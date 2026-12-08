package chrony

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ProcState is the chronyd object of GET /api/status.
type ProcState struct {
	State        string `json:"state"` // starting | running | restarting | stopped | backup
	PID          int    `json:"pid"`
	Since        int64  `json:"since"`
	Restarts     int    `json:"restarts"`
	LastExit     string `json:"last_exit"`
	Version      string `json:"version"`
	ClockControl bool   `json:"clock_control"`
}

// BindState is what chronyd reported about its server sockets since the last start.
type BindState struct {
	Errors map[string]string // address → German message
	Fatal  bool              // no server socket at all: chronyd exited ("Could not open NTP sockets")
}

// Supervisor runs chronyd in the foreground (-d) and restarts it with backoff.
type Supervisor struct {
	Bin  string
	User string
	Conf string
	// Prepare writes the configuration; it runs before every start.
	Prepare func() error
	// Args returns extra command-line options; it runs after Prepare, before every start.
	Args func() []string
	// OnExit is called (without locks held) after chronyd exited unexpectedly.
	OnExit func(bind BindState)
	Now    func() time.Time

	mu       sync.Mutex
	cmd      *exec.Cmd
	exited   chan struct{}
	state    ProcState
	bind     BindState
	want     bool
	backoff  time.Duration
	timer    *time.Timer
	started  time.Time
	lastLine string
}

const (
	minBackoff = 5 * time.Second
	maxBackoff = 5 * time.Minute
)

func (s *Supervisor) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Snapshot returns the process state and the bind errors.
func (s *Supervisor) Snapshot() (ProcState, BindState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	errs := make(map[string]string, len(s.bind.Errors))
	for k, v := range s.bind.Errors {
		errs[k] = v
	}
	return s.state, BindState{Errors: errs, Fatal: s.bind.Fatal}
}

// MarkReady switches starting → running once chronyc answers.
func (s *Supervisor) MarkReady() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.State == "starting" {
		s.state.State = "running"
	}
}

// Start starts chronyd (no-op while it runs).
func (s *Supervisor) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.want = true
	if s.cmd != nil {
		return nil
	}
	s.backoff = minBackoff
	return s.startLocked()
}

func (s *Supervisor) startLocked() error {
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.bind = BindState{Errors: map[string]string{}}
	s.lastLine = ""
	if s.Prepare != nil {
		if err := s.Prepare(); err != nil {
			s.state.State = "stopped"
			s.state.LastExit = "Konfiguration: " + err.Error()
			s.scheduleLocked()
			return err
		}
	}
	args := []string{"-d", "-x", "-r", "-f", s.Conf}
	if s.Args != nil {
		args = append(args, s.Args()...)
	}
	if s.User != "" {
		args = append(args, "-u", s.User)
	}
	cmd := exec.Command(s.Bin, args...)
	cmd.Stdout = io.Discard
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		s.state.State = "stopped"
		s.state.LastExit = err.Error()
		s.scheduleLocked()
		return err
	}
	s.cmd = cmd
	s.exited = make(chan struct{})
	s.started = s.now()
	s.state.State = "starting"
	s.state.PID = cmd.Process.Pid
	s.state.Since = s.started.UnixMilli()
	slog.Info("chronyd started", "pid", s.state.PID)
	go s.readLog(cmd, stderr)
	go s.wait(cmd, s.exited)
	return nil
}

func (s *Supervisor) readLog(cmd *exec.Cmd, r io.Reader) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		msg := StripLogTime(line)
		slog.Info("chronyd", "msg", msg)
		s.mu.Lock()
		if s.cmd == cmd {
			s.lastLine = msg
			if v, ok := ParseVersionLine(msg); ok {
				s.state.Version = v
			}
			if addr, ok := ParseBindError(msg); ok {
				s.bind.Errors[addr] = fmt.Sprintf("Port 123 auf %s ist belegt.", addr)
			}
			if strings.Contains(msg, "Could not open NTP sockets") {
				s.bind.Fatal = true
			}
		}
		s.mu.Unlock()
	}
}

func (s *Supervisor) wait(cmd *exec.Cmd, done chan struct{}) {
	err := cmd.Wait()
	s.mu.Lock()
	if s.cmd != cmd {
		s.mu.Unlock()
		close(done)
		return
	}
	s.cmd = nil
	s.state.PID = 0
	exit := "beendet"
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		exit = fmt.Sprintf("Exit-Code %d", ee.ExitCode())
	}
	if s.lastLine != "" {
		exit += ": " + s.lastLine
	}
	unexpected := s.want
	if unexpected {
		s.state.LastExit = exit
	}
	bind := BindState{Errors: map[string]string{}, Fatal: s.bind.Fatal}
	for k, v := range s.bind.Errors {
		bind.Errors[k] = v
	}
	if unexpected {
		slog.Warn("chronyd exited", "exit", exit)
		if s.now().Sub(s.started) > 5*time.Minute {
			s.backoff = minBackoff
		}
		s.state.Restarts++
		s.scheduleLocked()
	}
	cb := s.OnExit
	s.mu.Unlock()
	close(done)
	if unexpected && cb != nil {
		cb(bind)
	}
}

// scheduleLocked restarts after the backoff while chronyd is wanted.
func (s *Supervisor) scheduleLocked() {
	if !s.want {
		return
	}
	s.state.State = "restarting"
	d := s.backoff
	s.backoff = min(s.backoff*2, maxBackoff)
	s.timer = time.AfterFunc(d, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.want && s.cmd == nil {
			_ = s.startLocked()
		}
	})
}

// Stop stops chronyd (SIGTERM, then SIGKILL after 10 s) and leaves it in state.
func (s *Supervisor) Stop(state string) {
	s.mu.Lock()
	s.want = false
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	cmd, done := s.cmd, s.exited
	s.state.State = state
	s.mu.Unlock()
	if cmd == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
	s.mu.Lock()
	if s.cmd == cmd {
		s.cmd = nil
	}
	s.state.State = state
	s.state.PID = 0
	s.mu.Unlock()
}

// Restart stops and starts chronyd now (new configuration).
func (s *Supervisor) Restart() error {
	s.Stop("restarting")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.want = true
	s.backoff = minBackoff
	if s.cmd != nil {
		return nil
	}
	return s.startLocked()
}

// Wanted reports whether chronyd should run (false after Stop, e.g. during a backup).
func (s *Supervisor) Wanted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.want
}

// StripLogTime removes chronyd's "2026-12-08T10:00:00Z " prefix.
func StripLogTime(line string) string {
	if len(line) > 21 && line[4] == '-' && line[10] == 'T' && line[19] == 'Z' && line[20] == ' ' {
		return line[21:]
	}
	return line
}

// ParseVersionLine reads "chronyd version 4.6.1 starting (+CMDMON …)".
func ParseVersionLine(msg string) (string, bool) {
	const p = "chronyd version "
	if !strings.HasPrefix(msg, p) {
		return "", false
	}
	f := strings.Fields(msg[len(p):])
	if len(f) == 0 {
		return "", false
	}
	return f[0], true
}

// ParseBindError reads "Could not open NTP socket on 192.0.2.123:123" (IPv6 as [addr]:123) and
// returns the address.
func ParseBindError(msg string) (string, bool) {
	const p = "Could not open NTP socket on "
	i := strings.Index(msg, p)
	if i < 0 {
		return "", false
	}
	hostport := strings.Fields(msg[i+len(p):])
	if len(hostport) == 0 {
		return "", false
	}
	host, _, err := net.SplitHostPort(hostport[0])
	if err != nil {
		return "", false
	}
	return host, true
}
