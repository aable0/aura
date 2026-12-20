package ptyhub

import (
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/creack/pty"
)

// drainTimeout bounds how long the PTY output is drained after the process
// exits before the master side is closed.
const drainTimeout = 2 * time.Second

// Session wraps a PTY-backed process with fan-out readers and writers.
type Session struct {
	mu       sync.Mutex
	cmd      *exec.Cmd
	ptmx     *os.File
	closed   bool
	done     chan struct{}
	readDone chan struct{}
	waitErr  error

	subsMu sync.Mutex
	subs   map[chan []byte]struct{}

	lastOut   []byte
	lastOutMu sync.Mutex

	lastInput time.Time // guarded by mu
}

func Start(cmd *exec.Cmd) (*Session, error) {
	ptmx, err := pty.Start(cmd)
	if err != nil {
		return nil, err
	}
	s := &Session{
		cmd:      cmd,
		ptmx:     ptmx,
		done:     make(chan struct{}),
		readDone: make(chan struct{}),
		subs:     make(map[chan []byte]struct{}),
	}
	go s.readLoop()
	go func() {
		err := cmd.Wait()
		s.mu.Lock()
		s.waitErr = err
		s.mu.Unlock()
		// Let the reader drain output still buffered in the PTY (typically
		// beet's final summary or error) before closing the master side.
		// A leftover grandchild holding the slave open would block the
		// reader forever, hence the timeout.
		select {
		case <-s.readDone:
		case <-time.After(drainTimeout):
		}
		s.Close()
	}()
	return s, nil
}

func (s *Session) readLoop() {
	defer close(s.readDone)
	buf := make([]byte, 4096)
	for {
		n, err := s.ptmx.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			s.lastOutMu.Lock()
			s.lastOut = append(s.lastOut, chunk...)
			if len(s.lastOut) > 64*1024 {
				s.lastOut = s.lastOut[len(s.lastOut)-64*1024:]
			}
			s.lastOutMu.Unlock()
			s.broadcast(chunk)
		}
		if err != nil {
			return
		}
	}
}

func (s *Session) broadcast(chunk []byte) {
	s.subsMu.Lock()
	defer s.subsMu.Unlock()
	for ch := range s.subs {
		select {
		case ch <- chunk:
		default:
			// drop if slow
		}
	}
}

func (s *Session) Subscribe() (<-chan []byte, func()) {
	ch := make(chan []byte, 64)
	s.subsMu.Lock()
	s.subs[ch] = struct{}{}
	s.subsMu.Unlock()

	s.lastOutMu.Lock()
	backlog := append([]byte(nil), s.lastOut...)
	s.lastOutMu.Unlock()
	if len(backlog) > 0 {
		select {
		case ch <- backlog:
		default:
		}
	}

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			s.subsMu.Lock()
			delete(s.subs, ch)
			s.subsMu.Unlock()
			close(ch)
		})
	}
}

func (s *Session) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, io.ErrClosedPipe
	}
	s.lastInput = time.Now()
	return s.ptmx.Write(p)
}

// LastInput reports when input was last written to the process (zero if
// never), so callers can tell whether someone is at the terminal.
func (s *Session) LastInput() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastInput
}

func (s *Session) Resize(rows, cols uint16) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return io.ErrClosedPipe
	}
	return pty.Setsize(s.ptmx, &pty.Winsize{Rows: rows, Cols: cols})
}

func (s *Session) Done() <-chan struct{} {
	return s.done
}

// Drained is closed once the output read loop has stopped, i.e. all PTY
// output has been broadcast to subscribers.
func (s *Session) Drained() <-chan struct{} {
	return s.readDone
}

func (s *Session) WaitErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waitErr
}

func (s *Session) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	_ = s.ptmx.Close()
	if s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	s.mu.Unlock()

	select {
	case <-s.done:
	default:
		close(s.done)
	}

	// Don't close subscriber channels here — callers own unsub().
	s.subsMu.Lock()
	s.subs = make(map[chan []byte]struct{})
	s.subsMu.Unlock()
}
