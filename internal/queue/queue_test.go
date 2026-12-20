package queue

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"aura/internal/config"
	"aura/internal/db"
	"aura/internal/notify"
)

// colorize mimics how beets colours prompts: every letter run wrapped in its
// own SGR sequences, with the shortcut letter highlighted separately.
func colorize(s string) string {
	var b strings.Builder
	for _, r := range s {
		b.WriteString("\x1b[37m")
		b.WriteRune(r)
		b.WriteString("\x1b[39;49;00m")
	}
	return b.String()
}

// Raw PTY output captured from a real beets 2.10 candidate prompt (job log).
const rawCandidatePrompt = "\x1b[37m\x1b[39;49;00m\x1b[1;36mE\x1b[39;49;00m\x1b[37mnter search\x1b[39;49;00m\x1b[37m,\x1b[39;49;00m \x1b[37menter \x1b[39;49;00m\x1b[1;36mI\x1b[39;49;00m\x1b[37md\x1b[39;49;00m\x1b[37m,\x1b[39;49;00m \x1b[37ma\x1b[39;49;00m\x1b[1;36mB\x1b[39;49;00m\x1b[37mort\x1b[39;49;00m\x1b[37m?\x1b[39;49;00m "

func TestSanitizeTerminal(t *testing.T) {
	cases := map[string]string{
		colorize("enter search"):              "enter search",
		rawCandidatePrompt:                    "Enter search, enter Id, aBort? ",
		"a\r\nb\rc":                           "a\nb\nc",
		"\x1b]0;window title\x07visible":      "visible",
		"\x1b(Bplain":                         "plain",
		"bell\x07 and nul\x00 removed":        "bell and nul removed",
		"keeps unicode ➜ ≠ ş ğ ı":             "keeps unicode ➜ ≠ ş ğ ı",
		"tab\tand newline\nkept":              "tab\tand newline\nkept",
		"\x1b[1;36mA\x1b[39;49;00mpply, More": "Apply, More",
	}
	for in, want := range cases {
		if got := sanitizeTerminal(in); got != want {
			t.Errorf("sanitizeTerminal(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSplitPartialEsc(t *testing.T) {
	cases := []struct{ in, safe, carry string }{
		{"abc", "abc", ""},
		{"abc\x1b", "abc", "\x1b"},
		{"abc\x1b[", "abc", "\x1b["},
		{"abc\x1b[39;49", "abc", "\x1b[39;49"},
		{"abc\x1b[0m", "abc\x1b[0m", ""},
	}
	for _, c := range cases {
		safe, carry := splitPartialEsc(c.in)
		if safe != c.safe || carry != c.carry {
			t.Errorf("splitPartialEsc(%q) = (%q, %q), want (%q, %q)", c.in, safe, carry, c.safe, c.carry)
		}
	}
}

// Sanitised beets output, shaped like real job logs (names anonymised).
const (
	candidateList = `
Finding tags for album "Artist - Album".
  Candidates:
  1. 85.2% Artist - Album
             MusicBrainz, CD, 2012, US, Label, CAT-1, None
  2. 60.1% Artist - Other Album
             ≠ artist, album, year, ...
➜ # selection (default 1), Skip, Use as-is, as Tracks, Group albums,
Enter search, enter Id, aBort? `
	applyPrompt = `
  https://musicbrainz.org/release/00000000-0000-0000-0000-000000000000
  * Artist: Artist
  * Album: Album
     ≠ (#0) Track (4:22) -> (#1) Track (4:23)
➜ [A]pply, More candidates, Skip, Use as-is, as Tracks, Group albums,
Enter search, enter Id, aBort? `
	fallbackPrompt = "Enter search, enter Id, aBort? \na\n\nEnter one of 1-5, S, U, T, G, E, I, B: "
	plainProgress  = `
/music/incoming-20260101-000000-job1/Album (12 items)
Tagging:
    Artist - Album
URL:
    https://musicbrainz.org/release/00000000-0000-0000-0000-000000000000
(Similarity: 98.1%) (CD, 2012, US, Label)
`
)

func TestBeetPromptWaiting(t *testing.T) {
	cases := []struct {
		name string
		buf  string
		want bool
	}{
		{"candidate list", candidateList, true},
		{"apply prompt", applyPrompt, true},
		{"trailing blank lines ignored", applyPrompt + "\n\n\n", true},
		{"fallback prompt", fallbackPrompt, true},
		{"duplicate prompt", "This album is already in the library!\nOld: 1 items\nNew: 1 items\n\u279c Skip new, Keep all, Remove old, Merge all? ", true},
		{"duplicate prompt without arrow", "Old: 1 items\nNew: 1 items\nSkip new, Keep all, Remove old, Merge all? ", true},
		{"resume prompt", "Import of the directory:\n/music/incoming-x\nwas interrupted. Resume (Y/n)? ", true},
		{"yes/no fallback", "\u279c Enter Y or N: ", true},
		{"release id prompt", "Enter search, enter Id, aBort? \ni\n\nEnter release ID: ", true},
		{"recording id prompt", "Enter recording ID: ", true},
		{"manual search artist", "Enter search, enter Id, aBort? \ne\nArtist: ", true},
		{"manual search album", "Artist: Someone\nAlbum: ", true},
		{"manual search track", "Track: ", true},
		{"normal output", plainProgress, false},
		{"empty", "", false},
		{"artist line in a diff is not a prompt", "  * Artist: Someone\n  * Album: Something\n", false},
		{"answered prompt scrolled away", candidateList + "1\n" + plainProgress, false},
	}
	for _, c := range cases {
		if got := beetPromptWaiting([]byte(c.buf)); got != c.want {
			t.Errorf("%s: beetPromptWaiting = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestBeetOutputChunked feeds a coloured prompt split at every possible byte
// boundary, including inside escape sequences and multi-byte runes.
func TestBeetOutputChunked(t *testing.T) {
	raw := colorize("Finding tags for album.\r\n") + "\x1b[1;36m➜ \x1b[39;49;00m" + colorize("# selection (default 1), Skip,\r\n") + rawCandidatePrompt
	for split := 1; split < len(raw); split++ {
		var out beetOutput
		var plain strings.Builder
		p1, _ := out.feed([]byte(raw[:split]))
		p2, waiting := out.feed([]byte(raw[split:]))
		plain.WriteString(p1)
		plain.WriteString(p2)
		plain.WriteString(out.flush())
		if !waiting {
			t.Fatalf("split at %d: prompt not detected (plain=%q)", split, plain.String())
		}
		if strings.Contains(plain.String(), "\x1b") {
			t.Fatalf("split at %d: escape leaked into plain text: %q", split, plain.String())
		}
	}
}

func TestOverallProgress(t *testing.T) {
	cases := []struct {
		pct         float64
		item, total int
		want        float64
	}{
		{50, 0, 0, 50},
		{50, 1, 1, 50},
		{0, 1, 4, 0},
		{100, 1, 4, 25},
		{50, 3, 4, 62.5},
		{100, 4, 4, 100},
		{40, 5, 4, 40}, // inconsistent counters fall back to the raw value
	}
	for _, c := range cases {
		if got := overallProgress(c.pct, c.item, c.total); got != c.want {
			t.Errorf("overallProgress(%v, %d, %d) = %v, want %v", c.pct, c.item, c.total, got, c.want)
		}
	}
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDetectTitle(t *testing.T) {
	dir := t.TempDir()
	touch(t, filepath.Join(dir, "Album Name", "01.opus"))
	if got := detectTitle(dir); got != "Album Name" {
		t.Errorf("album dir: got %q", got)
	}

	dir = t.TempDir()
	touch(t, filepath.Join(dir, "NA", "Some Song.m4a"))
	if got := detectTitle(dir); got != "Some Song" {
		t.Errorf("NA dir falls back to the track: got %q", got)
	}

	dir = t.TempDir()
	touch(t, filepath.Join(dir, "Loose Track.opus"))
	if got := detectTitle(dir); got != "Loose Track" {
		t.Errorf("loose track: got %q", got)
	}

	if got := detectTitle(filepath.Join(t.TempDir(), "missing")); got != "" {
		t.Errorf("missing dir: got %q", got)
	}
}

func TestCleanupSession(t *testing.T) {
	noLog := func(string) {}

	dir := filepath.Join(t.TempDir(), "incoming-x")
	touch(t, filepath.Join(dir, "Album", "cover.jpg"))
	if kept := cleanupSession(dir, noLog); kept {
		t.Error("only non-audio left: should not be reported as kept")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("session dir should have been removed")
	}

	dir = filepath.Join(t.TempDir(), "incoming-y")
	touch(t, filepath.Join(dir, "Album", "01.OPUS"))
	if kept := cleanupSession(dir, noLog); !kept {
		t.Error("audio left: should be reported as kept")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Error("session dir with audio must be kept")
	}
}

func TestDiscardSession(t *testing.T) {
	inbox := t.TempDir()
	w := &Worker{cfg: &config.Config{Inbox: inbox}}

	sess := filepath.Join(inbox, "incoming-20260101-000000-job7")
	touch(t, filepath.Join(sess, "Album", "01.opus"))
	if err := w.DiscardSession(&db.Job{ID: 7, SessionDir: sess}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sess); !os.IsNotExist(err) {
		t.Error("session dir should be gone")
	}

	// Already gone: not an error.
	if err := w.DiscardSession(&db.Job{ID: 7, SessionDir: sess}); err != nil {
		t.Errorf("missing dir: %v", err)
	}

	for _, bad := range []string{
		inbox,
		filepath.Join(inbox, "music"),
		filepath.Join(inbox, "incoming-x", "nested"),
		filepath.Join(t.TempDir(), "incoming-elsewhere"),
	} {
		touch(t, filepath.Join(bad, "keep.opus"))
		if err := w.DiscardSession(&db.Job{ID: 8, SessionDir: bad}); err == nil {
			t.Errorf("DiscardSession(%s) should refuse", bad)
		}
		if _, err := os.Stat(filepath.Join(bad, "keep.opus")); err != nil {
			t.Errorf("%s was touched", bad)
		}
	}

	running := filepath.Join(inbox, "incoming-running")
	touch(t, filepath.Join(running, "a.opus"))
	w.current = 9
	if err := w.DiscardSession(&db.Job{ID: 9, SessionDir: running}); err == nil {
		t.Error("must refuse to discard the running job's session")
	}
}

func TestLogHubSnapshotThenLive(t *testing.T) {
	h := NewLogHub()
	var stored strings.Builder
	persist := func(s string) func() { return func() { stored.WriteString(s) } }

	h.Append(1, "a\n", persist("a\n"))
	history, ch, unsub := h.SubscribeSnapshot(1, stored.String)
	defer unsub()
	h.Append(1, "b\n", persist("b\n"))
	h.Append(2, "other job\n", nil)

	if history != "a\n" {
		t.Errorf("history = %q", history)
	}
	select {
	case got := <-ch:
		if got != "b\n" {
			t.Errorf("live chunk = %q", got)
		}
	default:
		t.Fatal("no live chunk")
	}
	select {
	case got := <-ch:
		t.Errorf("unexpected chunk %q", got)
	default:
	}
}

// fakeBeet puts an executable "beet" script first on PATH and returns a
// worker with a real store and one job in it.
func fakeBeet(t *testing.T, script string) (*Worker, *db.Job) {
	t.Helper()
	return fakeTool(t, "beet", script)
}

// fakeTool is fakeBeet for any executable name (e.g. yt-dlp).
func fakeTool(t *testing.T, name, script string) (*Worker, *db.Job) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	path := bin + ":" + os.Getenv("PATH")
	t.Setenv("PATH", path)
	store, err := db.Open(filepath.Join(t.TempDir(), "jobs.json"))
	if err != nil {
		t.Fatal(err)
	}
	jobs, _ := store.CreateJobs(context.Background(), []string{"https://example.invalid"})
	cfg := &config.Config{Inbox: t.TempDir(), Path: path}
	return NewWorker(cfg, store, NewLogHub(), nil), &jobs[0]
}

func runImport(w *Worker, job *db.Job) (<-chan error, *strings.Builder) {
	var log strings.Builder
	done := make(chan error, 1)
	go func() {
		done <- w.importBeet(context.Background(), job, w.cfg.Inbox, func(s string) { log.WriteString(s) })
	}()
	return done, &log
}

func waitStatus(t *testing.T, w *Worker, id int64, want db.Status) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if j, _ := w.store.GetJob(context.Background(), id); j.Status == want && j.Waiting == (want == db.StatusNeedsInput) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	j, _ := w.store.GetJob(context.Background(), id)
	t.Fatalf("status %s (waiting=%v), want %s", j.Status, j.Waiting, want)
}

func TestImportIdleWatchdog(t *testing.T) {
	oldIdle, oldTick := importIdleTimeout, idleCheckInterval
	importIdleTimeout, idleCheckInterval = 150*time.Millisecond, 20*time.Millisecond
	defer func() { importIdleTimeout, idleCheckInterval = oldIdle, oldTick }()

	w, job := fakeBeet(t, "echo starting\nsleep 1\necho finished\n")
	done, log := runImport(w, job)
	waitStatus(t, w, job.ID, db.StatusNeedsInput)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	waitStatus(t, w, job.ID, db.StatusImporting)
	if !strings.Contains(log.String(), "may be waiting for input") {
		t.Errorf("watchdog did not log: %q", log.String())
	}
}

func TestImportPromptAnswered(t *testing.T) {
	w, job := fakeBeet(t, `printf 'This album is already in the library!\r\n\033[1;36m\342\236\234 \033[0mSkip new, Keep all, Remove old, Merge all? '
read answer
echo "chose $answer"
echo one; echo two; echo three
`)
	done, log := runImport(w, job)
	waitStatus(t, w, job.ID, db.StatusNeedsInput)
	if _, err := w.PTY().Write([]byte("k\n")); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	waitStatus(t, w, job.ID, db.StatusImporting)
	if !strings.Contains(log.String(), "chose k") {
		t.Errorf("answer not seen in log: %q", log.String())
	}
}

// TestNeedsInputPushDeferredWhileTyping: a prompt that appears right after
// the user typed is not pushed immediately, but is pushed once the terminal
// has been quiet for inputQuietPeriod while beet still waits.
func TestNeedsInputPushDeferredWhileTyping(t *testing.T) {
	oldQuiet, oldTick, oldIdle := inputQuietPeriod, idleCheckInterval, importIdleTimeout
	inputQuietPeriod, idleCheckInterval, importIdleTimeout = 600*time.Millisecond, 25*time.Millisecond, time.Hour
	defer func() { inputQuietPeriod, idleCheckInterval, importIdleTimeout = oldQuiet, oldTick, oldIdle }()

	var mu sync.Mutex
	var pushes []time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Title") == "Aura: needs input" {
			mu.Lock()
			pushes = append(pushes, time.Now())
			mu.Unlock()
		}
	}))
	defer srv.Close()
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(pushes) }
	waitCount := func(n int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for count() < n && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if count() < n {
			t.Fatalf("got %d pushes, want %d", count(), n)
		}
	}

	prompt := `printf '\342\236\234 Apply, More candidates? '`
	w, job := fakeBeet(t, prompt+`
read a
echo "chose $a"; echo x1; echo x2; echo x3
sleep 0.2
`+prompt+`
read b
echo "chose $b"; echo y1; echo y2; echo y3
`)
	w.notifier = notify.New(srv.URL, "")
	done, _ := runImport(w, job)

	// Nobody has typed yet: the first prompt is pushed right away.
	waitCount(1)

	typed := time.Now()
	if _, err := w.PTY().Write([]byte("a\n")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond) // second prompt is up by now
	if c := count(); c != 1 {
		t.Fatalf("pushed %d times while the user was typing", c)
	}
	waitCount(2)
	mu.Lock()
	delay := pushes[1].Sub(typed)
	mu.Unlock()
	if delay < inputQuietPeriod {
		t.Errorf("deferred push sent after %v, before the quiet period", delay)
	}

	if _, err := w.PTY().Write([]byte("b\n")); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if c := count(); c != 2 {
		t.Errorf("got %d pushes in total, want 2", c)
	}
}

// TestFailedDownloadSession: a failed download that produced tracks keeps
// its session (importable by hand, discarded on retry); one that produced
// nothing is removed.
func TestFailedDownloadSession(t *testing.T) {
	// $out is the value after -o; strip the yt-dlp template to get the session.
	const findSession = `out=""; prev=""
for a in "$@"; do [ "$prev" = "-o" ] && out="$a"; prev="$a"; done
session="${out%%/%(album*}"
`
	for _, c := range []struct {
		name, script string
		keep         bool
	}{
		{"partial playlist", findSession + `mkdir -p "$session/Album"; echo x > "$session/Album/01.opus"; echo "ERROR: item 2 unavailable"; exit 1`, true},
		{"nothing downloaded", findSession + `echo "ERROR: unavailable"; exit 1`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, job := fakeTool(t, "yt-dlp", c.script)
			w.runJob(context.Background(), job)
			got, _ := w.store.GetJob(context.Background(), job.ID)
			if got.Status != db.StatusFailed {
				t.Fatalf("status %s", got.Status)
			}
			_, err := os.Stat(got.SessionDir)
			if kept := err == nil; kept != c.keep {
				t.Errorf("session kept=%v, want %v (log: %q)", kept, c.keep, got.Log)
			}
		})
	}
}
