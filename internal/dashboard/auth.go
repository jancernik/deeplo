package dashboard

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	sessionCookie  = "deeplo_session"
	sessionTTL     = 7 * 24 * time.Hour
	minTokenLength = 32
)

// Reads the login token from path, trimming surrounding whitespace.
func ReadToken(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read dashboard token file: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if len(token) < minTokenLength {
		return "", fmt.Errorf("dashboard token in %s is shorter than %d characters. Generate one with:\n  openssl rand -hex 32 > %s", path, minTokenLength, path)
	}
	return token, nil
}

// Issues and checks stateless session cookies: an expiry signed with a key
// derived from the token, so changing the token ends every session.
type sessions struct {
	tokenHash [sha256.Size]byte
	key       []byte
	now       func() time.Time
}

func newSessions(token string) *sessions {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte("deeplo dashboard session"))
	return &sessions{tokenHash: sha256.Sum256([]byte(token)), key: mac.Sum(nil), now: time.Now}
}

// Compares hashes so the time taken does not depend on the candidate.
func (sessions *sessions) tokenMatches(candidate string) bool {
	hash := sha256.Sum256([]byte(candidate))
	return subtle.ConstantTimeCompare(hash[:], sessions.tokenHash[:]) == 1
}

func (sessions *sessions) issue() *http.Cookie {
	expires := sessions.now().Add(sessionTTL)
	payload := strconv.FormatInt(expires.Unix(), 10)
	return &http.Cookie{
		Name:     sessionCookie,
		Value:    payload + "." + sessions.sign(payload),
		Path:     "/",
		Expires:  expires,
		MaxAge:   int(sessionTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}
}

func (sessions *sessions) valid(r *http.Request) bool {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	payload, signature, ok := strings.Cut(cookie.Value, ".")
	if !ok || !hmac.Equal([]byte(signature), []byte(sessions.sign(payload))) {
		return false
	}
	expires, err := strconv.ParseInt(payload, 10, 64)
	return err == nil && sessions.now().Unix() < expires
}

func (sessions *sessions) sign(payload string) string {
	mac := hmac.New(sha256.New, sessions.key)
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// Proxies terminating TLS report it in X-Forwarded-Proto. Trusting it can only
// add the Secure flag, which is harmless when wrong.
func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}
