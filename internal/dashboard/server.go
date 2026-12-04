// Package dashboard serves the optional web dashboard, a token-protected view
// over the same service the admin API uses.
package dashboard

import (
	"bytes"
	"context"
	"embed"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/jancernik/deeplo/internal/compose"
	"github.com/jancernik/deeplo/internal/engine"
	"github.com/jancernik/deeplo/internal/events"
	"github.com/jancernik/deeplo/internal/httpstream"
	"github.com/jancernik/deeplo/internal/service"
	"github.com/jancernik/deeplo/internal/state"
	"github.com/jancernik/deeplo/internal/utils"
)

//go:embed templates static
var files embed.FS

var pages = []string{"login", "overview", "containers", "logs", "runs", "run", "error"}

// The operations the dashboard uses, implemented by *service.Service.
type Operations interface {
	Status(ctx context.Context) (*service.Status, error)
	Runs(project, host string, limit int) ([]*state.Deployment, error)
	Run(id string) (*state.Deployment, error)
	OpenRunLog(id string) (io.ReadCloser, error)
	FollowRunLog(ctx context.Context, id string, w io.Writer) (*state.Deployment, error)
	Subscribe(buffer int) *events.Subscription
	Deploy(ctx context.Context, project, host string, pull bool) ([]engine.QueuedRun, error)
	Containers(ctx context.Context) []service.HostContainers
	Logs(ctx context.Context, request service.LogsRequest, w io.Writer) error
}

type Config struct {
	Port       int
	Token      string
	SessionTTL time.Duration
	Version    string
	Operations Operations
	Logger     *slog.Logger
}

type Server struct {
	config     Config
	sessions   *sessions
	templates  map[string]*template.Template
	streams    *httpstream.Streams
	httpServer *http.Server
	listener   net.Listener
}

var templateFuncs = template.FuncMap{
	"ago":            func(when time.Time) string { return utils.RelativeTime(when, time.Now()) },
	"short":          shortSha,
	"stamp":          func(when time.Time) string { return when.UTC().Format("2006-01-02 15:04:05 UTC") },
	"containerBadge": containerBadge,
	"lastRun": func(target service.TargetStatus) *state.Deployment {
		if len(target.Active) > 0 {
			return target.Active[len(target.Active)-1]
		}
		return target.Latest
	},
}

// Builds the server and parses every template, so a broken one fails startup.
func New(config Config) (*Server, error) {
	server := &Server{
		config:    config,
		sessions:  newSessions(config.Token, config.SessionTTL),
		templates: make(map[string]*template.Template),
		streams:   httpstream.New(),
	}
	for _, name := range pages {
		parsed, err := template.New(name).Funcs(templateFuncs).ParseFS(files, "templates/base.html", "templates/"+name+".html")
		if err != nil {
			return nil, fmt.Errorf("parse %s template: %w", name, err)
		}
		server.templates[name] = parsed
	}
	server.httpServer = &http.Server{
		Handler:           server.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	server.httpServer.RegisterOnShutdown(server.streams.CloseAll)
	return server, nil
}

func (server *Server) routes() http.Handler {
	static, _ := fs.Sub(files, "static")
	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.StripPrefix("/static/", cacheFor(24*time.Hour, http.FileServerFS(static))))
	mux.HandleFunc("GET /login", server.loginPage)
	mux.HandleFunc("POST /login", server.login)
	mux.HandleFunc("POST /logout", server.logout)

	private := http.NewServeMux()
	private.HandleFunc("GET /{$}", server.overview)
	private.HandleFunc("GET /containers", server.containers)
	private.HandleFunc("GET /logs", server.logs)
	private.HandleFunc("GET /runs", server.runs)
	private.HandleFunc("GET /runs/{id}", server.run)
	private.HandleFunc("GET /runs/{id}/log/stream", server.logStream)
	private.HandleFunc("GET /events", server.events)
	private.HandleFunc("POST /deploy", server.deploy)
	private.HandleFunc("/", server.notFound)
	mux.Handle("/", server.requireSession(private))

	return securityHeaders(http.NewCrossOriginProtection().Handler(mux))
}

func (server *Server) Start() error {
	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", server.config.Port))
	if err != nil {
		return fmt.Errorf("listen on port %d: %w", server.config.Port, err)
	}
	server.listener = listener
	go func() {
		if err := server.httpServer.Serve(listener); err != nil && err != http.ErrServerClosed {
			server.config.Logger.Error("dashboard server error", "err", err)
		}
	}()
	server.config.Logger.Info("dashboard listening", "addr", listener.Addr().String())
	return nil
}

func (server *Server) Shutdown(ctx context.Context) error {
	return server.httpServer.Shutdown(ctx)
}

// Pages redirect a request without a valid session to the login page. Live
// updates and actions get 401, so scripts never swap in the login page.
func (server *Server) requireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case server.sessions.valid(r):
			next.ServeHTTP(w, r)
		case (r.Method == http.MethodGet || r.Method == http.MethodHead) && !isLiveRequest(r):
			http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		default:
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}
	})
}

func isLiveRequest(r *http.Request) bool {
	return r.URL.Query().Has("partial") || strings.Contains(r.Header.Get("Accept"), "text/event-stream")
}

func (server *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	next := r.URL.Query().Get("next")
	if server.sessions.valid(r) {
		http.Redirect(w, r, safeNext(next), http.StatusSeeOther)
		return
	}
	server.render(w, r, http.StatusOK, "login", pageData{Title: "Log in", Next: next})
}

func (server *Server) login(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	next := r.PostFormValue("next")
	if !server.sessions.tokenMatches(r.PostFormValue("token")) {
		server.config.Logger.Warn("dashboard login failed", "remote", r.RemoteAddr)
		server.render(w, r, http.StatusUnauthorized, "login", pageData{Title: "Log in", Next: next, Error: "Invalid token."})
		return
	}
	cookie := server.sessions.issue()
	cookie.Secure = isHTTPS(r)
	http.SetCookie(w, cookie)
	http.Redirect(w, r, safeNext(next), http.StatusSeeOther)
}

func (server *Server) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: isHTTPS(r)})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// Accepts only a local path, so the login form cannot redirect off the site.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.ContainsRune(next, '\\') || strings.ContainsFunc(next, unicode.IsControl) {
		return "/"
	}
	return next
}

type pageData struct {
	Title    string
	Version  string
	SignedIn bool
	Nav      string
	Error    string
	Next     string
	// URL of the page's live region.
	Partial string

	Status *service.Status

	Containers []service.HostContainers
	Service    string
	Tail       string

	Runs     []*state.Deployment
	Project  string
	Host     string
	Projects []string
	Hosts    []string

	Run       *state.Deployment
	Log       string
	Streaming bool
}

// Renders the page, or only its live region when the request asks for it and
// the page has one.
func (server *Server) render(w http.ResponseWriter, r *http.Request, status int, name string, data pageData) {
	data.Version = server.config.Version
	data.SignedIn = server.sessions.valid(r)
	entry := "base"
	if r.URL.Query().Has("partial") && server.templates[name].Lookup("live") != nil {
		entry = "live"
	}
	var body bytes.Buffer
	if err := server.templates[name].ExecuteTemplate(&body, entry, data); err != nil {
		server.config.Logger.Error("render dashboard page", "page", name, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = body.WriteTo(w)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Referrer-Policy", "same-origin")
		header.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// Static URLs carry the version, so they can be cached. Replaces the no-store
// set by securityHeaders.
func cacheFor(maxAge time.Duration, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", int(maxAge.Seconds())))
		next.ServeHTTP(w, r)
	})
}

// Returns the badge label and style of a container.
func containerBadge(container compose.ServiceStatus) struct{ Label, Class string } {
	label := container.State
	if strings.EqualFold(container.Health, "unhealthy") {
		label = "unhealthy"
	}
	switch {
	case container.Problem() != "":
		return struct{ Label, Class string }{label, "failed"}
	case strings.EqualFold(container.State, "running"):
		return struct{ Label, Class string }{label, "success"}
	default:
		return struct{ Label, Class string }{label, "skipped"}
	}
}

func shortSha(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
