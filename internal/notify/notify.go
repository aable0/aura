// Package notify tells the user about job events: it posts to an
// ntfy-compatible endpoint and/or sends Web Push to subscribed browsers.
package notify

import (
	"context"
	"log"
	"net/http"
	"strings"
	"time"

	"aura/internal/db"
	"aura/internal/push"
)

// Notifier posts job events to an ntfy topic URL (e.g.
// https://ntfy.sh/aura-xyz) and to Web Push subscribers. A nil receiver, or
// one with neither an ntfy URL nor push subscribers, does nothing.
type Notifier struct {
	url    string
	token  string
	client *http.Client
	push   *push.Service
}

func New(url, token string) *Notifier {
	return &Notifier{
		url:   strings.TrimRight(url, "/"),
		token: token,
		client: &http.Client{
			Timeout: 10 * time.Second,
		},
	}
}

// WithPush also delivers every notification to p's Web Push subscribers.
func (n *Notifier) WithPush(p *push.Service) *Notifier {
	n.push = p
	return n
}

func (n *Notifier) Enabled() bool {
	return n != nil && (n.url != "" || n.push.Count() > 0)
}

type message struct {
	title, body    string
	priority, tags string // ntfy headers
}

// messageFor maps a job to its notification; ok is false for statuses that
// are not notified.
func messageFor(job *db.Job) (m message, ok bool) {
	name := job.Title
	if name == "" {
		name = job.URL
	}
	switch job.Status {
	case db.StatusDone:
		m = message{title: "Aura: done", priority: "3", tags: "white_check_mark"}
	case db.StatusFailed:
		m = message{title: "Aura: failed", priority: "4", tags: "warning"}
	case db.StatusCancelled:
		m = message{title: "Aura: cancelled", priority: "2", tags: "no_entry_sign"}
	case db.StatusNeedsInput:
		m = message{title: "Aura: needs input", priority: "4", tags: "hourglass"}
	default:
		return m, false
	}
	m.body = name
	if job.Error != "" {
		m.body += "\n" + job.Error
	}
	return m, true
}

// Notify sends a notification for a terminal or needs_input job status.
// Other statuses and an unconfigured notifier are no-ops.
func (n *Notifier) Notify(ctx context.Context, job *db.Job) {
	if !n.Enabled() || job == nil {
		return
	}
	m, ok := messageFor(job)
	if !ok {
		return
	}
	if n.url != "" {
		n.ntfy(ctx, m)
	}
	if n.push.Count() > 0 {
		_, err := n.push.Send(ctx, push.Message{
			Title:  m.title,
			Body:   m.body,
			URL:    "/",
			Urgent: job.Status == db.StatusNeedsInput || job.Status == db.StatusFailed,
		})
		if err != nil {
			log.Printf("web push for job %d: %v", job.ID, err)
		}
	}
}

func (n *Notifier) ntfy(ctx context.Context, m message) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, strings.NewReader(m.body))
	if err != nil {
		return
	}
	// Header values must be ASCII; the UTF-8 title travels in the body.
	req.Header.Set("Title", m.title)
	req.Header.Set("Priority", m.priority)
	req.Header.Set("Tags", m.tags)
	if n.token != "" {
		req.Header.Set("Authorization", "Bearer "+n.token)
	}

	resp, err := n.client.Do(req)
	if err != nil {
		return
	}
	_ = resp.Body.Close()
}
