// Package dashboard serves the optional web dashboard, a token-protected view
// over the same service the admin API uses.
package dashboard

import (
	"bytes"
	"context"
	"embed"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"
)

//go:embed templates static
var files embed.FS

var pages = []string{"login", "home"}

type Config struct {
	Port    int
	Token   string
	Version string
	Logger  *slog.Logger
}

type Server struct {
	config     Config
	sessions   *sessions
	templates  map[string]*template.Template
	httpServer *http.Server
	listener   net.Listener
}

// Builds the server and parses every template, so a broken one fails startup.
func New(config Config) (*Server, error) {
	server := &Server{config: config, sessions: newSessions(config.Token), templates: make(map[string]*template.Template)}
	for _, name := range pages {
		parsed, err := template.ParseFS(files, "templates/base.html", "templates/"+name+".html")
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
	private.HandleFunc("GET /{$}", server.home)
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

// Pages redirect a request without a valid session to the login page; other
// requests get 401.
func (server *Server) requireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case server.sessions.valid(r):
			next.ServeHTTP(w, r)
		case r.Method == http.MethodGet || r.Method == http.MethodHead:
			http.Redirect(w, r, "/login", http.StatusSeeOther)
		default:
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}
	})
}

func (server *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	if server.sessions.valid(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	server.render(w, http.StatusOK, "login", pageData{Title: "Log in"})
}

func (server *Server) login(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if !server.sessions.tokenMatches(r.PostFormValue("token")) {
		server.config.Logger.Warn("dashboard login failed", "remote", r.RemoteAddr)
		server.render(w, http.StatusUnauthorized, "login", pageData{Title: "Log in", Error: "Invalid token."})
		return
	}
	cookie := server.sessions.issue()
	cookie.Secure = isHTTPS(r)
	http.SetCookie(w, cookie)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (server *Server) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: isHTTPS(r)})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (server *Server) home(w http.ResponseWriter, _ *http.Request) {
	server.render(w, http.StatusOK, "home", pageData{Title: "Overview", SignedIn: true})
}

type pageData struct {
	Title    string
	Version  string
	SignedIn bool
	Error    string
}

func (server *Server) render(w http.ResponseWriter, status int, name string, data pageData) {
	data.Version = server.config.Version
	var body bytes.Buffer
	if err := server.templates[name].ExecuteTemplate(&body, "base", data); err != nil {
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
		if !strings.HasPrefix(r.URL.Path, "/static/") {
			header.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// Static URLs carry the version, so they can be cached.
func cacheFor(maxAge time.Duration, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", int(maxAge.Seconds())))
		next.ServeHTTP(w, r)
	})
}
