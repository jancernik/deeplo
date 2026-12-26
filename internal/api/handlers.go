package api

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"strconv"
	"time"

	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/runlog"
	"github.com/jancernik/deeplo/internal/state"
)

type HealthResponse struct {
	OK      bool   `json:"ok"`
	Version string `json:"version"`
	Uptime  string `json:"uptime"`
	// The newest version when it is newer than the running one.
	UpdateAvailable string `json:"update_available,omitempty"`
}

type DeploymentsResponse struct {
	Deployments []*state.Deployment `json:"deployments"`
}

type StatusResponse struct {
	Paused  bool           `json:"paused"`
	Issues  []StatusIssue  `json:"issues,omitempty"`
	Targets []TargetStatus `json:"targets"`
}

type StatusIssue struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

type TargetStatus struct {
	Project string `json:"project"`
	Host    string `json:"host"`
	Repo    string `json:"repo"`
	Branch  string `json:"branch"`
	// One of in-sync, out-of-date, queued, deploying, failed, not-deployed, rolled-back.
	State  string              `json:"state"`
	Head   string              `json:"head,omitempty"`
	Latest *state.Deployment   `json:"latest,omitempty"`
	Active []*state.Deployment `json:"active,omitempty"`
	// Automatic deploys are paused since a rollback.
	Held bool `json:"held,omitempty"`
}

type RunsResponse struct {
	Runs []*state.Deployment `json:"runs"`
}

type RefreshService struct {
	Service string `json:"service"`
	State   string `json:"state"`
	Status  string `json:"status"`
	Image   string `json:"image,omitempty"`
}

type RefreshProject struct {
	Project  string           `json:"project"`
	Error    string           `json:"error,omitempty"`
	Services []RefreshService `json:"services"`
}

type RefreshHost struct {
	Host     string           `json:"host"`
	Error    string           `json:"error,omitempty"`
	Projects []RefreshProject `json:"projects,omitempty"`
}

type RefreshResponse struct {
	Hosts []RefreshHost `json:"hosts"`
}

type ProbeHost struct {
	Host    string `json:"host"`
	Address string `json:"address"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
}

type ProbeResponse struct {
	Hosts []ProbeHost `json:"hosts"`
}

type ReloadResponse struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

type DeployResponse struct {
	// "project/host" per queued run, kept for older clients.
	Targets []string    `json:"targets"`
	Runs    []DeployRun `json:"runs"`
}

type ReleasesResponse struct {
	// By host, newest first.
	Releases []Release `json:"releases"`
}

type Release struct {
	Host      string    `json:"host"`
	ID        string    `json:"id"`
	CommitSha string    `json:"commit_sha"`
	CreatedAt time.Time `json:"created_at"`
	Current   bool      `json:"current,omitempty"`
}

type DeployRun struct {
	ID      string `json:"id"`
	Project string `json:"project"`
	Host    string `json:"host"`
	// The request joined a run that was already queued.
	Joined bool `json:"joined,omitempty"`
}

func (server *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	response := HealthResponse{
		OK:      true,
		Version: server.config.Version,
		Uptime:  time.Since(server.config.StartedAt).Round(time.Second).String(),
	}
	if server.config.UpdateAvailable != nil {
		response.UpdateAvailable = server.config.UpdateAvailable()
	}
	writeJSON(w, http.StatusOK, response)
}

func (server *Server) handleDeployments(w http.ResponseWriter, _ *http.Request) {
	deployments, err := server.config.Operations.LatestDeployments()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "read deployments: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, DeploymentsResponse{Deployments: deployments})
}

func (server *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	status, err := server.config.Operations.Status(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "read status: "+err.Error())
		return
	}
	response := StatusResponse{Paused: len(status.Issues) > 0, Targets: make([]TargetStatus, len(status.Targets))}
	for _, issue := range status.Issues {
		response.Issues = append(response.Issues, StatusIssue{Field: issue.Field, Message: issue.Message})
	}
	for i, target := range status.Targets {
		response.Targets[i] = TargetStatus{
			Project: target.Project,
			Host:    target.Host,
			Repo:    target.Repo,
			Branch:  target.Branch,
			State:   string(target.State),
			Head:    target.Head,
			Latest:  target.Latest,
			Active:  target.Active,
			Held:    target.Held,
		}
	}
	writeJSON(w, http.StatusOK, response)
}

func (server *Server) handleRuns(w http.ResponseWriter, r *http.Request) {
	project := r.URL.Query().Get("project")
	host := r.URL.Query().Get("host")
	limit := 50
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 {
			limit = v
		}
	}
	runs, err := server.config.Operations.Runs(project, host, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "read runs: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, RunsResponse{Runs: runs})
}

// With follow=true, streams the log until the run finishes. See RunStatusTrailer.
func (server *Server) handleRunLog(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if follow, _ := strconv.ParseBool(r.URL.Query().Get("follow")); follow {
		server.followRunLog(w, r, id)
		return
	}
	logFile, err := server.config.Operations.OpenRunLog(id)
	if err != nil {
		writeRunLogError(w, id, err)
		return
	}
	defer func() {
		if err := logFile.Close(); err != nil {
			server.config.Logger.Warn("close log file", "err", err)
		}
	}()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	io.Copy(w, logFile) //nolint:errcheck
}

func writeRunLogError(w http.ResponseWriter, id string, err error) {
	switch {
	case errors.Is(err, runlog.ErrInvalidRunID):
		writeError(w, http.StatusBadRequest, "invalid run ID format")
	case errors.Is(err, fs.ErrNotExist):
		writeError(w, http.StatusNotFound, "log not found: "+id)
	default:
		writeError(w, http.StatusInternalServerError, "read log: "+err.Error())
	}
}

func (server *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	observed := server.config.Operations.Containers(r.Context())
	hosts := make([]RefreshHost, len(observed))
	for i, host := range observed {
		hosts[i] = RefreshHost{Host: host.Host, Error: errorText(host.Err)}
		for _, project := range host.Projects {
			services := make([]RefreshService, 0, len(project.Services))
			for _, svc := range project.Services {
				services = append(services, RefreshService{Service: svc.Service, State: svc.State, Status: svc.Status, Image: svc.Image})
			}
			if len(services) == 0 {
				services = nil
			}
			hosts[i].Projects = append(hosts[i].Projects, RefreshProject{
				Project:  project.Project,
				Error:    errorText(project.Err),
				Services: services,
			})
		}
	}
	writeJSON(w, http.StatusOK, RefreshResponse{Hosts: hosts})
}

func (server *Server) handleProbe(w http.ResponseWriter, r *http.Request) {
	probed := server.config.Operations.Probe(r.Context())
	hosts := make([]ProbeHost, len(probed))
	for i, host := range probed {
		hosts[i] = ProbeHost{Host: host.Host, Address: host.Address, OK: host.Err == nil, Error: errorText(host.Err)}
	}
	writeJSON(w, http.StatusOK, ProbeResponse{Hosts: hosts})
}

func (server *Server) handleReload(w http.ResponseWriter, r *http.Request) {
	if err := server.config.Operations.Reload(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ReloadResponse{OK: true, Message: "config reloaded"})
}

func (server *Server) handleDeploy(w http.ResponseWriter, r *http.Request) {
	project := r.URL.Query().Get("project")
	if project == "" {
		writeError(w, http.StatusBadRequest, "project is required")
		return
	}
	pull := false
	if value := r.URL.Query().Get("pull"); value != "" {
		var err error
		if pull, err = strconv.ParseBool(value); err != nil {
			writeError(w, http.StatusBadRequest, "pull must be true or false")
			return
		}
	}
	runs, err := server.config.Operations.Deploy(r.Context(), project, r.URL.Query().Get("host"), pull)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeQueuedRuns(w, runs)
}

func (server *Server) handleRollback(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	if query.Get("project") == "" {
		writeError(w, http.StatusBadRequest, "project is required")
		return
	}
	if query.Has("release") && query.Get("release") == "" {
		writeError(w, http.StatusBadRequest, "release is empty")
		return
	}
	runs, err := server.config.Operations.Rollback(r.Context(), query.Get("project"), query.Get("host"), query.Get("release"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeQueuedRuns(w, runs)
}

func (server *Server) handleReleases(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	if query.Get("project") == "" {
		writeError(w, http.StatusBadRequest, "project is required")
		return
	}
	hosts, err := server.config.Operations.Releases(query.Get("project"), query.Get("host"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	response := ReleasesResponse{Releases: []Release{}}
	for _, host := range hosts {
		for _, release := range host.Releases {
			response.Releases = append(response.Releases, Release{
				Host:      host.Host,
				ID:        release.ID,
				CommitSha: release.CommitSha,
				CreatedAt: release.CreatedAt,
				Current:   release.ID == host.Current,
			})
		}
	}
	writeJSON(w, http.StatusOK, response)
}

func writeQueuedRuns(w http.ResponseWriter, runs []engine.QueuedRun) {
	response := DeployResponse{Targets: make([]string, len(runs)), Runs: make([]DeployRun, len(runs))}
	for i, run := range runs {
		response.Targets[i] = run.Project + "/" + run.Host
		response.Runs[i] = DeployRun{ID: run.ID, Project: run.Project, Host: run.Host, Joined: run.Joined}
	}
	writeJSON(w, http.StatusAccepted, response)
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

type errorBody struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errorBody{Error: msg})
}
