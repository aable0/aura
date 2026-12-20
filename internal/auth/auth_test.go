package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func sessionCookie(t *testing.T, m *Manager) *http.Cookie {
	t.Helper()
	rec := httptest.NewRecorder()
	if err := m.SetSession(rec, httptest.NewRequest("POST", "/login", nil)); err != nil {
		t.Fatal(err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("got %d cookies", len(cookies))
	}
	return cookies[0]
}

func requestWith(c *http.Cookie) *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	if c != nil {
		r.AddCookie(c)
	}
	return r
}

func TestSessionValidation(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	m := New(secret, "pw")
	c := sessionCookie(t, m)

	if !m.Valid(requestWith(c)) {
		t.Error("fresh session should be valid")
	}
	if m.Valid(requestWith(nil)) {
		t.Error("no cookie should be invalid")
	}

	other := New([]byte("another-secret-of-enough-length!"), "pw")
	if other.Valid(requestWith(c)) {
		t.Error("cookie signed with another secret should be invalid")
	}

	payload, sig, _ := strings.Cut(c.Value, ".")
	tampered := *c
	tampered.Value = payload + "x." + sig
	if m.Valid(requestWith(&tampered)) {
		t.Error("tampered payload should be invalid")
	}
	tampered.Value = "garbage"
	if m.Valid(requestWith(&tampered)) {
		t.Error("malformed cookie should be invalid")
	}

	expired := New(secret, "pw")
	expired.ttl = -time.Minute
	if m.Valid(requestWith(sessionCookie(t, expired))) {
		t.Error("expired session should be invalid")
	}
}

func TestCheckPassword(t *testing.T) {
	m := New([]byte("0123456789abcdef"), "correct horse")
	if !m.CheckPassword("correct horse") {
		t.Error("right password rejected")
	}
	for _, pw := range []string{"", "correct", "correct horse ", "Correct horse"} {
		if m.CheckPassword(pw) {
			t.Errorf("wrong password %q accepted", pw)
		}
	}
}

func TestLoginRateLimit(t *testing.T) {
	m := New([]byte("0123456789abcdef"), "pw")
	for i := 0; i < maxFailures; i++ {
		if !m.LoginAllowed() {
			t.Fatalf("blocked after %d failures", i)
		}
		m.RecordFailure()
	}
	if m.LoginAllowed() {
		t.Fatal("should be blocked after maxFailures")
	}
	// Age the failures past the window.
	m.mu.Lock()
	for i := range m.failures {
		m.failures[i] = m.failures[i].Add(-failWindow)
	}
	m.mu.Unlock()
	if !m.LoginAllowed() {
		t.Error("should be allowed again after the window")
	}
}

func TestSecureCookieOnlyOverHTTPS(t *testing.T) {
	m := New([]byte("0123456789abcdef"), "pw")
	for _, c := range []struct {
		proto string
		want  bool
	}{{"", false}, {"http", false}, {"https", true}, {"HTTPS", true}} {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/login", nil)
		if c.proto != "" {
			r.Header.Set("X-Forwarded-Proto", c.proto)
		}
		if err := m.SetSession(rec, r); err != nil {
			t.Fatal(err)
		}
		if got := rec.Result().Cookies()[0].Secure; got != c.want {
			t.Errorf("X-Forwarded-Proto=%q: Secure=%v, want %v", c.proto, got, c.want)
		}
	}
}
