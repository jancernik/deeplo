package dashboard

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/runlog"
	"github.com/jancernik/deeplo/internal/service"
	"github.com/jancernik/deeplo/internal/utils"
)

const runsPageLimit = 100

func (server *Server) overview(w http.ResponseWriter, r *http.Request) {
	status, err := server.config.Operations.Status(r.Context())
	if err != nil {
		server.fail(w, r, "read deploy status", err)
		return
	}
	server.render(w, r, http.StatusOK, "overview", pageData{Title: "Overview", Nav: "overview", Partial: "/?partial=1", Status: status})
}

// Upper bound for pages that wait on hosts, under the server's write timeout.
const hostRequestTimeout = 20 * time.Second

func (server *Server) containers(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), hostRequestTimeout)
	defer cancel()
	hosts := server.config.Operations.Containers(ctx)
	server.render(w, r, http.StatusOK, "containers", pageData{Title: "Containers", Nav: "containers", Containers: hosts})
}

const (
	logsTail     = "200"
	logsMaxBytes = 1 << 20
)

// Shows the end of a project's container logs, of one service when given.
func (server *Server) logs(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	request := service.LogsRequest{Project: query.Get("project"), Host: query.Get("host"), Tail: logsTail}
	if name := query.Get("service"); name != "" {
		request.Services = []string{name}
	}
	data := pageData{Title: "Logs", Nav: "containers", Project: request.Project, Host: request.Host, Service: query.Get("service"), Tail: logsTail}
	if request.Project == "" {
		data.Error = "No project given."
		server.render(w, r, http.StatusBadRequest, "logs", data)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), hostRequestTimeout)
	defer cancel()
	output := &utils.TailBuffer{Limit: logsMaxBytes}
	err := server.config.Operations.Logs(ctx, request, output)
	data.Log = output.String()
	status := http.StatusOK
	if err != nil {
		data.Error = err.Error()
		var requestErr *service.RequestError
		if errors.As(err, &requestErr) {
			status = http.StatusBadRequest
		}
	}
	server.render(w, r, status, "logs", data)
}

func (server *Server) runs(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	project, host := query.Get("project"), query.Get("host")
	runs, err := server.config.Operations.Runs(project, host, runsPageLimit)
	if err != nil {
		server.fail(w, r, "read runs", err)
		return
	}
	status, err := server.config.Operations.Status(r.Context())
	if err != nil {
		server.fail(w, r, "read deploy status", err)
		return
	}
	var projects, hosts []string
	for _, target := range status.Targets {
		projects = append(projects, target.Project)
		hosts = append(hosts, target.Host)
	}
	slices.Sort(projects)
	slices.Sort(hosts)

	partial := url.Values{"partial": {"1"}}
	for _, key := range []string{"project", "host"} {
		if value := query.Get(key); value != "" {
			partial.Set(key, value)
		}
	}
	server.render(w, r, http.StatusOK, "runs", pageData{
		Title: "Runs", Nav: "runs", Partial: "/runs?" + partial.Encode(),
		Runs: runs, Project: project, Host: host, Projects: slices.Compact(projects), Hosts: slices.Compact(hosts),
	})
}

func (server *Server) run(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	run, err := server.config.Operations.Run(id)
	if errors.Is(err, runlog.ErrInvalidRunID) || err == nil && run == nil {
		server.notFound(w, r)
		return
	}
	if err != nil {
		server.fail(w, r, "read run", err)
		return
	}
	data := pageData{Title: "Run " + id, Nav: "runs", Partial: "/runs/" + id + "?partial=1", Run: run, Streaming: !run.Status.Terminal()}
	if !data.Streaming && !r.URL.Query().Has("partial") {
		data.Log, err = server.readLog(id)
		if err != nil {
			server.fail(w, r, "read run log", err)
			return
		}
	}
	server.render(w, r, http.StatusOK, "run", data)
}

// Returns the whole log of a finished run, or "" when none was recorded.
func (server *Server) readLog(id string) (string, error) {
	file, err := server.config.Operations.OpenRunLog(id)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer file.Close() //nolint:errcheck
	data, err := io.ReadAll(file)
	return string(data), err
}

func (server *Server) deploy(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	project, host, pull := r.PostFormValue("project"), r.PostFormValue("host"), r.PostFormValue("pull") == "true"
	if project == "" {
		server.render(w, r, http.StatusBadRequest, "error", pageData{Title: "Deploy failed", Error: "No project given."})
		return
	}
	runs, err := server.config.Operations.Deploy(r.Context(), project, host, pull)
	if err != nil {
		server.render(w, r, http.StatusBadRequest, "error", pageData{Title: "Deploy failed", Error: err.Error()})
		return
	}
	redirectToRuns(w, r, project, runs)
}

func (server *Server) rollback(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	project := r.PostFormValue("project")
	if project == "" {
		server.render(w, r, http.StatusBadRequest, "error", pageData{Title: "Rollback failed", Error: "No project given."})
		return
	}
	runs, err := server.config.Operations.Rollback(r.Context(), project, r.PostFormValue("host"), r.PostFormValue("release"))
	if err != nil {
		server.render(w, r, http.StatusBadRequest, "error", pageData{Title: "Rollback failed", Error: err.Error()})
		return
	}
	redirectToRuns(w, r, project, runs)
}

func redirectToRuns(w http.ResponseWriter, r *http.Request, project string, runs []engine.QueuedRun) {
	if len(runs) == 1 {
		http.Redirect(w, r, "/runs/"+runs[0].ID, http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/runs?"+url.Values{"project": {project}}.Encode(), http.StatusSeeOther)
}

func (server *Server) notFound(w http.ResponseWriter, r *http.Request) {
	server.render(w, r, http.StatusNotFound, "error", pageData{Title: "Not found", Error: "Page not found."})
}

func (server *Server) fail(w http.ResponseWriter, r *http.Request, action string, err error) {
	server.config.Logger.Error("dashboard could not "+action, "err", err)
	server.render(w, r, http.StatusInternalServerError, "error", pageData{Title: "Error", Error: "Could not " + action + ", see the daemon log."})
}
