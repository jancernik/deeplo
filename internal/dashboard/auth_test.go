package dashboard

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	testToken = "0123456789abcdef0123456789abcdef"
	testTTL   = 30 * 24 * time.Hour
)

func TestReadToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token")
	if err := os.WriteFile(path, []byte("  "+testToken+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if token, err := ReadToken(path); err != nil || token != testToken {
		t.Errorf("token=%q err=%v", token, err)
	}

	if err := os.WriteFile(path, []byte(testToken[:31]+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadToken(path); err == nil || !strings.Contains(err.Error(), "openssl rand -hex 32 > "+path) {
		t.Errorf("short token: %v", err)
	}
	if _, err := ReadToken(filepath.Join(dir, "missing")); err == nil {
		t.Error("expected an error for a missing file")
	}
}

func TestSessions_TokenMatches(t *testing.T) {
	sessions := newSessions(testToken, testTTL)
	for candidate, want := range map[string]bool{
		testToken:       true,
		testToken + "x": false,
		testToken[:31]:  false,
		"":              false,
	} {
		if sessions.tokenMatches(candidate) != want {
			t.Errorf("tokenMatches(%q) = %v", candidate, !want)
		}
	}
}

func requestWith(cookie *http.Cookie) *http.Request {
	r, _ := http.NewRequest(http.MethodGet, "/", nil)
	if cookie != nil {
		r.AddCookie(cookie)
	}
	return r
}

func TestSessions_Cookie(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	sessions := newSessions(testToken, testTTL)
	sessions.now = func() time.Time { return now }
	cookie := sessions.issue()
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.MaxAge != int(testTTL.Seconds()) {
		t.Errorf("cookie = %+v", cookie)
	}
	if !sessions.valid(requestWith(cookie)) {
		t.Fatal("fresh session rejected")
	}

	payload, signature, _ := strings.Cut(cookie.Value, ".")
	for name, value := range map[string]string{
		"extended expiry":  "9999999999." + signature,
		"forged signature": payload + "." + strings.Repeat("A", len(signature)),
		"no signature":     payload,
		"garbage":          "x.y",
	} {
		if sessions.valid(requestWith(&http.Cookie{Name: sessionCookie, Value: value})) {
			t.Errorf("%s accepted", name)
		}
	}
	if sessions.valid(requestWith(nil)) {
		t.Error("missing cookie accepted")
	}

	now = now.Add(testTTL - time.Second)
	if !sessions.valid(requestWith(cookie)) {
		t.Fatal("session rejected before it expired")
	}
	now = now.Add(time.Second)
	if sessions.valid(requestWith(cookie)) {
		t.Error("expired session accepted")
	}
}

func TestSessions_NewTokenEndsSessions(t *testing.T) {
	cookie := newSessions(testToken, testTTL).issue()
	if newSessions(strings.Repeat("z", 32), testTTL).valid(requestWith(cookie)) {
		t.Error("a session outlived a token change")
	}
}
