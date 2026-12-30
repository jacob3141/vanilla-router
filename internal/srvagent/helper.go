// SPDX-License-Identifier: AGPL-3.0-or-later

package srvagent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"vanilla-router/internal/config"
	"vanilla-router/internal/servers"
)

// The helper is the only part that runs as root (D-04). It has a fixed list of actions: look at what only root may see,
// remember how long the owner wants the server on, switch off, open a login prompt, and start, stop and read jobs. Jobs only run if this server
// was set up for them, and never as root.

const (
	HelperSocket = "/run/vr-server-helper/helper.sock"
	holdFile     = "/run/vr-server-helper/hold"
	// LocalConfig is this server's own say. The router cannot change it (F-SRV-06).
	LocalConfig = "/etc/vanilla-server/config.json"
	// MaxHold limits "stay on until" on the command line, like the page does.
	MaxHold = 7 * 24 * time.Hour
)

// Local is the content of LocalConfig.
type Local struct {
	AllowPoweroff bool `json:"allow_poweroff"` // may vanilla-server switch this computer off at all
}

func loadLocal(p string) (l Local, err error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return l, err
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil {
		return Local{}, fmt.Errorf("%s: %w", p, err)
	}
	return l, nil
}

// Request and Response are one line of JSON each.
type Request struct {
	Action  string           `json:"action"` // look, hold, poweroff console or job.…
	Until   time.Time        `json:"until,omitzero"`
	Force   bool             `json:"force,omitempty"`
	ID      string           `json:"id,omitempty"`
	Job     *config.Job      `json:"job,omitempty"`
	Console *servers.Console `json:"console,omitempty"`
}
type Response struct {
	Error string `json:"error,omitempty"`
	Look  *Look  `json:"look,omitempty"`
	Log   string `json:"log,omitempty"`
}

// Look is what only root sees.
type Look struct {
	Allowed bool             `json:"allowed"`
	Reasons []servers.Reason `json:"reasons"`
	Volumes []servers.Volume `json:"volumes"` // pools with their state
	WOL     string           `json:"wol"`
	Tasks   servers.Tasks    `json:"tasks"`
	Jobs    []JobState       `json:"jobs"` // nil = could not be read
}

// Commands runs programs. The tests replace it.
type Commands interface {
	Run(ctx context.Context, name string, args ...string) (string, error)
}

// System is the real computer.
type System struct{}

// Run runs a program without a shell and returns what it prints on standard output.
func (System) Run(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C.UTF-8"}
	cmd.WaitDelay = 2 * time.Second
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		err = fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return string(out), err
}

// Helper is the process with root rights.
type Helper struct {
	Cmd    Commands
	Root   string // prefix for files, empty on a real server
	Socket string
	GID    int // group that may connect
	UID    int // user that may look and switch off, besides root
	Log    *slog.Logger
	Port   func() string // network port for Wake-on-LAN, empty = none or not known yet
	wolSet string

	consoles     atomic.Int32
	startConsole func(unit, tty string, c servers.Console) *exec.Cmd // for tests
	mu           sync.Mutex
}

func (h *Helper) unknown(what string, err error) servers.Reason {
	h.Log.Warn("could not check", "what", what, "err", err)
	return servers.Reason{Kind: servers.ReasonUnknown, Detail: what}
}

func (h *Helper) have(program string) bool {
	for _, d := range []string{"/usr/sbin/", "/usr/bin/"} {
		if _, err := os.Stat(h.Root + d + program); err == nil {
			return true
		}
	}
	return false
}

// running looks for a process by its name.
func (h *Helper) running(name string) bool {
	m, _ := filepath.Glob(h.Root + "/proc/[0-9]*/comm")
	for _, f := range m {
		if b, err := os.ReadFile(f); err == nil && strings.TrimSpace(string(b)) == name {
			return true
		}
	}
	return false
}

// look collects everything. Each source stands alone: if one cannot be read, that is a reason to stay on.
func (h *Helper) look(ctx context.Context) Look {
	l := Look{Reasons: []servers.Reason{}, Volumes: []servers.Volume{}}
	local, err := loadLocal(h.Root + LocalConfig)
	if err != nil {
		h.Log.Warn("settings of this server", "err", err)
	}
	l.Allowed = local.AllowPoweroff

	if h.have("smbstatus") && h.running("smbd") {
		out, err := h.Cmd.Run(ctx, "smbstatus", "--json")
		n := 0
		if err == nil {
			n, err = parseSMB(out, func(p string) bool { fi, err := os.Stat(h.Root + p); return err == nil && fi.IsDir() })
		}
		if err != nil {
			l.Reasons = append(l.Reasons, h.unknown("smb", err))
		} else if n > 0 {
			l.Reasons = append(l.Reasons, servers.Reason{Kind: servers.ReasonFiles, Detail: fmt.Sprint(n)})
		}
	}

	for _, f := range []string{"/var/lib/dpkg/lock-frontend", "/var/lib/dpkg/lock"} {
		held, err := locked(h.Root + f)
		if err != nil {
			l.Reasons = append(l.Reasons, h.unknown("packages", err))
		} else if held {
			l.Reasons = append(l.Reasons, servers.Reason{Kind: servers.ReasonUpdates})
		}
		if held || err != nil {
			break
		}
	}

	if b, err := os.ReadFile(h.Root + "/proc/mdstat"); err == nil {
		vols, busy := parseMdstat(string(b))
		l.Volumes, l.Reasons = append(l.Volumes, vols...), append(l.Reasons, busy...)
	} else if !os.IsNotExist(err) {
		l.Reasons = append(l.Reasons, h.unknown("raid", err))
	}

	if _, err := os.Stat(h.Root + "/sys/module/zfs"); err == nil && h.have("zpool") {
		out, err := h.Cmd.Run(ctx, "zpool", "list", "-H", "-p", "-o", "name,health,size,free")
		var vols []servers.Volume
		if err == nil {
			vols, err = parseZpoolList(out)
		}
		if err == nil && len(vols) > 0 {
			l.Volumes = append(l.Volumes, vols...)
			if out, err = h.Cmd.Run(ctx, "zpool", "status"); err == nil {
				l.Reasons = append(l.Reasons, parseZpoolStatus(out)...)
			}
		}
		if err != nil {
			l.Reasons = append(l.Reasons, h.unknown("zfs", err))
		}
	}

	if h.have("btrfs") {
		for _, m := range mounts(h.Root) {
			if m.fs != "btrfs" {
				continue
			}
			v := servers.Volume{Name: m.path, Type: "btrfs", State: "OK"}
			v.Total, v.Free = space(h.Root + m.path)
			if out, err := h.Cmd.Run(ctx, "btrfs", "device", "stats", m.path); err != nil {
				v.State = "?"
			} else if n := btrfsErrors(out); n > 0 {
				v.State, v.Bad = fmt.Sprintf("%d errors", n), true
			}
			l.Volumes = append(l.Volumes, v)
			out, err := h.Cmd.Run(ctx, "btrfs", "scrub", "status", m.path)
			if err != nil {
				l.Reasons = append(l.Reasons, h.unknown("btrfs", err))
			} else if btrfsScrub.MatchString(out) {
				l.Reasons = append(l.Reasons, servers.Reason{Kind: servers.ReasonDisks, Detail: m.path + ": scrub"})
			}
		}
	}

	if b, err := os.ReadFile(h.Root + holdFile); err == nil {
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(string(b)))
		if err != nil {
			l.Reasons = append(l.Reasons, h.unknown("hold", err))
		} else if t.After(time.Now()) {
			l.Reasons = append(l.Reasons, servers.Reason{Kind: servers.ReasonHold, Detail: t.UTC().Format(time.RFC3339)})
		}
	} else if !os.IsNotExist(err) {
		l.Reasons = append(l.Reasons, h.unknown("hold", err))
	}

	if l.Tasks, err = loadTasks(h.Root + TasksFile); err != nil {
		l.Reasons = append(l.Reasons, h.unknown("tasks", err))
	} else if l.Tasks.Jobs == "" {
		l.Jobs = []JobState{} // not asked to do any
	} else if l.Jobs, err = h.jobStates(ctx); err != nil {
		l.Jobs = nil
		l.Reasons = append(l.Reasons, h.unknown("jobs", err))
	}
	for _, j := range l.Jobs {
		if j.State == servers.JobRunning {
			l.Reasons = append(l.Reasons, servers.Reason{Kind: servers.ReasonJob, Detail: j.Name})
		}
	}

	l.WOL = h.wol(ctx, l.Allowed)
	return l
}

// wol turns Wake-on-LAN on once per port, otherwise a server that switched off could not be woken again.
func (h *Helper) wol(ctx context.Context, set bool) string {
	dev := ""
	if h.Port != nil {
		dev = h.Port()
	}
	if dev == "" {
		return ""
	}
	if set && h.wolSet != dev {
		if _, err := h.Cmd.Run(ctx, "ethtool", "-s", dev, "wol", "g"); err != nil {
			h.Log.Warn("Wake-on-LAN", "port", dev, "err", err)
		}
		h.wolSet = dev
	}
	out, err := h.Cmd.Run(ctx, "ethtool", dev)
	if err != nil {
		return ""
	}
	return parseWOL(out)
}

func parseWOL(out string) string {
	for l := range strings.SplitSeq(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "Wake-on: "); ok {
			if strings.Contains(v, "g") {
				return "on"
			}
			return "off"
		}
	}
	return "off" // the card does not know it at all
}

// locked says whether another process holds a lock on a file, without taking it.
func locked(p string) (bool, error) {
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	l := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: io.SeekStart}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &l); err != nil {
		return false, err
	}
	return l.Type != syscall.F_UNLCK, nil
}

func (h *Helper) setHold(until time.Time) error {
	p := h.Root + holdFile
	if until.IsZero() {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if until.After(time.Now().Add(MaxHold + time.Minute)) {
		return errors.New("at most seven days")
	}
	return config.WriteFileAtomic(p, []byte(until.UTC().Format(time.RFC3339)+"\n"), 0o644)
}

func (h *Helper) powerOff(ctx context.Context, force bool) error {
	local, err := loadLocal(h.Root + LocalConfig)
	if err != nil {
		return err
	}
	if !local.AllowPoweroff {
		return errors.New("switching off is not allowed on this server")
	}
	h.wol(ctx, true)
	args := []string{"poweroff"}
	if force {
		// The owner saw the reasons and still wants it. With a lock held, logind refuses even root unless polkit is
		// installed, so this is the same orderly shutdown directly from systemd.
		args = []string{"start", "--no-block", "--job-mode=replace-irreversibly", "poweroff.target"}
	}
	h.Log.Info("switching off", "force", force)
	_, err = h.Cmd.Run(ctx, "systemctl", args...)
	return err
}

func (h *Helper) handle(ctx context.Context, uid int, r Request) Response {
	fail := func(err error) Response {
		if err != nil {
			return Response{Error: err.Error()}
		}
		return Response{}
	}
	switch r.Action {
	case "look":
		l := h.look(ctx)
		return Response{Look: &l}
	case "poweroff":
		return fail(h.powerOff(ctx, r.Force))
	case "hold":
		if uid != 0 { // only the command line, the agent has no reason to
			return Response{Error: "not allowed"}
		}
		return fail(h.setHold(r.Until))
	}
	if strings.HasPrefix(r.Action, "job.") {
		return h.handleJob(ctx, r)
	}
	return Response{Error: "unknown action"}
}

// Serve answers until ctx ends.
func (h *Helper) Serve(ctx context.Context) error {
	os.Remove(h.Socket)
	ln, err := net.Listen("unix", h.Socket)
	if err != nil {
		return err
	}
	defer ln.Close()
	if os.Geteuid() == 0 {
		if err := os.Chown(h.Socket, 0, h.GID); err != nil {
			return err
		}
	}
	if err := os.Chmod(h.Socket, 0o660); err != nil {
		return err
	}
	go func() { <-ctx.Done(); ln.Close() }()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go h.serveConn(ctx, c.(*net.UnixConn))
	}
}

func (h *Helper) serveConn(ctx context.Context, c *net.UnixConn) {
	defer c.Close()
	uid, err := peerUID(c)
	if err != nil || uid != 0 && uid != h.UID {
		h.Log.Warn("connection rejected", "uid", uid, "err", err)
		return
	}
	c.SetDeadline(time.Now().Add(2 * time.Minute))
	var r Request
	in := bufio.NewReaderSize(c, 256<<10) // the longest line it takes
	line, err := in.ReadSlice('\n')
	if err == nil {
		err = json.Unmarshal(line, &r)
	}
	if err != nil {
		json.NewEncoder(c).Encode(Response{Error: "unreadable request"})
		return
	}
	if r.Action == "console" {
		h.serveConsole(ctx, c, in, r.Console)
		return
	}
	// One after the other: looking twice at the same time would only cost
	h.mu.Lock()
	defer h.mu.Unlock()
	json.NewEncoder(c).Encode(h.handle(ctx, uid, r))
}

func peerUID(c *net.UnixConn) (int, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return -1, err
	}
	var cred *syscall.Ucred
	var serr error
	if err := raw.Control(func(fd uintptr) {
		cred, serr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return -1, err
	}
	if serr != nil {
		return -1, serr
	}
	return int(cred.Uid), nil
}

// CallHelper sends one request.
func CallHelper(ctx context.Context, socket string, r Request) (Response, error) {
	var res Response
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return res, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(2 * time.Minute))
	if err := json.NewEncoder(c).Encode(r); err != nil {
		return res, err
	}
	if err := json.NewDecoder(bufio.NewReader(io.LimitReader(c, 1<<20))).Decode(&res); err != nil {
		return res, err
	}
	if res.Error != "" {
		return res, errors.New(res.Error)
	}
	return res, nil
}
