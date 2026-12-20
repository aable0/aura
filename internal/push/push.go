// Package push sends Web Push notifications (RFC 8030/8291, VAPID) to the
// browsers that subscribed from the UI, e.g. the home-screen app on iOS.
//
// The VAPID key pair and the subscriptions live in one small JSON file in the
// data dir. The keys must survive restarts: a new key pair invalidates every
// existing subscription.
package push

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	webpush "github.com/SherClockHolmes/webpush-go"
)

const (
	// maxSubscriptions caps stored devices; the oldest is dropped beyond it.
	maxSubscriptions = 20
	// ttl is how long the push service keeps a message for an offline device.
	ttl = 12 * 60 * 60
	// recordSize pads payloads to a fixed size well under the 4 KiB limit
	// push services enforce on the whole encrypted body.
	recordSize = 2048
	// maxBody leaves room for JSON escaping (up to 6x for control chars).
	maxBody = 300
)

// Subscription is a browser PushSubscription (its toJSON() shape) plus the
// origin it was created from, which serves as the VAPID subject by default.
type Subscription struct {
	Endpoint string    `json:"endpoint"`
	Keys     Keys      `json:"keys"`
	Origin   string    `json:"origin,omitempty"`
	Created  time.Time `json:"created"`
}

type Keys struct {
	P256dh string `json:"p256dh"`
	Auth   string `json:"auth"`
}

// Message is what the service worker turns into a notification.
type Message struct {
	Title  string `json:"title"`
	Body   string `json:"body"`
	Tag    string `json:"tag,omitempty"`
	URL    string `json:"url,omitempty"`
	Urgent bool   `json:"-"`
}

type state struct {
	PublicKey     string         `json:"vapid_public_key"`
	PrivateKey    string         `json:"vapid_private_key"`
	Subscriptions []Subscription `json:"subscriptions"`
}

type Service struct {
	path    string
	subject string
	client  *http.Client

	mu sync.Mutex
	st state
}

// Open loads the key pair and subscriptions from path, generating and saving
// a new key pair if the file does not exist yet. subject overrides the VAPID
// "sub" claim (a mailto: address or https URL); blank uses each
// subscription's origin.
func Open(path, subject string) (*Service, error) {
	s := &Service{
		path:    path,
		subject: strings.TrimSpace(subject),
		client:  &http.Client{Timeout: 15 * time.Second},
	}
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(b, &s.st); err != nil {
			return nil, fmt.Errorf("push: read %s: %w", path, err)
		}
	case errors.Is(err, os.ErrNotExist):
	default:
		return nil, err
	}
	if s.st.PublicKey == "" || s.st.PrivateKey == "" {
		priv, pub, err := webpush.GenerateVAPIDKeys()
		if err != nil {
			return nil, err
		}
		s.st = state{PublicKey: pub, PrivateKey: priv}
		if err := s.persistLocked(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// PublicKey is the VAPID application server key the browser subscribes with.
func (s *Service) PublicKey() string {
	return s.st.PublicKey
}

// Count reports how many devices are subscribed.
func (s *Service) Count() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.st.Subscriptions)
}

// Subscribe stores sub, replacing an existing one with the same endpoint.
func (s *Service) Subscribe(sub Subscription) error {
	if err := validate(sub); err != nil {
		return err
	}
	sub.Created = time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	subs := s.st.Subscriptions[:0:0]
	for _, old := range s.st.Subscriptions {
		if old.Endpoint != sub.Endpoint {
			subs = append(subs, old)
		}
	}
	subs = append(subs, sub)
	if len(subs) > maxSubscriptions {
		subs = subs[len(subs)-maxSubscriptions:]
	}
	s.st.Subscriptions = subs
	return s.persistLocked()
}

// Unsubscribe forgets the subscription with this endpoint, if any.
func (s *Service) Unsubscribe(endpoint string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.removeLocked(endpoint) {
		return nil
	}
	return s.persistLocked()
}

// Send pushes msg to every subscription. Subscriptions the push service
// reports as gone (404/410) are removed. It returns how many were delivered
// and the errors of the rest.
func (s *Service) Send(ctx context.Context, msg Message) (int, error) {
	if s == nil {
		return 0, nil
	}
	if len(msg.Body) > maxBody {
		msg.Body = truncate(msg.Body, maxBody)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(msg); err != nil {
		return 0, err
	}
	payload := bytes.TrimSpace(buf.Bytes())

	s.mu.Lock()
	subs := append([]Subscription(nil), s.st.Subscriptions...)
	pub, priv := s.st.PublicKey, s.st.PrivateKey
	s.mu.Unlock()

	urgency := webpush.UrgencyNormal
	if msg.Urgent {
		urgency = webpush.UrgencyHigh
	}
	var (
		sent int
		errs []error
		gone []string
	)
	for _, sub := range subs {
		resp, err := webpush.SendNotificationWithContext(ctx, payload, &webpush.Subscription{
			Endpoint: sub.Endpoint,
			Keys:     webpush.Keys{P256dh: sub.Keys.P256dh, Auth: sub.Keys.Auth},
		}, &webpush.Options{
			HTTPClient:      s.client,
			RecordSize:      recordSize,
			Subscriber:      s.subjectFor(sub),
			TTL:             ttl,
			Urgency:         urgency,
			VAPIDPublicKey:  pub,
			VAPIDPrivateKey: priv,
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", host(sub.Endpoint), err))
			continue
		}
		// Push services explain rejections in the body (Apple: e.g.
		// {"reason":"BadJwtToken"}); keep a little of it for the error.
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		_ = resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
			gone = append(gone, sub.Endpoint)
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			sent++
		default:
			msg := resp.Status
			if d := strings.TrimSpace(string(detail)); d != "" {
				msg += ": " + d
			}
			errs = append(errs, fmt.Errorf("%s: %s", host(sub.Endpoint), msg))
		}
	}

	if len(gone) > 0 {
		s.mu.Lock()
		changed := false
		for _, ep := range gone {
			changed = s.removeLocked(ep) || changed
		}
		if changed {
			if err := s.persistLocked(); err != nil {
				errs = append(errs, err)
			}
		}
		s.mu.Unlock()
	}
	return sent, errors.Join(errs...)
}

// subjectFor returns the VAPID subject in the form webpush-go expects: an
// https URL as is, or an e-mail address without "mailto:" (it adds that).
func (s *Service) subjectFor(sub Subscription) string {
	subj := s.subject
	if subj == "" {
		subj = sub.Origin
	}
	return strings.TrimPrefix(subj, "mailto:")
}

func (s *Service) removeLocked(endpoint string) bool {
	for i, sub := range s.st.Subscriptions {
		if sub.Endpoint == endpoint {
			s.st.Subscriptions = append(s.st.Subscriptions[:i:i], s.st.Subscriptions[i+1:]...)
			return true
		}
	}
	return false
}

// persistLocked writes the state atomically, private to the service user
// since it holds the VAPID private key.
func (s *Service) persistLocked() error {
	b, err := json.MarshalIndent(s.st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".push-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}

func validate(sub Subscription) error {
	u, err := url.Parse(sub.Endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("endpoint must be an https URL")
	}
	if n := decodedLen(sub.Keys.P256dh); n != 65 {
		return errors.New("bad p256dh key")
	}
	if n := decodedLen(sub.Keys.Auth); n != 16 {
		return errors.New("bad auth secret")
	}
	if o, err := url.Parse(sub.Origin); err != nil || o.Scheme != "https" || o.Host == "" {
		return errors.New("origin must be an https URL")
	}
	return nil
}

// decodedLen decodes a base64url key (padded or not) and returns its length,
// or -1 if it is not valid base64.
func decodedLen(k string) int {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(k, "="))
	if err != nil {
		return -1
	}
	return len(b)
}

func host(endpoint string) string {
	if u, err := url.Parse(endpoint); err == nil && u.Host != "" {
		return u.Host
	}
	return "push endpoint"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	// Don't cut a UTF-8 sequence in half.
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s + "…"
}
