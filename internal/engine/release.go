package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jancernik/deeplo/internal/compose"
	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/planner"
	"github.com/jancernik/deeplo/internal/runlog"
	"github.com/jancernik/deeplo/internal/state"
)

// Returns why release cannot be deployed with the current settings of project, or nil.
func CheckReleaseSettings(release *state.Release, project config.Project) error {
	var changed []string
	if release.RepoSubdir != project.RepoSubdir {
		changed = append(changed, "repo_subdir")
	}
	if !slices.Equal(release.ComposeFiles, project.ComposeFiles) {
		changed = append(changed, "compose_files")
	}
	if !slices.Equal(release.ExtraFiles, project.ExtraFiles) {
		changed = append(changed, "extra_files")
	}
	if !slices.Equal(release.PersistFiles, project.PersistFiles) {
		changed = append(changed, "persist_files")
	}
	if len(changed) == 0 {
		return nil
	}
	return fmt.Errorf("%s of project %q changed since release %s, restore the settings to roll back to it",
		strings.Join(changed, ", "), project.Name, release.ID)
}

// Returns the event that rolls target back to release.
func RollbackEvent(target planner.DeployTarget, release *state.Release) planner.RepoEvent {
	return planner.RepoEvent{
		Source:        planner.TriggerRollback,
		RepoName:      target.Repo.Name,
		Branch:        release.Branch,
		CommitSha:     release.CommitSha,
		ForcedTargets: []planner.DeployTarget{target},
		Redeploy:      true,
		Release:       release,
	}
}

// Time limit for recording what a deploy left on the host. It applies on its own, so a
// deploy that ran out of time or was stopped is still recorded.
const recordTimeout = 10 * time.Second

func recordContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
}

// Locks by host address. A deploy holds the read lock, so that no other project on the
// machine removes an image the deploy is about to start.
var hostImages sync.Map

func hostImagesLock(host config.Host) *sync.RWMutex {
	lock, _ := hostImages.LoadOrStore(host.Address, new(sync.RWMutex))
	return lock.(*sync.RWMutex)
}

// Keeps track of the images that deploys leave on the host. Problems after a deploy are
// only logged, since they do not change its outcome.
type releaseKeeper struct {
	executor *compose.Executor
	store    *state.FileStore
	project  config.Project
	run      *state.Deployment
	runLog   *runlog.RunLog
	logger   *slog.Logger
}

func (keeper *releaseKeeper) warn(message string, err error) {
	keeper.logger.Warn(message, "err", err)
	keeper.runLog.Logf("Warning: %s: %v", message, err)
}

func (keeper *releaseKeeper) update(change func(*state.TargetReleases)) error {
	return keeper.store.UpdateReleases(keeper.run.Project, keeper.run.Host, change)
}

// Tags the images of a release on the host. Fails when one is not there. Tags that no
// recorded release has are listed as unused first, so they are cleaned up if recording
// the release fails.
func (keeper *releaseKeeper) tag(ctx context.Context, images []state.ReleaseImage) error {
	if err := keeper.update(func(target *state.TargetReleases) { target.AddUnused(images...) }); err != nil {
		return err
	}
	ids := make(map[string]string, len(images))
	for _, image := range images {
		ids[image.Tag] = image.ID
	}
	missing, err := keeper.executor.TagImages(ctx, ids)
	if err != nil {
		return err
	}
	var names []string
	for _, image := range images {
		if slices.Contains(missing, image.Tag) {
			names = append(names, image.Service+" ("+image.Reference+")")
		}
	}
	if len(names) > 0 {
		return fmt.Errorf("the host no longer has the images of %s", strings.Join(names, ", "))
	}
	return nil
}

func (keeper *releaseKeeper) record(ctx context.Context, services []compose.ServiceStatus) error {
	verified := make(map[string]bool, len(services))
	for _, service := range services {
		verified[service.Name] = true
	}
	images, err := keeper.images(ctx, func(source compose.ContainerSource) bool { return verified[source.Container] })
	if err != nil {
		return err
	}
	if len(images) == 0 {
		if len(services) > 0 {
			return errors.New("the containers have no images")
		}
		return nil
	}
	for i := range images {
		images[i].Tag = compose.ReleaseTag(keeper.run.Project, keeper.run.ID, images[i].Service)
	}
	release := state.Release{
		ID:           keeper.run.ID,
		CommitSha:    keeper.run.CommitSha,
		Branch:       keeper.run.Branch,
		CreatedAt:    time.Now().UTC(),
		RepoSubdir:   keeper.project.RepoSubdir,
		ComposeFiles: keeper.project.ComposeFiles,
		ExtraFiles:   keeper.project.ExtraFiles,
		PersistFiles: keeper.project.PersistFiles,
		Images:       images,
	}
	recorded, err := keeper.store.GetReleases(keeper.run.Project, keeper.run.Host)
	if err != nil {
		return err
	}
	if current := recorded.Find(recorded.Current); current != nil && current.Equivalent(&release) {
		// Its tags can be gone, as after a prune or on a new machine.
		images = current.Images
	}
	if err := keeper.tag(ctx, images); err != nil {
		return err
	}
	return keeper.update(func(target *state.TargetReleases) { target.Add(release, keeper.project.KeepReleases) })
}

// Returns one untagged image per service from the containers that include selects, sorted
// by service.
func (keeper *releaseKeeper) images(ctx context.Context, include func(compose.ContainerSource) bool) ([]state.ReleaseImage, error) {
	sources, err := keeper.executor.ContainerSources(ctx)
	if err != nil {
		return nil, err
	}
	var images []state.ReleaseImage
	seen := map[string]bool{}
	for _, source := range sources {
		if !include(source) || seen[source.Service] {
			continue
		}
		seen[source.Service] = true
		images = append(images, state.ReleaseImage{
			Service:   source.Service,
			ID:        source.ImageID,
			Reference: source.Reference,
		})
	}
	slices.SortFunc(images, func(a, b state.ReleaseImage) int { return strings.Compare(a.Service, b.Service) })
	return images, nil
}

// Remembers the images that a failed deploy started, for the cleanup after the next
// successful one. before has the containers from before the deploy.
func (keeper *releaseKeeper) failed(ctx context.Context, before []compose.ContainerSource) {
	images, err := keeper.images(ctx, func(source compose.ContainerSource) bool {
		return !slices.ContainsFunc(before, func(earlier compose.ContainerSource) bool { return earlier.ImageID == source.ImageID })
	})
	if err != nil {
		keeper.logger.Warn("could not list the images of the failed deploy", "err", err)
		return
	}
	if len(images) == 0 {
		return
	}
	if err := keeper.update(func(target *state.TargetReleases) { target.AddUnused(images...) }); err != nil {
		keeper.logger.Warn("could not save the images of the failed deploy", "err", err)
	}
}

// Removes the images that no release needs. Leaves them for the next deploy while
// another deploy runs on the machine.
func (keeper *releaseKeeper) cleanup(ctx context.Context, host config.Host) {
	target, err := keeper.store.GetReleases(keeper.run.Project, keeper.run.Host)
	if err != nil {
		keeper.warn("could not clean up old images", err)
		return
	}
	lock := hostImagesLock(host)
	if len(target.Unused) == 0 || !lock.TryLock() {
		return
	}
	defer lock.Unlock()
	left, removed := removeImages(ctx, keeper.executor, target.Unused, keeper.logger)
	if removed > 0 {
		keeper.runLog.Logf("Old images removed: %d", removed)
	}
	if err := keeper.update(func(target *state.TargetReleases) {
		target.Unused = nil
		target.AddUnused(left...)
	}); err != nil {
		keeper.warn("could not save the image cleanup", err)
	}
}

// Removes images from the host. Returns those that need another attempt, and how many
// were removed.
func removeImages(ctx context.Context, executor *compose.Executor, images []state.ReleaseImage, logger *slog.Logger) ([]state.ReleaseImage, int) {
	// All names of an image go together, since any other name keeps it.
	byID := map[string][]state.ReleaseImage{}
	for _, image := range images {
		byID[image.ID] = append(byID[image.ID], image)
	}
	var left []state.ReleaseImage
	removed := 0
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		var references, tags []string
		for _, image := range byID[id] {
			references = append(references, image.Reference)
			if image.Tag != "" {
				tags = append(tags, image.Tag)
			}
		}
		result, err := executor.RemoveImage(ctx, id, references, tags)
		if err != nil {
			logger.Warn("could not remove an old image, the next deploy retries", "image", references[0], "err", err)
			left = append(left, byID[id]...)
			continue
		}
		logger.Debug("old image", "image", references[0], "id", id, "result", result)
		switch result {
		case compose.ImageRemoved:
			removed++
		case compose.ImageShared:
			for _, image := range byID[id] {
				image.Tag = ""
				left = append(left, image)
			}
		case compose.ImageInUse:
			left = append(left, byID[id]...)
		}
	}
	return left, removed
}

// Removes the images of a target whose containers are gone, and forgets its releases.
func removeReleases(ctx context.Context, executor *compose.Executor, store *state.FileStore, project string, host config.Host, logger *slog.Logger) {
	target, err := store.GetReleases(project, host.Name)
	if err != nil {
		logger.Warn("could not read the releases of a removed target", "err", err)
	} else {
		for _, release := range target.Releases {
			target.AddUnused(release.Images...)
		}
		lock := hostImagesLock(host)
		lock.Lock()
		defer lock.Unlock()
		removeImages(ctx, executor, target.Unused, logger)
	}
	if err := store.DeleteReleases(project, host.Name); err != nil {
		logger.Warn("could not delete the releases of a removed target", "err", err)
	}
}

// Hands the releases of a target to another host entry that deploys the project into
// the same directory of the same machine.
func moveReleases(store *state.FileStore, project, from, to string, logger *slog.Logger) {
	releases, err := store.GetReleases(project, from)
	if err == nil && len(releases.Releases)+len(releases.Unused) > 0 {
		err = store.UpdateReleases(project, to, func(target *state.TargetReleases) { target.Merge(releases) })
	}
	if err != nil {
		logger.Warn("could not move the releases to the other host entry", "to", to, "err", err)
	}
}
