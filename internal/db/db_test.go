package db

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

var ctx = context.Background()

func openTemp(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "jobs.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return s, path
}

func TestNextQueuedPriorityThenFIFO(t *testing.T) {
	s, _ := openTemp(t)
	jobs, err := s.CreateJobs(ctx, []string{"u1", "u2", "u3", "u4"})
	if err != nil {
		t.Fatal(err)
	}
	next := func() int64 {
		j, err := s.NextQueued(ctx)
		if err != nil || j == nil {
			t.Fatalf("NextQueued: %v %v", j, err)
		}
		if j.Log != "" {
			t.Error("NextQueued must not return the log")
		}
		return j.ID
	}
	if id := next(); id != jobs[0].ID {
		t.Errorf("FIFO: got %d", id)
	}
	if err := s.BumpPriority(ctx, jobs[2].ID, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.BumpPriority(ctx, jobs[3].ID, 1); err != nil {
		t.Fatal(err)
	}
	if id := next(); id != jobs[2].ID {
		t.Errorf("priority, FIFO among equals: got %d want %d", id, jobs[2].ID)
	}
	_ = s.UpdateJob(ctx, jobs[2].ID, map[string]any{"status": StatusDone})
	if err := s.BumpPriority(ctx, jobs[2].ID, 1); err != ErrNotQueued {
		t.Errorf("bumping a finished job: %v", err)
	}
	if id := next(); id != jobs[3].ID {
		t.Errorf("got %d want %d", id, jobs[3].ID)
	}
}

func TestPersistRoundTripAndResetInterrupted(t *testing.T) {
	s, path := openTemp(t)
	jobs, _ := s.CreateJobs(ctx, []string{"a", "b", "c"})
	_ = s.AppendLog(ctx, jobs[0].ID, "hello\n")
	_ = s.UpdateJob(ctx, jobs[0].ID, map[string]any{"status": StatusImporting, "title": "T"})
	_ = s.UpdateJob(ctx, jobs[1].ID, map[string]any{"status": StatusDone})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Error("temp file left behind")
	}

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	j, _ := s2.GetJob(ctx, jobs[0].ID)
	if j.Title != "T" || j.Log != "hello\n" || j.Status != StatusImporting {
		t.Errorf("round trip: %+v", j)
	}
	if err := s2.ResetInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	j, _ = s2.GetJob(ctx, jobs[0].ID)
	if j.Status != StatusFailed || j.Error != "interrupted by restart" {
		t.Errorf("interrupted job: %+v", j)
	}
	for id, want := range map[int64]Status{jobs[1].ID: StatusDone, jobs[2].ID: StatusQueued} {
		if j, _ := s2.GetJob(ctx, id); j.Status != want {
			t.Errorf("job %d: status %s, want %s", id, j.Status, want)
		}
	}
	more, _ := s2.CreateJobs(ctx, []string{"d"})
	if more[0].ID != jobs[2].ID+1 {
		t.Errorf("NextID not persisted: got %d", more[0].ID)
	}
}

func TestPruneLogsKeepsNewest(t *testing.T) {
	s, _ := openTemp(t)
	urls := make([]string, keepLogJobs+5)
	for i := range urls {
		urls[i] = "u"
	}
	jobs, _ := s.CreateJobs(ctx, urls)
	for _, j := range jobs {
		_ = s.AppendLog(ctx, j.ID, "log\n")
		_ = s.UpdateJob(ctx, j.ID, map[string]any{"status": StatusDone})
	}
	// An old job that is still queued keeps its log.
	_ = s.UpdateJob(ctx, jobs[1].ID, map[string]any{"status": StatusQueued})

	if _, err := s.CreateJobs(ctx, []string{"new"}); err != nil {
		t.Fatal(err)
	}
	total := len(jobs) + 1
	for i, j := range jobs {
		log, _ := s.GetLog(ctx, j.ID)
		old := i < total-keepLogJobs
		switch {
		case i == 1 && log == "":
			t.Error("unfinished old job lost its log")
		case i != 1 && old && log != "":
			t.Errorf("job %d (old) kept its log", j.ID)
		case !old && log == "":
			t.Errorf("job %d (recent) lost its log", j.ID)
		}
		if got, _ := s.GetJob(ctx, j.ID); got == nil {
			t.Errorf("job %d metadata lost", j.ID)
		}
	}
}

func TestAppendLogTruncates(t *testing.T) {
	s, _ := openTemp(t)
	jobs, _ := s.CreateJobs(ctx, []string{"u"})
	big := make([]byte, MaxLogBytes)
	for i := range big {
		big[i] = 'x'
	}
	_ = s.AppendLog(ctx, jobs[0].ID, string(big))
	_ = s.AppendLog(ctx, jobs[0].ID, "tail\n")
	log, _ := s.GetLog(ctx, jobs[0].ID)
	if len(log) > MaxLogBytes+64 {
		t.Errorf("log not bounded: %d bytes", len(log))
	}
	if log[len(log)-5:] != "tail\n" {
		t.Error("newest output must be kept")
	}
}

func TestCreateJobItemsKeepsAlbumMetadata(t *testing.T) {
	s, path := openTemp(t)
	_, err := s.CreateJobItems(ctx, []NewJob{{
		URL: "https://music.youtube.com/browse/MPREb_x", Title: "Album",
		Artist: "Artist", Year: "2012", Thumbnail: "https://lh3.example/cover=w120-h120",
	}})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := s2.ListJobs(ctx, 10, 0)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("ListJobs: %v %v", jobs, err)
	}
	j := jobs[0]
	if j.Title != "Album" || j.Artist != "Artist" || j.Year != "2012" || j.Thumbnail != "https://lh3.example/cover=w120-h120" {
		t.Errorf("metadata not kept across reload: %+v", j)
	}
}
