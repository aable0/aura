package config

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type Config struct {
	Addr           string
	Password       string
	Inbox          string
	Cookies        string
	DataDir        string
	SessionSecret  []byte
	Path           string
	AllowedOrigins []string
	NotifyURL      string
	NotifyToken    string
	PushSubject    string
	DiskWarnGB     float64
}

func Load() (*Config, error) {
	home, _ := os.UserHomeDir()
	// Data and inbox default to directories next to the process, so a bare
	// `AURA_PASSWORD=… ./aura` works anywhere; real installs set both.
	cfg := &Config{
		Addr:           envOr("AURA_ADDR", ":8787"),
		Password:       os.Getenv("AURA_PASSWORD"),
		Inbox:          absPath(envOr("AURA_INBOX", "inbox")),
		Cookies:        envOr("AURA_COOKIES", filepath.Join(home, ".config/yt-dlp/cookies.txt")),
		DataDir:        absPath(envOr("AURA_DATA", "data")),
		Path:           envOr("AURA_PATH", filepath.Join(home, ".local/bin")+":"+filepath.Join(home, ".deno/bin")+":/usr/local/bin:/usr/bin:/bin"),
		AllowedOrigins: splitList(os.Getenv("AURA_ALLOWED_ORIGINS")),
		NotifyURL:      strings.TrimSpace(os.Getenv("AURA_NOTIFY_URL")),
		NotifyToken:    strings.TrimSpace(os.Getenv("AURA_NOTIFY_TOKEN")),
		PushSubject:    strings.TrimSpace(os.Getenv("AURA_PUSH_SUBJECT")),
		DiskWarnGB:     envFloat("AURA_DISK_WARN_GB", 5),
	}
	if cfg.Password == "" {
		return nil, fmt.Errorf("AURA_PASSWORD is required")
	}
	secret := os.Getenv("AURA_SESSION_SECRET")
	if secret == "" {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		cfg.SessionSecret = b
	} else {
		cfg.SessionSecret = []byte(secret)
		if len(cfg.SessionSecret) < 16 {
			return nil, fmt.Errorf("AURA_SESSION_SECRET must be at least 16 bytes")
		}
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.Inbox, 0o755); err != nil {
		return nil, err
	}
	return cfg, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// absPath resolves a relative path against the working directory once, at
// startup, so later comparisons and child processes all see the same path.
func absPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func splitList(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func envFloat(key string, def float64) float64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 {
		return def
	}
	return f
}
