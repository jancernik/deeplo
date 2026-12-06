package compose

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jancernik/deeplo/internal/ssh"
)

// Runs Docker Compose commands on a remote host through connection.
type Executor struct {
	connection ssh.Connection
	remoteDir  string // stable project directory on the remote host
	project    string // stable compose project name
	logger     *slog.Logger
}

func NewExecutor(connection ssh.Connection, remoteDir, project string, logger *slog.Logger) *Executor {
	return &Executor{
		connection: connection,
		remoteDir:  remoteDir,
		project:    sanitizeProjectName(project),
		logger:     logger.With("component", "compose"),
	}
}

// Runs `docker compose config` in dir to validate the compose files
func (executor *Executor) Preflight(ctx context.Context, dir string, composeFiles []string) error {
	command := executor.buildCommand(dir, composeFiles, "config")
	stdout, stderr, err := executor.connection.Run(ctx, command)
	if err != nil {
		return fmt.Errorf("compose config failed:\nstdout: %s\nstderr: %s", stdout, strings.TrimSpace(stderr))
	}
	return nil
}

// Stages the bundle in <remoteDir>.staging/, validates compose config, swaps
// staging into place, brings services up, and verifies all are running.
// On preflight failure staging is cleaned up, the live directory is untouched.
// The swap has a brief window where remoteDir is absent, unavoidable over SSH
func (executor *Executor) Deploy(ctx context.Context, bundle *Bundle, options DeployOptions) (*DeployResult, error) {
	if err := bundle.Validate(); err != nil {
		return nil, fmt.Errorf("invalid bundle: %w", err)
	}
	if len(options.ComposeFiles) == 0 {
		return nil, fmt.Errorf("at least one compose file is required in DeployOptions")
	}

	stagingDir := executor.remoteDir + ".staging"
	oldDir := executor.remoteDir + ".old"

	executor.cleanup(ctx, stagingDir)
	mkdirCommand := fmt.Sprintf("mkdir -p %s", shellQuote(stagingDir))
	if _, stderr, err := executor.connection.Run(ctx, mkdirCommand); err != nil {
		return nil, fmt.Errorf("create staging dir: %w (stderr: %s)", err, strings.TrimSpace(stderr))
	}

	for _, file := range bundle.Files {
		remotePath := path.Join(stagingDir, file.RemoteName)
		executor.logger.Debug("uploading bundle file", "file", file.RemoteName)
		if err := executor.connection.Upload(ctx, file.LocalPath, remotePath); err != nil {
			executor.cleanup(ctx, stagingDir)
			return nil, fmt.Errorf("upload %q: %w", file.RemoteName, err)
		}
	}

	// Only copy persist files absent from staging, a committed version always wins over the host copy.
	for _, name := range options.PersistFiles {
		srcPath := path.Join(executor.remoteDir, name)
		dstDir := path.Join(stagingDir, path.Dir(name))
		dstPath := path.Join(stagingDir, name)
		copyCommand := fmt.Sprintf(
			"if [ -f %s ] && [ ! -e %s ]; then mkdir -p %s && cp %s %s; fi",
			shellQuote(srcPath), shellQuote(dstPath), shellQuote(dstDir), shellQuote(srcPath), shellQuote(dstPath),
		)
		if _, stderr, err := executor.connection.Run(ctx, copyCommand); err != nil {
			executor.cleanup(ctx, stagingDir)
			return nil, fmt.Errorf("copy persist file %q: %w (stderr: %s)", name, err, strings.TrimSpace(stderr))
		}
	}

	executor.logger.Debug("running compose preflight", "dir", stagingDir)
	if err := executor.Preflight(ctx, stagingDir, options.ComposeFiles); err != nil {
		executor.cleanup(ctx, stagingDir)
		return nil, fmt.Errorf("preflight: %w", err)
	}

	var imagesBefore map[string]ContainerImage
	if options.Pull {
		// The staging files name the same project, so this lists the current containers.
		var err error
		if imagesBefore, err = executor.Images(ctx, stagingDir, options.ComposeFiles); err != nil {
			executor.logger.Warn("list images before pull", "err", err)
		}
		executor.logger.Info("running docker compose pull", "dir", stagingDir)
		pullCommand := executor.buildCommand(stagingDir, options.ComposeFiles, "pull", "--ignore-buildable")
		if stderr, err := executor.runWithOutput(ctx, pullCommand, options.PullOutput); err != nil {
			executor.cleanup(ctx, stagingDir)
			return nil, fmt.Errorf("pull: %w (stderr: %s)", err, strings.TrimSpace(stderr))
		}
	}

	executor.logger.Debug("performing directory swap", "dir", executor.remoteDir)
	swapCommand := fmt.Sprintf(
		"rm -rf %s && ( [ ! -d %s ] || mv %s %s ) && mv %s %s",
		shellQuote(oldDir),
		shellQuote(executor.remoteDir), shellQuote(executor.remoteDir), shellQuote(oldDir),
		shellQuote(stagingDir), shellQuote(executor.remoteDir),
	)
	if _, stderr, err := executor.connection.Run(ctx, swapCommand); err != nil {
		return nil, fmt.Errorf("directory swap failed: %w (stderr: %s)", err, strings.TrimSpace(stderr))
	}

	executor.cleanup(ctx, oldDir)

	executor.logger.Info("running docker compose up", "dir", executor.remoteDir)
	upCommand := executor.buildCommand(executor.remoteDir, options.ComposeFiles, "up", "--detach", "--remove-orphans", "--quiet-pull", "--force-recreate", "--build")
	stderr, err := executor.runWithOutput(ctx, upCommand, options.Output)
	if err != nil {
		return nil, fmt.Errorf("docker compose up: %w (stderr: %s)", err, strings.TrimSpace(stderr))
	}

	result := &DeployResult{}
	if imagesBefore != nil {
		if imagesAfter, err := executor.Images(ctx, executor.remoteDir, options.ComposeFiles); err != nil {
			executor.logger.Warn("list images after pull", "err", err)
		} else {
			result.Images = &ImageReport{Changed: changedImages(imagesBefore, imagesAfter)}
		}
	}

	executor.logger.Debug("verifying runtime state", "dir", executor.remoteDir)
	services, err := executor.verifyRuntime(ctx, options)
	result.Services = services
	if err != nil {
		return result, fmt.Errorf("runtime check: %w", err)
	}

	return result, nil
}

// Delay before the runtime check, so containers that crash on start have exited.
var RuntimeSettle = 3 * time.Second

// Interval between runtime checks while health checks are starting.
var HealthPoll = 2 * time.Second

// Checks the containers of the active services after RuntimeSettle, and again while
// a health check is starting. Containers of inactive profiles come from manual runs
// and are not part of the deploy.
func (executor *Executor) verifyRuntime(ctx context.Context, options DeployOptions) ([]ServiceStatus, error) {
	start := time.Now()
	if err := sleep(ctx, RuntimeSettle); err != nil {
		return nil, err
	}
	command := executor.buildCommand(executor.remoteDir, options.ComposeFiles, "config", "--services")
	stdout, stderr, err := executor.connection.Run(ctx, command)
	if err != nil {
		return nil, fmt.Errorf("compose config --services: %w (stderr: %s)", err, strings.TrimSpace(stderr))
	}
	names := strings.Fields(stdout)
	if len(names) == 0 {
		return nil, nil
	}

	output := options.HealthOutput
	if output == nil {
		output = io.Discard
	}
	waiting := map[string]bool{} // containers seen starting, by name
	announced := false
	for {
		services, err := executor.ps(ctx, options.ComposeFiles, names...)
		if err != nil {
			return services, err
		}
		var starting []string
		for _, service := range services {
			if problem := service.Problem(); problem != "" {
				return services, fmt.Errorf("service %q %s", service.Service, problem)
			}
			switch {
			case strings.EqualFold(service.Health, "starting"):
				starting = append(starting, service.Service)
				waiting[service.Name] = true
			case waiting[service.Name]:
				fmt.Fprintf(output, "%s is healthy after %s\n", service.Service, time.Since(start).Round(time.Second)) //nolint:errcheck
				delete(waiting, service.Name)
			}
		}
		if len(starting) == 0 || options.HealthTimeout <= 0 {
			return services, nil
		}
		if !announced {
			announced = true
			fmt.Fprintf(output, "Waiting for health checks: %s\n", strings.Join(slices.Compact(starting), ", ")) //nolint:errcheck
		}
		if time.Since(start) >= options.HealthTimeout {
			return services, fmt.Errorf("service %q did not pass its health check within %s", starting[0], options.HealthTimeout)
		}
		if err := sleep(ctx, HealthPoll); err != nil {
			return services, err
		}
	}
}

// Waits for duration, or returns the context error when ctx ends first.
func sleep(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Copies the command's output to output as it arrives, or after it exits when
// the connection cannot stream. Returns its stderr.
func (executor *Executor) runWithOutput(ctx context.Context, command string, output io.Writer) (string, error) {
	streamer, canStream := executor.connection.(ssh.Streamer)
	if output == nil || !canStream {
		stdout, stderr, err := executor.connection.Run(ctx, command)
		if output != nil {
			_, _ = io.WriteString(output, stdout+stderr)
		}
		return stderr, err
	}
	var stderr bytes.Buffer
	shared := &lockedWriter{writer: output}
	err := streamer.Stream(ctx, command, shared, io.MultiWriter(&stderr, shared))
	return stderr.String(), err
}

// Serializes the stdout and stderr copies into one writer.
type lockedWriter struct {
	mutex  sync.Mutex
	writer io.Writer
}

func (locked *lockedWriter) Write(p []byte) (int, error) {
	locked.mutex.Lock()
	defer locked.mutex.Unlock()
	return locked.writer.Write(p)
}

// Runs `docker compose ps --all --format json` and returns the parsed service list.
func (executor *Executor) Ps(ctx context.Context, composeFiles []string) ([]ServiceStatus, error) {
	return executor.ps(ctx, composeFiles)
}

// Lists the containers of the named services, or of all when none is given.
func (executor *Executor) ps(ctx context.Context, composeFiles []string, names ...string) ([]ServiceStatus, error) {
	args := []string{"--all", "--format", "json"}
	if len(names) > 0 {
		args = append(args, "--")
		for _, name := range names {
			args = append(args, shellQuote(name))
		}
	}
	command := executor.buildCommand(executor.remoteDir, composeFiles, "ps", args...)
	stdout, stderr, err := executor.connection.Run(ctx, command)
	if err != nil {
		return nil, fmt.Errorf("compose ps: %w (stderr: %s)", err, strings.TrimSpace(stderr))
	}
	stdout = strings.TrimSpace(stdout)
	if stdout == "" || stdout == "null" || stdout == "[]" {
		return nil, nil
	}
	var services []ServiceStatus
	decoder := json.NewDecoder(strings.NewReader(stdout))
	for decoder.More() {
		var service ServiceStatus
		if err := decoder.Decode(&service); err != nil {
			return nil, fmt.Errorf("parse compose ps output: %w\nraw: %s", err, stdout)
		}
		services = append(services, service)
	}
	return services, nil
}

// Returns the image of each container by name, from `docker compose images` in dir.
func (executor *Executor) Images(ctx context.Context, dir string, composeFiles []string) (map[string]ContainerImage, error) {
	command := executor.buildCommand(dir, composeFiles, "images", "--format", "json")
	stdout, stderr, err := executor.connection.Run(ctx, command)
	if err != nil {
		return nil, fmt.Errorf("compose images: %w (stderr: %s)", err, strings.TrimSpace(stderr))
	}
	images := make(map[string]ContainerImage)
	stdout = strings.TrimSpace(stdout)
	if stdout == "" || stdout == "null" {
		return images, nil
	}
	// Accepts a JSON array or one object per line.
	var rows []ContainerImage
	if strings.HasPrefix(stdout, "[") {
		if err := json.Unmarshal([]byte(stdout), &rows); err != nil {
			return nil, fmt.Errorf("parse compose images output: %w", err)
		}
	} else {
		decoder := json.NewDecoder(strings.NewReader(stdout))
		for decoder.More() {
			var row ContainerImage
			if err := decoder.Decode(&row); err != nil {
				return nil, fmt.Errorf("parse compose images output: %w", err)
			}
			rows = append(rows, row)
		}
	}
	for _, row := range rows {
		images[row.ContainerName] = row
	}
	return images, nil
}

// Lists the containers in after whose image differs from before, by name.
func changedImages(before, after map[string]ContainerImage) []ImageChange {
	var changes []ImageChange
	for name, image := range after {
		previous, existed := before[name]
		if existed && previous.ID == image.ID {
			continue
		}
		change := ImageChange{Container: name, Image: image.Repository + ":" + image.Tag, To: image.ID}
		if existed {
			change.From = previous.ID
		}
		changes = append(changes, change)
	}
	slices.SortFunc(changes, func(a, b ImageChange) int { return strings.Compare(a.Container, b.Container) })
	return changes
}

// Writes the output of `docker compose logs` to output as it arrives, stderr included.
func (executor *Executor) Logs(ctx context.Context, composeFiles []string, options LogsOptions, output io.Writer) error {
	args := []string{"--no-color"}
	if options.Tail != "" {
		args = append(args, "--tail", shellQuote(options.Tail))
	}
	if options.Follow {
		args = append(args, "--follow")
	}
	if len(options.Services) > 0 {
		args = append(args, "--")
		for _, service := range options.Services {
			args = append(args, shellQuote(service))
		}
	}
	command := executor.buildCommand(executor.remoteDir, composeFiles, "logs", args...)
	var err error
	if streamer, canStream := executor.connection.(ssh.Streamer); canStream {
		shared := &lockedWriter{writer: output}
		err = streamer.Stream(ctx, command, shared, shared)
	} else {
		var stdout, stderr string
		stdout, stderr, err = executor.connection.Run(ctx, command)
		_, _ = io.WriteString(output, stdout+stderr)
	}
	if err != nil {
		return fmt.Errorf("compose logs: %w", err)
	}
	return nil
}

// Runs `docker compose down --remove-orphans` to stop and remove containers.
func (executor *Executor) Down(ctx context.Context, composeFiles []string) error {
	command := executor.buildCommand(executor.remoteDir, composeFiles, "down", "--remove-orphans")
	_, stderr, err := executor.connection.Run(ctx, command)
	if err != nil {
		return fmt.Errorf("compose down: %w (stderr: %s)", err, strings.TrimSpace(stderr))
	}
	return nil
}

// Removes the given directory, best-effort.
func (executor *Executor) cleanup(ctx context.Context, directory string) {
	if _, _, err := executor.connection.Run(ctx, "rm -rf "+shellQuote(directory)); err != nil {
		executor.logger.Debug("directory cleanup failed (non-fatal)", "err", err)
	}
}

func (executor *Executor) buildCommand(dir string, composeFiles []string, subcommand string, args ...string) string {
	parts := []string{"cd", shellQuote(dir), "&&", "docker compose"}
	if executor.project != "" {
		parts = append(parts, "--project-name", shellQuote(executor.project))
	}
	for _, composeFile := range composeFiles {
		parts = append(parts, "-f", shellQuote(composeFile))
	}
	parts = append(parts, subcommand)
	parts = append(parts, args...)
	return strings.Join(parts, " ")
}

func sanitizeProjectName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return ""
	}

	var builder strings.Builder
	lastWasReplacement := false
	for _, character := range name {
		switch {
		case character >= 'a' && character <= 'z', character >= '0' && character <= '9':
			builder.WriteRune(character)
			lastWasReplacement = false
		case character == '-' || character == '_':
			builder.WriteRune(character)
			lastWasReplacement = false
		default:
			if !lastWasReplacement {
				builder.WriteByte('-')
				lastWasReplacement = true
			}
		}
	}

	out := strings.Trim(builder.String(), "-_")
	if out == "" {
		return ""
	}
	if out[0] >= '0' && out[0] <= '9' {
		out = "deeplo-" + out
	}
	return out
}

// Returns single-quotes argument for safe shell use.
func shellQuote(argument string) string {
	return "'" + strings.ReplaceAll(argument, "'", "'\\''") + "'"
}
