package compose_test

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jancernik/deeplo/internal/compose"
)

func TestReleaseTag(t *testing.T) {
	cases := map[string]string{
		"web":       "deeplo.local/web:1-app",
		"My_App.v2": "deeplo.local/my-app-v2:1-app",
		"__":        "deeplo.local/project:1-app",
	}
	for project, want := range cases {
		if got := compose.ReleaseTag(project, "1", "app"); got != want {
			t.Errorf("ReleaseTag(%q) = %q, want %q", project, got, want)
		}
	}
}

// Docker allows 128 characters after the colon.
func TestReleaseTag_ShortensLongServiceNames(t *testing.T) {
	long := strings.Repeat("a", 130)
	first, second := compose.ReleaseTag("web", "1", long+"1"), compose.ReleaseTag("web", "1", long+"2")
	if _, tag, _ := strings.Cut(first, ":"); len(tag) != 128 || first == second {
		t.Errorf("tags = %q and %q", first, second)
	}
}

func TestContainerSources(t *testing.T) {
	conn := &mockConn{responders: []responder{{match: "docker inspect", stdout: strings.Join([]string{
		"/app-web-1|web|sha256:aa|nginx",
		"/app-db-1|db|sha256:bb|docker.io/library/postgres:16",
		"/app-api-1|api|sha256:cc|localhost:5000/api",
		"/app-pin-1|pin|sha256:dd|docker.io/library/nginx@sha256:ee",
		"/app-tag-1|tag|sha256:ff|localhost:5000/api:1@sha256:ee",
	}, "\n") + "\n"}}}
	sources, err := newExec(t, conn, "/srv/myapp").ContainerSources(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []compose.ContainerSource{
		{Container: "app-web-1", Service: "web", ImageID: "sha256:aa", Reference: "nginx:latest"},
		{Container: "app-db-1", Service: "db", ImageID: "sha256:bb", Reference: "postgres:16"},
		{Container: "app-api-1", Service: "api", ImageID: "sha256:cc", Reference: "localhost:5000/api:latest"},
		{Container: "app-pin-1", Service: "pin", ImageID: "sha256:dd", Reference: "nginx@sha256:ee"},
		{Container: "app-tag-1", Service: "tag", ImageID: "sha256:ff", Reference: "localhost:5000/api@sha256:ee"},
	}
	if !slices.Equal(sources, want) {
		t.Errorf("sources = %+v", sources)
	}
}

func TestTagImages_ReturnsMissing(t *testing.T) {
	conn := &mockConn{responders: []responder{{match: "docker tag", stdout: "deeplo.local/web:1-db\n"}}}
	missing, err := newExec(t, conn, "/srv/myapp").TagImages(context.Background(),
		map[string]string{"deeplo.local/web:1-app": "sha256:aa", "deeplo.local/web:1-db": "sha256:bb"})
	if err != nil || !slices.Equal(missing, []string{"deeplo.local/web:1-db"}) {
		t.Errorf("missing = %v, err %v", missing, err)
	}
}

func pinnedDeploy(t *testing.T, conn *mockConn) error {
	t.Helper()
	_, err := newExec(t, conn, "/srv/myapp").Deploy(context.Background(),
		makeBundle(t, map[string]string{"compose.yml": "services: {}\n"}),
		compose.DeployOptions{ComposeFiles: []string{"compose.yml"}, PinnedImages: map[string]string{"web": "deeplo.local/web:1-web"}})
	return err
}

func TestDeploy_PinnedImagesAreNotBuilt(t *testing.T) {
	conn := &mockConn{responders: []responder{
		{match: "config --format json", stdout: `{"services":{"web":{},"db":{"provider":{"type":"cloud"}}}}`},
	}}
	if err := pinnedDeploy(t, conn); err != nil {
		t.Fatal(err)
	}
	var up string
	for _, command := range conn.runLog {
		if strings.Contains(command, " up ") {
			up = command
		}
	}
	if !strings.Contains(up, "-f '.deeplo-images.yml' up") || strings.Contains(up, "--build") {
		t.Errorf("up = %q", up)
	}
	if !slices.ContainsFunc(conn.uploadLog, func(entry string) bool { return strings.HasSuffix(entry, "/srv/myapp.staging/.deeplo-images.yml") }) {
		t.Errorf("uploads = %v", conn.uploadLog)
	}
}

// Compose pulls or builds the image of a service without replicas too.
func TestDeploy_PinsServicesWithoutReplicas(t *testing.T) {
	conn := &pinReadingConn{mockConn: mockConn{responders: []responder{
		{match: "config --format json", stdout: `{"services":{"web":{},"off":{"scale":0},"none":{"deploy":{"replicas":0}}}}`},
	}}}
	_, err := compose.NewExecutor(conn, "/srv/myapp", "myapp", slog.Default()).Deploy(context.Background(),
		makeBundle(t, map[string]string{"compose.yml": "services: {}\n"}),
		compose.DeployOptions{ComposeFiles: []string{"compose.yml"}, PinnedImages: map[string]string{"web": "deeplo.local/web:1-web"}})
	if err != nil {
		t.Fatal(err)
	}
	pin := `{"image":"deeplo.local/web:1-web","pull_policy":"never"}`
	if want := `{"services":{"none":` + pin + `,"off":` + pin + `,"web":` + pin + `}}`; conn.pins != want {
		t.Errorf("pins = %s, want %s", conn.pins, want)
	}
}

// Keeps the content of the last uploaded pins file.
type pinReadingConn struct {
	mockConn
	pins string
}

func (conn *pinReadingConn) Upload(ctx context.Context, localPath, remotePath string) error {
	if strings.HasSuffix(remotePath, ".deeplo-images.yml") {
		content, err := os.ReadFile(localPath)
		if err != nil {
			return err
		}
		conn.pins = string(content)
	}
	return conn.mockConn.Upload(ctx, localPath, remotePath)
}

func TestDeploy_RefusesServicesWithoutAPinnedImage(t *testing.T) {
	conn := &mockConn{responders: []responder{{match: "config --format json", stdout: `{"services":{"web":{},"debug":{}}}`}}}
	err := pinnedDeploy(t, conn)
	if err == nil || !strings.HasPrefix(err.Error(), "preflight: the release has no image for debug") {
		t.Fatalf("err = %v", err)
	}
	for _, command := range conn.runLog {
		if strings.Contains(command, " up ") || strings.Contains(command, "mv ") {
			t.Errorf("the host changed: %q", command)
		}
	}
}

func TestRemoveImage_ReportsAFailure(t *testing.T) {
	conn := &mockConn{responders: []responder{{match: "docker rmi", stderr: "conflict", err: errors.New("exit 1")}}}
	_, err := newExec(t, conn, "/srv/myapp").RemoveImage(context.Background(), "sha256:aa", []string{"app:1"}, nil)
	if err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Errorf("err = %v", err)
	}
}
