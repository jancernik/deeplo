package client

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jancernik/deeplo/internal/api"
)

func startServer(t *testing.T, handler http.Handler) *Client {
	t.Helper()
	socketPath := filepath.Join(t.TempDir(), "deeplo.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return New(socketPath)
}

// Names are free-form in the config, so every reserved query character must
// reach the server as part of the value.
var awkwardNames = []string{
	"a&host=evil",
	"with space",
	"plus+sign",
	"hash#frag",
	"percent%2F",
	"semi;colon",
	"ünïcode",
}

func TestDeploy_EncodesQueryValues(t *testing.T) {
	for _, name := range awkwardNames {
		t.Run(name, func(t *testing.T) {
			var got url.Values
			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/v1/deploy", func(w http.ResponseWriter, r *http.Request) {
				got = r.URL.Query()
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(api.DeployResponse{})
			})
			client := startServer(t, mux)

			if _, err := client.Deploy(context.Background(), name, name+"-host", false); err != nil {
				t.Fatalf("Deploy: %v", err)
			}
			if got.Get("project") != name {
				t.Errorf("project = %q, want %q", got.Get("project"), name)
			}
			if got.Get("host") != name+"-host" {
				t.Errorf("host = %q, want %q", got.Get("host"), name+"-host")
			}
			if len(got) != 2 {
				t.Errorf("unexpected extra query params: %v", got)
			}
		})
	}
}

func TestDeploy_OmitsEmptyHost(t *testing.T) {
	var got url.Values
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/deploy", func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query()
		_ = json.NewEncoder(w).Encode(api.DeployResponse{})
	})
	client := startServer(t, mux)

	if _, err := client.Deploy(context.Background(), "web", "", false); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["host"]; ok {
		t.Errorf("host should be omitted when empty, got %v", got)
	}
}

func TestDeploy_SendsPullOnlyWhenSet(t *testing.T) {
	var got url.Values
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/deploy", func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query()
		_ = json.NewEncoder(w).Encode(api.DeployResponse{})
	})
	client := startServer(t, mux)

	if _, err := client.Deploy(context.Background(), "web", "", true); err != nil {
		t.Fatal(err)
	}
	if got.Get("pull") != "true" {
		t.Errorf("pull = %q, want true", got.Get("pull"))
	}
	if _, err := client.Deploy(context.Background(), "web", "", false); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["pull"]; ok {
		t.Errorf("pull should be omitted when false, got %v", got)
	}
}

func TestRuns_EncodesQueryValues(t *testing.T) {
	for _, name := range awkwardNames {
		t.Run(name, func(t *testing.T) {
			var got url.Values
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/v1/runs", func(w http.ResponseWriter, r *http.Request) {
				got = r.URL.Query()
				_ = json.NewEncoder(w).Encode(api.RunsResponse{})
			})
			client := startServer(t, mux)

			if _, err := client.Runs(context.Background(), name, name, 7); err != nil {
				t.Fatalf("Runs: %v", err)
			}
			if got.Get("project") != name || got.Get("host") != name || got.Get("limit") != "7" {
				t.Errorf("query = %v, want project=host=%q limit=7", got, name)
			}
		})
	}
}

func TestRuns_NoFiltersSendsNoQuery(t *testing.T) {
	var rawQuery string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/runs", func(w http.ResponseWriter, r *http.Request) {
		rawQuery = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(api.RunsResponse{})
	})
	client := startServer(t, mux)

	if _, err := client.Runs(context.Background(), "", "", 0); err != nil {
		t.Fatal(err)
	}
	if rawQuery != "" {
		t.Errorf("raw query = %q, want empty", rawQuery)
	}
}

// A run ID containing path syntax must stay a single path segment so it can't
// be routed to another endpoint.
func TestRunLog_EscapesID(t *testing.T) {
	var gotID string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/runs/{id}/log", func(w http.ResponseWriter, r *http.Request) {
		gotID = r.PathValue("id")
		_, _ = w.Write([]byte("log"))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("request escaped the run log route: %s", r.URL.Path)
		http.NotFound(w, r)
	})
	client := startServer(t, mux)

	id := "../../deployments?x=1#"
	if _, err := client.RunLog(context.Background(), id); err != nil {
		t.Fatalf("RunLog: %v", err)
	}
	if gotID != id {
		t.Errorf("id = %q, want %q", gotID, id)
	}
}

func TestRunLog_UsesServerErrorMessage(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/runs/{id}/log", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid run ID format"})
	})
	client := startServer(t, mux)

	_, err := client.RunLog(context.Background(), "nope")
	if err == nil || err.Error() != "invalid run ID format" {
		t.Fatalf("err = %v, want server message", err)
	}
}

func TestRunLog_NotFoundFallback(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/runs/{id}/log", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	client := startServer(t, mux)

	_, err := client.RunLog(context.Background(), "1-deadbeef")
	if err == nil || err.Error() != "run log not found: 1-deadbeef" {
		t.Fatalf("err = %v", err)
	}
}

func TestFollowRunLog(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/runs/{id}/log", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("follow") != "true" {
			t.Errorf("follow not requested: %s", r.URL)
		}
		switch r.PathValue("id") {
		case "done":
			w.Header().Set("Trailer", api.RunStatusTrailer)
			_, _ = w.Write([]byte("line\n"))
			w.Header().Set(api.RunStatusTrailer, "failed")
		case "cut":
			_, _ = w.Write([]byte("partial\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "log not found: missing"})
		}
	})
	client := startServer(t, mux)

	var out strings.Builder
	status, err := client.FollowRunLog(context.Background(), "done", &out)
	if err != nil || status != "failed" || out.String() != "line\n" {
		t.Errorf("finished run: status=%q err=%v out=%q", status, err, out.String())
	}

	out.Reset()
	if _, err := client.FollowRunLog(context.Background(), "cut", &out); err == nil || !strings.Contains(err.Error(), "ended before run cut finished") {
		t.Errorf("cut stream: err=%v", err)
	}
	if out.String() != "partial\n" {
		t.Errorf("cut stream should still print what arrived, got %q", out.String())
	}

	if _, err := client.FollowRunLog(context.Background(), "missing", &out); err == nil || err.Error() != "log not found: missing" {
		t.Errorf("missing run: err=%v", err)
	}
}

func TestLogs_EncodesQueryAndCopiesOutput(t *testing.T) {
	var got url.Values
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/logs", func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query()
		w.Header().Set("Trailer", api.LogsStatusTrailer)
		_, _ = w.Write([]byte("web-1  | ready\n"))
		w.Header().Set(api.LogsStatusTrailer, "ok")
	})
	client := startServer(t, mux)

	var output strings.Builder
	err := client.Logs(context.Background(), "a&b", LogsOptions{Host: "vm 1", Services: []string{"app", "db"}, Tail: "20", Follow: true}, &output)
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	if output.String() != "web-1  | ready\n" {
		t.Errorf("output = %q", output.String())
	}
	want := url.Values{"project": {"a&b"}, "host": {"vm 1"}, "service": {"app", "db"}, "tail": {"20"}, "follow": {"true"}}
	if got.Encode() != want.Encode() {
		t.Errorf("query = %v, want %v", got, want)
	}

	if err := client.Logs(context.Background(), "web", LogsOptions{}, &output); err != nil {
		t.Fatal(err)
	}
	if got.Encode() != "project=web" {
		t.Errorf("empty options should send only the project, got %v", got)
	}
}

func TestLogs_Errors(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/logs", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("project") {
		case "bad":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": `project "bad" not found`})
		case "late":
			w.Header().Set("Trailer", api.LogsStatusTrailer)
			_, _ = w.Write([]byte("partial\n"))
			w.Header().Set(api.LogsStatusTrailer, "compose logs: exit status 1")
		case "cut":
			_, _ = w.Write([]byte("partial\n"))
		default:
			w.WriteHeader(http.StatusBadGateway)
		}
	})
	client := startServer(t, mux)

	var output strings.Builder
	if err := client.Logs(context.Background(), "bad", LogsOptions{}, &output); err == nil || err.Error() != `project "bad" not found` {
		t.Errorf("request error = %v", err)
	}
	if err := client.Logs(context.Background(), "late", LogsOptions{}, &output); err == nil || err.Error() != "compose logs: exit status 1" || output.String() != "partial\n" {
		t.Errorf("late error = %v, output %q", err, output.String())
	}
	if err := client.Logs(context.Background(), "cut", LogsOptions{}, &output); err == nil || !strings.Contains(err.Error(), "ended early") {
		t.Errorf("cut stream error = %v", err)
	}
	if err := client.Logs(context.Background(), "other", LogsOptions{}, &output); err == nil || !strings.Contains(err.Error(), "502") {
		t.Errorf("status error = %v", err)
	}
}
