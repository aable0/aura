package queue

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"aura/internal/config"
	"aura/internal/db"
	"aura/internal/notify"
	"aura/internal/ptyhub"
)

// ErrNotCancellable is returned when a job is in a terminal state.
var ErrNotCancellable = errors.New("job is not cancellable")

type LogHub struct {
	mu   sync.Mutex
	subs map[int64]map[chan string]struct{}
}

func NewLogHub() *LogHub {
	return &LogHub{subs: make(map[int64]map[chan string]struct{})}
}

// logSubBuffer is how many chunks a slow subscriber may lag before chunks are
// dropped for it.
const logSubBuffer = 256

// SubscribeSnapshot takes a snapshot of the log so far and subscribes to new
// output atomically with respect to Append, so a chunk is never both in the
// snapshot and on the channel, nor in neither.
func (h *LogHub) SubscribeSnapshot(jobID int64, snap func() string) (string, <-chan string, func()) {
	ch := make(chan string, logSubBuffer)
	h.mu.Lock()
	var history string
	if snap != nil {
		history = snap()
	}
	if h.subs[jobID] == nil {
		h.subs[jobID] = make(map[chan string]struct{})
	}
	h.subs[jobID][ch] = struct{}{}
	h.mu.Unlock()
	return history, ch, func() {
		h.mu.Lock()
		delete(h.subs[jobID], ch)
		if len(h.subs[jobID]) == 0 {
			delete(h.subs, jobID)
		}
		h.mu.Unlock()
		close(ch)
	}
}

// Append runs persist (which stores the chunk) and fans the chunk out to
// subscribers under one lock, pairing with SubscribeSnapshot.
func (h *LogHub) Append(jobID int64, line string, persist func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if persist != nil {
		persist()
	}
	for ch := range h.subs[jobID] {
		select {
		case ch <- line:
		default:
		}
	}
}

type Worker struct {
	cfg      *config.Config
	store    *db.Store
	logs     *LogHub
	notifier *notify.Notifier
	cancel   context.CancelFunc
	loopDone chan struct{}

	mu        sync.Mutex
	current   int64
	pty       *ptyhub.Session
	jobCancel context.CancelFunc
	prompt    *Prompt // beets' open question, if it could be parsed
	promptSeq int64
}

func NewWorker(cfg *config.Config, store *db.Store, logs *LogHub, notifier *notify.Notifier) *Worker {
	return &Worker{cfg: cfg, store: store, logs: logs, notifier: notifier}
}

func (w *Worker) Start(ctx context.Context) {
	ctx, w.cancel = context.WithCancel(ctx)
	w.loopDone = make(chan struct{})
	go func() {
		defer close(w.loopDone)
		w.loop(ctx)
	}()
}

// stopTimeout bounds how long Stop waits for the running job to unwind.
const stopTimeout = 5 * time.Second

// Stop cancels the worker and waits (bounded) for the loop to exit, so the
// running job's goroutines are done before the store is closed. A job
// interrupted this way keeps its in-flight status on disk; ResetInterrupted
// marks it "interrupted by restart" on the next start.
func (w *Worker) Stop() {
	if w.cancel != nil {
		w.cancel()
	}
	w.mu.Lock()
	if w.jobCancel != nil {
		w.jobCancel()
	}
	if w.pty != nil {
		w.pty.Close()
	}
	w.mu.Unlock()
	if w.loopDone != nil {
		select {
		case <-w.loopDone:
		case <-time.After(stopTimeout):
		}
	}
}

func (w *Worker) Current() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.current
}

// Prompt returns a copy of the question beets is waiting on, or nil.
func (w *Worker) Prompt() *Prompt {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.prompt == nil {
		return nil
	}
	cp := *w.prompt
	return &cp
}

// setPrompt records the parsed question for job id (nil once it is gone). A
// question that differs from the open one, or follows a gap, gets a new Seq.
func (w *Worker) setPrompt(id int64, p *Prompt) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if p == nil || w.current != id {
		w.prompt = nil
		return
	}
	if w.prompt != nil && samePrompt(w.prompt, p) {
		return
	}
	w.promptSeq++
	p.Seq, p.JobID = w.promptSeq, id
	w.prompt = p
}

// ErrPromptGone means the question an answer was meant for is no longer
// open: it was answered already, or beets moved on.
var ErrPromptGone = errors.New("that question is no longer open")

// Answer types answer plus Enter into beet, but only while the question
// with this seq is still the open one, so a repeated tap cannot answer the
// next question too.
func (w *Worker) Answer(id, seq int64, answer string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.current != id || w.pty == nil || w.prompt == nil || w.prompt.Seq != seq {
		return ErrPromptGone
	}
	if _, err := w.pty.Write([]byte(answer + "\r")); err != nil {
		return err
	}
	w.prompt = nil
	return nil
}

func (w *Worker) PTY() *ptyhub.Session {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.pty
}

func (w *Worker) CancelJob(id int64) error {
	job, err := w.store.GetJob(context.Background(), id)
	if err != nil {
		return err
	}
	switch job.Status {
	case db.StatusQueued, db.StatusDownloading, db.StatusImporting, db.StatusNeedsInput:
	default:
		return ErrNotCancellable
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.current == id {
		if w.jobCancel != nil {
			w.jobCancel()
		}
		if w.pty != nil {
			w.pty.Close()
		}
	}
	return w.store.UpdateJob(context.Background(), id, map[string]any{
		"status": db.StatusCancelled,
		"error":  "cancelled",
	})
}

func (w *Worker) loop(ctx context.Context) {
	_ = w.store.ResetInterrupted(ctx)
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			job, err := w.store.NextQueued(ctx)
			if err != nil || job == nil {
				continue
			}
			w.runJob(ctx, job)
			if ctx.Err() != nil {
				return // shutting down: the job was interrupted, not finished
			}
			w.notifyJob(ctx, job.ID)
		}
	}
}

// notifyJob pushes a notification for the job's current status. The notifier
// ignores statuses it does not handle; terminal states and needs_input are
// covered. Cancelled-while-queued jobs never reach runJob and are not notified.
// The job is snapshotted now but sent in the background, so a slow push
// server never stalls the job loop or the PTY output watcher.
func (w *Worker) notifyJob(ctx context.Context, id int64) {
	if !w.notifier.Enabled() {
		return
	}
	job, err := w.store.GetJob(ctx, id)
	if err != nil {
		return
	}
	go w.notifier.Notify(context.WithoutCancel(ctx), job)
}

func (w *Worker) runJob(parent context.Context, job *db.Job) {
	jobCtx, cancel := context.WithCancel(parent)
	w.mu.Lock()
	w.current = job.ID
	w.jobCancel = cancel
	w.mu.Unlock()
	defer func() {
		cancel()
		w.mu.Lock()
		w.current = 0
		w.jobCancel = nil
		w.pty = nil
		w.prompt = nil
		w.mu.Unlock()
	}()

	appendLog := func(s string) {
		if !strings.HasSuffix(s, "\n") {
			s += "\n"
		}
		w.logs.Append(job.ID, s, func() {
			_ = w.store.AppendLog(jobCtx, job.ID, s)
		})
	}

	stamp := time.Now().Format("20060102-150405")
	session := filepath.Join(w.cfg.Inbox, fmt.Sprintf("%s%s-job%d", sessionPrefix, stamp, job.ID))
	if err := os.MkdirAll(session, 0o755); err != nil {
		_ = w.store.UpdateJob(jobCtx, job.ID, map[string]any{
			"status": db.StatusFailed,
			"error":  err.Error(),
		})
		return
	}
	_ = w.store.UpdateJob(jobCtx, job.ID, map[string]any{
		"status":      db.StatusDownloading,
		"session_dir": session,
		"progress":    0.0,
		"error":       "",
	})
	appendLog(fmt.Sprintf("==> downloading into %s", session))

	if err := w.download(jobCtx, job, session, appendLog); err != nil {
		if parent.Err() != nil {
			return // shutdown, not a user cancel; see Stop
		}
		status := db.StatusFailed
		if jobCtx.Err() != nil {
			status = db.StatusCancelled
		}
		_ = w.store.UpdateJob(context.Background(), job.ID, map[string]any{
			"status":   status,
			"error":    err.Error(),
			"progress": 0.0,
			"waiting":  false,
		})
		appendLog("download error: " + err.Error())
		// yt-dlp keeps going past a failed playlist item and exits non-zero
		// at the end, so a failed download may still hold finished tracks
		// worth importing by hand: keep those (a retry discards them). A
		// cancelled or empty session holds nothing useful.
		if status == db.StatusFailed && hasAudio(session) {
			appendLog("session kept (some tracks downloaded): " + session)
		} else if err := os.RemoveAll(session); err != nil {
			appendLog("cleanup failed: " + err.Error())
		} else {
			appendLog("session removed: " + session)
		}
		return
	}

	fields := map[string]any{
		"status":  db.StatusImporting,
		"waiting": false,
	}
	// A job queued from search already has the album's real title; the
	// directory name is a filesystem-safe (or, with no album tag, track) name.
	if job.Title == "" {
		if title := detectTitle(session); title != "" {
			fields["title"] = title
		}
	}
	_ = w.store.UpdateJob(jobCtx, job.ID, fields)
	appendLog("==> beet import " + session)

	if err := w.importBeet(jobCtx, job, session, appendLog); err != nil {
		if parent.Err() != nil {
			return // shutdown, not a user cancel; see Stop
		}
		status := db.StatusFailed
		if jobCtx.Err() != nil {
			status = db.StatusCancelled
		}
		_ = w.store.UpdateJob(context.Background(), job.ID, map[string]any{
			"status":   status,
			"error":    err.Error(),
			"progress": 0.0,
			"waiting":  false,
		})
		appendLog("import error: " + err.Error())
		return
	}

	if cleanupSession(session, appendLog) {
		// beets exited cleanly but never moved the audio out of the session,
		// so the album is not actually available to Navidrome. Surface it as a
		// failure: that fires the notification and exposes the retry button.
		appendLog("==> failed: import incomplete")
		_ = w.store.UpdateJob(context.Background(), job.ID, map[string]any{
			"status":   db.StatusFailed,
			"error":    "import incomplete: audio files left in session dir",
			"progress": 0.0,
			"waiting":  false,
		})
		return
	}
	appendLog("==> done")
	_ = w.store.UpdateJob(context.Background(), job.ID, map[string]any{
		"status":   db.StatusDone,
		"error":    "",
		"progress": 0.0,
		"waiting":  false,
	})
}

func (w *Worker) download(ctx context.Context, job *db.Job, session string, appendLog func(string)) error {
	args := []string{
		"--newline",
		"-f", "bestaudio/best",
		"-S", "abr",
		"--extract-audio",
		"--embed-metadata",
		"--embed-thumbnail",
		"--convert-thumbnails", "jpg",
		"--parse-metadata", "playlist_index:%(track_number)s",
		"-o", filepath.Join(session, "%(album,playlist_title)s/%(title)s.%(ext)s"),
	}
	// Pass the cookie file the health panel manages explicitly instead of
	// relying on a yt-dlp config file pointing at the same path.
	if _, err := os.Stat(w.cfg.Cookies); err == nil {
		args = append(args, "--cookies", w.cfg.Cookies)
	}
	args = append(args, "--", job.URL)
	cmd := exec.CommandContext(ctx, "yt-dlp", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	item, total := 0, 0
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if m := itemRe.FindStringSubmatch(line); m != nil {
			item, _ = strconv.Atoi(m[1])
			total, _ = strconv.Atoi(m[2])
			continue
		}
		if m := progressRe.FindStringSubmatch(line); m != nil {
			if pct, err := strconv.ParseFloat(m[1], 64); err == nil {
				w.store.SetProgress(ctx, job.ID, overallProgress(pct, item, total))
			}
			continue
		}
		appendLog(line)
	}
	return cmd.Wait()
}

// overallProgress maps a per-item download percentage onto the whole playlist
// so the bar does not jump to 100% for every track of an album.
func overallProgress(pct float64, item, total int) float64 {
	if total <= 0 || item <= 0 || item > total {
		return pct
	}
	return (float64(item-1) + pct/100) / float64(total) * 100
}

var (
	// progressRe matches yt-dlp's "[download]  42.3%" lines, which only appear
	// as discrete lines when yt-dlp runs with --newline.
	progressRe = regexp.MustCompile(`^\[download\]\s+([0-9]+(?:\.[0-9]+)?)%`)
	// itemRe matches "[download] Downloading item 3 of 10" for playlists.
	itemRe = regexp.MustCompile(`^\[download\] Downloading item (\d+) of (\d+)`)
)

// ansiRe strips terminal control sequences so prompt matching sees plain text.
// beets colourises individual characters, so sequences must be *removed*:
// replacing them with whitespace splits the very words we match on
// ("enter search" -> "e nter search").
var ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

// oscRe and escRe cover the remaining escape families beets/curtsies can emit
// (window titles, charset designation).
var (
	oscRe     = regexp.MustCompile(`\x1b\][^\x07]*\x07`)
	escRe     = regexp.MustCompile(`\x1b(?:[()*+][0-9A-Za-z]|[@-Z\\-_])`)
	ctrlRe    = regexp.MustCompile(`[\x00-\x08\x0b\x0c\x0e-\x1a\x1c-\x1f]`)
	partialRe = regexp.MustCompile(`\x1b(\[[0-9;?]*|[^\x1b]?)$`)
)

// sanitizeTerminal turns raw PTY output into text that reads sensibly in the
// plain-text log pane. The xterm panel keeps receiving the raw stream.
func sanitizeTerminal(s string) string {
	s = oscRe.ReplaceAllString(s, "")
	s = ansiRe.ReplaceAllString(s, "")
	s = escRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return ctrlRe.ReplaceAllString(s, "")
}

// splitPartialEsc returns the prefix that is safe to sanitise plus a trailing
// fragment of an escape sequence that PTY chunk boundaries may have cut in
// half. The fragment is prepended to the next chunk before sanitising.
func splitPartialEsc(s string) (string, string) {
	if m := partialRe.FindStringIndex(s); m != nil && m[1] == len(s) {
		return s[:m[0]], s[m[0]:]
	}
	return s, ""
}

// promptWindowBytes bounds how much recent de-colourised beet output is kept.
const promptWindowBytes = 2048

// beetPromptTokens are lowercased phrases that only appear in beets'
// interactive import prompts. The first candidate menu does NOT contain
// "more candidates" (that appears only after a match is chosen), so several
// distinct phrases must be listed.
var beetPromptTokens = []string{
	// beets' input_options() starts every generated prompt with U+279C, so
	// this catches menus that have no dedicated phrase below (e.g. the
	// duplicate-album "Skip new, Keep all, Remove old, Merge all?").
	"➜",
	"skip new",
	"merge all",
	"resume (y/n)",
	"enter one of",
	"enter y or n",
	"release id:",
	"recording id:",
	"# selection",
	"more candidates",
	"no candidates",
	"enter search",
	"group albums",
	"use as-is",
	"as tracks",
	"enter id",
	"apply these changes",
	"do you want to",
	"enter selection",
	"enter new value",
	"skip the rest of this album",
	"enter text, or type",
}

// beetPromptWaiting inspects the tail of recent beet output for an interactive
// prompt. Prompts wrap across terminal lines and arrive in several PTY reads,
// so the last few non-empty lines are joined before matching. Once beet is
// answered, new lines push the prompt out of that window and detection stops.
func beetPromptWaiting(buf []byte) bool {
	lines := strings.Split(string(buf), "\n")
	end := len(lines)
	for end > 0 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	if end == 0 {
		return false
	}
	start := end - 3
	if start < 0 {
		start = 0
	}
	joined := strings.ToLower(strings.Join(strings.Fields(strings.Join(lines[start:end], " ")), " "))
	for _, tok := range beetPromptTokens {
		if strings.Contains(joined, tok) {
			return true
		}
	}
	// Manual search asks via bare input_() prompts. Match only a final line
	// that is exactly the prompt: "  * Artist: Name" also appears in normal
	// match output.
	switch strings.ToLower(strings.TrimSpace(lines[end-1])) {
	case "artist:", "album:", "track:":
		return true
	}
	return false
}

// Stall watchdog: beets may stop at a prompt this package does not recognise.
// If it prints nothing for importIdleTimeout, the job is flagged as waiting
// (and notified) so it never sits silently "importing" forever.
var (
	importIdleTimeout = 5 * time.Minute
	idleCheckInterval = 30 * time.Second
)

// inputQuietPeriod defers needs_input pushes while someone has typed into the
// terminal recently (they are already at the prompt). A deferred push is sent
// once the terminal has been quiet that long and beet is still waiting.
var inputQuietPeriod = time.Minute

// beetOutput turns raw PTY chunks into plain text and tracks, over a window
// of recent output, whether beet is sitting at an interactive prompt.
type beetOutput struct {
	window []byte
	carry  string
}

// feed consumes one raw PTY chunk and returns its plain-text form plus
// whether beet now appears to be waiting for input.
func (b *beetOutput) feed(chunk []byte) (plain string, waiting bool) {
	safe, next := splitPartialEsc(b.carry + string(chunk))
	b.carry = next
	plain = sanitizeTerminal(safe)
	b.window = append(b.window, plain...)
	if len(b.window) > promptWindowBytes {
		b.window = append([]byte(nil), b.window[len(b.window)-promptWindowBytes:]...)
	}
	return plain, beetPromptWaiting(b.window)
}

// flush returns whatever trailing fragment was held back for the next chunk.
func (b *beetOutput) flush() string {
	tail := sanitizeTerminal(b.carry)
	b.carry = ""
	return tail
}

func (w *Worker) importBeet(ctx context.Context, job *db.Job, session string, appendLog func(string)) error {
	cmd := exec.Command("beet", "import", session)
	// PATH already has AURA_PATH prepended (main.go), so only TERM is added.
	cmd.Env = append(os.Environ(), "TERM=xterm-256color")
	sess, err := ptyhub.Start(cmd)
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.pty = sess
	w.mu.Unlock()

	ch, unsub := sess.Subscribe()
	processed := make(chan struct{})

	// Watch beet's output: flip to needs_input (and notify once) when an
	// interactive prompt appears, and back to importing once it is answered.
	// The log pane gets sanitised text (no ANSI soup); the xterm panel keeps
	// receiving the raw stream via its own subscription.
	go func() {
		defer close(processed)
		var out beetOutput
		pendingPush := false
		tryPush := func() {
			if pendingPush && time.Since(sess.LastInput()) > inputQuietPeriod {
				pendingPush = false
				w.notifyJob(ctx, job.ID)
			}
		}
		flagWaiting := func() {
			if w.store.SetStatus(ctx, job.ID, db.StatusNeedsInput, true) {
				pendingPush = true
			}
			tryPush()
		}
		ticker := time.NewTicker(idleCheckInterval)
		defer ticker.Stop()
		lastOutput := time.Now()
		waiting, idleFlagged := false, false
		for {
			select {
			case chunk, ok := <-ch:
				if !ok {
					if tail := out.flush(); tail != "" {
						appendLog(tail)
					}
					return
				}
				lastOutput = time.Now()
				idleFlagged = false
				var plain string
				plain, waiting = out.feed(chunk)
				if plain != "" {
					appendLog(plain)
				}
				if waiting {
					w.setPrompt(job.ID, parseBeetPrompt(out.window))
				} else {
					w.setPrompt(job.ID, nil)
				}
				switch {
				case waiting:
					flagWaiting()
				case strings.TrimSpace(plain) != "":
					w.store.SetStatus(ctx, job.ID, db.StatusImporting, false)
					pendingPush = false // answered before the push went out
				}
			case <-ticker.C:
				tryPush()
				if waiting || idleFlagged || time.Since(lastOutput) < importIdleTimeout {
					continue
				}
				idleFlagged = true
				appendLog(fmt.Sprintf("==> beet silent for %s; it may be waiting for input", importIdleTimeout.Round(time.Second)))
				flagWaiting()
			}
		}
	}()
	// Close subscriber channel and drain any buffered chunks before returning,
	// so a trailing status flip cannot override the caller's terminal status.
	defer func() { unsub(); <-processed }()

	select {
	case <-ctx.Done():
		sess.Close()
		return ctx.Err()
	case <-sess.Done():
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Wait briefly for the reader loop to flush any final output.
		select {
		case <-sess.Drained():
		case <-time.After(500 * time.Millisecond):
		}
		if err := sess.WaitErr(); err != nil {
			return fmt.Errorf("beet import exited: %w", err)
		}
		return nil
	}
}

func isAudioExt(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".opus", ".m4a", ".webm", ".mp3", ".flac", ".ogg":
		return true
	}
	return false
}

// firstAudioName returns the base name (without extension) of the first audio
// file found directly under dir, or "".
func firstAudioName(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if !e.IsDir() && isAudioExt(e.Name()) {
			return strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
		}
	}
	return ""
}

func detectTitle(session string) string {
	entries, err := os.ReadDir(session)
	if err != nil {
		return ""
	}
	var fallback string
	for _, e := range entries {
		if e.IsDir() {
			name := e.Name()
			// yt-dlp emits "NA" when the album/playlist tag is missing.
			if name != "" && name != "NA" {
				return name
			}
			if fallback == "" {
				fallback = firstAudioName(filepath.Join(session, name))
			}
			continue
		}
		if fallback == "" && isAudioExt(e.Name()) {
			fallback = strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
		}
	}
	return fallback
}

// sessionPrefix names per-job download directories under the inbox.
const sessionPrefix = "incoming-"

// DiscardSession deletes the download directory a finished job left behind
// (e.g. audio from an incomplete import). It refuses anything that is not a
// direct incoming-* child of the inbox, and the job currently running.
func (w *Worker) DiscardSession(job *db.Job) error {
	if job == nil || job.SessionDir == "" {
		return nil
	}
	if w.Current() == job.ID {
		return errors.New("job is running")
	}
	dir := filepath.Clean(job.SessionDir)
	if filepath.Dir(dir) != filepath.Clean(w.cfg.Inbox) || !strings.HasPrefix(filepath.Base(dir), sessionPrefix) {
		return fmt.Errorf("refusing to remove %s: not an inbox session dir", dir)
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return os.RemoveAll(dir)
}

// hasAudio reports whether any audio file exists anywhere under dir.
func hasAudio(dir string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || found {
			return nil
		}
		if !d.IsDir() && isAudioExt(path) {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// cleanupSession removes the download session once beets has consumed it.
// With beets' import.move enabled a successful import leaves no audio files
// behind, so files remaining means the import did not actually complete
// (e.g. it was interrupted at a prompt). Returns true when files were kept.
func cleanupSession(session string, appendLog func(string)) bool {
	if hasAudio(session) {
		appendLog("session kept (audio files remain): " + session)
		return true
	}
	if err := os.RemoveAll(session); err != nil {
		// beets consumed the audio; only the (now stray) directory remains.
		appendLog("cleanup failed: " + err.Error())
	} else {
		appendLog("session cleaned: " + session)
	}
	return false
}
