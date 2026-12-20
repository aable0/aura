package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"
)

const cookieName = "aura_session"

type Session struct {
	Exp int64 `json:"exp"`
}

type Manager struct {
	secret   []byte
	password string
	ttl      time.Duration

	mu       sync.Mutex
	failures []time.Time // recent failed logins, oldest first
}

func New(secret []byte, password string) *Manager {
	return &Manager{
		secret:   secret,
		password: password,
		ttl:      30 * 24 * time.Hour,
	}
}

// CheckPassword compares fixed-size HMAC digests in constant time, so
// neither the content nor the length of the password leaks through timing.
func (m *Manager) CheckPassword(pw string) bool {
	return hmac.Equal(m.digest(pw), m.digest(m.password))
}

func (m *Manager) digest(s string) []byte {
	mac := hmac.New(sha256.New, m.secret)
	mac.Write([]byte("password:" + s))
	return mac.Sum(nil)
}

// Failed logins are rate limited globally (single-user app; behind a proxy
// every client may share one address): at most maxFailures per failWindow.
const (
	maxFailures = 10
	failWindow  = time.Minute
)

// LoginAllowed reports whether another password attempt may be made now.
func (m *Manager) LoginAllowed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(time.Now())
	return len(m.failures) < maxFailures
}

// RecordFailure notes a failed password attempt.
func (m *Manager) RecordFailure() {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	m.pruneLocked(now)
	m.failures = append(m.failures, now)
}

func (m *Manager) pruneLocked(now time.Time) {
	i := 0
	for i < len(m.failures) && now.Sub(m.failures[i]) >= failWindow {
		i++
	}
	m.failures = m.failures[i:]
}

// isHTTPS reports whether the client reached us over HTTPS, directly or via
// a TLS-terminating proxy. Trusting the header is safe here: it can only
// make the client's own cookie stricter.
func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (m *Manager) SetSession(w http.ResponseWriter, r *http.Request) error {
	s := Session{Exp: time.Now().Add(m.ttl).Unix()}
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	mac := hmac.New(sha256.New, m.secret)
	mac.Write(raw)
	sig := mac.Sum(nil)
	val := base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(sig)
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    val,
		Path:     "/",
		HttpOnly: true,
		Secure:   isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(m.ttl.Seconds()),
	})
	return nil
}

func (m *Manager) ClearSession(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		MaxAge:   -1,
	})
}

func (m *Manager) Valid(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		return false
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 2 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, m.secret)
	mac.Write(raw)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return false
	}
	var s Session
	if err := json.Unmarshal(raw, &s); err != nil {
		return false
	}
	return time.Now().Unix() < s.Exp
}

func (m *Manager) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m.Valid(r) {
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/ws/") {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, "/login", http.StatusFound)
	})
}
