package compose

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"path"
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

	executor.logger.Debug("verifying runtime state", "dir", executor.remoteDir)
	services, psErr := executor.runtimeState(ctx, options.ComposeFiles)
	result := &DeployResult{Services: services}
	if psErr != nil {
		return result, fmt.Errorf("runtime check: %w", psErr)
	}
	for _, service := range services {
		if problem := service.Problem(); problem != "" {
			return result, fmt.Errorf("runtime check: service %q %s", service.Service, problem)
		}
	}

	return result, nil
}

// Delay before the runtime check, so containers that crash on start have exited.
var RuntimeSettle = 3 * time.Second

// Lists the containers of the active services after RuntimeSettle. Containers of
// inactive profiles come from manual runs and are not part of the deploy.
func (executor *Executor) runtimeState(ctx context.Context, composeFiles []string) ([]ServiceStatus, error) {
	select {
	case <-time.After(RuntimeSettle):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	command := executor.buildCommand(executor.remoteDir, composeFiles, "config", "--services")
	stdout, stderr, err := executor.connection.Run(ctx, command)
	if err != nil {
		return nil, fmt.Errorf("compose config --services: %w (stderr: %s)", err, strings.TrimSpace(stderr))
	}
	names := strings.Fields(stdout)
	if len(names) == 0 {
		return nil, nil
	}
	return executor.ps(ctx, composeFiles, names...)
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
