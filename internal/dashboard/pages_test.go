package dashboard

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/service"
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
		`<span class="badge badge-in-sync" tabindex="0" data-tip="Up to date. No newer commits affect this project.">in-sync</span>`,
		`<code title="`+headSha+`">abc1234</code>`,
		`<a href="/runs/`+runID+`">just now</a>`,
		`data-confirm="Deploy web to vm-1?"`,
		`<button type="submit" name="pull" value="true" data-confirm="Pull the newest images and deploy web to vm-1?">Pull &amp; deploy</button>`,
		`data-live="run repo config" data-partial="/?partial=1"`,
		`<script src="/static/app.js?v=1.2.3" defer></script>`,
	)
	if strings.Contains(body, "disabled") || strings.Contains(body, "banner") {
		t.Error("deploys shown as paused")
	}

	// The newest active run is the last run.
	fixture.saveRun(t, "1700000001-bbbbbbbb", "web", state.StatusRunning)
	fixture.saveRun(t, "1700000002-cccccccc", "web", state.StatusPending)
	_, body = fixture.get(t, "/")
	mustContain(t, body, `<a href="/runs/1700000002-cccccccc">`, `<span class="badge badge-deploying" tabindex="0" data-tip="A run is in progress.">deploying</span>`)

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

func TestRuns_ShowsNewest100(t *testing.T) {
	fixture := newFixture(t)
	for i := range 101 {
		fixture.saveRun(t, fmt.Sprintf("%d-bbbbbbbb", 1700000100+i), "web", state.StatusSuccess)
	}
	_, body := fixture.get(t, "/runs")
	if got := strings.Count(body, `<a href="/runs/1`); got != 100 || strings.Contains(body, "1700000100-bbbbbbbb") {
		t.Errorf("%d runs shown, oldest included: %t", got, strings.Contains(body, "1700000100-bbbbbbbb"))
	}
}

func TestRuns_FilterOptions(t *testing.T) {
	fixture := newFixture(t)
	fixture.config.Projects[0].Targets = []string{"vm-2", "vm-1"}
	fixture.config.Projects = append(fixture.config.Projects, config.Project{Name: "api", Repo: "infra", RepoSubdir: "api", Targets: []string{"vm-1"}})
	_, body := fixture.get(t, "/runs")
	mustContain(t, body,
		`<option value="">All projects</option><option>api</option><option>web</option></select>`,
		`<option value="">All hosts</option><option>vm-1</option><option>vm-2</option></select>`,
	)
}

type failingOperations struct{ Operations }

func (failingOperations) Status(context.Context) (*service.Status, error) {
	return nil, errors.New("disk failure")
}

func TestPages_StatusError(t *testing.T) {
	fixture := newFixture(t)
	fixture.server.config.Operations = failingOperations{fixture.server.config.Operations}
	for _, target := range []string{"/", "/runs"} {
		resp, body := fixture.get(t, target)
		if resp.StatusCode != http.StatusInternalServerError || !strings.Contains(body, "Could not read deploy status, see the daemon log.") || strings.Contains(body, "disk failure") {
			t.Errorf("%s: %d\n%s", target, resp.StatusCode, body)
		}
	}
}

func TestRunPage(t *testing.T) {
	fixture := newFixture(t)
	fixture.saveRun(t, runID, "web", state.StatusSuccess)
	fixture.writeLog(t, runID, "Deploy succeeded\n")
	_, body := fixture.get(t, "/runs/"+runID)
	mustContain(t, body, `<span class="badge badge-success" tabindex="0" data-tip="The run finished successfully.">success</span>`, "web on vm-1", "<code>"+headSha+"</code>", "Deploy succeeded")
	if strings.Contains(body, "data-log-stream") {
		t.Error("a finished run streams its log")
	}

	fixture.saveRun(t, "1700000001-bbbbbbbb", "web", state.StatusRunning)
	_, body = fixture.get(t, "/runs/1700000001-bbbbbbbb")
	mustContain(t, body, `data-log-stream="/runs/1700000001-bbbbbbbb/log/stream"`)

	fixture.saveRun(t, "1700000002-cccccccc", "web", state.StatusCancelled)
	_, body = fixture.get(t, "/runs/1700000002-cccccccc")
	mustContain(t, body, "No log recorded.")

	local := time.Date(2026, 1, 2, 21, 30, 0, 0, time.FixedZone("UTC-3", -3*60*60))
	if err := fixture.store.SaveDeployment(&state.Deployment{ID: "1700000003-dddddddd", Project: "web", Host: "vm-1", Status: state.StatusSuccess, QueuedAt: local, StartedAt: local, CompletedAt: &local}); err != nil {
		t.Fatal(err)
	}
	_, body = fixture.get(t, "/runs/1700000003-dddddddd")
	mustContain(t, body, "<dd>2026-01-03 00:30:00 UTC</dd>")

	for _, target := range []string{"/runs/1700000009-ffffffff", "/runs/not-an-id", "/runs/1700000009-ffffffff?partial=1"} {
		if resp, body := fixture.get(t, target); resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "Page not found.") {
			t.Errorf("%s: %d", target, resp.StatusCode)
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
	if len(fixture.dispatched) != 1 || fixture.dispatched[0].CommitSha != headSha || fixture.dispatched[0].ForcedTargets[0].Host.Name != "vm-1" ||
		fixture.dispatched[0].Pull {
		t.Errorf("dispatched = %+v", fixture.dispatched)
	}
	fixture.postDeploy(t, url.Values{"project": {"web"}, "host": {"vm-1"}, "pull": {"true"}})
	if len(fixture.dispatched) != 2 || !fixture.dispatched[1].Pull {
		t.Errorf("pull deploy dispatched = %+v", fixture.dispatched)
	}

	fixture.config.Projects[0].Targets = []string{"vm-1", "vm-2"}
	resp, _ = fixture.postDeploy(t, url.Values{"project": {"web"}})
	if resp.Header.Get("Location") != "/runs?project=web" {
		t.Errorf("deploy to every host redirects to %q", resp.Header.Get("Location"))
	}

	for _, form := range []url.Values{{}, {"project": {"web"}, "pad": {strings.Repeat("x", 4096)}}} {
		resp, body := fixture.postDeploy(t, form)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "No project given.") {
			t.Errorf("missing project or oversized form: %d", resp.StatusCode)
		}
	}
	fixture.config.Projects[0].DeploySubdir = ".."
	resp, body := fixture.postDeploy(t, url.Values{"project": {"web"}})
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
	fixture := newFixture(t)
	server := fixture.server
	body := readBody(t, serve(t, server, http.MethodGet, "/login?next=/runs/"+runID, nil, nil))
	mustContain(t, body, `name="next" value="/runs/`+runID+`"`)

	for next, want := range map[string]string{
		"/runs/" + runID:         "/runs/" + runID,
		"":                       "/",
		"//evil.example":         "/",
		"https://evil.example":   "/",
		"/\\evil.example":        "/",
		"/ok\r\nSet-Cookie: x=y": "/",
		// Browsers drop the tab, which leaves //evil.example.
		"/\t/evil.example": "/",
	} {
		resp := serve(t, server, http.MethodPost, "/login", url.Values{"token": {testToken}, "next": {next}}, nil)
		if got := resp.Header.Get("Location"); got != want {
			t.Errorf("next %q redirects to %q, want %q", next, got, want)
		}
		resp = serve(t, server, http.MethodGet, "/login?"+url.Values{"next": {next}}.Encode(), nil, withCookie(fixture.cookie))
		if got := resp.Header.Get("Location"); got != want {
			t.Errorf("signed in, next %q redirects to %q, want %q", next, got, want)
		}
	}
}

func TestContainers(t *testing.T) {
	fixture := newFixture(t)
	fixture.config.Projects = append(fixture.config.Projects,
		config.Project{Name: "api", Repo: "infra", RepoSubdir: "api", Targets: []string{"vm-1", "vm-2"}},
		config.Project{Name: "jobs", Repo: "infra", RepoSubdir: "jobs", Targets: []string{"vm-1"}},
	)
	fixture.config.ApplyDefaults()
	fixture.downHosts = []string{"10.0.0.2"}
	fixture.hostRun = func(_, command string) (string, error) {
		switch {
		case strings.Contains(command, "'web'"):
			return `{"Service":"app","State":"running","Health":"healthy","Status":"Up 2 minutes (healthy)","Image":"nginx:1.27"}
{"Service":"migrate","State":"exited","ExitCode":0,"Status":"Exited (0) 2 minutes ago","Image":"app:latest"}
{"Service":"worker","State":"exited","ExitCode":1,"Status":"Exited (1) 1 minute ago","Image":"app:latest"}
{"Service":"cache","State":"running","Health":"unhealthy","Status":"Up 1 minute (unhealthy)","Image":"redis:7"}`, nil
		case strings.Contains(command, "'api'"):
			return "", nil
		default:
			return "", errors.New("no such project")
		}
	}

	resp, body := fixture.get(t, "/containers")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	mustContain(t, body,
		`<a href="/containers" aria-current="page">Containers</a>`,
		`<h2>vm-1</h2>`, `<h2>vm-2</h2>`,
		`<td data-label="Service"><a href="/logs?project=web&amp;host=vm-1&amp;service=app">app</a></td>`+"\n"+`<td data-label="State"><span class="badge badge-success" tabindex="0" data-tip="The container is running.">running</span></td>`,
		`<td data-label="Service"><a href="/logs?project=web&amp;host=vm-1&amp;service=migrate">migrate</a></td>`+"\n"+`<td data-label="State"><span class="badge badge-skipped" tabindex="0" data-tip="The container has stopped. Its status shows the exit code.">exited</span></td>`,
		`<td data-label="Service"><a href="/logs?project=web&amp;host=vm-1&amp;service=worker">worker</a></td>`+"\n"+`<td data-label="State"><span class="badge badge-failed" tabindex="0" data-tip="The container has stopped. Its status shows the exit code.">exited</span></td>`,
		`<td data-label="Service"><a href="/logs?project=web&amp;host=vm-1&amp;service=cache">cache</a></td>`+"\n"+`<td data-label="State"><span class="badge badge-failed" tabindex="0" data-tip="The container is running, but its health check fails.">unhealthy</span></td>`,
		`<td class="wide" data-label="Image"><code>nginx:1.27</code></td>`,
		`Up 2 minutes (healthy)`,
		`<td data-label="Project">api</td>`+"\n"+`<td class="wide muted" colspan="4">No containers</td>`,
		`<td data-label="Project">jobs</td>`+"\n"+`<td class="wide error" colspan="4">compose ps: no such project`,
		`<p class="error">SSH dial: unreachable</p>`,
	)

	fixture.config.Projects = nil
	_, body = fixture.get(t, "/containers")
	mustContain(t, body, `No projects configured.`)
}

// A host that never answers must not outlast the server's write timeout.
func TestContainersBoundsSlowHosts(t *testing.T) {
	fixture := newFixture(t)
	var deadline time.Time
	fixture.dialHook = func(ctx context.Context) {
		deadline, _ = ctx.Deadline()
	}
	fixture.hostRun = func(string, string) (string, error) { return "", nil }
	start := time.Now()
	fixture.get(t, "/containers")
	if deadline.IsZero() || deadline.Sub(start) > hostRequestTimeout+time.Second {
		t.Errorf("containers deadline = %v after start, want at most %v", deadline.Sub(start), hostRequestTimeout)
	}
	if hostRequestTimeout >= fixture.server.httpServer.WriteTimeout {
		t.Errorf("containers timeout %v must stay under the write timeout %v", hostRequestTimeout, fixture.server.httpServer.WriteTimeout)
	}
}

func TestLogs(t *testing.T) {
	fixture := newFixture(t)
	fixture.config.Projects = append(fixture.config.Projects,
		config.Project{Name: "api", Repo: "infra", RepoSubdir: "api", Targets: []string{"vm-1", "vm-2"}})
	fixture.config.ApplyDefaults()
	var commands []string
	fixture.hostRun = func(address, command string) (string, error) {
		commands = append(commands, address+": "+command)
		if strings.Contains(command, "'worker'") {
			return "worker-1  | <boom>\n", errors.New("exit status 1")
		}
		return "app-1  | listening on :80\n", nil
	}

	resp, body := fixture.get(t, "/logs?project=web&service=app")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	mustContain(t, body,
		`<a href="/containers" aria-current="page">Containers</a>`,
		`app in web, the last 200 lines of each container.`,
		`<pre class="log">app-1  | listening on :80`,
		`<input type="hidden" name="service" value="app">`,
	)
	if len(commands) != 1 || !strings.HasPrefix(commands[0], "10.0.0.1: ") ||
		!strings.HasSuffix(commands[0], " logs --no-color --tail '200' -- 'app'") {
		t.Errorf("commands = %q", commands)
	}

	resp, body = fixture.get(t, "/logs?project=web&host=vm-1&service=worker")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `<p class="error">compose logs: exit status 1`) ||
		!strings.Contains(body, "worker-1  | &lt;boom&gt;") {
		t.Errorf("failed logs keep their output and show the error: %d\n%s", resp.StatusCode, body)
	}

	for target, message := range map[string]string{
		"/logs":                          "No project given.",
		"/logs?project=nope":             `project &#34;nope&#34; not found`,
		"/logs?project=api":              `project &#34;api&#34; runs on several hosts (vm-1, vm-2), choose one`,
		"/logs?project=web&service=-all": `invalid service name &#34;-all&#34;`,
	} {
		resp, body := fixture.get(t, target)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, message) {
			t.Errorf("%s: %d, want 400 with %q\n%s", target, resp.StatusCode, message, body)
		}
	}
}

func TestLogsBoundsSlowHosts(t *testing.T) {
	fixture := newFixture(t)
	var deadline time.Time
	fixture.dialHook = func(ctx context.Context) { deadline, _ = ctx.Deadline() }
	fixture.hostRun = func(string, string) (string, error) { return "", nil }
	start := time.Now()
	fixture.get(t, "/logs?project=web")
	if deadline.IsZero() || deadline.Sub(start) > hostRequestTimeout+time.Second {
		t.Errorf("logs deadline = %v after start, want at most %v", deadline.Sub(start), hostRequestTimeout)
	}
}
