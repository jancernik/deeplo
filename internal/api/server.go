package api

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"time"

	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/events"
	"github.com/jancernik/deeplo/internal/httpstream"
	"github.com/jancernik/deeplo/internal/service"
	"github.com/jancernik/deeplo/internal/state"
)

// The operations the admin API exposes, implemented by *service.Service.
type Operations interface {
	LatestDeployments() ([]*state.Deployment, error)
	Status(ctx context.Context) (*service.Status, error)
	Runs(project, host string, limit int) ([]*state.Deployment, error)
	OpenRunLog(id string) (io.ReadCloser, error)
	FollowRunLog(ctx context.Context, id string, w io.Writer) (*state.Deployment, error)
	Subscribe(buffer int) *events.Subscription
	Containers(ctx context.Context) []service.HostContainers
	Probe(ctx context.Context) []service.HostProbe
	Reload(ctx context.Context) error
	Deploy(ctx context.Context, project, host string, pull bool) ([]engine.QueuedRun, error)
	Rollback(ctx context.Context, project, host, releaseID string) ([]engine.QueuedRun, error)
	Releases(project, host string) ([]service.HostReleases, error)
	Logs(ctx context.Context, request service.LogsRequest, w io.Writer) error
}

type Config struct {
	SocketPath string
	// Group given access to the socket. Empty keeps the default ownership.
	AdminGroup string
	StartedAt  time.Time
	Version    string
	// Returns a version newer than Version, or "". Optional.
	UpdateAvailable func() string
	Operations      Operations
	Logger          *slog.Logger
}

type Server struct {
	config     Config
	httpServer *http.Server
	listener   net.Listener

	streams *httpstream.Streams
}

// Wires up the admin API server. Call Start to begin accepting connections.
func New(serverConfig Config) *Server {
	server := &Server{config: serverConfig, streams: httpstream.New()}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", server.handleHealth)
	mux.HandleFunc("GET /api/v1/deployments", server.handleDeployments)
	mux.HandleFunc("GET /api/v1/status", server.handleStatus)
	mux.HandleFunc("GET /api/v1/runs", server.handleRuns)
	mux.HandleFunc("GET /api/v1/runs/{id}/log", server.handleRunLog)
	mux.HandleFunc("GET /api/v1/events", server.handleEvents)
	mux.HandleFunc("POST /api/v1/refresh", server.handleRefresh)
	mux.HandleFunc("POST /api/v1/probe", server.handleProbe)
	mux.HandleFunc("POST /api/v1/reload", server.handleReload)
	mux.HandleFunc("POST /api/v1/deploy", server.handleDeploy)
	mux.HandleFunc("POST /api/v1/rollback", server.handleRollback)
	mux.HandleFunc("GET /api/v1/releases", server.handleReleases)
	mux.HandleFunc("GET /api/v1/logs", server.handleLogs)

	server.httpServer = &http.Server{
		Handler:      mux,
		ReadTimeout:  60 * time.Second,
		WriteTimeout: 60 * time.Second,
	}
	server.httpServer.RegisterOnShutdown(server.streams.CloseAll)
	return server
}

// Opens the Unix socket and begins serving in a background goroutine.
func (server *Server) Start() error {
	_ = os.Remove(server.config.SocketPath)

	if err := os.MkdirAll(filepath.Dir(server.config.SocketPath), 0750); err != nil {
		return fmt.Errorf("create socket dir: %w", err)
	}

	listener, err := net.Listen("unix", server.config.SocketPath)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", server.config.SocketPath, err)
	}
	if err := os.Chmod(server.config.SocketPath, 0660); err != nil {
		_ = listener.Close()
		return fmt.Errorf("chmod socket: %w", err)
	}

	// Optionally hand the socket (and its directory) to an operator group so a
	// non-root operator can reach it without joining the daemon's own group.
	if group := server.config.AdminGroup; group != "" {
		if err := chownToGroup(server.config.SocketPath, group); err != nil {
			server.config.Logger.Warn("could not set admin socket group", "group", group, "err", err)
		}
	}

	server.listener = listener
	go func() {
		if err := server.httpServer.Serve(listener); err != nil && err != http.ErrServerClosed {
			server.config.Logger.Error("admin server error", "err", err)
		}
	}()
	server.config.Logger.Info("admin socket listening", "path", server.config.SocketPath)
	return nil
}

func chownToGroup(socketPath, groupName string) error {
	group, err := user.LookupGroup(groupName)
	if err != nil {
		return fmt.Errorf("lookup group %q: %w", groupName, err)
	}
	gid, err := strconv.Atoi(group.Gid)
	if err != nil {
		return fmt.Errorf("parse gid %q: %w", group.Gid, err)
	}
	if err := os.Chown(socketPath, -1, gid); err != nil {
		return fmt.Errorf("chown socket: %w", err)
	}
	if err := os.Chown(filepath.Dir(socketPath), -1, gid); err != nil {
		return fmt.Errorf("chown socket dir: %w", err)
	}
	return nil
}

// Gracefully stops the server and removes the socket file.
func (server *Server) Shutdown(ctx context.Context) error {
	err := server.httpServer.Shutdown(ctx)
	_ = os.Remove(server.config.SocketPath)
	return err
}
