package dashboard

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/state"
)

func TestRollback(t *testing.T) {
	fixture := newFixture(t)
	fixture.saveRun(t, runID, "web", state.StatusSuccess)
	if _, body := fixture.get(t, "/"); strings.Contains(body, "Roll back") {
		t.Error("a target without an earlier release should have no rollback button")
	}
	project := fixture.config.Projects[0]
	if err := fixture.store.UpdateReleases("web", "vm-1", func(target *state.TargetReleases) {
		for _, id := range []string{"1-a", "1-b"} {
			target.Add(state.Release{ID: id, CommitSha: "sha" + id, CreatedAt: time.Now().Add(-time.Hour), RepoSubdir: project.RepoSubdir,
				ComposeFiles: project.ComposeFiles, PersistFiles: project.PersistFiles}, 3)
		}
		target.CurrentRun = runID
		target.Hold = &state.Hold{RunID: runID}
	}); err != nil {
		t.Fatal(err)
	}
	if _, body := fixture.get(t, "/"); !strings.Contains(body, `formaction="/rollback" name="release" value="1-a"`) || !strings.Contains(body, ">paused</span>") || !strings.Contains(body, "deployed 1h ago?") {
		t.Errorf("overview:\n%s", body)
	}

	form := url.Values{"project": {"web"}, "host": {"vm-1"}, "release": {"1-a"}}
	resp := serve(t, fixture.server, http.MethodPost, "/rollback", form, withCookie(fixture.cookie))
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), "/runs/") {
		t.Errorf("status %d, location %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if len(fixture.dispatched) != 1 || fixture.dispatched[0].Release.ID != "1-a" ||
		len(fixture.dispatched[0].ForcedTargets) != 1 || fixture.dispatched[0].ForcedTargets[0].Host.Name != "vm-1" {
		t.Errorf("dispatched = %+v", fixture.dispatched)
	}
	form.Set("release", "nope")
	if resp := serve(t, fixture.server, http.MethodPost, "/rollback", form, withCookie(fixture.cookie)); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown release: status %d", resp.StatusCode)
	}
	form.Set("release", "1-a")
	form.Set("host", "nope")
	if resp := serve(t, fixture.server, http.MethodPost, "/rollback", form, withCookie(fixture.cookie)); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown host: status %d", resp.StatusCode)
	}

	fixture.config.Hosts[0].Address = ""
	_, body := fixture.get(t, "/")
	if button := regexp.MustCompile(`<button[^>]*formaction="/rollback"[^>]*>`).FindString(body); !strings.Contains(button, " disabled") {
		t.Errorf("the button should be disabled while the config is invalid: %s", button)
	}
}
