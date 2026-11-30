package config

import (
	"fmt"
	"path"
	"strings"
)

// Returns the directory a project is deployed to on host.
func RemoteDir(host Host, project Project) string {
	return path.Join(host.DeployDir, project.EffectiveDeploySubdir())
}

// Returns a host entry through which config deploys project into dir on the
// machine host reaches.
func (config *Config) TargetDeployingInto(projectName string, host Host, dir string) (string, bool) {
	if config == nil {
		return "", false
	}
	project, ok := config.ProjectIndex()[projectName]
	if !ok {
		return "", false
	}
	hostByName := config.HostIndex()
	for _, name := range project.Targets {
		other, ok := hostByName[name]
		if ok && machineKey(other) == machineKey(host) && RemoteDir(other, project) == dir {
			return name, true
		}
	}
	return "", false
}

// Reports an error unless remoteDir lies strictly inside deployDir. Deploys and
// teardowns run rm -rf on the project directory and its staging siblings, so
// this guards against a directory that resolves to deployDir or outside it.
func CheckRemoteDir(deployDir, remoteDir string) error {
	if strings.TrimSpace(deployDir) == "" {
		return fmt.Errorf("deploy_dir is empty")
	}
	base := path.Clean(deployDir)
	dir := path.Clean(remoteDir)
	if !isWithin(dir, base) {
		return fmt.Errorf("remote directory %q is not inside deploy_dir %q", remoteDir, deployDir)
	}
	return nil
}

// Validates a deploy_subdir value, which defaults to the project name.
func ValidateDeploySubdir(subdir string) error {
	switch {
	case strings.TrimSpace(subdir) == "":
		return fmt.Errorf("must not be empty")
	case strings.ContainsRune(subdir, 0):
		return fmt.Errorf("must not contain NUL bytes")
	case path.IsAbs(subdir):
		return fmt.Errorf("must be relative to deploy_dir, got %q", subdir)
	}
	for segment := range strings.SplitSeq(subdir, "/") {
		if segment == "." || segment == ".." {
			return fmt.Errorf("must not contain '.' or '..' segments, got %q", subdir)
		}
	}
	return nil
}

// Validates a repo_subdir value. "." selects the repo root.
func validateRepoSubdir(subdir string) error {
	if path.IsAbs(subdir) {
		return fmt.Errorf("must be relative to the repo root, got %q", subdir)
	}
	if cleaned := path.Clean(subdir); cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("must stay inside the repo, got %q", subdir)
	}
	return nil
}

// Reports whether two project directories on the same host would interfere.
// A deploy also uses <dir>.staging and <dir>.old, so those count as owned.
func remoteDirsOverlap(first, second string) bool {
	for _, a := range ownedDirs(first) {
		for _, b := range ownedDirs(second) {
			if a == b || isWithin(a, b) || isWithin(b, a) {
				return true
			}
		}
	}
	return false
}

func ownedDirs(dir string) []string {
	dir = path.Clean(dir)
	return []string{dir, dir + ".staging", dir + ".old"}
}

// Reports whether child is a strict descendant of parent.
func isWithin(child, parent string) bool {
	if parent == "/" {
		return child != "/" && strings.HasPrefix(child, "/")
	}
	if parent == "." {
		return child != "." && !path.IsAbs(child) && child != ".." && !strings.HasPrefix(child, "../")
	}
	return strings.HasPrefix(child, parent+"/")
}
