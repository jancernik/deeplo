package dashboard

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/state"
)

func mustContain(t *testing.T, body string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
}

func TestOverview(t *testing.T) {
	fixture := newFixture(t)
	fixture.saveRun(t, runID, "web", state.StatusSuccess)

	resp, body := fixture.get(t, "/")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	mustContain(t, body,
		`<td data-label="Project">web</td>`, `<td data-label="Host">vm-1</td>`,
		`<span class="badge badge-in-sync">in-sync</span>`,
		`<code title="`+headSha+`">abc1234</code>`,
		`<a href="/runs/`+runID+`">just now</a>`,
		`data-confirm="Deploy web to vm-1?"`,
		`data-live="run repo config" data-partial="/?partial=1"`,
		`<script src="/static/app.js?v=1.2.3" defer></script>`,
	)
	if strings.Contains(body, "disabled") || strings.Contains(body, "banner") {
		t.Error("deploys shown as paused")
	}

	_, partial := fixture.get(t, "/?partial=1")
	if strings.Contains(partial, "<html") || !strings.Contains(partial, "<table>") {
		t.Errorf("partial is not just the live region:\n%s", partial)
	}
}

func TestOverview_PausedAndEmpty(t *testing.T) {
	fixture := newFixture(t)
	fixture.config.Projects[0].DeploySubdir = ".."
	_, body := fixture.get(t, "/")
	mustContain(t, body, "Deploys are paused until the config is fixed:", "<code>projects[0].deploy_subdir</code>", "<button type=\"submit\" disabled>Deploy</button>")

	fixture.config = &config.Config{}
	_, body = fixture.get(t, "/")
	mustContain(t, body, "No projects configured.")
}

// Names and log text come from config and remote output, so they must be escaped.
func TestPagesEscapeContent(t *testing.T) {
	fixture := newFixture(t)
	fixture.config.Projects[0].Name = "<img src=x onerror=alert(1)>"
	fixture.saveRun(t, runID, "<b>web</b>", state.StatusFailed)
	fixture.writeLog(t, runID, "<script>alert(1)</script>\n")

	for _, target := range []string{"/", "/runs", "/runs/" + runID} {
		_, body := fixture.get(t, target)
		if strings.Contains(body, "<img src=x") || strings.Contains(body, "<b>web</b>") || strings.Contains(body, "<script>alert") {
			t.Errorf("%s renders unescaped content:\n%s", target, body)
		}
	}
	_, body := fixture.get(t, "/runs/"+runID)
	mustContain(t, body, "&lt;script&gt;alert(1)&lt;/script&gt;")
}

func TestRuns(t *testing.T) {
	fixture := newFixture(t)
	_, body := fixture.get(t, "/runs")
	mustContain(t, body, "No runs recorded yet.", `<option>web</option>`, `<option>vm-1</option>`, "data-submit-on-change")

	fixture.saveRun(t, runID, "web", state.StatusSuccess)
	fixture.saveRun(t, "1700000001-bbbbbbbb", "api", state.StatusFailed)
	_, body = fixture.get(t, "/runs?project=web")
	mustContain(t, body, `href="/runs/`+runID+`"`, `<option selected>web</option>`, `data-partial="/runs?partial=1&amp;project=web"`)
	if strings.Contains(body, "1700000001-bbbbbbbb") {
		t.Error("filter by project ignored")
	}
}

func TestRunPage(t *testing.T) {
	fixture := newFixture(t)
	fixture.saveRun(t, runID, "web", state.StatusSuccess)
	fixture.writeLog(t, runID, "Deploy succeeded\n")
	_, body := fixture.get(t, "/runs/"+runID)
	mustContain(t, body, `<span class="badge badge-success">success</span>`, "web on vm-1", "<code>"+headSha+"</code>", "Deploy succeeded")
	if strings.Contains(body, "data-log-stream") {
		t.Error("a finished run streams its log")
	}

	fixture.saveRun(t, "1700000001-bbbbbbbb", "web", state.StatusRunning)
	_, body = fixture.get(t, "/runs/1700000001-bbbbbbbb")
	mustContain(t, body, `data-log-stream="/runs/1700000001-bbbbbbbb/log/stream"`)

	fixture.saveRun(t, "1700000002-cccccccc", "web", state.StatusCancelled)
	_, body = fixture.get(t, "/runs/1700000002-cccccccc")
	mustContain(t, body, "No log recorded.")

	for _, id := range []string{"1700000009-ffffffff", "not-an-id"} {
		if resp, body := fixture.get(t, "/runs/"+id); resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "Page not found.") {
			t.Errorf("%s: %d", id, resp.StatusCode)
		}
	}
}

func (fixture *fixture) postDeploy(t *testing.T, form url.Values) (*http.Response, string) {
	t.Helper()
	resp := serve(t, fixture.server, http.MethodPost, "/deploy", form, withCookie(fixture.cookie))
	return resp, readBody(t, resp)
}

func TestDeploy(t *testing.T) {
	fixture := newFixture(t)
	resp, _ := fixture.postDeploy(t, url.Values{"project": {"web"}, "host": {"vm-1"}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/runs/"+runID {
		t.Fatalf("deploy: %d to %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if len(fixture.dispatched) != 1 || fixture.dispatched[0].CommitSha != headSha || fixture.dispatched[0].ForcedTargets[0].Host.Name != "vm-1" {
		t.Errorf("dispatched = %+v", fixture.dispatched)
	}

	fixture.config.Projects[0].Targets = []string{"vm-1", "vm-2"}
	resp, _ = fixture.postDeploy(t, url.Values{"project": {"web"}})
	if resp.Header.Get("Location") != "/runs?project=web" {
		t.Errorf("deploy to every host redirects to %q", resp.Header.Get("Location"))
	}

	resp, body := fixture.postDeploy(t, url.Values{})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "No project given.") {
		t.Errorf("missing project: %d", resp.StatusCode)
	}
	fixture.config.Projects[0].DeploySubdir = ".."
	resp, body = fixture.postDeploy(t, url.Values{"project": {"web"}})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "deploys are paused") || !strings.Contains(body, `action="/logout"`) {
		t.Errorf("paused deploy: %d\n%s", resp.StatusCode, body)
	}
}

func TestLiveRequestsWithoutSessionGet401(t *testing.T) {
	server := newTestServer(t)
	for _, configure := range []func(*http.Request){
		nil,
		func(r *http.Request) { r.Header.Set("Accept", "text/event-stream") },
	} {
		target := "/?partial=1"
		if configure != nil {
			target = "/events"
		}
		if resp := serve(t, server, http.MethodGet, target, nil, configure); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s without a session: %d", target, resp.StatusCode)
		}
	}
	resp := serve(t, server, http.MethodGet, "/runs/"+runID, nil, nil)
	if resp.Header.Get("Location") != "/login?next=%2Fruns%2F"+runID {
		t.Errorf("page redirect = %q", resp.Header.Get("Location"))
	}
}

func TestLoginReturnsToRequestedPage(t *testing.T) {
	server := newTestServer(t)
	body := readBody(t, serve(t, server, http.MethodGet, "/login?next=/runs/"+runID, nil, nil))
	mustContain(t, body, `name="next" value="/runs/`+runID+`"`)

	for next, want := range map[string]string{
		"/runs/" + runID:         "/runs/" + runID,
		"":                       "/",
		"//evil.example":         "/",
		"https://evil.example":   "/",
		"/\\evil.example":        "/",
		"/ok\r\nSet-Cookie: x=y": "/",
	} {
		resp := serve(t, server, http.MethodPost, "/login", url.Values{"token": {testToken}, "next": {next}}, nil)
		if got := resp.Header.Get("Location"); got != want {
			t.Errorf("next %q redirects to %q, want %q", next, got, want)
		}
	}
}
