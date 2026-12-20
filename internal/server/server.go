package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"aura/internal/auth"
	"aura/internal/config"
	"aura/internal/db"
	"aura/internal/health"
	"aura/internal/push"
	"aura/internal/queue"
	"aura/internal/ytmusic"
)

type Server struct {
	cfg    *config.Config
	store  *db.Store
	auth   *auth.Manager
	worker *queue.Worker
	logs   *queue.LogHub
	health *health.Checker
	push   *push.Service
	webFS  fs.FS
	mux    *http.ServeMux

	yt          *ytmusic.Client
	searchMu    sync.Mutex
	searchCache map[string]searchEntry
}

type searchEntry struct {
	albums []ytmusic.Album
	at     time.Time
}

const (
	searchTTL      = 5 * time.Minute
	searchCacheMax = 64
	searchMaxLen   = 200
)

func New(cfg *config.Config, store *db.Store, worker *queue.Worker, logs *queue.LogHub, checker *health.Checker, pusher *push.Service, webFS fs.FS) *Server {
	s := &Server{
		cfg:    cfg,
		store:  store,
		auth:   auth.New(cfg.SessionSecret, cfg.Password),
		worker: worker,
		logs:   logs,
		health: checker,
		push:   pusher,
		webFS:  webFS,
		mux:    http.NewServeMux(),

		yt:          ytmusic.New(),
		searchCache: map[string]searchEntry{},
	}
	s.routes()
	return s
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) routes() {
	static, err := fs.Sub(s.webFS, "static")
	if err != nil {
		log.Printf("static assets unavailable: %v", err)
	} else {
		s.mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(static))))
	}

	s.mux.HandleFunc("GET /sw.js", s.handleServiceWorker)
	s.mux.HandleFunc("GET /login", s.handleLoginPage)
	s.mux.HandleFunc("POST /login", s.handleLogin)
	s.mux.HandleFunc("POST /logout", s.handleLogout)

	authed := s.auth.Middleware
	s.mux.Handle("GET /", authed(http.HandlerFunc(s.handleIndex)))
	s.mux.Handle("GET /api/jobs", authed(http.HandlerFunc(s.handleListJobs)))
	s.mux.Handle("POST /api/jobs", authed(http.HandlerFunc(s.handleCreateJobs)))
	s.mux.Handle("GET /api/jobs/{id}", authed(http.HandlerFunc(s.handleGetJob)))
	s.mux.Handle("POST /api/jobs/{id}/cancel", authed(http.HandlerFunc(s.handleCancelJob)))
	s.mux.Handle("POST /api/jobs/{id}/retry", authed(http.HandlerFunc(s.handleRetryJob)))
	s.mux.Handle("POST /api/jobs/{id}/priority", authed(http.HandlerFunc(s.handlePriorityJob)))
	s.mux.Handle("POST /api/jobs/{id}/answer", authed(http.HandlerFunc(s.handleAnswerJob)))
	s.mux.Handle("GET /api/jobs/{id}/log", authed(http.HandlerFunc(s.handleJobLogSSE)))
	s.mux.Handle("GET /api/search", authed(http.HandlerFunc(s.handleSearch)))
	s.mux.Handle("GET /api/health", authed(http.HandlerFunc(s.handleHealth)))
	s.mux.Handle("POST /api/health/update/yt-dlp", authed(http.HandlerFunc(s.handleUpdateYTDLP)))
	s.mux.Handle("POST /api/health/update/deno", authed(http.HandlerFunc(s.handleUpdateDeno)))
	s.mux.Handle("POST /api/cookies", authed(http.HandlerFunc(s.handleCookieUpload)))
	s.mux.Handle("POST /api/cookies/test", authed(http.HandlerFunc(s.handleCookieTest)))
	s.mux.Handle("GET /api/push", authed(http.HandlerFunc(s.handlePushInfo)))
	s.mux.Handle("POST /api/push/subscribe", authed(http.HandlerFunc(s.handlePushSubscribe)))
	s.mux.Handle("POST /api/push/unsubscribe", authed(http.HandlerFunc(s.handlePushUnsubscribe)))
	s.mux.Handle("POST /api/push/test", authed(http.HandlerFunc(s.handlePushTest)))
	s.mux.Handle("GET /ws/jobs/{id}/pty", authed(http.HandlerFunc(s.handlePTY)))
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if s.auth.Valid(r) {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	s.serveHTML(w, "login.html")
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", 400)
		return
	}
	if !s.auth.LoginAllowed() {
		http.Error(w, "too many failed attempts, try again in a minute", http.StatusTooManyRequests)
		return
	}
	pw := r.FormValue("password")
	if !s.auth.CheckPassword(pw) {
		s.auth.RecordFailure()
		http.Error(w, "invalid password", http.StatusUnauthorized)
		return
	}
	if err := s.auth.SetSession(w, r); err != nil {
		http.Error(w, "session error", 500)
		return
	}
	accept := r.Header.Get("Accept")
	if strings.Contains(accept, "application/json") || r.Header.Get("X-Requested-With") == "fetch" {
		writeJSON(w, map[string]any{"ok": true})
		return
	}
	http.Redirect(w, r, "/", http.StatusFound)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.auth.ClearSession(w)
	http.Redirect(w, r, "/login", http.StatusFound)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	s.serveHTML(w, "index.html")
}

func (s *Server) serveHTML(w http.ResponseWriter, name string) {
	b, err := fs.ReadFile(s.webFS, "templates/"+name)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(b)
}

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	limit := clamp(intParam(r, "limit", 50), 1, 500)
	offset := max(intParam(r, "offset", 0), 0)
	jobs, err := s.store.ListJobs(r.Context(), limit, offset)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if jobs == nil {
		jobs = []db.Job{}
	}
	total, err := s.store.CountJobs(r.Context())
	if err != nil {
		total = len(jobs)
	}
	writeJSON(w, map[string]any{
		"jobs":    jobs,
		"current": s.worker.Current(),
		"prompt":  s.worker.Prompt(),
		"total":   total,
	})
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad id", 400)
		return
	}
	job, err := s.store.GetJob(r.Context(), id)
	if err != nil {
		http.Error(w, "not found", 404)
		return
	}
	writeJSON(w, job)
}

type createReq struct {
	URLs   []string     `json:"urls"`
	Text   string       `json:"text"`
	Albums []albumInput `json:"albums"`
}

// albumInput is a search result queued as-is, so the job can show its title
// and cover before yt-dlp has fetched anything.
type albumInput struct {
	URL       string `json:"url"`
	Title     string `json:"title"`
	Artist    string `json:"artist"`
	Year      string `json:"year"`
	Thumbnail string `json:"thumbnail"`
}

func (s *Server) handleCreateJobs(w http.ResponseWriter, r *http.Request) {
	var req createReq
	ct := r.Header.Get("Content-Type")
	if strings.Contains(ct, "application/json") {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
	} else {
		_ = r.ParseForm()
		req.Text = r.FormValue("urls")
	}
	urls := req.URLs
	meta := map[string]albumInput{}
	for _, a := range req.Albums {
		u := strings.TrimSpace(a.URL)
		urls = append(urls, u)
		// Only https covers: the page renders them in an <img>.
		if !strings.HasPrefix(a.Thumbnail, "https://") {
			a.Thumbnail = ""
		}
		meta[u] = a
	}
	if req.Text != "" {
		for _, line := range strings.Split(req.Text, "\n") {
			line = strings.TrimSpace(line)
			if line != "" {
				urls = append(urls, line)
			}
		}
	}
	clean := make([]db.NewJob, 0, len(urls))
	for _, u := range urls {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			http.Error(w, "not a url: "+u, 400)
			return
		}
		a := meta[u]
		clean = append(clean, db.NewJob{
			URL:       u,
			Title:     limitLen(a.Title),
			Artist:    limitLen(a.Artist),
			Year:      limitLen(a.Year),
			Thumbnail: limitLen(a.Thumbnail),
		})
	}
	if len(clean) == 0 {
		http.Error(w, "no urls", 400)
		return
	}
	jobs, err := s.store.CreateJobItems(r.Context(), clean)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	writeJSON(w, map[string]any{"jobs": jobs})
}

// handleAnswerJob types an answer into beet's open question. The client names
// the question (seq) it is answering; a stale one gets 409.
func (s *Server) handleAnswerJob(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad id", 400)
		return
	}
	var req struct {
		Seq    int64  `json:"seq"`
		Answer string `json:"answer"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		http.Error(w, "bad json", 400)
		return
	}
	// One line of text: Enter is added by the worker.
	if strings.ContainsFunc(req.Answer, func(c rune) bool { return c < 0x20 || c == 0x7f }) || len(req.Answer) > 512 {
		http.Error(w, "answer must be one line of text", 400)
		return
	}
	if err := s.worker.Answer(id, req.Seq, req.Answer); err != nil {
		if errors.Is(err, queue.ErrPromptGone) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		http.Error(w, err.Error(), 500)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// limitLen caps client-supplied metadata so a bad request cannot bloat jobs.json.
func limitLen(v string) string {
	v = strings.TrimSpace(v)
	if len(v) > 1024 {
		return ""
	}
	return v
}

func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad id", 400)
		return
	}
	if err := s.worker.CancelJob(id); err != nil {
		if errors.Is(err, queue.ErrNotCancellable) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		http.Error(w, err.Error(), 500)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (s *Server) handleRetryJob(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad id", 400)
		return
	}
	job, err := s.store.GetJob(r.Context(), id)
	if err != nil {
		http.Error(w, "not found", 404)
		return
	}
	if job.Status != db.StatusFailed && job.Status != db.StatusCancelled {
		http.Error(w, "only failed or cancelled jobs can be retried", http.StatusConflict)
		return
	}
	created, err := s.store.CreateJobs(r.Context(), []string{job.URL})
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	// The retry downloads into a fresh session, so whatever the old attempt
	// left in the inbox (e.g. an incomplete import) is no longer needed.
	if err := s.worker.DiscardSession(job); err != nil {
		log.Printf("retry job %d: discard old session: %v", id, err)
	}
	writeJSON(w, map[string]any{"jobs": created})
}

func (s *Server) handlePriorityJob(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad id", 400)
		return
	}
	var req struct {
		Delta int `json:"delta"`
	}
	if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
	} else {
		_ = r.ParseForm()
		req.Delta, _ = strconv.Atoi(r.FormValue("delta"))
	}
	if req.Delta == 0 {
		http.Error(w, "delta required", 400)
		return
	}
	if err := s.store.BumpPriority(r.Context(), id, req.Delta); err != nil {
		switch {
		case errors.Is(err, db.ErrNotQueued):
			http.Error(w, err.Error(), http.StatusConflict)
		case errors.Is(err, os.ErrNotExist):
			http.Error(w, "not found", http.StatusNotFound)
		default:
			http.Error(w, err.Error(), 500)
		}
		return
	}
	job, _ := s.store.GetJob(r.Context(), id)
	writeJSON(w, map[string]any{"ok": true, "job": job})
}

func (s *Server) handleJobLogSSE(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad id", 400)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "sse unsupported", 500)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	// The history event always comes first (even when empty) and replaces the
	// client's log, so EventSource auto-reconnects never duplicate output.
	history, ch, unsub := s.logs.SubscribeSnapshot(id, func() string {
		l, _ := s.store.GetLog(r.Context(), id)
		return l
	})
	defer unsub()
	fmt.Fprintf(w, "event: history\ndata: %s\n\n", jsonEscape(history))
	flusher.Flush()

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			fmt.Fprintf(w, ": ping\n\n")
			flusher.Flush()
		case line, ok := <-ch:
			if !ok {
				return
			}
			fmt.Fprintf(w, "data: %s\n\n", jsonEscape(line))
			flusher.Flush()
		}
	}
}

// handleSearch looks up albums on YouTube Music. Results are cached briefly
// per query so retyping the same search doesn't hit YouTube again; errors are
// never cached.
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "empty search"})
		return
	}
	if len(q) > searchMaxLen {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "search too long"})
		return
	}
	key := strings.ToLower(q)

	s.searchMu.Lock()
	e, ok := s.searchCache[key]
	s.searchMu.Unlock()
	if ok && time.Since(e.at) < searchTTL {
		writeJSON(w, map[string]any{"albums": e.albums})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	albums, err := s.yt.SearchAlbums(ctx, q)
	if err != nil {
		log.Printf("search %q: %v", q, err)
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": "search unavailable: " + err.Error()})
		return
	}

	s.searchMu.Lock()
	if len(s.searchCache) >= searchCacheMax {
		clear(s.searchCache)
	}
	s.searchCache[key] = searchEntry{albums: albums, at: time.Now()}
	s.searchMu.Unlock()

	writeJSON(w, map[string]any{"albums": albums})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("refresh") != "" {
		writeJSON(w, s.health.Refresh(r.Context()))
		return
	}
	writeJSON(w, s.health.Report(r.Context()))
}

func (s *Server) handleUpdateYTDLP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	out, err := s.health.UpdateYTDLP(ctx)
	writeJSON(w, map[string]any{"output": out, "error": errString(err)})
}

func (s *Server) handleUpdateDeno(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	out, err := s.health.UpdateDeno(ctx)
	writeJSON(w, map[string]any{"output": out, "error": errString(err)})
}

func (s *Server) handleCookieUpload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		http.Error(w, "bad multipart", 400)
		return
	}
	f, _, err := r.FormFile("cookies")
	if err != nil {
		http.Error(w, "missing cookies file", 400)
		return
	}
	defer f.Close()
	if err := s.health.SaveCookies(f); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, health.ErrInvalidCookies) {
			code = http.StatusBadRequest
		}
		http.Error(w, err.Error(), code)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "cookies": s.health.Cookies()})
}

func (s *Server) handleCookieTest(w http.ResponseWriter, r *http.Request) {
	// A normal run takes ~15s on a small board, but the deno challenge solve can
	// crawl while a download/import is competing for the CPU.
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	out, err := s.health.TestCookies(ctx)
	writeJSON(w, map[string]any{"output": out, "error": errString(err), "ok": err == nil})
}

func (s *Server) handlePTY(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad id", 400)
		return
	}
	if s.worker.Current() != id {
		http.Error(w, "no active pty for job", 409)
		return
	}
	sess := s.worker.PTY()
	if sess == nil {
		http.Error(w, "pty not ready", 409)
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: s.cfg.AllowedOrigins,
	})
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	ctx := r.Context()
	ch, unsub := sess.Subscribe()
	defer unsub()

	go func() {
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			// resize protocol: {"type":"resize","rows":N,"cols":N}
			if len(data) > 0 && data[0] == '{' {
				var msg struct {
					Type string `json:"type"`
					Rows uint16 `json:"rows"`
					Cols uint16 `json:"cols"`
				}
				if json.Unmarshal(data, &msg) == nil && msg.Type == "resize" {
					_ = sess.Resize(msg.Rows, msg.Cols)
					continue
				}
			}
			_, _ = sess.Write(data)
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-sess.Done():
			return
		case chunk, ok := <-ch:
			if !ok {
				return
			}
			if err := conn.Write(ctx, websocket.MessageBinary, chunk); err != nil {
				return
			}
		}
	}
}

func intParam(r *http.Request, name string, def int) int {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func jsonEscape(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
