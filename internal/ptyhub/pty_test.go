package ptyhub

import (
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestFinalOutputDelivered checks that output still buffered in the PTY when
// the process exits reaches subscribers before the session closes.
func TestFinalOutputDelivered(t *testing.T) {
	for i := 0; i < 50; i++ {
		cmd := exec.Command("sh", "-c", `head -c 3000 /dev/zero | tr "\\0" x; echo; echo FINAL-MARKER`)
		s, err := Start(cmd)
		if err != nil {
			t.Fatal(err)
		}
		ch, unsub := s.Subscribe()
		var out strings.Builder
		timeout := time.After(10 * time.Second)
	read:
		for {
			select {
			case chunk := <-ch:
				out.Write(chunk)
			case <-s.Done():
				// Done fires only after the reader drained; collect what is
				// already queued for us.
				for {
					select {
					case chunk := <-ch:
						out.Write(chunk)
					default:
						break read
					}
				}
			case <-timeout:
				t.Fatal("timed out")
			}
		}
		unsub()
		if !strings.Contains(out.String(), "FINAL-MARKER") {
			t.Fatalf("run %d: final output lost (got %d bytes)", i, out.Len())
		}
	}
}
