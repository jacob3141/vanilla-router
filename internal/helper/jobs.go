// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"vanilla-router/internal/backup"
	"vanilla-router/internal/config"
	"vanilla-router/internal/jobs"
	"vanilla-router/internal/servers"
)

// What a server is for (PLAN.md 3.13.7), and the jobs of those that process something (3.13.3).

const (
	defaultBackupUser = "vr-backup"
	defaultBackupPath = "/srv/router-backup"
	defaultJobFolder  = "/srv/jobs"
	presetValid       = 12 * time.Hour
)

// TaskChoice is what the owner ticks for a server. The tasks can be combined freely.
type TaskChoice struct {
	Backup     bool   `json:"backup"`
	BackupPath string `json:"backup_path"`
	Jobs       bool   `json:"jobs"`
	Folder     string `json:"folder"`
	Docker     bool   `json:"docker"`
	Parallel   int    `json:"parallel"`
	Console    bool   `json:"console"`
}

// ServerPreset is what the owner chose before a server exists: it fills in the form when that server wants to connect.
type ServerPreset struct {
	Name     string     `json:"name"`
	Shutdown string     `json:"shutdown"`
	Tasks    TaskChoice `json:"tasks"`
	BMC      string     `json:"bmc"`
	at       time.Time
}

func trimPath(p, def string) string {
	if p = strings.TrimRight(strings.TrimSpace(p), "/"); p == "" {
		return def
	}
	return p
}

// chooseTasks enters the tasks of a server into a configuration that is not saved yet. address is where the server was seen,
// for a new backup server. It returns the ID of a backup server it created, whose key has to go if saving fails.
func (s *Server) chooseTasks(ctx context.Context, nc *config.Config, id string, t TaskChoice, address string) (created string, err error) {
	x := nc.ServerByID(id)
	b := nc.BackupServerByMAC(x.MAC)
	x.Console = t.Console
	if t.Jobs {
		x.Jobs = &config.ServerJobs{Folder: trimPath(t.Folder, defaultJobFolder), Docker: t.Docker, Parallel: max(t.Parallel, 1)}
	} else {
		if slices.ContainsFunc(nc.Jobs, func(j config.Job) bool { return j.Server == id }) {
			return "", Userf("There are still saved jobs for this server. Please delete them first.")
		}
		d, err := s.jobs.Load()
		if err != nil {
			return "", err
		}
		if len(d.Active(id)) > 0 {
			return "", Userf("Jobs are still running on this server.")
		}
		x.Jobs = nil
	}
	switch {
	case b != nil && !t.Backup:
		return "", Userf("This server holds backups. Please remove it on the page Backup first.")
	case b != nil: // whoever switches it off, both places say the same
		b.Shutdown = x.Shutdown
	case t.Backup:
		if x.MAC == "" {
			return "", Userf("Backups need the MAC address of the server.")
		}
		if a, err := netip.ParseAddr(address); err != nil || !a.Is4() {
			if address = s.addressOf(ctx, x.MAC); address == "" {
				return "", Userf("The address of the server is not known. Please switch it on first.")
			}
		}
		n := config.BackupServer{ID: newID(), Name: x.Name, Host: address, Port: 22, User: defaultBackupUser, Path: trimPath(t.BackupPath, defaultBackupPath),
			MAC: x.MAC, Wake: true, Shutdown: x.Shutdown, Settings: true, Files: true, Containers: true, Schedule: true, Time: "02:00",
			KeepDaily: 7, KeepWeekly: 4, KeepMonthly: 6}
		if n.PublicKey, err = backup.NewKey(ctx, s.backupSecrets(), n); err != nil {
			return "", err
		}
		all := config.Backup{RouterID: newID()}
		if nc.Backup != nil {
			all = *nc.Backup
		}
		all.Servers = append(slices.Clone(all.Servers), n)
		nc.Backup = &all
		return n.ID, nil
	}
	return "", nil
}

// addressOf looks for the IPv4 address of a server that is on.
func (s *Server) addressOf(ctx context.Context, mac string) string {
	if s.cfg.DryRun {
		return "192.0.2.10"
	}
	a, _ := backup.Find(ctx, config.BackupServer{MAC: mac, Port: 22})
	return a
}

// changeServer changes one server together with its tasks and saves both at once. s.mu must be held.
func (s *Server) changeServer(ctx context.Context, f func(nc *config.Config) (id string, err error), t *TaskChoice, address string) error {
	c, err := s.loadConfig()
	if err != nil {
		return err
	}
	nc := *c
	nc.Servers, nc.Management = slices.Clone(c.Servers), slices.Clone(c.Management)
	if c.Backup != nil {
		b := *c.Backup
		b.Servers = slices.Clone(b.Servers)
		nc.Backup = &b
	}
	id, err := f(&nc)
	if err != nil {
		return err
	}
	created := ""
	if t != nil {
		if created, err = s.chooseTasks(ctx, &nc, id, *t, address); err != nil {
			return err
		}
	}
	if _, err = s.commitConfig(&nc, 0); err != nil && created != "" {
		os.Remove(filepath.Join(s.backupSecrets(), config.BackupServer{ID: created}.KeyRef()))
	}
	return err
}

// setupFor is what a server is told when somebody runs `vr-server setup` on it.
func setupFor(c *config.Config, x config.Server) servers.Setup {
	o := servers.Setup{Console: x.Console}
	if b := c.BackupServerByMAC(x.MAC); b != nil {
		o.Backup = &servers.BackupSetup{User: b.User, Path: b.Path, Key: b.PublicKey}
	}
	if x.Jobs != nil {
		j := *x.Jobs
		o.Jobs = &j
	}
	return o
}

// setupNeeded says whether the server still has to be set up for what the owner chose. A backup server that was set up in
// the old way, with the command from the page Backup, is complete.
func setupNeeded(c *config.Config, x config.Server, r *servers.Report) bool {
	if jobSetupNeeded(x, r) || x.Console && (r == nil || r.Tasks == nil || !r.Tasks.Console) {
		return true
	}
	b := c.BackupServerByMAC(x.MAC)
	return b != nil && b.HostKey == ""
}

// jobSetupNeeded is the part of it that jobs have to wait for.
func jobSetupNeeded(x config.Server, r *servers.Report) bool {
	var t servers.Tasks
	if r != nil && r.Tasks != nil {
		t = *r.Tasks
	}
	j := x.Jobs
	return j != nil && (t.Jobs != j.Folder || j.Docker && !t.Docker)
}

// takeHostKey pins the SSH key of a backup server. It comes over the connection whose key the owner compared, so nothing has
// to be compared again.
func (s *Server) takeHostKey(c *config.Config, x config.Server, r servers.Report) {
	b := c.BackupServerByMAC(x.MAC)
	if b == nil || r.Tasks == nil || r.Tasks.Backup != b.Path || r.HostKey == b.HostKey || !config.ValidHostKey(r.HostKey) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.changeBackup(func(all *config.Backup) error {
		if i := serverIndex(all, b.ID); i >= 0 {
			all.Servers[i].HostKey = r.HostKey
		}
		return nil
	}); err != nil {
		s.cfg.Log.Error("host key of the backup server", "server", x.Name, "err", err)
	}
}

// jobsNeed says whether a server still has jobs to do.
func (s *Server) jobsNeed(x config.Server) bool {
	if x.Jobs == nil {
		return false
	}
	d, err := s.jobs.Load()
	return err == nil && len(d.Active(x.ID)) > 0
}

// JobRun is a run as the page shows it.
type JobRun struct {
	jobs.Run
	ServerName string `json:"server_name"`
}

// SavedJob is a saved job as the page shows it.
type SavedJob struct {
	config.Job
	Next time.Time `json:"next,omitzero"`
}

func jobError(err error) error {
	if err == nil {
		return nil
	}
	return &UserError{Msg: err.Error()}
}

// checkJob normalizes a job from the form and checks that its server takes it.
func checkJob(c *config.Config, j *config.Job) error {
	j.Name, j.Image = strings.TrimSpace(j.Name), strings.TrimSpace(j.Image)
	j.Command = strings.TrimSpace(strings.ReplaceAll(j.Command, "\r\n", "\n"))
	if j.Kind == config.JobProgram {
		j.Image = ""
	}
	if !j.Schedule {
		j.Time, j.Days = "", nil
	}
	slices.Sort(j.Days)
	j.Days = slices.Compact(j.Days)
	id := j.ID
	if id == "" {
		j.ID = newID()
	}
	err := config.ValidateJob(*j)
	j.ID = id
	if err != nil {
		return userConfigError(err)
	}
	x := c.ServerByID(j.Server)
	if x == nil || x.Jobs == nil {
		return Userf("This server does not take jobs.")
	}
	if j.Kind == config.JobContainer && !x.Jobs.Docker {
		return Userf("This server does not run containers. That can be changed on the page Servers.")
	}
	return nil
}

func (s *Server) kickJobs() {
	select {
	case s.jobKick <- struct{}{}:
	default:
	}
}

// enqueue starts a job as soon as its server has time.
func (s *Server) enqueue(j config.Job) (string, error) {
	id := newID()
	err := s.jobs.Update(func(d *jobs.Data) error { return d.Add(id, j, false, time.Now()) })
	if err != nil {
		return "", jobError(err)
	}
	s.kickJobs()
	return id, nil
}

func (s *Server) registerJobs() {
	type idParam struct {
		ID string `json:"id"`
	}
	config1 := func() (*config.Config, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.loadConfig()
	}
	withID := func(name string, f func(id string) (any, error)) {
		s.handle(name, func(ctx context.Context, raw json.RawMessage) (any, error) {
			var p idParam
			if err := decode(raw, &p); err != nil {
				return nil, err
			}
			return f(p.ID)
		})
	}

	s.handle("jobs.get", func(ctx context.Context, _ json.RawMessage) (any, error) {
		c, err := config1()
		if err != nil {
			return nil, err
		}
		d, err := s.jobs.Load()
		if err != nil {
			return nil, err
		}
		type target struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			Folder string `json:"folder"`
			Docker bool   `json:"docker"`
			Online bool   `json:"online"`
			Waking bool   `json:"waking"`
			Setup  bool   `json:"setup"` // still has to be set up
		}
		names, ts := map[string]string{}, []target{}
		for _, x := range c.Servers {
			names[x.ID] = x.Name
			if x.Jobs == nil {
				continue
			}
			i := s.serverInfo(c, x)
			ts = append(ts, target{x.ID, x.Name, x.Jobs.Folder, x.Jobs.Docker, i.Online, i.Waking, jobSetupNeeded(x, s.serverStore().Load(x.ID).Report)})
		}
		now := time.Now().In(routerZone(c))
		saved, runs := []SavedJob{}, []JobRun{}
		for _, j := range c.Jobs {
			saved = append(saved, SavedJob{j, jobs.Next(j, now)})
		}
		for _, r := range slices.Backward(d.Runs) {
			runs = append(runs, JobRun{r, names[r.Job.Server]})
		}
		// Somebody looks: then running jobs send their output every few seconds
		s.live.mu.Lock()
		s.live.watch = time.Now()
		s.live.mu.Unlock()
		return map[string]any{"servers": ts, "saved": saved, "runs": runs, "timezone": c.System.Timezone}, nil
	})

	s.handle("jobs.run", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var j config.Job
		if err := decode(raw, &j); err != nil {
			return nil, err
		}
		c, err := config1()
		if err != nil {
			return nil, err
		}
		j.ID, j.Schedule = "", false
		if err := checkJob(c, &j); err != nil {
			return nil, err
		}
		id, err := s.enqueue(j)
		return map[string]string{"id": id}, err
	})

	s.handle("jobs.save", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var j config.Job
		if err := decode(raw, &j); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		c, err := s.loadConfig()
		if err != nil {
			return nil, err
		}
		if err := checkJob(c, &j); err != nil {
			return nil, err
		}
		nc := *c
		nc.Jobs = slices.Clone(c.Jobs)
		var old *config.Job
		if j.ID == "" {
			j.ID = newID()
			nc.Jobs = append(nc.Jobs, j)
		} else {
			if old = c.JobByID(j.ID); old == nil {
				return nil, Userf("This job does not exist (any more).")
			}
			*nc.JobByID(j.ID) = j
		}
		if _, err := s.commitConfig(&nc, 0); err != nil {
			return nil, err
		}
		if j.Schedule && (old == nil || !old.Schedule || old.Time != j.Time || !slices.Equal(old.Days, j.Days)) {
			if err := s.jobs.Update(func(d *jobs.Data) error { d.Restamp(j.ID, time.Now()); return nil }); err != nil {
				return nil, err
			}
		}
		return map[string]string{"id": j.ID}, nil
	})

	withID("jobs.delete", func(id string) (any, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		c, err := s.loadConfig()
		if err != nil {
			return nil, err
		}
		nc := *c
		nc.Jobs = slices.DeleteFunc(slices.Clone(c.Jobs), func(j config.Job) bool { return j.ID == id })
		_, err = s.commitConfig(&nc, 0)
		return nil, err
	})

	// Starts a saved job, or repeats a run
	withID("jobs.start", func(id string) (any, error) {
		c, err := config1()
		if err != nil {
			return nil, err
		}
		var j config.Job
		if p := c.JobByID(id); p != nil {
			j = *p
		} else {
			d, err := s.jobs.Load()
			if err != nil {
				return nil, err
			}
			i := slices.IndexFunc(d.Runs, func(r jobs.Run) bool { return r.ID == id })
			if i < 0 {
				return nil, Userf("This job does not exist (any more).")
			}
			j = d.Runs[i].Job
		}
		check := j
		if err := checkJob(c, &check); err != nil {
			return nil, err
		}
		n, err := s.enqueue(j)
		return map[string]string{"id": n}, err
	})

	withID("jobs.cancel", func(id string) (any, error) {
		return nil, jobError(s.jobs.Update(func(d *jobs.Data) error { return d.Cancel(id, time.Now()) }))
	})
	withID("jobs.remove", func(id string) (any, error) {
		if !pairingIDRe.MatchString(id) {
			return nil, Userf("Invalid parameters.")
		}
		return nil, jobError(s.jobs.Remove(id))
	})
	withID("jobs.log.get", func(id string) (any, error) {
		if !pairingIDRe.MatchString(id) {
			return nil, Userf("Invalid parameters.")
		}
		return map[string]string{"log": s.jobs.Log(id)}, nil
	})
}

func (s *Server) registerJobLink() {
	s.handle("srv.setup", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ID string `json:"id"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		c, x, err := s.server(p.ID)
		if err != nil {
			return nil, err
		}
		return setupFor(c, x), nil
	})
	s.handle("srv.job", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ID     string            `json:"id"`
			Report servers.JobReport `json:"report"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		if _, _, err := s.server(p.ID); err != nil {
			return nil, err
		}
		if !pairingIDRe.MatchString(p.Report.ID) {
			return nil, Userf("Invalid parameters.")
		}
		return nil, jobError(s.jobs.Accept(p.ID, p.Report, time.Now()))
	})
}

// jobLoop plans jobs and wakes the servers that have something to do.
func (s *Server) jobLoop(ctx context.Context) {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	woke := map[string]bool{}
	for {
		s.jobStep(woke, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.terms.sweep(time.Now())
		case <-s.jobKick:
		}
	}
}

func (s *Server) jobStep(woke map[string]bool, now time.Time) {
	s.mu.Lock()
	c, err := s.loadConfig()
	s.mu.Unlock()
	if err != nil {
		return
	}
	d, err := s.jobs.Load()
	if err != nil {
		s.cfg.Log.Error("jobs", "err", err)
		return
	}
	if slices.ContainsFunc(c.Jobs, func(j config.Job) bool { return j.Schedule }) || len(d.Marks) > 0 {
		zone := now.In(routerZone(c))
		if err := s.jobs.Update(func(x *jobs.Data) error { x.Plan(c.Jobs, newID, zone); d = *x; return nil }); err != nil {
			s.cfg.Log.Error("jobs", "err", err)
			return
		}
	}
	fail := func(id, why string) {
		if err := s.jobs.Update(func(x *jobs.Data) error { x.Fail(id, why, now); return nil }); err != nil {
			s.cfg.Log.Error("jobs", "err", err)
		}
		delete(woke, id)
	}
	for _, x := range c.Servers {
		if len(d.Active(x.ID)) == 0 || s.live.online(x.ID) && !s.isGoing(x.ID, now) {
			delete(woke, x.ID)
			continue
		}
		s.live.mu.Lock()
		_, waking := s.live.waking[x.ID]
		failed := s.live.failed[x.ID]
		s.live.mu.Unlock()
		switch {
		case waking:
		case x.MAC == "" && c.BMCByServer(x.ID) == nil:
			fail(x.ID, "The server is off, and the router cannot switch it on without its MAC address.")
		case woke[x.ID] && failed:
			fail(x.ID, "The server could not be switched on.")
		default:
			woke[x.ID] = true
			if err := s.wakeServer(c, x); err != nil {
				s.cfg.Log.Info("jobs: not woken", "server", x.Name, "err", err)
			}
		}
	}
}

func (s *Server) isGoing(id string, now time.Time) bool {
	st := s.serverStore().Load(id)
	return st.IsGoing(now)
}
