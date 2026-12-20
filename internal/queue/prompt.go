package queue

import (
	"regexp"
	"strings"
	"unicode"
)

// Prompt is beets' current interactive question in a form the UI can offer
// as buttons. It lives in memory only, like download progress.
type Prompt struct {
	// Seq changes every time a new question appears (also when beets asks
	// the very same question again), so an answer can name the question it
	// was meant for.
	Seq   int64  `json:"seq"`
	JobID int64  `json:"job_id"`
	Text  string `json:"text"`
	// Options are the menu choices; Key is what to type (without Enter).
	Options []PromptOption `json:"options,omitempty"`
	// Candidates are the numbered matches of a "# selection" menu.
	Candidates []PromptOption `json:"candidates,omitempty"`
	// Free means beets wants typed text (a search term, an ID, …).
	Free bool `json:"free,omitempty"`
}

type PromptOption struct {
	Key     string `json:"key"`
	Label   string `json:"label"`
	Detail  string `json:"detail,omitempty"`
	Default bool   `json:"default,omitempty"`
}

// menuLookback is how many lines a wrapped menu may span (a 30-column
// terminal wraps the full candidate menu over about eight).
const menuLookback = 10

var (
	candidateRe = regexp.MustCompile(`^\s*(\d+)\.\s+(.+?)\s*$`)
	defaultRe   = regexp.MustCompile(`\(default (\d+)\)`)
	yesNoRe     = regexp.MustCompile(`(?i)\(\s*(y)\s*/\s*(n)\s*\)\s*\?$|enter y or n:$`)
	bracketRe   = regexp.MustCompile(`^\[(\pL)\](.*)$`)
)

// parseBeetPrompt reads the question beets is waiting on from the tail of its
// de-colourised output. It returns nil when the tail is not a question it can
// break into choices or a text field, and also once something has been typed
// after the question (it has been answered, or is being answered).
func parseBeetPrompt(buf []byte) *Prompt {
	lines := strings.Split(string(buf), "\n")
	end := len(lines)
	for end > 0 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	if end == 0 {
		return nil
	}
	// A generated menu starts with "➜" and beets wraps it to the terminal
	// width: two lines at 80 columns, more once a phone has resized the PTY.
	// Stop at an earlier question (a line with "?" before the last one).
	start := end - 1
	for i := end - 1; i >= 0 && i >= end-menuLookback; i-- {
		if strings.Contains(lines[i], "➜") {
			start = i
			break
		}
		if i < end-1 && strings.Contains(lines[i], "?") {
			break
		}
	}
	text := strings.Join(strings.Fields(strings.Join(lines[start:end], " ")), " ")
	text = strings.TrimSpace(strings.TrimPrefix(text, "➜"))
	if i := strings.Index(text, "?"); i >= 0 && i < len(text)-1 {
		// An earlier, answered question sits in the same lines (e.g. "aBort? x"
		// then "Enter one of …:"): only the last line is the current one.
		start = end - 1
		text = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[start]), "➜"))
	}
	if text == "" {
		return nil
	}
	p := &Prompt{Text: text}

	if m := yesNoRe.FindStringSubmatch(text); m != nil {
		def := strings.Contains(text, "(Y/") || strings.Contains(text, "(Y /")
		p.Options = []PromptOption{
			{Key: "y", Label: "Yes", Default: def},
			{Key: "n", Label: "No", Default: !def && strings.Contains(text, "/N)")},
		}
		return p
	}

	switch {
	case strings.HasSuffix(text, "?"):
		for _, part := range strings.Split(strings.TrimSuffix(text, "?"), ",") {
			part = strings.TrimSpace(part)
			if strings.HasPrefix(part, "# selection") {
				p.Candidates = parseCandidates(lines[:start], part)
				continue
			}
			if o, ok := menuOption(part); ok {
				p.Options = append(p.Options, o)
			}
		}
		if len(p.Options) == 0 && len(p.Candidates) == 0 {
			return nil
		}
		return p
	case strings.HasSuffix(text, ":"):
		// "Enter release ID:", "Artist:", "Enter one of 1-5, S, U: ", …
		p.Free = true
		return p
	}
	// Anything else, including a question followed by typed input.
	return nil
}

// menuOption turns one beets menu entry into a button. beets marks the key by
// capitalising it ("aBort", "enter Id") or, for the default, in brackets
// ("[A]pply").
func menuOption(part string) (PromptOption, bool) {
	if m := bracketRe.FindStringSubmatch(part); m != nil {
		return PromptOption{
			Key:     strings.ToLower(m[1]),
			Label:   sentenceCase(m[1] + m[2]),
			Default: true,
		}, true
	}
	for _, r := range part {
		if unicode.IsUpper(r) {
			return PromptOption{Key: string(unicode.ToLower(r)), Label: sentenceCase(part)}, true
		}
	}
	return PromptOption{}, false
}

func sentenceCase(s string) string {
	s = strings.ToLower(s)
	for i, r := range s {
		return string(unicode.ToUpper(r)) + s[i+len(string(r)):]
	}
	return s
}

// parseCandidates collects the numbered matches printed above a "# selection"
// menu, with the indented line under each as its detail.
func parseCandidates(above []string, part string) []PromptOption {
	def := ""
	if m := defaultRe.FindStringSubmatch(part); m != nil {
		def = m[1]
	}
	// Walk back to the "Candidates:" header (or the start of the window).
	first := 0
	for i := len(above) - 1; i >= 0; i-- {
		if strings.TrimSpace(above[i]) == "Candidates:" {
			first = i + 1
			break
		}
	}
	var out []PromptOption
	for _, line := range above[first:] {
		if m := candidateRe.FindStringSubmatch(line); m != nil {
			out = append(out, PromptOption{Key: m[1], Label: m[2], Default: m[1] == def})
			continue
		}
		if n := len(out); n > 0 && out[n-1].Detail == "" && strings.TrimSpace(line) != "" {
			out[n-1].Detail = strings.TrimSpace(line)
		}
	}
	return out
}

// samePrompt reports whether two parsed prompts ask the same thing.
func samePrompt(a, b *Prompt) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Text == b.Text && len(a.Candidates) == len(b.Candidates)
}
