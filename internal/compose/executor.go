package compose

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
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
	home       string // working directory of the SSH session, set on first use
}

func NewExecutor(connection ssh.Connection, remoteDir, project string, logger *slog.Logger) *Executor {
	return &Executor{
		connection: connection,
		remoteDir:  remoteDir,
		project:    sanitizeProjectName(project),
		logger:     logger.With("component", "compose"),
	}
}

// Runs `docker compose config` in dir to validate the compose files, then checks
// that every bind mount from the deploy directory has its source in dir.
func (executor *Executor) Preflight(ctx context.Context, dir string, composeFiles []string) error {
	_, err := executor.preflight(ctx, dir, composeFiles)
	return err
}

func (executor *Executor) preflight(ctx context.Context, dir string, composeFiles []string) (*composeModel, error) {
	command := executor.buildCommand(dir, composeFiles, "config", "--format", "json")
	stdout, stderr, err := executor.connection.Run(ctx, command)
	if err != nil {
		return nil, fmt.Errorf("compose config failed:\nstdout: %s\nstderr: %s", stdout, strings.TrimSpace(stderr))
	}
	model := &composeModel{}
	if strings.TrimSpace(stdout) != "" {
		if err := json.Unmarshal([]byte(stdout), model); err != nil {
			return nil, fmt.Errorf("parse compose config: %w", err)
		}
	}
	return model, executor.checkBindMounts(ctx, dir, model)
}

// The parts of the resolved compose config that deploys check.
type composeModel struct {
	Services map[string]composeService `json:"services"`
}

type composeService struct {
	Scale  *int `json:"scale"`
	Deploy struct {
		Replicas *int `json:"replicas"`
	} `json:"deploy"`
	Provider json.RawMessage `json:"provider"`
	Volumes  []struct {
		Type   string `json:"type"`
		Source string `json:"source"`
	} `json:"volumes"`
}

func (service composeService) replicas() int {
	switch {
	case service.Scale != nil:
		return *service.Scale
	case service.Deploy.Replicas != nil:
		return *service.Deploy.Replicas
	default:
		return 1
	}
}

// Fails for bind mounts whose source lies in the deploy directory but is missing from
// dir. Docker would create the source as a root-owned directory, which the next deploy
// replaces with the rest of the directory.
func (executor *Executor) checkBindMounts(ctx context.Context, dir string, model *composeModel) error {
	if len(model.Services) == 0 {
		return nil
	}
	// Compose reports absolute sources, and a relative deploy_dir is in the SSH user's home.
	absoluteDir, err := executor.absolute(ctx, dir)
	if err != nil {
		return err
	}
	absoluteRemoteDir, err := executor.absolute(ctx, executor.remoteDir)
	if err != nil {
		return err
	}
	servicesBySource := map[string][]string{} // relative source path -> services
	for name, service := range model.Services {
		for _, volume := range service.Volumes {
			if volume.Type != "bind" {
				continue
			}
			if relative, ok := relativeTo(volume.Source, absoluteDir, absoluteRemoteDir); ok && relative != "." {
				servicesBySource[relative] = append(servicesBySource[relative], name)
			}
		}
	}
	if len(servicesBySource) == 0 {
		return nil
	}

	sources := slices.Sorted(maps.Keys(servicesBySource))
	quoted := make([]string, len(sources))
	for i, source := range sources {
		quoted[i] = shellQuote(source)
	}
	command := fmt.Sprintf(`cd %s && for p in %s; do [ -e "$p" ] || [ -L "$p" ] || printf '%%s\n' "$p"; done`,
		shellQuote(dir), strings.Join(quoted, " "))
	stdout, stderr, err := executor.connection.Run(ctx, command)
	if err != nil {
		return fmt.Errorf("check bind mount sources: %w (stderr: %s)", err, strings.TrimSpace(stderr))
	}
	var missing []string
	for _, source := range strings.Split(strings.TrimSpace(stdout), "\n") {
		if source == "" {
			continue
		}
		services := servicesBySource[source]
		slices.Sort(services)
		missing = append(missing, fmt.Sprintf("./%s (%s)", source, strings.Join(slices.Compact(services), ", ")))
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("bind mounts from the deploy directory that the deploy does not include: %s. "+
		"Each deploy replaces %s, so Docker would create them as root and their contents would not survive the next deploy. "+
		"Use a named volume or a path outside the deploy directory, or ship them with extra_files. "+
		"An empty directory needs a file in the repo, such as .gitkeep",
		strings.Join(missing, ", "), executor.remoteDir)
}

// Returns source relative to the first of dirs that contains it.
func relativeTo(source string, dirs ...string) (string, bool) {
	source = path.Clean(source)
	for _, dir := range dirs {
		dir = path.Clean(dir)
		if source == dir {
			return ".", true
		}
		if relative, ok := strings.CutPrefix(source, dir+"/"); ok {
			return relative, true
		}
	}
	return "", false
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

	if err := executor.removeDir(ctx, stagingDir, options.Output); err != nil {
		return nil, fmt.Errorf("remove leftover staging dir: %w", err)
	}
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

	composeFiles := options.ComposeFiles
	if len(options.PinnedImages) > 0 {
		if err := executor.uploadPins(ctx, stagingDir, options.PinnedImages); err != nil {
			executor.cleanup(ctx, stagingDir)
			return nil, fmt.Errorf("upload image pins: %w", err)
		}
		composeFiles = append(slices.Clone(composeFiles), pinsFile)
	}

	executor.logger.Debug("running compose preflight", "dir", stagingDir)
	model, err := executor.preflight(ctx, stagingDir, composeFiles)
	if err == nil && len(options.PinnedImages) > 0 {
		missing, idle := unpinnedServices(model, options.PinnedImages)
		switch {
		case len(missing) > 0:
			err = fmt.Errorf("the release has no image for %s. Its environment may have changed since, such as COMPOSE_PROFILES in .env",
				strings.Join(missing, ", "))
		case len(idle) > 0:
			err = executor.uploadPins(ctx, stagingDir, pinIdleServices(options.PinnedImages, idle))
		}
	}
	if err != nil {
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

	if err := executor.removeDir(ctx, oldDir, options.Output); err != nil {
		executor.cleanup(ctx, stagingDir)
		return nil, fmt.Errorf("remove leftover previous dir: %w", err)
	}
	executor.logger.Debug("performing directory swap", "dir", executor.remoteDir)
	swapCommand := fmt.Sprintf(
		"( [ ! -d %s ] || mv %s %s ) && mv %s %s",
		shellQuote(executor.remoteDir), shellQuote(executor.remoteDir), shellQuote(oldDir),
		shellQuote(stagingDir), shellQuote(executor.remoteDir),
	)
	if _, stderr, err := executor.connection.Run(ctx, swapCommand); err != nil {
		return nil, fmt.Errorf("directory swap failed: %w (stderr: %s)", err, strings.TrimSpace(stderr))
	}
	executor.logger.Info("running docker compose up", "dir", executor.remoteDir)
	upArgs := []string{"--detach", "--remove-orphans", "--quiet-pull", "--force-recreate"}
	if len(options.PinnedImages) == 0 {
		// A build would replace the pinned images.
		upArgs = append(upArgs, "--build")
	}
	upCommand := executor.buildCommand(executor.remoteDir, composeFiles, "up", upArgs...)
	stderr, err := executor.runWithOutput(ctx, upCommand, options.Output)
	if err != nil {
		// Containers that up did not replace still mount the previous dir, so the next
		// deploy removes it.
		return nil, fmt.Errorf("docker compose up: %w (stderr: %s)", err, strings.TrimSpace(stderr))
	}
	if err := executor.removeDir(ctx, oldDir, options.Output); err != nil {
		executor.logger.Warn("could not remove the previous deploy dir, the next deploy retries", "err", err)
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

// Runs `docker compose down --remove-orphans` to stop and remove containers. Without
// the project directory, as after a failed first deploy, the containers are found by
// the project name.
func (executor *Executor) Down(ctx context.Context, composeFiles []string) error {
	command := executor.buildCommand(executor.remoteDir, composeFiles, "down", "--remove-orphans")
	if executor.project != "" {
		command = fmt.Sprintf("if [ -d %s ]; then %s; else docker compose --project-name %s down --remove-orphans; fi",
			shellQuote(executor.remoteDir), command, shellQuote(executor.project))
	}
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

// Removes the project directory and the staging and previous dirs of its deploys.
func (executor *Executor) RemoveDirs(ctx context.Context) error {
	for _, dir := range []string{executor.remoteDir, executor.remoteDir + ".staging", executor.remoteDir + ".old"} {
		if err := executor.removeDir(ctx, dir, nil); err != nil {
			return err
		}
	}
	return nil
}

// Image of the helper container that removes files the deploy user cannot.
const CleanupImage = "busybox:1.37"

// Removes dir. Containers write files as their own users into the bind mounts of a
// deploy directory, and the deploy user cannot remove those. A root helper container
// removes them, which the deploy user's Docker access allows. The helper only runs
// where the deploy user can write the parent dir, as it can in deploy_dir.
func (executor *Executor) removeDir(ctx context.Context, dir string, output io.Writer) error {
	_, stderr, err := executor.connection.Run(ctx, "rm -rf "+shellQuote(dir))
	if err == nil {
		return nil
	}
	manual := fmt.Sprintf("remove %s: %s. Remove it as root on the host", dir, strings.TrimSpace(firstLine(stderr)))
	absoluteDir, err := executor.absolute(ctx, dir)
	if err != nil {
		return fmt.Errorf("%s (%w)", manual, err)
	}
	if _, _, err := executor.connection.Run(ctx, "test -w "+shellQuote(path.Dir(absoluteDir))); err != nil {
		return fmt.Errorf("%s (the deploy user cannot write its parent dir, so no helper container removes it)", manual)
	}
	executor.logger.Info("removing files of other users with a helper container", "dir", dir, "image", CleanupImage)
	// --mount takes CSV, where a quoted field can hold commas and doubled quotes.
	source := `"source=` + strings.ReplaceAll(absoluteDir, `"`, `""`) + `"`
	helper := fmt.Sprintf(
		"docker run --rm --network none --security-opt label=disable --user 0:0 --mount %s %s find /target -mindepth 1 -delete && rm -rf %s",
		shellQuote("type=bind,"+source+",target=/target"), CleanupImage, shellQuote(dir),
	)
	if _, stderr, err := executor.connection.Run(ctx, helper); err != nil {
		return fmt.Errorf("%s (the helper container failed: %w: %s)", manual, err, strings.TrimSpace(stderr))
	}
	if output != nil {
		fmt.Fprintf(output, "Removed %s, with files of other users, from a helper container\n", dir) //nolint:errcheck
	}
	return nil
}

// Returns dir as an absolute path. Relative paths are in the SSH session's working
// directory, the user's home.
func (executor *Executor) absolute(ctx context.Context, dir string) (string, error) {
	if path.IsAbs(dir) {
		return path.Clean(dir), nil
	}
	if executor.home == "" {
		stdout, stderr, err := executor.connection.Run(ctx, "pwd")
		home := strings.TrimSpace(stdout)
		if err != nil || !path.IsAbs(home) {
			return "", fmt.Errorf("resolve the home dir: %v (stdout: %q, stderr: %s)", err, home, strings.TrimSpace(stderr))
		}
		executor.home = home
	}
	return path.Join(executor.home, dir), nil
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return line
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
