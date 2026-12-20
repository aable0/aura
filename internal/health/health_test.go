package health

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestRunToolTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	// The backgrounded sleep keeps the output pipe open after sh is killed,
	// like yt-dlp's deno solver child; WaitDelay must still return promptly.
	_, err := runTool(ctx, "sh", "-c", "sleep 30 & sleep 30")
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("want timeout error, got %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("runTool blocked for %v after the deadline", d)
	}
}

func TestRunToolPassesThroughFailure(t *testing.T) {
	out, err := runTool(context.Background(), "sh", "-c", "echo hi; exit 3")
	if err == nil || strings.Contains(err.Error(), "timed out") {
		t.Fatalf("want plain exit error, got %v", err)
	}
	if out != "hi\n" {
		t.Fatalf("output = %q", out)
	}
}
