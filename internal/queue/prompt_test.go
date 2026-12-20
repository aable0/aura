package queue

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func keys(opts []PromptOption) []string {
	out := make([]string, len(opts))
	for i, o := range opts {
		out[i] = o.Key + "=" + o.Label
	}
	return out
}

func TestParseBeetPromptMenus(t *testing.T) {
	cases := []struct {
		name       string
		buf        string
		options    []string
		candidates []string
		free       bool
	}{
		{
			name:       "candidate list",
			buf:        candidateList,
			options:    []string{"s=Skip", "u=Use as-is", "t=As tracks", "g=Group albums", "e=Enter search", "i=Enter id", "b=Abort"},
			candidates: []string{"1=85.2% Artist - Album", "2=60.1% Artist - Other Album"},
		},
		{
			name:    "apply prompt",
			buf:     applyPrompt,
			options: []string{"a=Apply", "m=More candidates", "s=Skip", "u=Use as-is", "t=As tracks", "g=Group albums", "e=Enter search", "i=Enter id", "b=Abort"},
		},
		{
			name:    "duplicate album",
			buf:     "This album is already in the library!\nOld: 1 items\nNew: 1 items\n\u279c Skip new, Keep all, Remove old, Merge all? ",
			options: []string{"s=Skip new", "k=Keep all", "r=Remove old", "m=Merge all"},
		},
		{
			name:    "resume",
			buf:     "Import of the directory:\n/music/incoming-x\nwas interrupted. Resume (Y/n)? ",
			options: []string{"y=Yes", "n=No"},
		},
		{
			name:    "yes or no",
			buf:     "\u279c Enter Y or N: ",
			options: []string{"y=Yes", "n=No"},
		},
		{name: "release id", buf: "Enter search, enter Id, aBort? \ni\n\nEnter release ID: ", free: true},
		{name: "manual search", buf: "Enter search, enter Id, aBort? \ne\nArtist: ", free: true},
		{name: "fallback after a bad key", buf: fallbackPrompt, free: true},
		{
			name:    "menu wrapped for a narrow phone terminal",
			buf:     "  * Album: Album\n\u279c [A]pply, More\ncandidates, Skip,\nUse as-is, as\nTracks, Group\nalbums, Enter\nsearch, enter Id,\naBort? ",
			options: []string{"a=Apply", "m=More candidates", "s=Skip", "u=Use as-is", "t=As tracks", "g=Group albums", "e=Enter search", "i=Enter id", "b=Abort"},
		},
		{
			name: "answered menu then fallback on the next lines",
			buf:  "\u279c [A]pply, More candidates,\nSkip, aBort? x\nEnter one of A, M, S, B: ",
			free: true,
		},
	}
	for _, c := range cases {
		p := parseBeetPrompt([]byte(c.buf))
		if p == nil {
			t.Errorf("%s: no prompt", c.name)
			continue
		}
		if got := keys(p.Options); len(c.options) > 0 && !reflect.DeepEqual(got, c.options) {
			t.Errorf("%s: options %q, want %q", c.name, got, c.options)
		}
		if got := keys(p.Candidates); !reflect.DeepEqual(got, c.candidates) && len(c.candidates)+len(got) > 0 {
			t.Errorf("%s: candidates %q, want %q", c.name, got, c.candidates)
		}
		if p.Free != c.free {
			t.Errorf("%s: free = %v, want %v", c.name, p.Free, c.free)
		}
	}
}

func TestParseBeetPromptDetails(t *testing.T) {
	p := parseBeetPrompt([]byte(candidateList))
	if p == nil || len(p.Candidates) != 2 {
		t.Fatalf("candidates: %+v", p)
	}
	if !p.Candidates[0].Default || p.Candidates[1].Default {
		t.Errorf("default should be candidate 1: %+v", p.Candidates)
	}
	if p.Candidates[0].Detail != "MusicBrainz, CD, 2012, US, Label, CAT-1, None" {
		t.Errorf("detail: %q", p.Candidates[0].Detail)
	}
	a := parseBeetPrompt([]byte(applyPrompt))
	if !a.Options[0].Default || a.Options[1].Default {
		t.Errorf("[A]pply should be the only default: %+v", a.Options)
	}
	if a.Text != "[A]pply, More candidates, Skip, Use as-is, as Tracks, Group albums, Enter search, enter Id, aBort?" {
		t.Errorf("text: %q", a.Text)
	}
	r := parseBeetPrompt([]byte("Resume (Y/n)? "))
	if !r.Options[0].Default || r.Options[1].Default {
		t.Errorf("resume should default to yes: %+v", r.Options)
	}
}

func TestParseBeetPromptNone(t *testing.T) {
	for name, buf := range map[string]string{
		"empty":            "",
		"normal output":    plainProgress,
		"typed after menu": applyPrompt + "a",
		"half a menu":      "\u279c # selection (default 1), Skip, Use as-is, as Tracks, Group albums,\n",
		"answered":         candidateList + "1\n" + plainProgress,
	} {
		if p := parseBeetPrompt([]byte(buf)); p != nil {
			t.Errorf("%s: got %+v, want nil", name, p)
		}
	}
}

// TestAnswerPrompt runs a fake beet that asks the same question twice: each
// gets its own seq, a stale seq is refused, and the answer reaches beet.
func TestAnswerPrompt(t *testing.T) {
	prompt := `printf '\342\236\234 [A]pply, More candidates, aBort? '`
	w, job := fakeBeet(t, prompt+`
read a
echo "chose $a"
`+prompt+`
read b
echo "chose $b"
`)
	w.mu.Lock()
	w.current = job.ID
	w.mu.Unlock()
	done, log := runImport(w, job)

	waitPrompt := func(after int64) *Prompt {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if p := w.Prompt(); p != nil && p.Seq > after {
				return p
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("no prompt after seq %d", after)
		return nil
	}

	first := waitPrompt(0)
	if first.JobID != job.ID || len(first.Options) != 3 || first.Options[0].Key != "a" {
		t.Fatalf("first prompt: %+v", first)
	}
	if err := w.Answer(job.ID, first.Seq+1, "a"); !errors.Is(err, ErrPromptGone) {
		t.Fatalf("wrong seq: err = %v", err)
	}
	if err := w.Answer(job.ID, first.Seq, "a"); err != nil {
		t.Fatal(err)
	}
	if err := w.Answer(job.ID, first.Seq, "a"); !errors.Is(err, ErrPromptGone) {
		t.Fatalf("repeated answer: err = %v", err)
	}

	second := waitPrompt(first.Seq)
	if err := w.Answer(job.ID, second.Seq, "m"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	for _, want := range []string{"chose a", "chose m"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, log.String())
		}
	}
}
