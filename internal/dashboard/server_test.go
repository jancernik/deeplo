package dashboard

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func newTestServer(t *testing.T) *Server {
	t.Helper()
	return newFixture(t).server
}

func serve(t *testing.T, server *Server, method, target string, body url.Values, configure func(*http.Request)) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = strings.NewReader(body.Encode())
	}
	r := httptest.NewRequest(method, target, reader)
	if body != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if configure != nil {
		configure(r)
	}
	recorder := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(recorder, r)
	return recorder.Result()
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func sessionFrom(t *testing.T, resp *http.Response) *http.Cookie {
	t.Helper()
	for _, cookie := range resp.Cookies() {
		if cookie.Name == sessionCookie {
			return cookie
		}
	}
	t.Fatalf("no session cookie in %v", resp.Header["Set-Cookie"])
	return nil
}

func withCookie(cookie *http.Cookie) func(*http.Request) {
	return func(r *http.Request) { r.AddCookie(cookie) }
}

func TestLogin(t *testing.T) {
	server := newTestServer(t)

	resp := serve(t, server, http.MethodGet, "/login", nil, nil)
	if body := readBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(body, `name="token"`) || strings.Contains(body, `action="/logout"`) {
		t.Fatalf("login page: %d\n%s", resp.StatusCode, body)
	}

	resp = serve(t, server, http.MethodPost, "/login", url.Values{"token": {"wrong"}}, nil)
	if body := readBody(t, resp); resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "Invalid token.") || len(resp.Cookies()) != 0 {
		t.Errorf("wrong token: %d cookies=%v\n%s", resp.StatusCode, resp.Cookies(), body)
	}
	resp = serve(t, server, http.MethodPost, "/login", url.Values{"token": {testToken}, "pad": {strings.Repeat("x", 4096)}}, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("oversized login: %d", resp.StatusCode)
	}

	resp = serve(t, server, http.MethodPost, "/login", url.Values{"token": {testToken}}, nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Fatalf("login: %d to %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	cookie := sessionFrom(t, resp)
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Secure || cookie.MaxAge != int(testTTL.Seconds()) {
		t.Errorf("cookie over plain HTTP = %+v", cookie)
	}

	resp = serve(t, server, http.MethodGet, "/", nil, withCookie(cookie))
	if body := readBody(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(body, "<h1>Overview</h1>") || !strings.Contains(body, `action="/logout"`) {
		t.Errorf("home: %d\n%s", resp.StatusCode, body)
	}
	resp = serve(t, server, http.MethodGet, "/login", nil, withCookie(cookie))
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Errorf("login page while signed in: %d", resp.StatusCode)
	}
	if resp = serve(t, server, http.MethodGet, "/nope", nil, withCookie(cookie)); resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown page: %d", resp.StatusCode)
	}
}

func TestSecureCookiesBehindHTTPSProxy(t *testing.T) {
	server := newTestServer(t)
	for _, proto := range []string{"https", "HTTPS"} {
		behindProxy := func(r *http.Request) { r.Header.Set("X-Forwarded-Proto", proto) }
		for _, target := range []string{"/login", "/logout"} {
			resp := serve(t, server, http.MethodPost, target, url.Values{"token": {testToken}}, behindProxy)
			if !sessionFrom(t, resp).Secure {
				t.Errorf("%s with X-Forwarded-Proto %s: cookie not Secure", target, proto)
			}
		}
	}
}

func TestLogout(t *testing.T) {
	resp := serve(t, newTestServer(t), http.MethodPost, "/logout", nil, nil)
	cookie := sessionFrom(t, resp)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" || cookie.MaxAge >= 0 || cookie.Secure {
		t.Errorf("logout: %d %v", resp.StatusCode, resp.Header["Set-Cookie"])
	}
}

func TestRequireSession(t *testing.T) {
	server := newTestServer(t)
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		if resp := serve(t, server, method, "/", nil, nil); resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login?next=%2F" {
			t.Errorf("%s without a session: %d", method, resp.StatusCode)
		}
	}
	if resp := serve(t, server, http.MethodPost, "/deploy", url.Values{}, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("POST without a session: %d", resp.StatusCode)
	}
}

func TestCrossOriginPostsAreRejected(t *testing.T) {
	server := newTestServer(t)
	for _, target := range []string{"/login", "/logout"} {
		resp := serve(t, server, http.MethodPost, target, url.Values{"token": {testToken}}, func(r *http.Request) {
			r.Header.Set("Origin", "https://evil.example")
			r.Header.Set("Sec-Fetch-Site", "cross-site")
		})
		if resp.StatusCode != http.StatusForbidden || len(resp.Cookies()) != 0 {
			t.Errorf("cross-origin POST %s: %d", target, resp.StatusCode)
		}
	}
}

func TestSecurityHeadersAndStatic(t *testing.T) {
	server := newTestServer(t)
	page := serve(t, server, http.MethodGet, "/login", nil, nil)
	for header, want := range map[string]string{
		"Content-Security-Policy": "default-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'",
		"X-Content-Type-Options":  "nosniff",
		"Referrer-Policy":         "same-origin",
		"Cache-Control":           "no-store",
	} {
		if got := page.Header.Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	if body := readBody(t, page); !strings.Contains(body, `href="/static/style.css?v=1.2.3"`) {
		t.Errorf("stylesheet link missing the version:\n%s", body)
	}

	css := serve(t, server, http.MethodGet, "/static/style.css", nil, nil)
	if css.StatusCode != http.StatusOK || !strings.HasPrefix(css.Header.Get("Content-Type"), "text/css") || css.Header.Get("Cache-Control") != "public, max-age=86400" {
		t.Errorf("stylesheet: %d %q %q", css.StatusCode, css.Header.Get("Content-Type"), css.Header.Get("Cache-Control"))
	}
}

// Shutdown ends open event streams instead of waiting for them.
func TestStartAndShutdown(t *testing.T) {
	fixture := newFixture(t)
	server := fixture.server
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	address := "http://" + server.listener.Addr().String()
	// A pooling client may dial a spare connection, which Shutdown waits on.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Get(address + "/login")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("login page over the network: %d", resp.StatusCode)
	}
	request, _ := http.NewRequest(http.MethodGet, address+"/events", nil)
	request.AddCookie(fixture.cookie)
	stream, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close() //nolint:errcheck

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := http.Get(address + "/login"); err == nil {
		t.Error("still serving after Shutdown")
	}
}

func TestUpdateNotice(t *testing.T) {
	fixture := newFixture(t)
	available := ""
	fixture.server.config.UpdateAvailable = func() string { return available }
	if _, body := fixture.get(t, "/"); strings.Contains(body, "<footer>") {
		t.Errorf("without an update:\n%s", body)
	}
	available = "9.9.9"
	if _, body := fixture.get(t, "/"); !strings.Contains(body, `<a href="https://github.com/jancernik/deeplo/releases/tag/v9.9.9">deeplo 9.9.9 is available</a>`) {
		t.Errorf("with an update:\n%s", body)
	}
	if body := readBody(t, serve(t, fixture.server, http.MethodGet, "/login", nil, nil)); strings.Contains(body, "9.9.9") {
		t.Error("the login page should not show versions")
	}
}
