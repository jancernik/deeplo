package config

import (
	"slices"
	"strings"
	"testing"
)

func TestValidateDeploySubdir(t *testing.T) {
	valid := []string{"app", "my app", "team/api", "app.v2", "-dash", "a//b", "trailing/"}
	for _, subdir := range valid {
		if err := ValidateDeploySubdir(subdir); err != nil {
			t.Errorf("ValidateDeploySubdir(%q) = %v, want nil", subdir, err)
		}
	}
	invalid := []string{"", "  ", ".", "..", "../x", "x/..", "a/./b", "a/../b", "/abs", "/", "nul\x00byte"}
	for _, subdir := range invalid {
		if err := ValidateDeploySubdir(subdir); err == nil {
			t.Errorf("ValidateDeploySubdir(%q) = nil, want error", subdir)
		}
	}
}

func TestCheckRemoteDir(t *testing.T) {
	cases := []struct {
		deployDir, remoteDir string
		ok                   bool
	}{
		{"/srv/apps", "/srv/apps/web", true},
		{"/srv/apps/", "/srv/apps/web", true},
		{"/srv/apps", "/srv/apps/team/api", true},
		{"apps", "apps/web", true},
		{".", "web", true},
		{"/", "/web", true},
		{"/srv/apps", "/srv/apps", false},
		{"/srv/apps", "/srv/apps/", false},
		{"/srv/apps", "/srv", false},
		{"/srv/apps", "/srv/apps-other/web", false},
		{"/srv/apps", "/etc", false},
		{"/srv/apps", "/", false},
		{"apps", "web", false},
		{".", "../web", false},
		{".", ".", false},
		{"", "web", false},
	}
	for _, tc := range cases {
		err := CheckRemoteDir(tc.deployDir, tc.remoteDir)
		if (err == nil) != tc.ok {
			t.Errorf("CheckRemoteDir(%q, %q) = %v, want ok=%v", tc.deployDir, tc.remoteDir, err, tc.ok)
		}
	}
}

// Every subdir accepted by validation must yield a directory that passes the
// runtime guard, so validation and the guard can't drift apart.
func TestRemoteDir_ValidSubdirsPassRuntimeGuard(t *testing.T) {
	for _, deployDir := range []string{"/srv/apps", "/srv/apps/", "apps", ".", "/"} {
		for _, subdir := range []string{"app", "team/api", "a//b", "trailing/"} {
			dir := RemoteDir(Host{DeployDir: deployDir}, Project{Name: "p", DeploySubdir: subdir})
			if err := CheckRemoteDir(deployDir, dir); err != nil {
				t.Errorf("deploy_dir %q subdir %q: %v", deployDir, subdir, err)
			}
		}
	}
}

// Configs that skip ApplyDefaults must still resolve to the project directory,
// never to deploy_dir itself.
func TestRemoteDir_EmptySubdirUsesProjectName(t *testing.T) {
	got := RemoteDir(Host{DeployDir: "/srv"}, Project{Name: "web"})
	if got != "/srv/web" {
		t.Errorf("RemoteDir = %q, want /srv/web", got)
	}
}

func TestRemoteDirsOverlap(t *testing.T) {
	cases := []struct {
		a, b    string
		overlap bool
	}{
		{"/srv/a", "/srv/b", false},
		{"/srv/a", "/srv/ab", false},
		{"/srv/a", "/srv/a.v2", false},
		{"/srv/a", "/srv/a", true},
		{"/srv/a", "/srv/a/b", true},
		{"/srv/a", "/srv/a.old", true},
		{"/srv/a", "/srv/a.staging", true},
		{"/srv/a", "/srv/a.old/x", true},
		{"/srv/a.staging", "/srv/a", true},
		{"/srv/a/", "/srv/a", true},
	}
	for _, tc := range cases {
		if got := remoteDirsOverlap(tc.a, tc.b); got != tc.overlap {
			t.Errorf("remoteDirsOverlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.overlap)
		}
	}
}

func issueFields(issues []ValidationIssue) []string {
	var fields []string
	for _, issue := range issues {
		fields = append(fields, issue.Field)
	}
	return fields
}

func TestValidate_DeploySubdir(t *testing.T) {
	for _, subdir := range []string{"..", "../escape", "/etc", "."} {
		t.Run(subdir, func(t *testing.T) {
			config := makeValidConfig()
			config.Projects[0].DeploySubdir = subdir
			fields := issueFields(config.BlockingIssues())
			if !slices.Contains(fields, "projects[0].deploy_subdir") {
				t.Errorf("expected projects[0].deploy_subdir error, got %v", fields)
			}
		})
	}
}

// The deploy_subdir default is the project name, so an unsafe name must be
// reported with a hint to set deploy_subdir.
func TestValidate_UnsafeProjectNameAsDefaultSubdir(t *testing.T) {
	config, err := Parse([]byte(`
hosts: [{name: h1, address: 10.0.0.1, deploy_dir: /srv}]
repos: [{name: r1, url: git@github.com:o/r.git}]
projects: [{name: "..", repo: r1, repo_subdir: app, targets: [h1]}]
`))
	if err != nil {
		t.Fatal(err)
	}
	issues := config.BlockingIssues()
	if len(issues) != 1 || issues[0].Field != "projects[0].deploy_subdir" {
		t.Fatalf("issues = %+v", issues)
	}
	if !strings.Contains(issues[0].Message, "set deploy_subdir") {
		t.Errorf("message lacks hint: %q", issues[0].Message)
	}
}

func TestValidate_RepoSubdir(t *testing.T) {
	for _, subdir := range []string{"..", "../other", "/abs", "a/../../b"} {
		t.Run(subdir, func(t *testing.T) {
			config := makeValidConfig()
			config.Projects[0].RepoSubdir = subdir
			fields := issueFields(config.BlockingIssues())
			if !slices.Contains(fields, "projects[0].repo_subdir") {
				t.Errorf("expected projects[0].repo_subdir error, got %v", fields)
			}
		})
	}
	for _, subdir := range []string{".", "apps/x", "apps/x/"} {
		config := makeValidConfig()
		config.Projects[0].RepoSubdir = subdir
		if issues := config.BlockingIssues(); len(issues) != 0 {
			t.Errorf("repo_subdir %q: unexpected issues %+v", subdir, issues)
		}
	}
}

func overlapConfig(first, second Project) *Config {
	config := makeValidConfig()
	config.Hosts = append(config.Hosts, Host{Name: "vm-docker-2", Address: "10.0.0.22", DeployDir: "/srv/deeplo/apps"})
	first.Repo, first.RepoSubdir, first.ComposeFiles = "infra", "apps/a", []string{"compose.yml"}
	second.Repo, second.RepoSubdir, second.ComposeFiles = "infra", "apps/b", []string{"compose.yml"}
	config.Projects = []Project{first, second}
	return config
}

func TestValidate_OverlappingRemoteDirs(t *testing.T) {
	cases := []struct {
		name          string
		first, second Project
	}{
		{"same subdir", Project{Name: "a", DeploySubdir: "shared"}, Project{Name: "b", DeploySubdir: "shared"}},
		{"nested", Project{Name: "a", DeploySubdir: "apps"}, Project{Name: "b", DeploySubdir: "apps/b"}},
		{"staging sibling", Project{Name: "a", DeploySubdir: "web"}, Project{Name: "b", DeploySubdir: "web.staging"}},
		{"old sibling", Project{Name: "a", DeploySubdir: "web"}, Project{Name: "b", DeploySubdir: "web.old"}},
		{"name default collides", Project{Name: "web"}, Project{Name: "b", DeploySubdir: "web"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.first.Targets = []string{"vm-docker-1"}
			tc.second.Targets = []string{"vm-docker-1"}
			issues := overlapConfig(tc.first, tc.second).BlockingIssues()
			if len(issues) != 1 || issues[0].Field != "projects[1].deploy_subdir" {
				t.Fatalf("issues = %+v, want one projects[1].deploy_subdir overlap", issues)
			}
			if !strings.Contains(issues[0].Message, `host "vm-docker-1"`) {
				t.Errorf("message should name the host: %q", issues[0].Message)
			}
		})
	}
}

// The same subdir is fine when the projects never share a host.
func TestValidate_SameSubdirOnDifferentHostsIsAllowed(t *testing.T) {
	first := Project{Name: "a", DeploySubdir: "shared", Targets: []string{"vm-docker-1"}}
	second := Project{Name: "b", DeploySubdir: "shared", Targets: []string{"vm-docker-2"}}
	if issues := overlapConfig(first, second).BlockingIssues(); len(issues) != 0 {
		t.Fatalf("unexpected issues: %+v", issues)
	}
}

func TestValidate_TildeDeployDirWarns(t *testing.T) {
	config := makeValidConfig()
	config.Hosts[0].DeployDir = "~/apps"
	if blocking := config.BlockingIssues(); len(blocking) != 0 {
		t.Fatalf("tilde must only warn, got %+v", blocking)
	}
	if fields := issueFields(config.Validate()); !slices.Contains(fields, "hosts[0].deploy_dir") {
		t.Errorf("expected a deploy_dir warning, got %v", fields)
	}
}

func TestApplyDefaults_NormalizesRepoSubdir(t *testing.T) {
	cases := map[string][]string{
		"apps/web/":   {"apps/web/**"},
		"./apps/web":  {"apps/web/**"},
		"apps//web":   {"apps/web/**"},
		".":           {"**"},
		"./":          {"**"},
		"apps/web":    {"apps/web/**"},
		"apps/../web": {"web/**"},
	}
	for raw, wantWatch := range cases {
		config := &Config{Projects: []Project{{Name: "p", RepoSubdir: raw}}}
		config.ApplyDefaults()
		project := config.Projects[0]
		if strings.HasSuffix(project.RepoSubdir, "/") || strings.Contains(project.RepoSubdir, "//") {
			t.Errorf("repo_subdir %q not normalized: %q", raw, project.RepoSubdir)
		}
		if !slices.Equal(project.WatchPaths, wantWatch) {
			t.Errorf("repo_subdir %q: watch_paths = %v, want %v", raw, project.WatchPaths, wantWatch)
		}
	}
}

func TestEffectiveWatchPaths_ExplicitWins(t *testing.T) {
	project := Project{RepoSubdir: "apps/web", WatchPaths: []string{"shared/**"}}
	if got := project.EffectiveWatchPaths(); !slices.Equal(got, []string{"shared/**"}) {
		t.Errorf("got %v", got)
	}
}
