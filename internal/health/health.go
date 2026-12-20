package health

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"aura/internal/config"
)

type CookieInfo struct {
	Path      string `json:"path"`
	Exists    bool   `json:"exists"`
	ExpiresAt *int64 `json:"expires_at,omitempty"`
	Expired   bool   `json:"expired"`
	DaysLeft  *int   `json:"days_left,omitempty"`
	Error     string `json:"error,omitempty"`
}

type ToolInfo struct {
	Name        string `json:"name"`
	Installed   bool   `json:"installed"`
	Version     string `json:"version"`
	Latest      string `json:"latest,omitempty"`
	UpdateAvail bool   `json:"update_available"`
	Error       string `json:"error,omitempty"`
}

type DiskInfo struct {
	Path    string  `json:"path"`
	Total   uint64  `json:"total"`
	Free    uint64  `json:"free"`
	UsedPct float64 `json:"used_pct"`
	Device  uint64  `json:"device"`
	Error   string  `json:"error,omitempty"`
}

type DiskReport struct {
	Inbox    DiskInfo `json:"inbox"`
	Data     DiskInfo `json:"data"`
	WarnFree uint64   `json:"warn_free_bytes"`
	Low      bool     `json:"low"`
}

type Report struct {
	YTDLP   ToolInfo   `json:"ytdlp"`
	Deno    ToolInfo   `json:"deno"`
	Cookies CookieInfo `json:"cookies"`
	Disk    DiskReport `json:"disk"`
}

type Checker struct {
	cfg    *config.Config
	client *http.Client
	ttl    time.Duration

	mu       sync.Mutex
	cached   Report
	cachedAt time.Time
}

func New(cfg *config.Config) *Checker {
	return &Checker{
		cfg: cfg,
		client: &http.Client{
			Timeout: 5 * time.Second,
		},
		ttl: 60 * time.Second,
	}
}

// Report returns a cached report when one is fresher than the TTL, otherwise
// it rebuilds the report. External commands and GitHub requests are never
// repeated within the TTL window.
func (c *Checker) Report(ctx context.Context) Report {
	return c.report(ctx, false)
}

// Refresh always rebuilds the report and updates the cache.
func (c *Checker) Refresh(ctx context.Context) Report {
	return c.report(ctx, true)
}

// Invalidate drops the cached report so the next call rebuilds it.
func (c *Checker) Invalidate() {
	c.mu.Lock()
	c.cachedAt = time.Time{}
	c.mu.Unlock()
}

// collectTimeout bounds one full health check (tool versions, GitHub).
const collectTimeout = 30 * time.Second

func (c *Checker) report(ctx context.Context, force bool) Report {
	c.mu.Lock()
	if !force && !c.cachedAt.IsZero() && time.Since(c.cachedAt) < c.ttl {
		r := c.cached
		c.mu.Unlock()
		return r
	}
	c.mu.Unlock()

	// Detach from the request: a closed dialog must not cancel the checks
	// half-way and leave a report full of "context canceled" in the cache.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), collectTimeout)
	defer cancel()
	r := c.collect(ctx)

	c.mu.Lock()
	c.cached = r
	c.cachedAt = time.Now()
	c.mu.Unlock()
	return r
}

// collect checks the tools concurrently to bound worst-case latency.
func (c *Checker) collect(ctx context.Context) Report {
	var ytdlp, deno ToolInfo
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		ytdlp = c.checkYTDLP(ctx)
	}()
	go func() {
		defer wg.Done()
		deno = c.checkDeno(ctx)
	}()
	wg.Wait()
	return Report{
		YTDLP:   ytdlp,
		Deno:    deno,
		Cookies: c.checkCookies(),
		Disk:    c.checkDisk(),
	}
}

func (c *Checker) checkDisk() DiskReport {
	warnBytes := uint64(c.cfg.DiskWarnGB * float64(1<<30))
	rep := DiskReport{
		Inbox:    c.diskFor(c.cfg.Inbox),
		Data:     c.diskFor(c.cfg.DataDir),
		WarnFree: warnBytes,
	}
	if warnBytes > 0 {
		for _, d := range []DiskInfo{rep.Inbox, rep.Data} {
			if d.Error == "" && d.Total > 0 && d.Free < warnBytes {
				rep.Low = true
			}
		}
	}
	return rep
}

func (c *Checker) diskFor(path string) DiskInfo {
	info, err := diskUsage(path)
	info.Path = path
	if err != nil {
		info.Error = err.Error()
	}
	return info
}

// Cookies returns the current cookie status without disturbing the cache.
func (c *Checker) Cookies() CookieInfo {
	return c.checkCookies()
}

func (c *Checker) checkYTDLP(ctx context.Context) ToolInfo {
	info := ToolInfo{Name: "yt-dlp"}
	out, err := exec.CommandContext(ctx, "yt-dlp", "--version").CombinedOutput()
	if err != nil {
		info.Error = err.Error()
		return info
	}
	info.Installed = true
	info.Version = strings.TrimSpace(string(out))
	latest, err := c.githubLatest(ctx, "yt-dlp/yt-dlp")
	if err != nil {
		info.Error = "latest check: " + err.Error()
		return info
	}
	info.Latest = latest
	info.UpdateAvail = normalizeVer(latest) != normalizeVer(info.Version) && latest != ""
	return info
}

func (c *Checker) checkDeno(ctx context.Context) ToolInfo {
	info := ToolInfo{Name: "deno"}
	out, err := exec.CommandContext(ctx, "deno", "--version").CombinedOutput()
	if err != nil {
		info.Error = err.Error()
		return info
	}
	info.Installed = true
	lines := strings.Split(string(out), "\n")
	if len(lines) > 0 {
		// "deno 2.9.7 (stable, ...)"
		fields := strings.Fields(lines[0])
		if len(fields) >= 2 {
			info.Version = fields[1]
		} else {
			info.Version = strings.TrimSpace(lines[0])
		}
	}
	latest, err := c.githubLatest(ctx, "denoland/deno")
	if err != nil {
		info.Error = "latest check: " + err.Error()
		return info
	}
	info.Latest = strings.TrimPrefix(latest, "v")
	info.UpdateAvail = normalizeVer(info.Latest) != normalizeVer(info.Version) && info.Latest != ""
	return info
}

func (c *Checker) githubLatest(ctx context.Context, repo string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/"+repo+"/releases/latest", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "aura")
	resp, err := c.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("github %d: %s", resp.StatusCode, string(b))
	}
	var payload struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", err
	}
	return payload.TagName, nil
}

func normalizeVer(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	return v
}

func (c *Checker) checkCookies() CookieInfo {
	info := CookieInfo{Path: c.cfg.Cookies}
	f, err := os.Open(c.cfg.Cookies)
	if err != nil {
		info.Error = err.Error()
		return info
	}
	defer f.Close()
	info.Exists = true

	var soonestFuture int64
	var latestAny int64
	foundAny := false
	foundFuture := false
	now := time.Now().Unix()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimPrefix(strings.TrimSpace(sc.Text()), "#HttpOnly_")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 7 {
			continue
		}
		exp, err := strconv.ParseInt(parts[4], 10, 64)
		if err != nil || exp <= 0 {
			continue
		}
		if !foundAny || exp > latestAny {
			latestAny = exp
			foundAny = true
		}
		if exp >= now && (!foundFuture || exp < soonestFuture) {
			soonestFuture = exp
			foundFuture = true
		}
	}
	if !foundAny {
		info.Error = "no expiry timestamps found"
		return info
	}
	chosen := latestAny
	if foundFuture {
		chosen = soonestFuture
	}
	info.ExpiresAt = &chosen
	days := int((chosen - now) / 86400)
	info.DaysLeft = &days
	info.Expired = !foundFuture
	return info
}

// ErrInvalidCookies is returned by SaveCookies when the upload is not a
// Netscape-format cookies.txt.
var ErrInvalidCookies = errors.New("not a Netscape cookies.txt (no tab-separated cookie lines)")

// maxCookieBytes bounds an uploaded cookies file.
const maxCookieBytes = 8 << 20

// validCookies reports whether b looks like a Netscape cookies.txt: at least
// one non-comment line with 7 tab-separated fields. "#HttpOnly_" prefixed
// lines are real cookies, not comments.
func validCookies(b []byte) bool {
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimRight(line, "\r")
		line = strings.TrimPrefix(line, "#HttpOnly_")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if len(strings.Split(line, "\t")) >= 7 {
			return true
		}
	}
	return false
}

// SaveCookies validates and atomically replaces the cookie file, so a wrong
// upload can never clobber working cookies.
func (c *Checker) SaveCookies(r io.Reader) error {
	b, err := io.ReadAll(io.LimitReader(r, maxCookieBytes+1))
	if err != nil {
		return err
	}
	if len(b) > maxCookieBytes || !validCookies(b) {
		return ErrInvalidCookies
	}
	dir := filepath.Dir(c.cfg.Cookies)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "cookies-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, c.cfg.Cookies); err != nil {
		return err
	}
	c.Invalidate()
	return nil
}

func (c *Checker) TestCookies(ctx context.Context) (string, error) {
	// Lightweight probe: list formats for a known YTM track; should work with valid premium cookies.
	args := []string{"-F", "--playlist-end", "1"}
	if _, err := os.Stat(c.cfg.Cookies); err == nil {
		args = append(args, "--cookies", c.cfg.Cookies)
	}
	args = append(args, "https://music.youtube.com/watch?v=lYBUbBu4W08")
	return runTool(ctx, "yt-dlp", args...)
}

// runTool runs a maintenance command and returns its combined output. A
// context deadline is reported as a timeout rather than "signal: killed", and
// WaitDelay stops a child that outlives the killed parent (yt-dlp's deno
// challenge solver) from holding the output pipe and blocking the request.
func runTool(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("%s timed out; the server may be busy (e.g. a download or import is running), try again", name)
	}
	return string(out), err
}

func (c *Checker) UpdateYTDLP(ctx context.Context) (string, error) {
	out, err := runTool(ctx, "pipx", "upgrade", "yt-dlp")
	c.Invalidate()
	return out, err
}

func (c *Checker) UpdateDeno(ctx context.Context) (string, error) {
	out, err := runTool(ctx, "deno", "upgrade")
	c.Invalidate()
	return out, err
}
