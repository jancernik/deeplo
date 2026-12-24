package config

import (
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type Severity int

const (
	SeverityError Severity = iota
	SeverityWarning
)

type ValidationIssue struct {
	Field    string
	Message  string
	Severity Severity
}

func (config *Config) Validate() []ValidationIssue {
	var issues []ValidationIssue

	add := func(field, format string, args ...any) {
		issues = append(issues, ValidationIssue{Field: field, Message: fmt.Sprintf(format, args...), Severity: SeverityError})
	}
	addWarning := func(field, format string, args ...any) {
		issues = append(issues, ValidationIssue{Field: field, Message: fmt.Sprintf(format, args...), Severity: SeverityWarning})
	}

	// Hosts
	if len(config.Hosts) == 0 {
		add("hosts", "at least one host is required")
	}
	seenHosts := make(map[string]bool)
	for i, host := range config.Hosts {
		prefix := fmt.Sprintf("hosts[%d]", i)
		if host.Name == "" {
			add(prefix+".name", "name is required")
		} else if seenHosts[host.Name] {
			add(prefix+".name", "duplicate host name %q", host.Name)
		} else {
			seenHosts[host.Name] = true
		}
		if host.Address == "" {
			add(prefix+".address", "address is required")
		}
		if host.DeployDir == "" {
			add(prefix+".deploy_dir", "deploy_dir is required")
		} else if strings.HasPrefix(host.DeployDir, "~") {
			addWarning(prefix+".deploy_dir", "~ is not expanded on the host, use an absolute path, got %q", host.DeployDir)
		}
		if host.Port != 0 && (host.Port < 1 || host.Port > 65535) {
			add(prefix+".port", "must be 1–65535 when set, got %d", host.Port)
		}
	}

	// Repos
	if len(config.Repos) == 0 {
		add("repos", "at least one repo is required")
	}
	seenRepos := make(map[string]bool)
	for i, repo := range config.Repos {
		prefix := fmt.Sprintf("repos[%d]", i)
		if repo.Name == "" {
			add(prefix+".name", "name is required")
		} else if seenRepos[repo.Name] {
			add(prefix+".name", "duplicate repo name %q", repo.Name)
		} else {
			seenRepos[repo.Name] = true
		}
		if repo.URL == "" {
			add(prefix+".url", "url is required")
		}
		if repo.Branch == "" {
			add(prefix+".branch", "branch is required")
		}
		switch repo.TriggerMode {
		case TriggerModeWebhook, TriggerModePoll, TriggerModeHybrid, "":
		default:
			add(prefix+".trigger_mode", "unknown trigger mode %q, must be webhook, poll, or hybrid", repo.TriggerMode)
		}
		if field := prefix + ".poll_interval"; repo.PollInterval < 0 || config.zeros[field] {
			add(field, "poll_interval must be more than 0, leave it out for the default of 60s")
		}
	}

	// Projects
	if len(config.Projects) == 0 {
		addWarning("projects", "no projects configured; the daemon will deploy nothing and tear down existing deployments")
	}
	seenProjects := make(map[string]bool)
	for i, project := range config.Projects {
		prefix := fmt.Sprintf("projects[%d]", i)
		if project.Name == "" {
			add(prefix+".name", "name is required")
		} else if seenProjects[project.Name] {
			add(prefix+".name", "duplicate project name %q", project.Name)
		} else {
			seenProjects[project.Name] = true
		}
		if project.Repo == "" {
			add(prefix+".repo", "repo is required")
		} else if !seenRepos[project.Repo] {
			add(prefix+".repo", "repo %q does not reference a known repo", project.Repo)
		}
		if project.RepoSubdir == "" {
			add(prefix+".repo_subdir", "repo_subdir is required")
		} else if err := validateRepoSubdir(project.RepoSubdir); err != nil {
			add(prefix+".repo_subdir", "%v", err)
		}
		if err := ValidateDeploySubdir(project.EffectiveDeploySubdir()); err != nil {
			if project.DeploySubdir == "" || project.DeploySubdir == project.Name {
				add(prefix+".deploy_subdir", "%v (defaults to the project name, set deploy_subdir explicitly)", err)
			} else {
				add(prefix+".deploy_subdir", "%v", err)
			}
		}
		if len(project.ComposeFiles) == 0 {
			add(prefix+".compose_files", "at least one compose file is required")
		}
		for j, pattern := range project.WatchPaths {
			if err := validateWatchPath(pattern); err != nil {
				add(fmt.Sprintf("%s.watch_paths[%d]", prefix, j), "%v", err)
			}
		}
		for j, name := range project.PersistFiles {
			if err := validatePersistFile(name); err != nil {
				add(fmt.Sprintf("%s.persist_files[%d]", prefix, j), "%v", err)
			}
		}
		if field := prefix + ".health_timeout"; project.HealthTimeout < 0 || config.zeros[field] {
			add(field, "health_timeout must be more than 0, leave it out for the default of 5m")
		}
		if field := prefix + ".keep_releases"; project.KeepReleases < 0 || config.zeros[field] {
			add(field, "keep_releases must be at least 1, leave it out for the default of 3")
		}
		if len(project.Targets) == 0 {
			add(prefix+".targets", "at least one target host is required")
		}
		for j, target := range project.Targets {
			if !seenHosts[target] {
				add(fmt.Sprintf("%s.targets[%d]", prefix, j), "target %q does not reference a known host", target)
			}
		}
	}

	for _, overlap := range config.overlappingRemoteDirs() {
		add(overlap.field, "%s", overlap.message)
	}

	return issues
}

type remoteDirOverlap struct {
	field   string
	message string
}

// Finds projects whose remote directories on one machine would interfere,
// since deploying or removing one would replace or delete the other's files.
// Host entries with the same address and port count as one machine.
func (config *Config) overlappingRemoteDirs() []remoteDirOverlap {
	type placement struct {
		index   int
		project string
		host    string
		dir     string
	}
	hostByName := config.HostIndex()
	placementsByMachine := make(map[string][]placement)
	var machineOrder []string
	for i, project := range config.Projects {
		if ValidateDeploySubdir(project.EffectiveDeploySubdir()) != nil {
			continue
		}
		for _, hostName := range project.Targets {
			host, ok := hostByName[hostName]
			if !ok || host.DeployDir == "" {
				continue
			}
			machine := machineKey(host)
			if _, seen := placementsByMachine[machine]; !seen {
				machineOrder = append(machineOrder, machine)
			}
			placementsByMachine[machine] = append(placementsByMachine[machine], placement{i, project.Name, hostName, RemoteDir(host, project)})
		}
	}

	var overlaps []remoteDirOverlap
	for _, machine := range machineOrder {
		placements := placementsByMachine[machine]
		for j := range placements {
			for i := range j {
				first, second := placements[i], placements[j]
				if first.host == second.host && first.project == second.project {
					continue
				}
				if !remoteDirsOverlap(first.dir, second.dir) {
					continue
				}
				message := fmt.Sprintf("remote directory %q overlaps project %q (%q) on host %q",
					second.dir, first.project, first.dir, second.host)
				if first.host != second.host {
					message = fmt.Sprintf("remote directory %q on host %q overlaps project %q (%q) on host %q, which has the same address",
						second.dir, second.host, first.project, first.dir, first.host)
				}
				overlaps = append(overlaps, remoteDirOverlap{
					field:   fmt.Sprintf("projects[%d].deploy_subdir", second.index),
					message: message,
				})
			}
		}
	}
	return overlaps
}

// Identifies the machine a host entry reaches. A relative deploy_dir resolves
// in the SSH user's home, so the user is part of the key then.
func machineKey(host Host) string {
	key := strings.ToLower(strings.TrimSpace(host.Address)) + ":" + strconv.Itoa(host.Port)
	if !path.IsAbs(host.DeployDir) {
		key += ":" + host.User
	}
	return key
}

func (config *Config) BlockingIssues() []ValidationIssue {
	var blocking []ValidationIssue
	for _, issue := range config.Validate() {
		if issue.Severity == SeverityError {
			blocking = append(blocking, issue)
		}
	}
	return blocking
}

func validatePersistFile(name string) error {
	if name == "" {
		return fmt.Errorf("persist file name must not be empty")
	}
	if strings.HasPrefix(name, "/") {
		return fmt.Errorf("persist file name must be relative, got %q", name)
	}
	if slices.Contains(strings.Split(name, "/"), "..") {
		return fmt.Errorf("persist file name must not contain '..', got %q", name)
	}
	return nil
}

func validateWatchPath(pattern string) error {
	if pattern == "" {
		return fmt.Errorf("watch path must not be empty")
	}
	for segment := range strings.SplitSeq(pattern, "/") {
		if segment == "**" {
			continue
		}
		if _, err := filepath.Match(segment, "x"); err != nil {
			return fmt.Errorf("invalid watch path pattern %q: %w", pattern, err)
		}
	}
	return nil
}
