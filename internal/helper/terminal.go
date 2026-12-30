// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"vanilla-router/internal/apd"
	"vanilla-router/internal/pty"
	"vanilla-router/internal/servers"
)

// Interactive terminals. The standard library has no WebSocket, so the browser reads and writes in small requests. A
// session is a real pseudo terminal with docker exec or attach on it, or the console of a server, whose vanilla-server
// carries the data over its own connection (PLAN.md 3.13.8).

const (
	termMaxSessions = 8
	termIdle        = 30 * time.Minute
	consoleIdle     = 3 * time.Minute  // an open browser asks every few seconds. A forgotten login must not keep a server on
	consoleStart    = 30 * time.Second // for a server to answer
	termWait        = 8 * time.Second
	termBuffer      = 1 << 20
	consoleBuffer   = 256 << 10 // more than this waits for the browser instead of getting lost
)

var termShellRe = regexp.MustCompile(`^/[a-zA-Z0-9/_.-]{1,100}$`)

type termSession struct {
	cmd *exec.Cmd // a container's
	pty *os.File

	server     string // a server's: its ID
	rows, cols int
	attached   bool
	in         []byte
	inWake     chan struct{}
	opened     time.Time

	wake  chan struct{}
	mu    sync.Mutex
	buf   []byte
	alive bool
	last  time.Time
}

// termTable holds the open terminals.
type termTable struct {
	mu       sync.Mutex
	sessions map[string]*termSession
}

func signal(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

func (t *termSession) pump() {
	b := make([]byte, 32*1024)
	for {
		n, err := t.pty.Read(b)
		t.mu.Lock()
		// A client that stopped reading must not grow this without limit
		if n > 0 && len(t.buf) < termBuffer {
			t.buf = append(t.buf, b[:n]...)
		}
		if err != nil {
			t.alive = false
		}
		t.mu.Unlock()
		signal(t.wake)
		if err != nil {
			return
		}
	}
}

func (t *termSession) stop() {
	if t.server != "" {
		t.end("")
		return
	}
	if t.cmd.Process != nil {
		t.cmd.Process.Kill()
	}
	t.pty.Close()
}

// end closes the console of a server. The last words are still shown.
func (t *termSession) end(why string) {
	t.mu.Lock()
	if t.alive && why != "" {
		t.buf = append(t.buf, "\r\n"+why+"\r\n"...)
	}
	t.alive = false
	t.mu.Unlock()
	signal(t.wake)
	signal(t.inWake)
}

func (t *termSession) write(b []byte) error {
	if t.server == "" {
		_, err := t.pty.Write(b)
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.alive || len(t.in) > termBuffer {
		return os.ErrClosed
	}
	t.in = append(t.in, b...)
	signal(t.inWake)
	return nil
}

func (tt *termTable) find(id string) (*termSession, error) {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	t := tt.sessions[id]
	if t == nil {
		return nil, Userf("This terminal has ended.")
	}
	return t, nil
}

func (tt *termTable) remove(id string) {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	if t := tt.sessions[id]; t != nil {
		t.stop()
		delete(tt.sessions, id)
	}
}

func (tt *termTable) removeServer(server string) {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	for id, t := range tt.sessions {
		if t.server == server {
			t.stop()
			delete(tt.sessions, id)
		}
	}
}

// sweep ends terminals nobody looks at any more.
func (tt *termTable) sweep(now time.Time) {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	for id, t := range tt.sessions {
		t.mu.Lock()
		idle, late := termIdle, false
		if t.server != "" {
			idle, late = consoleIdle, t.alive && !t.attached && now.Sub(t.opened) > consoleStart
		}
		old := now.Sub(t.last) > idle
		t.mu.Unlock()
		if late {
			t.end("The server did not open a console.")
		}
		if old {
			t.stop()
			delete(tt.sessions, id)
		}
	}
}

func (tt *termTable) add(t *termSession) (string, error) {
	tt.sweep(time.Now())
	tt.mu.Lock()
	defer tt.mu.Unlock()
	if len(tt.sessions) >= termMaxSessions {
		return "", Userf("Too many open terminals, please close one.")
	}
	var idb [16]byte
	rand.Read(idb[:])
	id := hex.EncodeToString(idb[:])
	t.wake, t.alive, t.last, t.opened = make(chan struct{}, 1), true, time.Now(), time.Now()
	if t.server != "" {
		t.inWake = make(chan struct{}, 1)
	} else {
		if err := t.start(); err != nil {
			return "", err
		}
	}
	tt.sessions[id] = t
	return id, nil
}

// waiting lists the consoles a server is to open, and says whether any is open.
func (tt *termTable) waiting(server string) (list []servers.Console, open bool) {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	for id, t := range tt.sessions {
		if t.server != server {
			continue
		}
		t.mu.Lock()
		open = open || t.alive
		if t.alive && !t.attached {
			list = append(list, servers.Console{ID: id, Rows: t.rows, Cols: t.cols})
		}
		t.mu.Unlock()
	}
	return list, open
}

// start runs the program of a container's terminal.
func (t *termSession) start() error {
	master, slave, err := pty.Open()
	if err != nil {
		return Userf("No terminal could be opened.")
	}
	defer slave.Close()
	pty.SetSize(master, 24, 80)
	t.cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root", "TERM=xterm-256color"}
	t.cmd.Stdin, t.cmd.Stdout, t.cmd.Stderr = slave, slave, slave
	t.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := t.cmd.Start(); err != nil {
		master.Close()
		return Userf("The terminal could not be started.")
	}
	t.pty = master
	go t.pump()
	go t.cmd.Wait()
	return nil
}

func (s *Server) registerTerminal() {
	s.handle("docker.term.open", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Name  string `json:"name"`
			Mode  string `json:"mode"`
			Shell string `json:"shell"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		if !containerNameRe.MatchString(p.Name) {
			return nil, Userf("Invalid container name.")
		}
		var args []string
		switch p.Mode {
		case "exec":
			if !termShellRe.MatchString(p.Shell) {
				return nil, Userf("Please enter the path of a shell, for example /bin/sh.")
			}
			args = []string{"exec", "-it", "-e", "TERM=xterm-256color", p.Name, p.Shell}
		case "attach":
			args = []string{"attach", p.Name}
		default:
			return nil, Userf("Unknown terminal mode.")
		}
		cmd := exec.Command("docker", args...)
		if s.cfg.DryRun {
			cmd = exec.Command("sh") // the test instance has no Docker, a local shell exercises the same path
		}
		id, err := s.terms.add(&termSession{cmd: cmd})
		if err != nil {
			return nil, err
		}
		return map[string]string{"id": id}, nil
	})

	s.handle("servers.console.open", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Server string `json:"server"`
			Rows   int    `json:"rows"`
			Cols   int    `json:"cols"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		if !servers.ValidSize(p.Rows, p.Cols) {
			return nil, Userf("Invalid size.")
		}
		s.mu.Lock()
		c, err := s.loadConfig()
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		x := c.ServerByID(p.Server)
		switch {
		case x == nil:
			return nil, Userf("This server does not exist (any more).")
		case !x.Console:
			return nil, Userf("The console is not turned on for this server.")
		case !s.live.online(x.ID):
			return nil, Userf("The server is not switched on.")
		}
		if r := s.serverStore().Load(x.ID).Report; r == nil || r.Tasks == nil || !r.Tasks.Console {
			return nil, Userf("The console has to be allowed on the server first: sudo vr-server setup")
		}
		id, err := s.terms.add(&termSession{server: x.ID, rows: p.Rows, cols: p.Cols})
		if err != nil {
			return nil, err
		}
		return map[string]string{"id": id}, nil
	})

	type ref struct {
		ID   string `json:"id"`
		Data []byte `json:"data"`
		Rows int    `json:"rows"`
		Cols int    `json:"cols"`
	}
	for _, kind := range []string{"docker.term.", "servers.console."} {
		// session finds the terminal, but never one of the other kind
		session := func(raw json.RawMessage) (*termSession, ref, error) {
			var p ref
			if err := decode(raw, &p); err != nil {
				return nil, p, err
			}
			t, err := s.terms.find(p.ID)
			if err == nil && (t.server != "") != strings.HasPrefix(kind, "servers.") {
				return nil, p, Userf("This terminal has ended.")
			}
			if err == nil {
				t.mu.Lock()
				t.last = time.Now()
				t.mu.Unlock()
			}
			return t, p, err
		}

		s.handle(kind+"read", func(ctx context.Context, raw json.RawMessage) (any, error) {
			t, p, err := session(raw)
			if err != nil {
				return nil, err
			}
			take := func() ([]byte, bool) {
				t.mu.Lock()
				defer t.mu.Unlock()
				b := t.buf
				t.buf = nil
				return b, t.alive
			}
			b, alive := take()
			if len(b) == 0 && alive {
				select {
				case <-t.wake:
				case <-time.After(termWait):
				case <-ctx.Done():
				}
				b, alive = take()
			}
			if !alive && len(b) == 0 {
				s.terms.remove(p.ID)
			}
			return map[string]any{"data": b, "alive": alive}, nil
		})

		s.handle(kind+"write", func(ctx context.Context, raw json.RawMessage) (any, error) {
			t, p, err := session(raw)
			if err != nil {
				return nil, err
			}
			if len(p.Data) > 65536 {
				return nil, Userf("Too much text at once.")
			}
			if t.write(p.Data) != nil {
				return nil, Userf("This terminal has ended.")
			}
			return nil, nil
		})

		s.handle(kind+"close", func(ctx context.Context, raw json.RawMessage) (any, error) {
			if _, p, err := session(raw); err == nil {
				s.terms.remove(p.ID)
			}
			return nil, nil
		})

		if kind == "docker.term." { // a console has the size it was opened with
			s.handle(kind+"resize", func(ctx context.Context, raw json.RawMessage) (any, error) {
				t, p, err := session(raw)
				if err != nil {
					return nil, err
				}
				if !servers.ValidSize(p.Rows, p.Cols) {
					return nil, Userf("Invalid size.")
				}
				return nil, pty.SetSize(t.pty, p.Rows, p.Cols)
			})
		}
	}
}

// registerConsoleLink is the other end of a server's console: vr-apd passes on what the server sends.
func (s *Server) registerConsoleLink() {
	session := func(raw json.RawMessage) (*termSession, apd.ConsoleData, error) {
		var p apd.ConsoleData
		if err := decode(raw, &p); err != nil {
			return nil, p, err
		}
		t, err := s.terms.find(p.ID)
		if err == nil && (t.server == "" || t.server != p.Server) {
			return nil, p, Userf("This terminal has ended.")
		}
		return t, p, err
	}
	s.handle("srv.console.attach", func(ctx context.Context, raw json.RawMessage) (any, error) {
		t, _, err := session(raw)
		if err != nil {
			return nil, err
		}
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.attached || !t.alive {
			return nil, Userf("This terminal has ended.")
		}
		t.attached = true
		return nil, nil
	})
	// in returns what was typed, or nothing after a while
	s.handle("srv.console.in", func(ctx context.Context, raw json.RawMessage) (any, error) {
		t, _, err := session(raw)
		if err != nil {
			return apd.ConsoleReply{}, nil // closed in the browser
		}
		take := func() apd.ConsoleReply {
			t.mu.Lock()
			defer t.mu.Unlock()
			b := t.in
			t.in = nil
			return apd.ConsoleReply{Data: b, Alive: t.alive}
		}
		r := take()
		if len(r.Data) == 0 && r.Alive {
			select {
			case <-t.inWake:
			case <-time.After(termWait):
			case <-ctx.Done():
			}
			r = take()
		}
		return r, nil
	})
	s.handle("srv.console.out", func(ctx context.Context, raw json.RawMessage) (any, error) {
		t, p, err := session(raw)
		if err != nil {
			return apd.ConsoleReply{}, nil
		}
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			t.mu.Lock()
			if !t.alive || len(t.buf) < consoleBuffer {
				if t.alive {
					t.buf = append(t.buf, p.Data...)
				}
				r := apd.ConsoleReply{Alive: t.alive}
				t.mu.Unlock()
				signal(t.wake)
				return r, nil
			}
			t.mu.Unlock()
			if time.Now().After(end) || ctx.Err() != nil {
				t.end("")
				return apd.ConsoleReply{}, nil // nobody reads any more
			}
		}
	})
	s.handle("srv.console.end", func(ctx context.Context, raw json.RawMessage) (any, error) {
		if t, _, err := session(raw); err == nil {
			t.end("")
		}
		return nil, nil
	})
}
