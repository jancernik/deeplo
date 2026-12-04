package cli

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/jancernik/deeplo/internal/api"
)

func TestLogsCmd(t *testing.T) {
	var got url.Values
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/logs", func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query()
		w.Header().Set("Trailer", api.LogsStatusTrailer)
		_, _ = w.Write([]byte("web-1  | ready\n"))
		w.Header().Set(api.LogsStatusTrailer, "ok")
	})
	withAdminSocket(t, startFakeDaemon(t, mux))

	out, _, err := runCmd(t, LogsCmd(), []string{"logs", "web"})
	if err != nil {
		t.Fatalf("logs: %v", err)
	}
	if out != "web-1  | ready\n" {
		t.Errorf("output = %q", out)
	}
	if got.Encode() != "project=web&tail=100" {
		t.Errorf("default query = %v", got)
	}

	if _, _, err := runCmd(t, LogsCmd(), []string{"logs", "web", "app", "db", "--host", "vm-1", "-n", "all", "-f"}); err != nil {
		t.Fatalf("logs with flags: %v", err)
	}
	want := url.Values{"project": {"web"}, "service": {"app", "db"}, "host": {"vm-1"}, "tail": {"all"}, "follow": {"true"}}
	if got.Encode() != want.Encode() {
		t.Errorf("query = %v, want %v", got, want)
	}
}

func TestLogsCmdRequiresProject(t *testing.T) {
	_, _, err := runCmd(t, LogsCmd(), []string{"logs"})
	if err == nil || !strings.Contains(err.Error(), "missing <project>") {
		t.Errorf("err = %v", err)
	}
}

func TestLogsCmdReportsDaemonErrors(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/logs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"project \"web\" runs on several hosts (vm-1, vm-2), choose one"}`))
	})
	withAdminSocket(t, startFakeDaemon(t, mux))
	_, _, err := runCmd(t, LogsCmd(), []string{"logs", "web"})
	if err == nil || !strings.Contains(err.Error(), "runs on several hosts") {
		t.Errorf("err = %v", err)
	}
}
