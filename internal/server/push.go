package server

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/url"

	"aura/internal/push"
)

const maxPushBody = 8 << 10

// handleServiceWorker serves the service worker from the site root so its
// scope covers the whole app (a worker under /static/ could only control
// /static/). It must be reachable without a session, like /static/.
func (s *Server) handleServiceWorker(w http.ResponseWriter, r *http.Request) {
	b, err := fs.ReadFile(s.webFS, "static/sw.js")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(b)
}

func (s *Server) handlePushInfo(w http.ResponseWriter, r *http.Request) {
	if s.push == nil {
		writeJSON(w, map[string]any{"enabled": false})
		return
	}
	writeJSON(w, map[string]any{
		"enabled":   true,
		"publicKey": s.push.PublicKey(),
		"devices":   s.push.Count(),
	})
}

func (s *Server) handlePushSubscribe(w http.ResponseWriter, r *http.Request) {
	if s.push == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{"error": "push is unavailable"})
		return
	}
	var sub push.Subscription
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPushBody)).Decode(&sub); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
		return
	}
	sub.Origin = requestOrigin(r)
	if err := s.push.Subscribe(sub); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "devices": s.push.Count()})
}

func (s *Server) handlePushUnsubscribe(w http.ResponseWriter, r *http.Request) {
	if s.push == nil {
		writeJSON(w, map[string]any{"ok": true})
		return
	}
	var req struct {
		Endpoint string `json:"endpoint"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPushBody)).Decode(&req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
		return
	}
	if err := s.push.Unsubscribe(req.Endpoint); err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "devices": s.push.Count()})
}

func (s *Server) handlePushTest(w http.ResponseWriter, r *http.Request) {
	if s.push == nil || s.push.Count() == 0 {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "no device has notifications enabled"})
		return
	}
	sent, err := s.push.Send(r.Context(), push.Message{
		Title: "Aura: test",
		Body:  "Notifications work.",
		Tag:   "test",
		URL:   "/",
	})
	writeJSON(w, map[string]any{"sent": sent, "error": errString(err)})
}

// requestOrigin is the browser's Origin header, or the URL the request
// arrived on when it is missing. It becomes the VAPID subject, which push
// services require to be an https URL or a mailto: address.
func requestOrigin(r *http.Request) string {
	if o := r.Header.Get("Origin"); o != "" {
		if u, err := url.Parse(o); err == nil && u.Host != "" {
			return u.Scheme + "://" + u.Host
		}
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}
