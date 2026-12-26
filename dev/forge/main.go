// Command forge is the git forge of the dev environment. It runs sshd for the
// sample repos, sends a GitHub push webhook for every push, and records the
// calls deeplo makes to a fake GitHub API.
//
// The repos' post-receive hooks run "forge hook", which reads the pushed changes and
// hands them to the server. The server runs no commands on what it receives.
package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	listenAddress = ":8480"
	hookURL       = "http://127.0.0.1:8480/hook"
	zeroSHA       = "0000000000000000000000000000000000000000"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "hook" {
		if err := runHook(); err != nil {
			fmt.Fprintln(os.Stderr, "forge hook:", err)
			os.Exit(1)
		}
		return
	}
	if err := runServer(); err != nil {
		log.Fatal(err)
	}
}

type hookRequest struct {
	Repo   string        `json:"repo"`
	Pushes []pushPayload `json:"pushes"`
}

// Runs in the repo directory as the post-receive hook.
func runHook() error {
	updates, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	repo, err := os.Getwd()
	if err != nil {
		return err
	}
	pushes, err := readPushes(context.Background(), repo, string(updates))
	if err != nil {
		return err
	}
	body, err := json.Marshal(hookRequest{Repo: repo, Pushes: pushes})
	if err != nil {
		return err
	}
	response, err := http.Post(hookURL, "application/json", bytes.NewReader(body)) //nolint:noctx
	if err != nil {
		return err
	}
	defer response.Body.Close() //nolint:errcheck
	_, err = io.Copy(os.Stdout, response.Body)
	return err
}

// Returns a push for each "<old> <new> <ref>" line of the post-receive input, without
// deleted branches.
func readPushes(ctx context.Context, repo, updates string) ([]pushPayload, error) {
	var pushes []pushPayload
	for _, line := range strings.Split(strings.TrimSpace(updates), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[1] == zeroSHA {
			continue
		}
		commit, err := changedFiles(ctx, repo, fields[0], fields[1])
		if err != nil {
			return nil, err
		}
		pushes = append(pushes, pushPayload{Before: fields[0], After: fields[1], Ref: fields[2], Commits: []pushCommit{commit}})
	}
	return pushes, nil
}

type event struct {
	Time    time.Time `json:"time"`
	Kind    string    `json:"kind"`
	Summary string    `json:"summary"`
}

type commitStatus struct {
	State       string `json:"state"`
	Context     string `json:"context"`
	Description string `json:"description"`
	sha         string
}

type server struct {
	reposDir      string
	webhookURL    string
	webhookSecret []byte
	client        *http.Client

	mutex        sync.Mutex
	events       []event
	statuses     []commitStatus
	deploymentID int64
}

func runServer() error {
	forge := &server{
		reposDir:   envOr("FORGE_REPOS", "/srv/git"),
		webhookURL: os.Getenv("FORGE_WEBHOOK_URL"),
		client:     &http.Client{Timeout: 10 * time.Second},
	}
	if secretFile := os.Getenv("FORGE_WEBHOOK_SECRET_FILE"); secretFile != "" {
		secret, err := os.ReadFile(secretFile)
		if err != nil {
			return err
		}
		forge.webhookSecret = bytes.TrimSpace(secret)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	sshd := exec.CommandContext(ctx, "/usr/sbin/sshd", "-D", "-e")
	sshd.Stdout, sshd.Stderr = os.Stderr, os.Stderr
	if err := sshd.Start(); err != nil {
		return fmt.Errorf("start sshd: %w", err)
	}
	sshdDone := make(chan error, 1)
	go func() { sshdDone <- sshd.Wait() }()

	httpServer := &http.Server{Addr: listenAddress, Handler: forge.routes(), ReadHeaderTimeout: 10 * time.Second}
	serveDone := make(chan error, 1)
	go func() { serveDone <- httpServer.ListenAndServe() }()

	select {
	case <-ctx.Done():
	case err := <-sshdDone:
		return fmt.Errorf("sshd exited: %v", err)
	case err := <-serveDone:
		return err
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return httpServer.Shutdown(shutdownCtx)
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func (forge *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /hook", forge.handleHook)
	mux.HandleFunc("POST /api/v3/repos/{owner}/{repo}/deployments", forge.handleDeployment)
	mux.HandleFunc("POST /api/v3/repos/{owner}/{repo}/deployments/{id}/statuses", forge.handleDeploymentStatus)
	mux.HandleFunc("POST /api/v3/repos/{owner}/{repo}/statuses/{sha}", forge.handleCommitStatus)
	mux.HandleFunc("GET /api/v3/repos/{owner}/{repo}/commits/{sha}/statuses", forge.handleListStatuses)
	mux.HandleFunc("GET /events", forge.handleEvents)
	mux.HandleFunc("GET /{$}", forge.handleIndex)
	return mux
}

func (forge *server) record(kind, format string, args ...any) {
	forge.mutex.Lock()
	defer forge.mutex.Unlock()
	forge.events = append(forge.events, event{Time: time.Now().UTC(), Kind: kind, Summary: fmt.Sprintf(format, args...)})
}

func (forge *server) handleHook(writer http.ResponseWriter, request *http.Request) {
	var hook hookRequest
	if err := json.NewDecoder(request.Body).Decode(&hook); err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	fullName, err := filepath.Rel(forge.reposDir, strings.TrimSuffix(hook.Repo, ".git"))
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	for _, push := range hook.Pushes {
		push.Repository.FullName = fullName
		result := forge.sendWebhook(request.Context(), push)
		forge.record("push", "%s %s %.7s: %s", fullName, push.Ref, push.After, result)
		fmt.Fprintf(writer, "webhook: %s\n", result) //nolint:errcheck
	}
}

type pushPayload struct {
	Ref        string `json:"ref"`
	Before     string `json:"before"`
	After      string `json:"after"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Commits []pushCommit `json:"commits"`
}

type pushCommit struct {
	ID       string   `json:"id"`
	Added    []string `json:"added"`
	Removed  []string `json:"removed"`
	Modified []string `json:"modified"`
}

// Sends a push webhook signed like GitHub's and returns the outcome for the event log.
func (forge *server) sendWebhook(ctx context.Context, push pushPayload) string {
	if forge.webhookURL == "" {
		return "no webhook URL"
	}
	body, err := json.Marshal(push)
	if err != nil {
		return err.Error()
	}

	mac := hmac.New(sha256.New, forge.webhookSecret)
	mac.Write(body)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, forge.webhookURL, bytes.NewReader(body))
	if err != nil {
		return err.Error()
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-GitHub-Event", "push")
	request.Header.Set("X-GitHub-Delivery", fmt.Sprintf("%.12s-%d", push.After, time.Now().UnixNano()))
	request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	response, err := forge.client.Do(request)
	if err != nil {
		return "delivery failed: " + err.Error()
	}
	defer response.Body.Close() //nolint:errcheck
	return "delivered, HTTP " + response.Status
}

// Lists the files changed between two commits as one commit entry, which is all
// deeplo reads from a push. A new branch lists every file.
func changedFiles(ctx context.Context, repo, before, after string) (pushCommit, error) {
	commit := pushCommit{ID: after}
	if before == zeroSHA {
		output, err := git(ctx, repo, "ls-tree", "-r", "--name-only", after)
		commit.Added = strings.Fields(output)
		return commit, err
	}
	output, err := git(ctx, repo, "diff", "--name-status", "--no-renames", before, after)
	if err != nil {
		return commit, err
	}
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		status, path, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		switch status {
		case "A":
			commit.Added = append(commit.Added, path)
		case "D":
			commit.Removed = append(commit.Removed, path)
		default:
			commit.Modified = append(commit.Modified, path)
		}
	}
	return commit, nil
}

func git(ctx context.Context, repo string, args ...string) (string, error) {
	command := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...)
	output, err := command.Output()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return "", fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(string(exitErr.Stderr)))
	}
	return string(output), err
}

func (forge *server) authorized(writer http.ResponseWriter, request *http.Request) bool {
	if !strings.HasPrefix(request.Header.Get("Authorization"), "Bearer ") {
		http.Error(writer, `{"message":"Requires authentication"}`, http.StatusUnauthorized)
		return false
	}
	return true
}

func decodeBody(request *http.Request) map[string]any {
	body := map[string]any{}
	_ = json.NewDecoder(request.Body).Decode(&body)
	return body
}

func (forge *server) handleDeployment(writer http.ResponseWriter, request *http.Request) {
	if !forge.authorized(writer, request) {
		return
	}
	body := decodeBody(request)
	forge.mutex.Lock()
	forge.deploymentID++
	id := forge.deploymentID
	forge.mutex.Unlock()
	forge.record("deployment", "%s/%s #%d environment=%v ref=%.7v",
		request.PathValue("owner"), request.PathValue("repo"), id, body["environment"], body["ref"])
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(writer).Encode(map[string]int64{"id": id})
}

func (forge *server) handleDeploymentStatus(writer http.ResponseWriter, request *http.Request) {
	if !forge.authorized(writer, request) {
		return
	}
	body := decodeBody(request)
	forge.record("deployment_status", "%s/%s #%s %v: %v",
		request.PathValue("owner"), request.PathValue("repo"), request.PathValue("id"), body["state"], body["description"])
	writer.WriteHeader(http.StatusCreated)
}

func (forge *server) handleCommitStatus(writer http.ResponseWriter, request *http.Request) {
	if !forge.authorized(writer, request) {
		return
	}
	var status commitStatus
	_ = json.NewDecoder(request.Body).Decode(&status)
	status.sha = request.PathValue("sha")
	forge.mutex.Lock()
	forge.statuses = append(forge.statuses, status)
	forge.mutex.Unlock()
	forge.record("commit_status", "%s/%s %.7s %s %s: %s",
		request.PathValue("owner"), request.PathValue("repo"), status.sha, status.Context, status.State, status.Description)
	writer.WriteHeader(http.StatusCreated)
}

// Lists a commit's statuses newest first, like GitHub.
func (forge *server) handleListStatuses(writer http.ResponseWriter, request *http.Request) {
	forge.mutex.Lock()
	statuses := []commitStatus{}
	for i := len(forge.statuses) - 1; i >= 0; i-- {
		if forge.statuses[i].sha == request.PathValue("sha") {
			statuses = append(statuses, forge.statuses[i])
		}
	}
	forge.mutex.Unlock()
	writer.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(writer).Encode(statuses)
}

func (forge *server) handleEvents(writer http.ResponseWriter, _ *http.Request) {
	forge.mutex.Lock()
	defer forge.mutex.Unlock()
	writer.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(writer).Encode(forge.events)
}

// Lists the events newest first.
func (forge *server) handleIndex(writer http.ResponseWriter, _ *http.Request) {
	forge.mutex.Lock()
	defer forge.mutex.Unlock()
	writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if len(forge.events) == 0 {
		fmt.Fprintln(writer, "No events yet. Push to a repo or run a deploy.") //nolint:errcheck
	}
	for i := len(forge.events) - 1; i >= 0; i-- {
		item := forge.events[i]
		fmt.Fprintf(writer, "%s  %-17s  %s\n", item.Time.Format("15:04:05"), item.Kind, item.Summary) //nolint:errcheck
	}
}
