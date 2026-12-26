package state

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type FileStore struct {
	dataPath     string
	mu           sync.Mutex
	runObserver  func(*Deployment)
	repoObserver func(*RepoState)
	// Pending and running runs by ID, as saved by this process.
	active map[string]*Deployment
}

func NewFileStore(dataPath string) *FileStore {
	return &FileStore{dataPath: dataPath, active: make(map[string]*Deployment)}
}

func (store *FileStore) Init() error {
	for _, dir := range []string{
		filepath.Join(store.dataPath, "state", "poll"),
		filepath.Join(store.dataPath, "history", "runs"),
	} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("create state directory %q: %w", dir, err)
		}
	}
	return nil
}

// Sets a function called with a copy of each run record after it is written.
// Calls happen in write order under the store lock, so observer must not
// block or use the store.
func (store *FileStore) SetRunObserver(observer func(*Deployment)) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.runObserver = observer
}

// Sets a function called with a copy of each repo state after it is written,
// under the same rules as SetRunObserver.
func (store *FileStore) SetRepoObserver(observer func(*RepoState)) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.repoObserver = observer
}

// Writes the run record to history. Executed deploys also become the latest
// deployment of their target; other runs and teardowns do not.
func (store *FileStore) SaveDeployment(deployment *Deployment) error {
	if deployment == nil {
		return errors.New("deployment is nil")
	}
	if strings.ContainsAny(deployment.ID, "/\\") {
		return fmt.Errorf("deployment ID %q is invalid", deployment.ID)
	}

	store.mu.Lock()
	defer store.mu.Unlock()

	if err := writeJSON(store.runFilePath(deployment.ID), deployment); err != nil {
		return fmt.Errorf("write run file %q: %w", deployment.ID, err)
	}
	if deployment.Status.Terminal() {
		delete(store.active, deployment.ID)
	} else {
		store.active[deployment.ID] = deployment.Clone()
	}
	if store.runObserver != nil {
		// Runs after the index update and before the unlock.
		defer store.runObserver(deployment.Clone())
	}
	if !deployment.Status.Executed() || deployment.Kind != KindDeploy {
		return nil
	}
	if err := store.updateProjectsIndex(deployment); err != nil {
		return fmt.Errorf("update latest deployment for host %q project %q: %w", deployment.Host, deployment.Project, err)
	}
	return nil
}

func (store *FileStore) updateProjectsIndex(deployment *Deployment) error {
	projectsFilePath := filepath.Join(store.dataPath, "state", "projects.json")
	latestDeployments := make(map[string]*Deployment)

	if err := readJSON(projectsFilePath, &latestDeployments); err != nil && !os.IsNotExist(err) {
		return err
	}

	hostProjectKey := indexKeyForProjectHost(deployment.Project, deployment.Host)
	currentLatest, exists := latestDeployments[hostProjectKey]

	if !exists || currentLatest.ID == deployment.ID || !deployment.StartedAt.Before(currentLatest.StartedAt) {
		latestDeployments[hostProjectKey] = deployment
	}

	return writeJSON(projectsFilePath, latestDeployments)
}

// Returns recorded runs, newest first. Run files are replaced atomically, so
// the scan reads them without holding the store lock.
func (store *FileStore) ListDeployments(project, host string, limit int) ([]*Deployment, error) {
	runsDirectoryPath := filepath.Join(store.dataPath, "history", "runs")
	dirEntries, err := os.ReadDir(runsDirectoryPath)
	if err != nil {
		if os.IsNotExist(err) {
			return []*Deployment{}, nil
		}
		return nil, fmt.Errorf("read runs directory: %w", err)
	}

	deployments := []*Deployment{}
	var parseErrors []error
	for _, dirEntry := range dirEntries {
		if dirEntry.IsDir() || !strings.HasSuffix(dirEntry.Name(), ".json") {
			continue
		}
		var deployment Deployment
		if err := readJSON(filepath.Join(runsDirectoryPath, dirEntry.Name()), &deployment); err != nil {
			// Retention cleanup may remove a run during the scan.
			if !os.IsNotExist(err) {
				parseErrors = append(parseErrors, fmt.Errorf("parse %q: %w", dirEntry.Name(), err))
			}
			continue
		}
		if err := validateDeploymentRecord(&deployment); err != nil {
			parseErrors = append(parseErrors, fmt.Errorf("parse %q: %w", dirEntry.Name(), err))
			continue
		}
		if project != "" && deployment.Project != project {
			continue
		}
		if host != "" && deployment.Host != host {
			continue
		}
		deployments = append(deployments, &deployment)
	}

	sort.SliceStable(deployments, func(i, j int) bool {
		return deployments[i].RecordedAt().After(deployments[j].RecordedAt())
	})

	if limit > 0 && len(deployments) > limit {
		deployments = deployments[:limit]
	}
	return deployments, errors.Join(parseErrors...)
}

// Returns the run record with id, or nil when there is none.
func (store *FileStore) GetDeployment(id string) (*Deployment, error) {
	if !ValidRunID.MatchString(id) {
		return nil, fmt.Errorf("invalid run ID %q", id)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	var deployment Deployment
	if err := readJSON(store.runFilePath(id), &deployment); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return &deployment, nil
}

func (store *FileStore) GetLatestDeployment(project, host string) (*Deployment, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.readLatestDeploymentByKey(indexKeyForProjectHost(project, host))
}

func (store *FileStore) readLatestDeploymentByKey(hostProjectKey string) (*Deployment, error) {
	projectsFilePath := filepath.Join(store.dataPath, "state", "projects.json")
	var deployments map[string]*Deployment
	if err := readJSON(projectsFilePath, &deployments); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	deployment := deployments[hostProjectKey]
	if deployment == nil {
		return nil, nil
	}
	if err := validateDeploymentRecord(deployment); err != nil {
		return nil, fmt.Errorf("read latest deployment for key %q: %w", hostProjectKey, err)
	}
	return deployment, nil
}

// Returns the pending and running runs saved by this process, oldest first.
func (store *FileStore) ActiveRuns() []*Deployment {
	store.mu.Lock()
	defer store.mu.Unlock()
	runs := make([]*Deployment, 0, len(store.active))
	for _, run := range store.active {
		runs = append(runs, run.Clone())
	}
	sort.Slice(runs, func(i, j int) bool {
		if !runs[i].RecordedAt().Equal(runs[j].RecordedAt()) {
			return runs[i].RecordedAt().Before(runs[j].RecordedAt())
		}
		return runs[i].ID < runs[j].ID
	})
	return runs
}

func (store *FileStore) ListLatestDeployments() ([]*Deployment, error) {
	store.mu.Lock()
	defer store.mu.Unlock()

	projectsFilePath := filepath.Join(store.dataPath, "state", "projects.json")
	var latestDeployments map[string]*Deployment
	if err := readJSON(projectsFilePath, &latestDeployments); err != nil {
		if os.IsNotExist(err) {
			return []*Deployment{}, nil
		}
		return nil, err
	}

	deployments := make([]*Deployment, 0, len(latestDeployments))
	for _, deployment := range latestDeployments {
		if err := validateDeploymentRecord(deployment); err != nil {
			return nil, fmt.Errorf("read latest deployments: %w", err)
		}
		deployments = append(deployments, deployment)
	}
	sort.Slice(deployments, func(i, j int) bool {
		if deployments[i].Project != deployments[j].Project {
			return deployments[i].Project < deployments[j].Project
		}
		return deployments[i].Host < deployments[j].Host
	})
	return deployments, nil
}

func (store *FileStore) DeleteLatestDeployment(project, host string) (bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()

	projectsFilePath := filepath.Join(store.dataPath, "state", "projects.json")
	var latestDeployments map[string]*Deployment
	if err := readJSON(projectsFilePath, &latestDeployments); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}

	hostProjectKey := indexKeyForProjectHost(project, host)
	if _, exists := latestDeployments[hostProjectKey]; !exists {
		return false, nil
	}
	delete(latestDeployments, hostProjectKey)

	if err := writeJSON(projectsFilePath, latestDeployments); err != nil {
		return false, fmt.Errorf("write projects index: %w", err)
	}
	return true, nil
}

// Settles runs left unfinished by a previous daemon process: running runs
// become failed, pending runs become cancelled. Call once at startup, before
// any new run is queued.
func (store *FileStore) RecoverInterruptedRuns() (failed, cancelled int, err error) {
	store.mu.Lock()
	defer store.mu.Unlock()

	now := time.Now().UTC()
	settle := func(deployment *Deployment) bool {
		switch deployment.Status {
		case StatusRunning:
			deployment.Status = StatusFailed
			deployment.Error = interruptedPrefix + "daemon shutdown while the run was in progress"
		case StatusPending:
			deployment.Status = StatusCancelled
			deployment.Error = interruptedPrefix + "daemon stopped before the deploy started"
		default:
			return false
		}
		deployment.CompletedAt = &now
		return true
	}
	count := func(deployment *Deployment) {
		if deployment.Status == StatusFailed {
			failed++
		} else {
			cancelled++
		}
	}

	settledByID := make(map[string]*Deployment)
	runsDirectoryPath := filepath.Join(store.dataPath, "history", "runs")
	dirEntries, err := os.ReadDir(runsDirectoryPath)
	if err != nil && !os.IsNotExist(err) {
		return 0, 0, fmt.Errorf("read runs directory: %w", err)
	}
	for _, dirEntry := range dirEntries {
		if dirEntry.IsDir() || !strings.HasSuffix(dirEntry.Name(), ".json") {
			continue
		}
		var deployment Deployment
		if err := readJSON(filepath.Join(runsDirectoryPath, dirEntry.Name()), &deployment); err != nil {
			continue
		}
		if validateDeploymentRecord(&deployment) != nil || !settle(&deployment) {
			continue
		}
		if err := writeJSON(store.runFilePath(deployment.ID), &deployment); err != nil {
			return failed, cancelled, fmt.Errorf("update run file %q: %w", deployment.ID, err)
		}
		settledByID[deployment.ID] = &deployment
		count(&deployment)
	}

	projectsFilePath := filepath.Join(store.dataPath, "state", "projects.json")
	var latestDeployments map[string]*Deployment
	if err := readJSON(projectsFilePath, &latestDeployments); err != nil {
		if os.IsNotExist(err) {
			return failed, cancelled, nil
		}
		return failed, cancelled, fmt.Errorf("read projects index: %w", err)
	}
	indexChanged := false
	for key, deployment := range latestDeployments {
		if settledDeployment, ok := settledByID[deployment.ID]; ok {
			latestDeployments[key] = settledDeployment
			indexChanged = true
			continue
		}
		// The run file may be gone, for example removed by log retention.
		if settle(deployment) {
			if err := writeJSON(store.runFilePath(deployment.ID), deployment); err != nil {
				return failed, cancelled, fmt.Errorf("update run file %q: %w", deployment.ID, err)
			}
			count(deployment)
			indexChanged = true
		}
	}
	if !indexChanged {
		return failed, cancelled, nil
	}
	if err := writeJSON(projectsFilePath, latestDeployments); err != nil {
		return failed, cancelled, fmt.Errorf("write projects index: %w", err)
	}
	return failed, cancelled, nil
}

func (store *FileStore) SaveRepoState(repoState *RepoState) error {
	if repoState == nil {
		return errors.New("repo state is nil")
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	snapshot := *repoState
	snapshot.UpdatedAt = time.Now().UTC()
	path := store.repoStatePath(snapshot.Repo, snapshot.Branch)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("create repo state dir: %w", err)
	}
	if err := writeJSON(path, &snapshot); err != nil {
		return err
	}
	if store.repoObserver != nil {
		store.repoObserver(&snapshot)
	}
	return nil
}

func (store *FileStore) GetRepoState(repoName, branch string) (*RepoState, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	var repoState RepoState
	if err := readJSON(store.repoStatePath(repoName, branch), &repoState); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return &repoState, nil
}

func (store *FileStore) runFilePath(id string) string {
	return filepath.Join(store.dataPath, "history", "runs", id+".json")
}

func (store *FileStore) repoStatePath(repoName, branch string) string {
	return filepath.Join(store.dataPath, "state", "poll", sanitizePathSegment(repoName), sanitizePathSegment(branch)+".json")
}

func indexKeyForProjectHost(projectName, hostName string) string {
	return hostName + "/" + projectName
}

func validateDeploymentRecord(deployment *Deployment) error {
	if deployment == nil {
		return errors.New("deployment record is nil")
	}
	if deployment.ID == "" {
		return errors.New("deployment record has empty ID")
	}
	if deployment.Project == "" {
		return fmt.Errorf("deployment %q has empty project", deployment.ID)
	}
	if deployment.Host == "" {
		return fmt.Errorf("deployment %q has empty host", deployment.ID)
	}
	return nil
}

var pathSegmentReplacer = strings.NewReplacer(
	"%", "%25",
	"/", "%2F",
	"\\", "%5C",
	":", "%3A",
)

func sanitizePathSegment(segment string) string {
	return pathSegmentReplacer.Replace(segment)
}

var ValidRunID = regexp.MustCompile(`^[0-9]+-[0-9a-f]{8}$`)

func NewID() string {
	randomBytes := make([]byte, 4)
	if _, err := rand.Read(randomBytes); err != nil {
		panic("crypto/rand unavailable: " + err.Error())
	}
	return fmt.Sprintf("%d-%s", time.Now().Unix(), hex.EncodeToString(randomBytes))
}
