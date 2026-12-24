package state_test

import (
	"slices"
	"testing"
	"time"

	"github.com/jancernik/deeplo/internal/state"
)

func release(id string) state.Release {
	return state.Release{ID: id, CommitSha: "sha-" + id, ComposeFiles: []string{"compose.yml"},
		Images: []state.ReleaseImage{{Service: "web", ID: "sha256:" + id, Reference: "app:latest", Tag: "deeplo.local/web:" + id + "-web"}}}
}

func releaseIDs(target *state.TargetReleases) []string {
	var ids []string
	for _, release := range target.Releases {
		ids = append(ids, release.ID)
	}
	return ids
}

func unusedIDs(target *state.TargetReleases) []string {
	var ids []string
	for _, image := range target.Unused {
		ids = append(ids, image.ID)
	}
	return ids
}

func TestTargetReleases_AddKeepsTheNewest(t *testing.T) {
	target := &state.TargetReleases{}
	for _, id := range []string{"1", "2", "3", "4"} {
		target.Add(release(id), 3)
	}
	if got := releaseIDs(target); !slices.Equal(got, []string{"4", "3", "2"}) || target.Current != "4" {
		t.Errorf("releases = %v, current %s", got, target.Current)
	}
	if got := unusedIDs(target); !slices.Equal(got, []string{"sha256:1"}) {
		t.Errorf("unused = %v", got)
	}
	if previous := target.Previous(); previous == nil || previous.ID != "3" {
		t.Errorf("previous = %+v", previous)
	}
}

func TestTargetReleases_AddDropsReleasesThatWereRolledBackFrom(t *testing.T) {
	target := &state.TargetReleases{}
	for _, id := range []string{"1", "2", "3"} {
		target.Add(release(id), 3)
	}
	target.Current = "2"
	target.Add(release("4"), 3)
	if got := releaseIDs(target); !slices.Equal(got, []string{"4", "2", "1"}) {
		t.Errorf("releases = %v", got)
	}
	if got := unusedIDs(target); !slices.Equal(got, []string{"sha256:3"}) {
		t.Errorf("unused = %v", got)
	}
}

func TestTargetReleases_AddSkipsAnEquivalentRelease(t *testing.T) {
	target := &state.TargetReleases{}
	target.Add(release("1"), 3)
	target.Add(release("2"), 3)
	again := release("2")
	again.ID = "3"
	target.Add(again, 3)
	if got := releaseIDs(target); !slices.Equal(got, []string{"2", "1"}) || target.Current != "2" {
		t.Errorf("releases = %v, current %s", got, target.Current)
	}
	again.Images = []state.ReleaseImage{{Service: "web", ID: "sha256:moved"}}
	target.Add(again, 3)
	if target.Current != "3" {
		t.Errorf("a release with another image should be added, current %s", target.Current)
	}
}

func TestTargetReleases_AddAlwaysKeepsTheCurrentRelease(t *testing.T) {
	target := &state.TargetReleases{}
	target.Add(release("1"), 0)
	target.Add(release("2"), 0)
	if got := releaseIDs(target); !slices.Equal(got, []string{"2"}) || target.Previous() != nil {
		t.Errorf("releases = %v, previous %v", got, target.Previous())
	}
}

func TestReleases_StoredPerTarget(t *testing.T) {
	store := state.NewFileStore(t.TempDir())
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	hold := &state.Hold{RunID: "1", Since: time.Now().UTC()}
	if err := store.UpdateReleases("web", "vm-1", func(target *state.TargetReleases) {
		target.Add(release("1"), 3)
		target.Hold = hold
	}); err != nil {
		t.Fatal(err)
	}
	saved, err := store.GetReleases("web", "vm-1")
	if err != nil || saved.Current != "1" || saved.Hold == nil || !saved.Hold.Since.Equal(hold.Since) {
		t.Fatalf("saved = %+v, err %v", saved, err)
	}
	if other, err := store.GetReleases("web", "vm-2"); err != nil || other.Current != "" || other.Hold != nil {
		t.Errorf("another host = %+v, err %v", other, err)
	}
	for range 2 {
		if err := store.DeleteReleases("web", "vm-1"); err != nil {
			t.Fatal(err)
		}
	}
	if deleted, err := store.GetReleases("web", "vm-1"); err != nil || deleted.Current != "" {
		t.Errorf("after delete = %+v, err %v", deleted, err)
	}
}

func TestTargetReleases_RestorePutsBackADroppedRelease(t *testing.T) {
	target := &state.TargetReleases{}
	start := time.Now()
	var first state.Release
	for i, id := range []string{"1", "2", "3", "4"} {
		next := release(id)
		next.CreatedAt = start.Add(time.Duration(i) * time.Minute)
		if id == "1" {
			first = next
		}
		target.Add(next, 3)
	}
	target.Restore(first, "rollback")
	if got := releaseIDs(target); !slices.Equal(got, []string{"4", "3", "2", "1"}) || target.Current != "1" || target.CurrentRun != "rollback" {
		t.Errorf("releases = %v, current %s by %s", got, target.Current, target.CurrentRun)
	}
	if len(target.Unused) != 0 {
		t.Errorf("the images of a restored release are in use, unused = %v", target.Unused)
	}
	target.Add(release("5"), 3)
	if got := releaseIDs(target); !slices.Equal(got, []string{"5", "1"}) {
		t.Errorf("releases after the next deploy = %v", got)
	}
}

func TestTargetReleases_MergeKeepsBothHistories(t *testing.T) {
	older, newer := &state.TargetReleases{}, &state.TargetReleases{}
	first, second := release("1"), release("2")
	second.CreatedAt = time.Now()
	older.Add(first, 3)
	older.AddUnused(state.ReleaseImage{ID: "sha256:old"})
	newer.Add(second, 3)
	newer.Merge(older)
	if got := releaseIDs(newer); !slices.Equal(got, []string{"2", "1"}) || newer.Current != "2" || !slices.Equal(unusedIDs(newer), []string{"sha256:old"}) {
		t.Errorf("releases = %v, current %s, unused %v", got, newer.Current, newer.Unused)
	}
	empty := &state.TargetReleases{}
	empty.Merge(older)
	if empty.Current != "1" {
		t.Errorf("current = %q", empty.Current)
	}
}
