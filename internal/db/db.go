package db

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type Status string

const (
	StatusQueued      Status = "queued"
	StatusDownloading Status = "downloading"
	StatusImporting   Status = "importing"
	StatusNeedsInput  Status = "needs_input"
	StatusDone        Status = "done"
	StatusFailed      Status = "failed"
	StatusCancelled   Status = "cancelled"
)

// ErrNotQueued is returned when an operation requires a queued job.
var ErrNotQueued = errors.New("job is not queued")

type Job struct {
	ID         int64     `json:"id"`
	URL        string    `json:"url"`
	Title      string    `json:"title"`
	Artist     string    `json:"artist,omitempty"`
	Year       string    `json:"year,omitempty"`
	Thumbnail  string    `json:"thumbnail,omitempty"`
	Status     Status    `json:"status"`
	Priority   int       `json:"priority"`
	Progress   float64   `json:"progress"`
	Waiting    bool      `json:"waiting,omitempty"`
	SessionDir string    `json:"session_dir"`
	Error      string    `json:"error"`
	Log        string    `json:"log,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// MaxLogBytes caps the in-memory log kept per job. Older output is trimmed
// from the front once the limit is exceeded.
const MaxLogBytes = 1 << 20

type storeData struct {
	NextID int64 `json:"next_id"`
	Jobs   []Job `json:"jobs"`
}

// Store is a simple JSON file job store (avoids heavy CGO/modernc builds on small boards).
type Store struct {
	path string
	mu   sync.Mutex
	data storeData
}

func Open(path string) (*Store, error) {
	s := &Store{path: path, data: storeData{NextID: 1, Jobs: []Job{}}}
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if err := s.persistLocked(); err != nil {
				return nil, err
			}
			return s, nil
		}
		return nil, err
	}
	if len(b) > 0 {
		if err := json.Unmarshal(b, &s.data); err != nil {
			return nil, err
		}
	}
	if s.data.NextID == 0 {
		s.data.NextID = 1
	}
	if s.data.Jobs == nil {
		s.data.Jobs = []Job{}
	}
	return s, nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.persistLocked()
}

// persistLocked atomically replaces the store file. The temp file is synced
// before the rename and the directory after it, so a power cut leaves either
// the old or the new file, never a truncated one (which would make startup
// fail).
func (s *Store) persistLocked() error {
	b, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(s.path)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// keepLogJobs is how many of the newest jobs keep their logs. Older finished
// jobs keep their metadata (history stays visible) but drop the log, which
// bounds jobs.json and memory.
const keepLogJobs = 200

func (s *Store) pruneLogsLocked() {
	for i := 0; i < len(s.data.Jobs)-keepLogJobs; i++ {
		j := &s.data.Jobs[i]
		switch j.Status {
		case StatusDone, StatusFailed, StatusCancelled:
			j.Log = ""
		}
	}
}

// NewJob describes a job to queue. Only URL is required; the rest is album
// metadata known up front when the job was picked from search results.
type NewJob struct {
	URL       string
	Title     string
	Artist    string
	Year      string
	Thumbnail string
}

func (s *Store) CreateJobs(ctx context.Context, urls []string) ([]Job, error) {
	items := make([]NewJob, len(urls))
	for i, u := range urls {
		items[i] = NewJob{URL: u}
	}
	return s.CreateJobItems(ctx, items)
}

// CreateJobItems queues one job per item, keeping any album metadata given.
func (s *Store) CreateJobItems(ctx context.Context, items []NewJob) ([]Job, error) {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	out := make([]Job, 0, len(items))
	for _, it := range items {
		j := Job{
			ID:        s.data.NextID,
			URL:       it.URL,
			Title:     it.Title,
			Artist:    it.Artist,
			Year:      it.Year,
			Thumbnail: it.Thumbnail,
			Status:    StatusQueued,
			CreatedAt: now,
			UpdatedAt: now,
		}
		s.data.NextID++
		s.data.Jobs = append(s.data.Jobs, j)
		out = append(out, j)
	}
	s.pruneLogsLocked()
	return out, s.persistLocked()
}

func (s *Store) ListJobs(ctx context.Context, limit, offset int) ([]Job, error) {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	n := len(s.data.Jobs)
	start := n - 1 - offset
	out := make([]Job, 0, min(limit, max(start+1, 0)))
	for i := start; i >= 0 && len(out) < limit; i-- {
		j := s.data.Jobs[i]
		j.Log = ""
		out = append(out, j)
	}
	return out, nil
}

// CountJobs returns the total number of stored jobs.
func (s *Store) CountJobs(ctx context.Context) (int, error) {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.data.Jobs), nil
}

func (s *Store) GetJob(ctx context.Context, id int64) (*Job, error) {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.findLocked(id)
	if j == nil {
		return nil, os.ErrNotExist
	}
	cp := *j
	return &cp, nil
}

func (s *Store) GetLog(ctx context.Context, id int64) (string, error) {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.findLocked(id)
	if j == nil {
		return "", os.ErrNotExist
	}
	return j.Log, nil
}

func (s *Store) AppendLog(ctx context.Context, id int64, chunk string) error {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.findLocked(id)
	if j == nil {
		return os.ErrNotExist
	}
	j.Log += chunk
	if len(j.Log) > MaxLogBytes {
		j.Log = "...(earlier output truncated)...\n" + j.Log[len(j.Log)-MaxLogBytes:]
	}
	j.UpdatedAt = time.Now().UTC()
	// Keep log in memory; disk flush happens on status updates.
	return nil
}

func (s *Store) UpdateJob(ctx context.Context, id int64, fields map[string]any) error {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.findLocked(id)
	if j == nil {
		return os.ErrNotExist
	}
	for k, v := range fields {
		switch k {
		case "title":
			j.Title, _ = v.(string)
		case "status":
			switch t := v.(type) {
			case Status:
				j.Status = t
			case string:
				j.Status = Status(t)
			}
		case "session_dir":
			j.SessionDir, _ = v.(string)
		case "error":
			j.Error, _ = v.(string)
		case "progress":
			j.Progress, _ = v.(float64)
		case "waiting":
			j.Waiting, _ = v.(bool)
		case "log":
			j.Log, _ = v.(string)
		}
	}
	j.UpdatedAt = time.Now().UTC()
	return s.persistLocked()
}

func (s *Store) NextQueued(ctx context.Context) (*Job, error) {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	var best *Job
	for i := range s.data.Jobs {
		j := &s.data.Jobs[i]
		if j.Status != StatusQueued {
			continue
		}
		// Slice order is ascending ID, so strict '>' keeps FIFO on ties.
		if best == nil || j.Priority > best.Priority {
			best = j
		}
	}
	if best == nil {
		return nil, nil
	}
	cp := *best
	cp.Log = ""
	return &cp, nil
}

// SetProgress records download progress in memory only. Progress is transient
// and deliberately not persisted to disk.
func (s *Store) SetProgress(ctx context.Context, id int64, pct float64) {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.findLocked(id); j != nil {
		j.Progress = pct
	}
}

// SetStatus updates status and the waiting flag in memory only. It reports
// whether the value actually changed, so callers can de-duplicate repeated
// updates (e.g. firing a notification once per prompt).
func (s *Store) SetStatus(ctx context.Context, id int64, status Status, waiting bool) bool {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.findLocked(id)
	if j == nil {
		return false
	}
	if j.Status == status && j.Waiting == waiting {
		return false
	}
	j.Status = status
	j.Waiting = waiting
	j.UpdatedAt = time.Now().UTC()
	return true
}

// BumpPriority adjusts the priority of a queued job. Non-queued jobs are
// rejected with ErrNotQueued.
func (s *Store) BumpPriority(ctx context.Context, id int64, delta int) error {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.findLocked(id)
	if j == nil {
		return os.ErrNotExist
	}
	if j.Status != StatusQueued {
		return ErrNotQueued
	}
	j.Priority += delta
	j.UpdatedAt = time.Now().UTC()
	return s.persistLocked()
}

func (s *Store) ResetInterrupted(ctx context.Context) error {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	for i := range s.data.Jobs {
		switch s.data.Jobs[i].Status {
		case StatusDownloading, StatusImporting, StatusNeedsInput:
			s.data.Jobs[i].Status = StatusFailed
			s.data.Jobs[i].Error = "interrupted by restart"
			s.data.Jobs[i].UpdatedAt = now
		}
	}
	return s.persistLocked()
}

func (s *Store) findLocked(id int64) *Job {
	for i := range s.data.Jobs {
		if s.data.Jobs[i].ID == id {
			return &s.data.Jobs[i]
		}
	}
	return nil
}
