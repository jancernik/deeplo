package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func run(t *testing.T, dir string, name string, args ...string) string {
	t.Helper()
	command := exec.Command(name, args...)
	command.Dir = dir
	command.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func commit(t *testing.T, work string, files map[string]string, remove ...string) string {
	t.Helper()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(work, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range remove {
		run(t, work, "git", "rm", "-q", name)
	}
	run(t, work, "git", "add", "-A")
	run(t, work, "git", "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "change")
	run(t, work, "git", "push", "-q", "origin", "HEAD:main")
	return run(t, work, "git", "rev-parse", "HEAD")
}

type receivedPush struct {
	event     string
	signature string
	payload   pushPayload
}

// The forge sends a push webhook in GitHub's format, signed with the shared secret.
func TestPushWebhook(t *testing.T) {
	reposDir := t.TempDir()
	bare := filepath.Join(reposDir, "acme", "apps.git")
	run(t, reposDir, "git", "init", "-q", "--bare", "-b", "main", bare)
	work := t.TempDir()
	run(t, work, "git", "clone", "-q", bare, ".")

	secret := []byte("s3cret")
	pushes := make(chan receivedPush, 2)
	receiver := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		mac := hmac.New(sha256.New, secret)
		mac.Write(body)
		push := receivedPush{event: request.Header.Get("X-GitHub-Event")}
		if hmac.Equal([]byte(request.Header.Get("X-Hub-Signature-256")), []byte("sha256="+hex.EncodeToString(mac.Sum(nil)))) {
			push.signature = "valid"
		}
		if err := json.Unmarshal(body, &push.payload); err != nil {
			t.Error(err)
		}
		writer.WriteHeader(http.StatusAccepted)
		pushes <- push
	}))
	defer receiver.Close()

	forge := &server{reposDir: reposDir, webhookURL: receiver.URL, webhookSecret: secret, client: receiver.Client()}
	forgeServer := httptest.NewServer(forge.routes())
	defer forgeServer.Close()

	push := func(before, after string) receivedPush {
		t.Helper()
		read, err := readPushes(t.Context(), bare, before+" "+after+" refs/heads/main\n"+after+" "+zeroSHA+" refs/heads/deleted\n")
		if err != nil || len(read) != 1 {
			t.Fatalf("pushes = %+v (%v), want one without the deleted branch", read, err)
		}
		body, err := json.Marshal(hookRequest{Repo: bare, Pushes: read})
		if err != nil {
			t.Fatal(err)
		}
		response, err := http.Post(forgeServer.URL+"/hook", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close() //nolint:errcheck
		select {
		case received := <-pushes:
			if received.event != "push" || received.signature != "valid" {
				t.Errorf("event %q with a %q signature", received.event, received.signature)
			}
			return received
		case <-time.After(5 * time.Second):
			t.Fatal("no webhook was sent")
			return receivedPush{}
		}
	}

	changed := func(payload pushPayload) []string {
		var files []string
		for _, commit := range payload.Commits {
			files = append(files, commit.Added...)
			files = append(files, commit.Removed...)
			files = append(files, commit.Modified...)
		}
		slices.Sort(files)
		return files
	}

	first := commit(t, work, map[string]string{"a.txt": "1", "b.txt": "1"})
	payload := push(zeroSHA, first).payload
	if payload.Repository.FullName != "acme/apps" || payload.Ref != "refs/heads/main" || payload.After != first {
		t.Errorf("first push = %+v", payload)
	}
	if files := changed(payload); !slices.Equal(files, []string{"a.txt", "b.txt"}) {
		t.Errorf("a new branch lists every file, got %v", files)
	}

	second := commit(t, work, map[string]string{"a.txt": "2", "c.txt": "1"}, "b.txt")
	payload = push(first, second).payload
	if payload.Before != first || payload.After != second {
		t.Errorf("second push = %+v", payload)
	}
	if files := changed(payload); !slices.Equal(files, []string{"a.txt", "b.txt", "c.txt"}) {
		t.Errorf("changed files = %v, want the modified, added and removed files", files)
	}
}

func TestFakeGitHubAPI(t *testing.T) {
	forge := &server{}
	forgeServer := httptest.NewServer(forge.routes())
	defer forgeServer.Close()

	post := func(path string, authorized bool) *http.Response {
		t.Helper()
		request, _ := http.NewRequest(http.MethodPost, forgeServer.URL+path, strings.NewReader(`{"state":"success","environment":"web"}`))
		if authorized {
			request.Header.Set("Authorization", "Bearer token")
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { response.Body.Close() }) //nolint:errcheck
		return response
	}

	if response := post("/api/v3/repos/acme/apps/deployments", false); response.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated call: HTTP %d", response.StatusCode)
	}
	for want := int64(1); want <= 2; want++ {
		var created struct{ ID int64 }
		if err := json.NewDecoder(post("/api/v3/repos/acme/apps/deployments", true).Body).Decode(&created); err != nil || created.ID != want {
			t.Errorf("deployment id = %d (%v), want %d", created.ID, err, want)
		}
	}
	for _, path := range []string{"/api/v3/repos/acme/apps/deployments/2/statuses", "/api/v3/repos/acme/apps/statuses/abc1234"} {
		if response := post(path, true); response.StatusCode != http.StatusCreated {
			t.Errorf("%s: HTTP %d", path, response.StatusCode)
		}
	}

	var statuses []commitStatus
	listed, err := http.Get(forgeServer.URL + "/api/v3/repos/acme/apps/commits/abc1234/statuses")
	if err != nil {
		t.Fatal(err)
	}
	defer listed.Body.Close() //nolint:errcheck
	if err := json.NewDecoder(listed.Body).Decode(&statuses); err != nil || len(statuses) != 1 || statuses[0].State != "success" {
		t.Errorf("listed statuses = %+v (%v)", statuses, err)
	}

	var events []event
	response, err := http.Get(forgeServer.URL + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close() //nolint:errcheck
	if err := json.NewDecoder(response.Body).Decode(&events); err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, item := range events {
		kinds = append(kinds, item.Kind)
	}
	if want := []string{"deployment", "deployment", "deployment_status", "commit_status"}; !slices.Equal(kinds, want) {
		t.Errorf("events = %v, want %v", kinds, want)
	}
}
