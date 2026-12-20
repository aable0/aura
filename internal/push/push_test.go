package push

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/hkdf"
)

// device is a fake browser: its key pair and auth secret, for decrypting.
type device struct {
	priv *ecdh.PrivateKey
	auth []byte
}

func newDevice(t *testing.T) *device {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	return &device{priv: priv, auth: auth}
}

func (d *device) sub(endpoint string) Subscription {
	return Subscription{
		Endpoint: endpoint,
		Keys: Keys{
			P256dh: base64.RawURLEncoding.EncodeToString(d.priv.PublicKey().Bytes()),
			Auth:   base64.RawURLEncoding.EncodeToString(d.auth),
		},
		Origin: "https://aura.example",
	}
}

// decrypt undoes RFC 8291 (aes128gcm, single record) the way a browser does.
func (d *device) decrypt(t *testing.T, body []byte) []byte {
	t.Helper()
	salt := body[:16]
	idLen := int(body[20])
	asPub := body[21 : 21+idLen]
	ct := body[21+idLen:]

	serverKey, err := ecdh.P256().NewPublicKey(asPub)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := d.priv.ECDH(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	info := append([]byte("WebPush: info\x00"), d.priv.PublicKey().Bytes()...)
	info = append(info, asPub...)
	ikm := make([]byte, 32)
	_, _ = io.ReadFull(hkdf.New(sha256.New, secret, d.auth, info), ikm)

	cek := make([]byte, 16)
	_, _ = io.ReadFull(hkdf.New(sha256.New, ikm, salt, []byte("Content-Encoding: aes128gcm\x00")), cek)
	nonce := make([]byte, 12)
	_, _ = io.ReadFull(hkdf.New(sha256.New, ikm, salt, []byte("Content-Encoding: nonce\x00")), nonce)

	block, _ := aes.NewCipher(cek)
	gcm, _ := cipher.NewGCM(block)
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	// Strip padding: the last non-zero byte is the delimiter (2).
	i := len(plain) - 1
	for i >= 0 && plain[i] == 0 {
		i--
	}
	if i < 0 || plain[i] != 2 {
		t.Fatalf("bad padding delimiter")
	}
	return plain[:i]
}

type received struct {
	headers http.Header
	body    []byte
}

func pushServer(t *testing.T, status int) (*httptest.Server, func() []received) {
	t.Helper()
	var mu sync.Mutex
	var got []received
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, received{headers: r.Header.Clone(), body: b})
		mu.Unlock()
		w.WriteHeader(status)
		if status >= 400 {
			_, _ = io.WriteString(w, `{"reason":"BadJwtToken"}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []received {
		mu.Lock()
		defer mu.Unlock()
		return append([]received(nil), got...)
	}
}

func open(t *testing.T, dir, subject string, srv *httptest.Server) *Service {
	t.Helper()
	s, err := Open(filepath.Join(dir, "push.json"), subject)
	if err != nil {
		t.Fatal(err)
	}
	if srv != nil {
		s.client = srv.Client()
	}
	return s
}

func jwtClaims(t *testing.T, authz string) map[string]any {
	t.Helper()
	tok := strings.TrimPrefix(strings.SplitN(authz, ",", 2)[0], "vapid t=")
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("bad jwt in %q", authz)
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	if err := json.Unmarshal(b, &claims); err != nil {
		t.Fatal(err)
	}
	return claims
}

func TestKeysPersist(t *testing.T) {
	dir := t.TempDir()
	a := open(t, dir, "", nil)
	if a.PublicKey() == "" {
		t.Fatal("no public key")
	}
	fi, err := os.Stat(filepath.Join(dir, "push.json"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("push.json mode %v, want 0600", fi.Mode().Perm())
	}
	b := open(t, dir, "", nil)
	if a.PublicKey() != b.PublicKey() {
		t.Error("key pair changed on reopen")
	}
}

func TestSubscribeValidates(t *testing.T) {
	s := open(t, t.TempDir(), "", nil)
	d := newDevice(t)

	bad := d.sub("http://push.example/x")
	if err := s.Subscribe(bad); err == nil {
		t.Error("accepted an http endpoint")
	}
	bad = d.sub("https://push.example/x")
	bad.Keys.Auth = "short"
	if err := s.Subscribe(bad); err == nil {
		t.Error("accepted a bad auth secret")
	}
	bad = d.sub("https://push.example/x")
	bad.Origin = "http://aura.example"
	if err := s.Subscribe(bad); err == nil {
		t.Error("accepted an http origin")
	}

	ok := d.sub("https://push.example/x")
	if err := s.Subscribe(ok); err != nil {
		t.Fatal(err)
	}
	if err := s.Subscribe(ok); err != nil { // same endpoint again: replaced
		t.Fatal(err)
	}
	if n := s.Count(); n != 1 {
		t.Errorf("count %d after resubscribing, want 1", n)
	}
}

func TestSendDelivers(t *testing.T) {
	srv, got := pushServer(t, http.StatusCreated)
	dir := t.TempDir()
	s := open(t, dir, "", srv)
	d := newDevice(t)
	if err := s.Subscribe(d.sub(srv.URL + "/push/1")); err != nil {
		t.Fatal(err)
	}

	sent, err := s.Send(context.Background(), Message{Title: "Aura: done", Body: "Album ş", Tag: "job-7", URL: "/", Urgent: true})
	if err != nil || sent != 1 {
		t.Fatalf("sent=%d err=%v", sent, err)
	}
	reqs := got()
	if len(reqs) != 1 {
		t.Fatalf("%d requests", len(reqs))
	}
	h := reqs[0].headers
	if h.Get("Content-Encoding") != "aes128gcm" {
		t.Errorf("Content-Encoding %q", h.Get("Content-Encoding"))
	}
	if h.Get("TTL") == "" || h.Get("TTL") == "0" {
		t.Errorf("TTL %q, want a positive value", h.Get("TTL"))
	}
	if h.Get("Urgency") != "high" {
		t.Errorf("Urgency %q, want high", h.Get("Urgency"))
	}
	if len(reqs[0].body) > 4096 {
		t.Errorf("body %d bytes, over the 4 KiB push limit", len(reqs[0].body))
	}
	if rs := binary.BigEndian.Uint32(reqs[0].body[16:20]); rs != recordSize {
		t.Errorf("record size %d", rs)
	}
	if sub := jwtClaims(t, h.Get("Authorization"))["sub"]; sub != "https://aura.example" {
		t.Errorf("vapid sub %v, want the origin", sub)
	}

	var msg Message
	if err := json.Unmarshal(d.decrypt(t, reqs[0].body), &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Title != "Aura: done" || msg.Body != "Album ş" || msg.Tag != "job-7" || msg.URL != "/" {
		t.Errorf("payload %+v", msg)
	}
}

func TestSubjectOverride(t *testing.T) {
	srv, got := pushServer(t, http.StatusCreated)
	s := open(t, t.TempDir(), "mailto:me@example.com", srv)
	if err := s.Subscribe(newDevice(t).sub(srv.URL + "/p")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Send(context.Background(), Message{Title: "x"}); err != nil {
		t.Fatal(err)
	}
	if sub := jwtClaims(t, got()[0].headers.Get("Authorization"))["sub"]; sub != "mailto:me@example.com" {
		t.Errorf("vapid sub %v", sub)
	}
}

func TestSendDropsGoneSubscriptions(t *testing.T) {
	srv, _ := pushServer(t, http.StatusGone)
	dir := t.TempDir()
	s := open(t, dir, "", srv)
	if err := s.Subscribe(newDevice(t).sub(srv.URL + "/gone")); err != nil {
		t.Fatal(err)
	}
	sent, err := s.Send(context.Background(), Message{Title: "x"})
	if sent != 0 || err != nil {
		t.Fatalf("sent=%d err=%v", sent, err)
	}
	if n := s.Count(); n != 0 {
		t.Errorf("count %d after 410, want 0", n)
	}
	if n := open(t, dir, "", nil).Count(); n != 0 {
		t.Errorf("removal not persisted: %d on reopen", n)
	}
}

func TestSendReportsErrors(t *testing.T) {
	srv, _ := pushServer(t, http.StatusForbidden)
	s := open(t, t.TempDir(), "", srv)
	if err := s.Subscribe(newDevice(t).sub(srv.URL + "/x")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Send(context.Background(), Message{Title: "x"}); err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "BadJwtToken") {
		t.Errorf("err %v, want the 403 and its reason", err)
	}
	if s.Count() != 1 {
		t.Error("dropped a subscription on a non-gone error")
	}
}

func TestTruncateKeepsUTF8(t *testing.T) {
	s := truncate(strings.Repeat("ş", 10), 5) // ş is 2 bytes
	if !strings.HasSuffix(s, "…") || strings.ContainsRune(s, '�') {
		t.Errorf("truncate gave %q", s)
	}
	if got := strings.TrimSuffix(s, "…"); got != "şş" {
		t.Errorf("truncate kept %q", got)
	}
}
