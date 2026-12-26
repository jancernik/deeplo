package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// The image a service ran in a release.
type ReleaseImage struct {
	Service string `json:"service"`
	ID      string `json:"id"`
	// The image name the container was created with, such as nginx:1.29.
	Reference string `json:"reference"`
	// The deeplo tag that keeps the image on the host. Empty for an image of a failed
	// deploy, and once the tag is removed.
	Tag string `json:"tag,omitempty"`
}

// A verified deploy that a rollback can restore. ID is the run that deployed it.
type Release struct {
	ID           string         `json:"id"`
	CommitSha    string         `json:"commit_sha"`
	Branch       string         `json:"branch"`
	CreatedAt    time.Time      `json:"created_at"`
	RepoSubdir   string         `json:"repo_subdir"`
	ComposeFiles []string       `json:"compose_files"`
	ExtraFiles   []string       `json:"extra_files,omitempty"`
	PersistFiles []string       `json:"persist_files,omitempty"`
	Images       []ReleaseImage `json:"images"`
}

// Reports whether both releases deploy the same commit, files and images.
func (release *Release) Equivalent(other *Release) bool {
	return release.CommitSha == other.CommitSha &&
		release.RepoSubdir == other.RepoSubdir &&
		slices.Equal(release.ComposeFiles, other.ComposeFiles) &&
		slices.Equal(release.ExtraFiles, other.ExtraFiles) &&
		slices.Equal(release.PersistFiles, other.PersistFiles) &&
		slices.EqualFunc(release.Images, other.Images, func(a, b ReleaseImage) bool {
			return a.Service == b.Service && a.ID == b.ID
		})
}

// A run that paused or resumed the automatic deploys of a target, and when it was
// requested. Runs queued before that are out of date.
type Hold struct {
	RunID string    `json:"run_id"`
	Since time.Time `json:"since"`
}

// The releases of one project on one host.
type TargetReleases struct {
	// The release the host runs, unless a later deploy failed.
	Current string `json:"current,omitempty"`
	// The latest run that recorded or restored the current release.
	CurrentRun string `json:"current_run,omitempty"`
	// Newest first.
	Releases []Release `json:"releases,omitempty"`
	// The rollback that paused automatic deploys, or nil when they are not paused.
	Hold *Hold `json:"hold,omitempty"`
	// The deploy that ended the last pause.
	Resumed *Hold `json:"resumed,omitempty"`
	// Images of dropped releases and failed deploys, not removed from the host yet.
	Unused []ReleaseImage `json:"unused,omitempty"`
}

// Returns the release with id, or nil when there is none.
func (target *TargetReleases) Find(id string) *Release {
	for i := range target.Releases {
		if target.Releases[i].ID == id {
			return &target.Releases[i]
		}
	}
	return nil
}

// Returns the release before the current one, or nil when there is none.
func (target *TargetReleases) Previous() *Release {
	index := target.currentIndex()
	if index < 0 || index+1 >= len(target.Releases) {
		return nil
	}
	return &target.Releases[index+1]
}

func (target *TargetReleases) currentIndex() int {
	return slices.IndexFunc(target.Releases, func(release Release) bool { return release.ID == target.Current })
}

// Makes release the current one. An equivalent current release stays in its place.
// Drops the releases that were rolled back from, then the oldest ones beyond keep.
func (target *TargetReleases) Add(release Release, keep int) {
	if index := target.currentIndex(); index >= 0 {
		target.drop(target.Releases[:index])
		target.Releases = slices.Clone(target.Releases[index:])
	}
	if current := target.Find(target.Current); current == nil || !current.Equivalent(&release) {
		target.Releases = append([]Release{release}, target.Releases...)
		target.Current = release.ID
	}
	target.CurrentRun = release.ID
	if keep = max(keep, 1); len(target.Releases) > keep {
		target.drop(target.Releases[keep:])
		target.Releases = slices.Clone(target.Releases[:keep])
	}
	target.reclaim()
}

// Makes release the current one after run restored it. Puts it back in the list when a
// deploy dropped it while the rollback was queued.
func (target *TargetReleases) Restore(release Release, run string) {
	if target.Find(release.ID) == nil {
		target.Releases = append(target.Releases, release)
		target.sort()
	}
	target.Current = release.ID
	target.CurrentRun = run
	target.reclaim()
}

// Adds the releases and unused images of other, for a target that takes over its
// directory on the same machine.
func (target *TargetReleases) Merge(other *TargetReleases) {
	for _, release := range other.Releases {
		if target.Find(release.ID) == nil {
			target.Releases = append(target.Releases, release)
		}
	}
	target.sort()
	if target.Current == "" {
		target.Current = other.Current
	}
	target.AddUnused(other.Unused...)
	target.reclaim()
}

func (target *TargetReleases) sort() {
	slices.SortStableFunc(target.Releases, func(a, b Release) int { return b.CreatedAt.Compare(a.CreatedAt) })
}

// Drops the unused images whose tag a release needs.
func (target *TargetReleases) reclaim() {
	tags := map[string]bool{}
	for _, release := range target.Releases {
		for _, image := range release.Images {
			tags[image.Tag] = true
		}
	}
	delete(tags, "")
	target.Unused = slices.DeleteFunc(target.Unused, func(image ReleaseImage) bool { return tags[image.Tag] })
}

func (target *TargetReleases) drop(releases []Release) {
	for _, release := range releases {
		target.AddUnused(release.Images...)
	}
}

func (target *TargetReleases) AddUnused(images ...ReleaseImage) {
	for _, image := range images {
		if !slices.Contains(target.Unused, image) {
			target.Unused = append(target.Unused, image)
		}
	}
}

// Returns the releases of a target, empty when none are recorded.
func (store *FileStore) GetReleases(project, host string) (*TargetReleases, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.readReleases(project, host)
}

// Applies update to the releases of a target and saves them.
func (store *FileStore) UpdateReleases(project, host string, update func(*TargetReleases)) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	target, err := store.readReleases(project, host)
	if err != nil {
		return err
	}
	update(target)
	path := store.releasesPath(project, host)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("create releases dir: %w", err)
	}
	return writeJSON(path, target)
}

func (store *FileStore) DeleteReleases(project, host string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	if err := os.Remove(store.releasesPath(project, host)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (store *FileStore) readReleases(project, host string) (*TargetReleases, error) {
	target := &TargetReleases{}
	if err := readJSON(store.releasesPath(project, host), target); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("read releases of %s on %s: %w", project, host, err)
	}
	return target, nil
}

func (store *FileStore) releasesPath(project, host string) string {
	return filepath.Join(store.dataPath, "state", "releases", sanitizePathSegment(indexKeyForProjectHost(project, host))+".json")
}
