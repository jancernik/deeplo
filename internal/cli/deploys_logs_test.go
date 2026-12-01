package cli

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jancernik/deeplo/internal/api"
)

// runLogs runs `deploys logs` against the daemon at sock.
func runLogs(t *testing.T, sock string, args ...string) (string, error) {
	t.Helper()
	withAdminSocket(t, sock)
	out, _, err := runCmd(t, DeploysCmd(), append([]string{"deploys", "logs"}, args...))
	return out, err
}

// TestLogsFetchesFromDaemon verifies logs fetches the run log from the daemon.
func TestLogsFetchesFromDaemon(t *testing.T) {
	const logContent = "[10:00:00Z] deploy started\n[10:00:05Z] done\n"
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/runs/{id}/log", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(logContent))
	})
	sock := startFakeDaemon(t, mux)

	out, err := runLogs(t, sock, "1700000000-aabbccdd")
	if err != nil {
		t.Fatalf("logs: unexpected error: %v\noutput:\n%s", err, out)
	}
	if out != logContent {
		t.Errorf("logs: expected %q, got %q", logContent, out)
	}
}

// TestLogsRequiresDaemon verifies logs errors when the daemon is unreachable.
func TestLogsRequiresDaemon(t *testing.T) {
	if _, err := runLogs(t, filepath.Join(t.TempDir(), "no.sock"), "someid"); err == nil {
		t.Fatal("logs: expected error when daemon unreachable")
	}
}

// TestLogsRequiresRunID verifies logs with no argument fails with a clear usage
// error.
func TestLogsRequiresRunID(t *testing.T) {
	_, err := runLogs(t, filepath.Join(t.TempDir(), "unused.sock"))
	if err == nil {
		t.Fatal("logs (no args): expected error, got nil")
	}
	if !strings.Contains(err.Error(), "run-id") || !strings.Contains(err.Error(), "history") {
		t.Errorf("logs (no args): error should name the missing arg and point at history, got %q", err.Error())
	}
}

func TestLogsFollow(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/runs/{id}/log", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("follow") != "true" {
			t.Errorf("follow not requested: %s", r.URL)
		}
		w.Header().Set("Trailer", api.RunStatusTrailer)
		_, _ = w.Write([]byte("streamed\n"))
		if r.PathValue("id") == "1700000000-aabbccdd" {
			w.Header().Set(api.RunStatusTrailer, "success")
		}
	})
	sock := startFakeDaemon(t, mux)

	out, err := runLogs(t, sock, "-f", "1700000000-aabbccdd")
	if err != nil || out != "streamed\n" {
		t.Fatalf("follow: err=%v out=%q", err, out)
	}
	if _, err := runLogs(t, sock, "--follow", "1700000000-eeeeeeee"); err == nil || !strings.Contains(err.Error(), "ended before run") {
		t.Errorf("cut stream: err=%v", err)
	}
}

func TestLogsFollowExitStatus(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/runs/{id}/log", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Trailer", api.RunStatusTrailer)
		_, _ = w.Write([]byte("log\n"))
		w.Header().Set(api.RunStatusTrailer, map[string]string{
			"1700000000-aaaaaaaa": "success",
			"1700000000-bbbbbbbb": "failed",
			"1700000000-cccccccc": "cancelled",
			"1700000000-dddddddd": "skipped",
		}[r.PathValue("id")])
	})
	sock := startFakeDaemon(t, mux)

	for id, wantFailure := range map[string]bool{
		"1700000000-aaaaaaaa": false,
		"1700000000-bbbbbbbb": true,
		"1700000000-cccccccc": true,
		"1700000000-dddddddd": false,
	} {
		_, err := runLogs(t, sock, "-f", "--exit-status", id)
		if wantFailure != (err != nil) || (err != nil && !IsSilentExit(err)) {
			t.Errorf("%s: err = %v, want failure %v", id, err, wantFailure)
		}
		// Without the flag a failed run is not a command failure.
		if _, err := runLogs(t, sock, "-f", id); err != nil {
			t.Errorf("%s without --exit-status: %v", id, err)
		}
	}
	if _, err := runLogs(t, sock, "--exit-status", "1700000000-aaaaaaaa"); err == nil || !strings.Contains(err.Error(), "requires --follow") {
		t.Errorf("--exit-status without --follow: %v", err)
	}
}
