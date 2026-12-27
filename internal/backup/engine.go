// SPDX-License-Identifier: AGPL-3.0-or-later

package backup

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"vanilla-router/internal/apply"
	"vanilla-router/internal/config"
	"vanilla-router/internal/servers"
)

// Engine runs the jobs. It runs as root in a unit of its own (vrctl backup), so that neither an update of the web
// interface nor a restore, which stops it, ends the job.
type Engine struct {
	Store   Store
	Secrets string
	Version string        // of the software
	Servers servers.Store // what the servers with vanilla-server reported, default servers.StateDir
	Log     func(format string, args ...any)

	cfg    *config.Config
	job    Job
	saved  time.Time
	docker *docker
}

func (e *Engine) logf(format string, args ...any) {
	if e.Log != nil {
		e.Log(format, args...)
	}
}

func (e *Engine) phase(p string) {
	e.logf("%s", p)
	e.job.Phase, e.job.Percent, e.job.Bytes, e.job.Speed = p, -1, 0, ""
	e.Store.SaveJob(e.job)
}

func (e *Engine) progress(percent int, bytes int64, speed string) {
	e.job.Percent, e.job.Bytes, e.job.Speed = percent, bytes, speed
	if time.Since(e.saved) > time.Second {
		e.saved = time.Now()
		e.Store.SaveJob(e.job)
	}
}

func (e *Engine) warn(format string, args ...any) {
	w := fmt.Sprintf(format, args...)
	e.logf("Warning: %s", w)
	e.job.Warnings = append(e.job.Warnings, w)
}

// Run backs up to a server.
func (e *Engine) Run(ctx context.Context, id string) error {
	return e.do(ctx, id, "run", func(ctx context.Context, srv config.BackupServer) error {
		return e.withServer(ctx, srv, true, func(r *Remote) error { return e.backup(ctx, r) })
	})
}

// Request runs the job that the helper wrote down.
func (e *Engine) Request(ctx context.Context) error {
	q, err := e.Store.ReadRequest()
	if err != nil {
		return err
	}
	if err := q.Validate(); err != nil {
		return err
	}
	return e.do(ctx, q.Server, q.Kind, func(ctx context.Context, srv config.BackupServer) error {
		if q.Kind == "list" {
			// The server stays on: whoever looks at the list wants to restore something next.
			return e.withServer(ctx, srv, false, func(r *Remote) error { return e.refresh(ctx, r) })
		}
		return e.restore(ctx, srv, q)
	})
}

func (e *Engine) do(ctx context.Context, id, kind string, work func(context.Context, config.BackupServer) error) error {
	unlock, err := e.Store.Lock(true)
	if err != nil {
		return err
	}
	defer unlock()
	os.Remove(e.Store.cancelFile())
	if e.cfg, err = config.Load(config.Path); err != nil {
		return err
	}
	p := e.cfg.BackupServerByID(id)
	if p == nil {
		return errors.New("this backup server does not exist")
	}
	srv := *p
	e.docker = newDocker(dockerSocket)
	e.job = Job{Server: id, Kind: kind, Started: time.Now(), Percent: -1}
	if kind == "run" {
		e.Store.Update(id, func(st *State) { st.Running, st.LastStart, st.Attempts = true, e.job.Started, st.Attempts+1 })
	}
	e.phase("Connecting to the server")
	err = work(ctx, srv)

	interrupted := ctx.Err() != nil && !e.Store.cancelled()
	if ctx.Err() != nil {
		err = errors.New("The job was cancelled.")
		if interrupted {
			err = errors.New("The job was interrupted by a restart.")
		}
	}
	e.job.Ended = time.Now()
	if err != nil {
		e.job.Error = err.Error()
	}
	e.Store.SaveJob(e.job)
	if kind == "run" {
		e.Store.Update(id, func(st *State) {
			// After an interruption Running stays, the schedule then continues the backup
			st.Running, st.LastEnd, st.Error, st.Warnings = interrupted, e.job.Ended, e.job.Error, e.job.Warnings
			if !interrupted {
				st.Attempts = 0
			}
			if err == nil {
				st.LastOK = e.job.Ended
			}
		})
	}
	return err
}

// withServer wakes the server if necessary, runs f and shuts it down again as configured.
func (e *Engine) withServer(ctx context.Context, srv config.BackupServer, off bool, f func(*Remote) error) error {
	addr, err := e.reach(ctx, srv)
	if err != nil {
		return err
	}
	r, err := Open(srv, addr, e.Secrets, e.Store.Run)
	if err != nil {
		return err
	}
	err = f(r)
	if off {
		e.powerOff(ctx, r)
	}
	return err
}

func (e *Engine) reach(ctx context.Context, srv config.BackupServer) (string, error) {
	if err := e.waitGoing(ctx, srv); err != nil {
		return "", err
	}
	if addr, ok := Find(ctx, srv); ok {
		return addr, nil
	}
	if !srv.Wake {
		return "", errors.New("The server is not reachable. Is it switched on?")
	}
	e.phase("Switching the server on and waiting for it")
	e.markWaking(srv)
	end := time.Now().Add(wakeTimeout)
	for next := time.Now(); time.Now().Before(end); {
		if !time.Now().Before(next) {
			if err := Wake(ctx, e.cfg, srv); err != nil {
				return "", fmt.Errorf("The wake packet could not be sent: %w", err)
			}
			next = time.Now().Add(wakeInterval)
		}
		if addr, ok := Find(ctx, srv); ok {
			e.Store.Update(srv.ID, func(st *State) { st.Woken = time.Now() })
			return addr, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
	return "", errors.New("The server did not answer within 15 minutes after the wake packet. Please check that Wake-on-LAN is on in its BIOS. If it uses a fixed address of its own, it must match this home network.")
}

func (e *Engine) powerOff(ctx context.Context, r *Remote) {
	if x := e.cfg.ServerByMAC(r.Srv.MAC); x != nil && Managed(e.serverStore(), *x, time.Now()) {
		e.logf("The server switches itself off when nothing needs it any more")
		e.Store.Update(r.Srv.ID, func(st *State) { st.Woken = time.Time{} })
		return
	}
	woken := e.Store.Load(r.Srv.ID).Woken
	if r.Srv.Shutdown == config.ShutdownNever || r.Srv.Shutdown == config.ShutdownWoken && (woken.IsZero() || time.Since(woken) > 48*time.Hour) {
		return
	}
	if ctx.Err() != nil {
		if !e.Store.cancelled() { // the router restarts and will continue
			return
		}
		var cancel func()
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 40*time.Second)
		defer cancel()
	}
	e.phase("Shutting the server down")
	if err := r.PowerOff(ctx); err != nil {
		e.warn("The server could not be shut down: %v", err)
		return
	}
	e.Store.Update(r.Srv.ID, func(st *State) { st.Woken = time.Time{} })
}

func (e *Engine) refresh(ctx context.Context, r *Remote) error {
	vs, err := r.Versions(ctx)
	if err != nil {
		return err
	}
	free, total := r.Space(ctx)
	return e.Store.Update(r.Srv.ID, func(st *State) {
		st.Versions, st.Listed, st.Free, st.Total = vs, time.Now(), free, total
	})
}

// --- rsync ---------------------------------------------------------------------------

var progressRe = regexp.MustCompile(`^\s*([\d,]+)B?\s+(\d+)%\s+(\S+/s)`)

type rsyncStats struct{ size, sent int64 }

// parseProgress reads a line of --info=progress2. Since rsync 3.5 the number of bytes ends with a B.
func parseProgress(l string) (bytes int64, percent int, speed string, ok bool) {
	m := progressRe.FindStringSubmatch(l)
	if m == nil {
		return 0, 0, "", false
	}
	bytes, _ = strconv.ParseInt(strings.ReplaceAll(m[1], ",", ""), 10, 64)
	percent, _ = strconv.Atoi(m[2])
	return bytes, percent, m[3], true
}

func statValue(l, label string) (int64, bool) {
	v, ok := strings.CutPrefix(l, label)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.ReplaceAll(strings.TrimSuffix(strings.TrimSpace(v), " bytes"), ",", ""), 10, 64)
	return n, err == nil
}

// rsync copies with owners, permissions, ACLs, extended attributes and hard links. r is nil for a copy on this router.
// Changed files are copied whole: in a home network that is faster than searching them for unchanged parts.
func (e *Engine) rsync(ctx context.Context, r *Remote, args ...string) (rsyncStats, error) {
	var st rsyncStats
	base := []string{"-aHAX", "--numeric-ids", "--mkpath", "--whole-file", "--sparse", "--no-inc-recursive", "--info=progress2", "--stats"}
	if r != nil {
		base = append(base, "-M--fake-super", "-e", "ssh "+strings.Join(r.sshArgs(), " "))
	}
	cmd := command(ctx, "rsync", append(base, args...)...)
	var stderr tail
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return st, err
	}
	if err := cmd.Start(); err != nil {
		return st, err
	}
	sc := bufio.NewScanner(out)
	sc.Split(func(data []byte, eof bool) (int, []byte, error) { // progress lines end with \r
		if i := bytes.IndexAny(data, "\r\n"); i >= 0 {
			return i + 1, data[:i], nil
		}
		if eof && len(data) > 0 {
			return len(data), data, nil
		}
		return 0, nil, nil
	})
	for sc.Scan() {
		if n, p, speed, ok := parseProgress(sc.Text()); ok {
			e.progress(p, n, speed)
		} else if n, ok := statValue(sc.Text(), "Total file size:"); ok {
			st.size = n
		} else if n, ok := statValue(sc.Text(), "Total transferred file size:"); ok {
			st.sent = n
		}
	}
	err = cmd.Wait()
	if ctx.Err() != nil {
		return st, ctx.Err()
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 24 {
		return st, nil // files that disappeared while copying, only possible without a snapshot
	}
	if err != nil {
		s := stderr.String()
		switch {
		case strings.Contains(s, "No space left on device"):
			return st, errors.New("The disk is full.")
		case errors.As(err, &ee) && ee.ExitCode() == 255:
			return st, sshError(err, s)
		}
		// rsync's last line only names the exit code, the reason comes before it
		lines := slices.DeleteFunc(strings.Split(s, "\n"), func(l string) bool {
			return strings.TrimSpace(l) == "" || strings.HasPrefix(l, "rsync error:")
		})
		if len(lines) > 0 {
			return st, fmt.Errorf("Copying failed: %s", strings.TrimSpace(lines[0]))
		}
		return st, fmt.Errorf("Copying failed: %w", err)
	}
	return st, nil
}

// --- Snapshots -----------------------------------------------------------------------

const (
	snapDir      = "/.snapshots"
	snapPrefix   = "backup-source-"
	beforePrefix = "before-restore-"
	beforeKeep   = 14 * 24 * time.Hour
)

type mount struct{ path, fs string }

// virtual file systems never hold data to back up.
var virtualFS = []string{"proc", "sysfs", "devtmpfs", "tmpfs", "devpts", "cgroup2", "overlay", "nsfs", "autofs", "mqueue", "debugfs", "tracefs", "securityfs", "pstore", "bpf", "efivarfs", "fusectl", "configfs", "hugetlbfs", "ramfs", "binfmt_misc", "squashfs", "fuse.lxcfs"}

func parseMounts(info string) []mount {
	var out []mount
	unesc := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for _, l := range strings.Split(info, "\n") {
		left, right, ok := strings.Cut(l, " - ")
		f := strings.Fields(left)
		g := strings.Fields(right)
		if !ok || len(f) < 5 || len(g) < 1 || slices.Contains(virtualFS, g[0]) {
			continue
		}
		out = append(out, mount{unesc.Replace(f[4]), g[0]})
	}
	return out
}

func within(p, dir string) bool { return p == dir || dir == "/" || strings.HasPrefix(p, dir+"/") }

// mountOf returns the file system that contains a path.
func mountOf(ms []mount, p string) mount {
	best := mount{path: "/"}
	for _, m := range ms {
		if within(p, m.path) && len(m.path) >= len(best.path) {
			best = m
		}
	}
	return best
}

// snapshots freezes file systems on first use, so that everything in a backup is from the same moment and running
// databases look like after a power cut, which they can handle. Without btrfs the live files are read.
type snapshots struct {
	e      *Engine
	mounts []mount
	made   map[string]string // mount point → snapshot, "" = none possible
}

func (e *Engine) newSnapshots() *snapshots {
	b, _ := os.ReadFile("/proc/self/mountinfo")
	return &snapshots{e: e, mounts: parseMounts(string(b)), made: map[string]string{}}
}

func (s *snapshots) path(ctx context.Context, p string) string {
	m := mountOf(s.mounts, p)
	snap, seen := s.made[m.path]
	if !seen {
		if m.fs == "btrfs" {
			dst := filepath.Join(snapDir, snapPrefix+strconv.Itoa(len(s.made)))
			if out, err := command(ctx, "btrfs", "subvolume", "snapshot", "-r", m.path, dst).CombinedOutput(); err == nil {
				snap = dst
			} else {
				s.e.logf("no snapshot of %s, reading the live files: %s", m.path, bytes.TrimSpace(out))
			}
		}
		s.made[m.path] = snap
	}
	if snap == "" {
		return p
	}
	rel, _ := filepath.Rel(m.path, p)
	return filepath.Join(snap, rel)
}

// below returns file systems mounted under a path. A snapshot does not contain them.
func (s *snapshots) below(p string) []string {
	var out []string
	for _, m := range s.mounts {
		if m.path != p && within(m.path, p) {
			out = append(out, m.path)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func deleteSnapshots(prefix string) {
	l, _ := filepath.Glob(filepath.Join(snapDir, prefix+"*"))
	for _, p := range l {
		apply.ExecRunner{}.Run(nil, "btrfs", "subvolume", "delete", p)
	}
}

func (e *Engine) beforeFile() string { return filepath.Join(e.Store.State, "before-restore") }

// keepBefore saves the router's state before a restore. The data that a restore overwrites can be taken from there.
func (e *Engine) keepBefore(ctx context.Context) {
	deleteSnapshots(beforePrefix)
	for name, p := range map[string]string{"system": "/", "config": "/etc/vanilla-router", "state": "/var/lib/vanilla-router"} {
		if out, err := command(ctx, "btrfs", "subvolume", "snapshot", "-r", p, filepath.Join(snapDir, beforePrefix+name)).CombinedOutput(); err != nil {
			e.warn("The state before the restore could not be kept: %s", bytes.TrimSpace(out))
			return
		}
	}
	os.WriteFile(e.beforeFile(), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
}

// DropBefore deletes the state before the last restore after two weeks, because it takes up space.
func (e *Engine) DropBefore() {
	if fi, err := os.Stat(e.beforeFile()); err == nil && time.Since(fi.ModTime()) > beforeKeep {
		deleteSnapshots(beforePrefix)
		os.Remove(e.beforeFile())
	}
}
