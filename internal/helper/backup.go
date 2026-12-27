// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"vanilla-router/internal/backup"
	"vanilla-router/internal/config"
)

// Backup servers (F-ADD-03, D-22). The jobs run in units of their own (vr-backup@<server>, vr-backup-job), this file only
// changes the configuration, starts them on schedule and shows how far they are.

const maxBackupServers = 32

func (s *Server) backupStore() backup.Store {
	return backup.Store{State: s.Path(backup.StateDir), Run: s.Path(backup.RunDir)}
}

func (s *Server) backupSecrets() string { return s.Path(s.cfg.SecretsDir) }

func routerZone(c *config.Config) *time.Location {
	if l, err := time.LoadLocation(c.System.Timezone); err == nil {
		return l
	}
	return time.UTC
}

type backupServerInfo struct {
	config.BackupServer
	Fingerprint string       `json:"fingerprint"`
	State       backup.State `json:"state"`
	Managed     bool         `json:"managed"` // runs vanilla-server, so it decides itself when to switch off
	Next        time.Time    `json:"next,omitzero"`
}

// backupServer returns the configuration and one of its servers.
func (s *Server) backupServer(id string) (*config.Config, config.BackupServer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.loadConfig()
	if err != nil {
		return nil, config.BackupServer{}, err
	}
	p := c.BackupServerByID(id)
	if p == nil {
		return nil, config.BackupServer{}, Userf("This backup server does not exist.")
	}
	return c, *p, nil
}

// changeBackup changes the backup section and saves it. s.mu must be held.
func (s *Server) changeBackup(f func(*config.Backup) error) error {
	c, err := s.loadConfig()
	if err != nil {
		return err
	}
	b := config.Backup{RouterID: newID()}
	if c.Backup != nil {
		b = *c.Backup
	}
	b.Servers = slices.Clone(b.Servers)
	if err := f(&b); err != nil {
		return err
	}
	if len(b.Servers) > maxBackupServers {
		return Userf("More than %d backup servers are not possible.", maxBackupServers)
	}
	nc := *c
	nc.Backup = &b
	_, err = s.commitConfig(&nc, 0)
	return err
}

func serverIndex(b *config.Backup, id string) int {
	return slices.IndexFunc(b.Servers, func(x config.BackupServer) bool { return x.ID == id })
}

// backupRemote finds the server without waking it and prepares a connection.
func (s *Server) backupRemote(ctx context.Context, id string) (*backup.Remote, error) {
	_, srv, err := s.backupServer(id)
	if err != nil {
		return nil, err
	}
	addr, ok := backup.Find(ctx, srv)
	if !ok {
		return nil, Userf("The server is not reachable. Is it switched on?")
	}
	r, err := backup.Open(srv, addr, s.backupSecrets(), s.backupStore().Run)
	if err != nil {
		return nil, &UserError{Msg: err.Error()}
	}
	return r, nil
}

func (s *Server) startBackupUnit(ctx context.Context, unit string) error {
	if s.cfg.DryRun {
		return nil
	}
	run(ctx, "systemctl", "reset-failed", unit)
	_, err := run(ctx, "systemctl", "start", "--no-block", unit)
	return err
}

// backupBusy refuses a second job started by hand. Scheduled ones queue.
func (s *Server) backupBusy() error {
	if s.backupStore().Busy() {
		return Userf("Another backup or restore is running. Please wait until it has finished.")
	}
	return nil
}

func (s *Server) registerBackup() {
	type idParam struct {
		ID string `json:"id"`
	}
	withID := func(name string, f func(ctx context.Context, id string) (any, error)) {
		s.handle(name, func(ctx context.Context, raw json.RawMessage) (any, error) {
			var p idParam
			if err := decode(raw, &p); err != nil {
				return nil, err
			}
			return f(ctx, p.ID)
		})
	}

	s.handle("backup.get", func(ctx context.Context, _ json.RawMessage) (any, error) {
		s.mu.Lock()
		c, err := s.loadConfig()
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		st := s.backupStore()
		now := time.Now().In(routerZone(c))
		out := []backupServerInfo{}
		router := ""
		if c.Backup != nil {
			router = c.Backup.RouterID
			for _, b := range c.Backup.Servers {
				i := backupServerInfo{BackupServer: b, Fingerprint: backup.Fingerprint(b.HostKey), State: st.Load(b.ID), Managed: s.backupManaged(c, b)}
				if b.HostKey != "" {
					i.Next = backup.Next(b, now)
				}
				out = append(out, i)
			}
		}
		return map[string]any{"router_id": router, "servers": out, "job": st.Job(), "busy": st.Busy(), "timezone": c.System.Timezone,
			"lan": c.LAN.IPv4, "dry_run": s.cfg.DryRun}, nil
	})

	s.handle("backup.server.set", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p config.BackupServer
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		p.Name, p.Host, p.Path = strings.TrimSpace(p.Name), strings.ToLower(strings.TrimSpace(p.Host)), strings.TrimRight(strings.TrimSpace(p.Path), "/")
		p.User = strings.TrimSpace(p.User)
		if p.MAC = strings.TrimSpace(p.MAC); p.MAC != "" {
			m, err := config.NormalizeMAC(p.MAC)
			if err != nil {
				return nil, Userf("%v", err)
			}
			p.MAC = m
		}
		slices.Sort(p.Days)
		p.Days = slices.Compact(p.Days)
		s.mu.Lock()
		defer s.mu.Unlock()
		isNew := p.ID == ""
		if isNew {
			p.ID = newID()
			key, err := backup.NewKey(ctx, s.backupSecrets(), p)
			if err != nil {
				return nil, err
			}
			p.PublicKey, p.HostKey = key, ""
		}
		wasScheduled := false
		err := s.changeBackup(func(b *config.Backup) error {
			if isNew {
				b.Servers = append(b.Servers, p)
				return nil
			}
			i := serverIndex(b, p.ID)
			if i < 0 {
				return Userf("This backup server does not exist.")
			}
			old := b.Servers[i]
			// Keys are never taken from the form
			p.PublicKey, p.HostKey = old.PublicKey, old.HostKey
			wasScheduled = old.Schedule && old.Time == p.Time && slices.Equal(old.Days, p.Days)
			b.Servers[i] = p
			return nil
		})
		if err != nil {
			if isNew {
				os.Remove(filepath.Join(s.backupSecrets(), p.KeyRef()))
			}
			return nil, err
		}
		if !wasScheduled { // a new time counts from now, it is not made up for
			if err := s.backupStore().Update(p.ID, func(st *backup.State) { st.Since = time.Now() }); err != nil {
				return nil, err
			}
		}
		return map[string]string{"id": p.ID}, nil
	})

	withID("backup.server.delete", func(ctx context.Context, id string) (any, error) {
		if err := s.backupBusy(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		var gone config.BackupServer
		if err := s.changeBackup(func(b *config.Backup) error {
			i := serverIndex(b, id)
			if i < 0 {
				return Userf("This backup server does not exist.")
			}
			gone = b.Servers[i]
			b.Servers = slices.Delete(b.Servers, i, i+1)
			return nil
		}); err != nil {
			return nil, err
		}
		os.Remove(filepath.Join(s.backupSecrets(), gone.KeyRef()))
		s.backupStore().Remove(id)
		return nil, nil
	})

	withID("backup.server.newkey", func(ctx context.Context, id string) (any, error) {
		if err := s.backupBusy(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return nil, s.changeBackup(func(b *config.Backup) error {
			i := serverIndex(b, id)
			if i < 0 {
				return Userf("This backup server does not exist.")
			}
			key, err := backup.NewKey(ctx, s.backupSecrets(), b.Servers[i])
			b.Servers[i].PublicKey = key
			return err
		})
	})

	withID("backup.server.script", func(ctx context.Context, id string) (any, error) {
		_, srv, err := s.backupServer(id)
		if err != nil {
			return nil, err
		}
		return map[string]string{"script": backup.SetupScript(srv), "public_key": srv.PublicKey}, nil
	})

	withID("backup.server.scan", func(ctx context.Context, id string) (any, error) {
		_, srv, err := s.backupServer(id)
		if err != nil {
			return nil, err
		}
		if s.cfg.DryRun {
			key := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
			return map[string]string{"host_key": key, "fingerprint": backup.Fingerprint(key)}, nil
		}
		addr, ok := backup.Find(ctx, srv)
		if !ok {
			return nil, Userf("The server is not reachable. Is it switched on?")
		}
		key, err := backup.ScanHostKey(ctx, addr, srv.Port)
		if err != nil {
			return nil, &UserError{Msg: err.Error()}
		}
		return map[string]string{"host_key": key, "fingerprint": backup.Fingerprint(key)}, nil
	})

	s.handle("backup.server.trust", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ID      string `json:"id"`
			HostKey string `json:"host_key"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		if backup.Fingerprint(p.HostKey) == "" {
			return nil, Userf("Invalid key.")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return nil, s.changeBackup(func(b *config.Backup) error {
			i := serverIndex(b, p.ID)
			if i < 0 {
				return Userf("This backup server does not exist.")
			}
			b.Servers[i].HostKey = p.HostKey
			return nil
		})
	})

	withID("backup.server.check", func(ctx context.Context, id string) (any, error) {
		if s.cfg.DryRun {
			return backup.Check{Address: "192.0.2.10", Rsync: true, Folder: true, Power: true, Free: 3 << 40, Total: 4 << 40, MAC: "02:00:00:00:00:10"}, nil
		}
		r, err := s.backupRemote(ctx, id)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
		defer cancel()
		c, err := r.Check(ctx)
		if err != nil {
			return nil, &UserError{Msg: err.Error()}
		}
		// Known without asking the owner: the address that the next Wake-on-LAN packet needs
		if r.Srv.MAC == "" && c.MAC != "" {
			s.mu.Lock()
			defer s.mu.Unlock()
			if err := s.changeBackup(func(b *config.Backup) error {
				if i := serverIndex(b, id); i >= 0 {
					b.Servers[i].MAC = c.MAC
				}
				return nil
			}); err != nil {
				return nil, err
			}
		}
		return c, nil
	})

	withID("backup.server.online.get", func(ctx context.Context, id string) (any, error) {
		_, srv, err := s.backupServer(id)
		if err != nil {
			return nil, err
		}
		if s.cfg.DryRun {
			return map[string]bool{"online": true}, nil
		}
		_, ok := backup.Find(ctx, srv)
		return map[string]bool{"online": ok}, nil
	})

	withID("backup.server.wake", func(ctx context.Context, id string) (any, error) {
		c, srv, err := s.backupServer(id)
		if err != nil || s.cfg.DryRun {
			return nil, err
		}
		if x := c.ServerByMAC(srv.MAC); x != nil {
			return nil, s.wakeServer(c, *x)
		}
		if err := backup.Wake(ctx, c, srv); err != nil {
			s.cfg.Log.Error("backup: wake-on-lan", "err", err)
			return nil, Userf("The wake packet could not be sent.")
		}
		return nil, nil
	})

	withID("backup.server.poweroff", func(ctx context.Context, id string) (any, error) {
		if err := s.backupBusy(); err != nil || s.cfg.DryRun {
			return nil, err
		}
		r, err := s.backupRemote(ctx, id)
		if err != nil {
			return nil, err
		}
		if err := r.PowerOff(ctx); err != nil {
			return nil, &UserError{Msg: err.Error()}
		}
		return nil, s.backupStore().Update(id, func(st *backup.State) { st.Woken = time.Time{} })
	})

	withID("backup.run", func(ctx context.Context, id string) (any, error) {
		_, srv, err := s.backupServer(id)
		if err != nil {
			return nil, err
		}
		if srv.HostKey == "" {
			return nil, Userf("Please confirm the server's fingerprint first.")
		}
		if err := s.backupBusy(); err != nil {
			return nil, err
		}
		if s.cfg.DryRun {
			go s.fakeBackup(id, "run")
			return nil, nil
		}
		return nil, s.startBackupUnit(ctx, "vr-backup@"+srv.ID+".service")
	})

	startRequest := func(ctx context.Context, q backup.Request) error {
		_, srv, err := s.backupServer(q.Server)
		if err != nil {
			return err
		}
		if srv.HostKey == "" {
			return Userf("Please confirm the server's fingerprint first.")
		}
		if err := q.Validate(); err != nil {
			return &UserError{Msg: err.Error()}
		}
		if err := s.backupBusy(); err != nil {
			return err
		}
		if s.cfg.DryRun {
			go s.fakeBackup(q.Server, q.Kind)
			return nil
		}
		if err := s.backupStore().WriteRequest(q); err != nil {
			return err
		}
		return s.startBackupUnit(ctx, "vr-backup-job.service")
	}
	withID("backup.refresh", func(ctx context.Context, id string) (any, error) {
		return nil, startRequest(ctx, backup.Request{Kind: "list", Server: id})
	})
	s.handle("backup.restore", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p backup.Request
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		p.Kind = "restore"
		if p.Settings {
			if s.pendingInfo() != nil {
				return nil, Userf("A change of the settings is still waiting for confirmation. Please confirm or revert it first.")
			}
		}
		return nil, startRequest(ctx, p)
	})
	s.handle("backup.cancel", func(ctx context.Context, _ json.RawMessage) (any, error) {
		st := s.backupStore()
		j := st.Job()
		if j == nil || !st.Busy() {
			return nil, Userf("No job is running.")
		}
		if j.Kind == "restore" {
			return nil, Userf("A restore cannot be cancelled, the router would be left half restored.")
		}
		if err := st.MarkCancelled(); err != nil {
			return nil, err
		}
		if j.Kind == "list" {
			return nil, s.apply(ctx, "systemctl", "stop", "--no-block", "vr-backup-job.service")
		}
		return nil, s.apply(ctx, "systemctl", "stop", "--no-block", "vr-backup@"+j.Server+".service")
	})

	// Recovery file
	s.handle("backup.recovery.export", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Password string `json:"password"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		c, err := s.loadConfig()
		if err != nil {
			return nil, err
		}
		if c.Backup == nil || len(c.Backup.Servers) == 0 {
			return nil, Userf("Please add a backup server first.")
		}
		r := backup.Recovery{Created: time.Now().UTC().Truncate(time.Second), RouterName: c.System.Hostname + "." + c.DNS.Domain,
			LAN: c.LAN.IPv4, Backup: *c.Backup, Keys: map[string]string{}}
		for _, srv := range c.Backup.Servers {
			b, err := os.ReadFile(filepath.Join(s.backupSecrets(), srv.KeyRef()))
			if err != nil {
				return nil, err
			}
			r.Keys[srv.ID] = string(b)
		}
		sealed, err := r.Seal(p.Password)
		if err != nil {
			return nil, &UserError{Msg: err.Error()}
		}
		return sealed, nil
	})

	s.handle("backup.recovery.import", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			File     backup.SealedRecovery `json:"file"`
			Password string                `json:"password"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		r, err := p.File.Open(p.Password)
		if err != nil {
			return nil, &UserError{Msg: err.Error()}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := s.changeBackup(func(b *config.Backup) error {
			if len(b.Servers) == 0 {
				b.RouterID = r.Backup.RouterID // a new router continues the series
			}
			for _, srv := range r.Backup.Servers {
				if serverIndex(b, srv.ID) >= 0 {
					continue // still there, with keys that may be newer
				}
				if r.Keys[srv.ID] == "" {
					return Userf("The recovery file cannot be read.")
				}
				// Off until the restore: backups of the still empty router would push out the good ones
				srv.Schedule = false
				b.Servers = append(b.Servers, srv)
			}
			// Checks the IDs, before they become file names
			t := config.Config{Backup: b}
			if err := t.ValidateBackup(); err != nil {
				return userConfigError(err)
			}
			for _, srv := range r.Backup.Servers {
				f := filepath.Join(s.backupSecrets(), srv.KeyRef())
				if _, err := os.Stat(f); errors.Is(err, os.ErrNotExist) {
					if err := config.WriteFileAtomic(f, []byte(r.Keys[srv.ID]), 0o600); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
		return map[string]string{"router_name": r.RouterName, "lan": r.LAN}, nil
	})

	if !s.cfg.DryRun {
		go s.backupScheduler()
	}
}

// backupScheduler starts due backups. It looks at the clock instead of using systemd timers, so that a changed schedule
// needs no generated units, and a missed or interrupted backup is noticed.
func (s *Server) backupScheduler() {
	st := s.backupStore()
	for range time.Tick(30 * time.Second) {
		s.mu.Lock()
		c, err := s.loadConfig()
		s.mu.Unlock()
		if err != nil || c.Backup == nil || st.Busy() {
			continue
		}
		now := time.Now().In(routerZone(c))
		for _, srv := range c.Backup.Servers {
			state := st.Load(srv.ID)
			if state.Since.IsZero() {
				st.Update(srv.ID, func(x *backup.State) { x.Since = now })
				continue
			}
			if !backup.Due(srv, state, now) {
				continue
			}
			s.cfg.Log.Info("backup: starting on schedule", "server", srv.Name)
			if err := s.startBackupUnit(context.Background(), "vr-backup@"+srv.ID+".service"); err != nil {
				s.cfg.Log.Error("backup: not started", "server", srv.Name, "err", err)
			}
			break // one after the other, the next one is due at the next look
		}
	}
}

// fakeBackup simulates a job for the test instance.
func (s *Server) fakeBackup(id, kind string) {
	st := s.backupStore()
	unlock, err := st.Lock(false)
	if err != nil {
		return
	}
	defer unlock()
	j := backup.Job{Server: id, Kind: kind, Started: time.Now()}
	for _, p := range []string{"Connecting to the server", "Backing up the settings", "Backing up the file share"} {
		for n := 0; n <= 100; n += 20 {
			j.Phase, j.Percent, j.Bytes, j.Speed = p, n, int64(n)<<30, "98.50MB/s"
			st.SaveJob(j)
			time.Sleep(300 * time.Millisecond)
		}
	}
	j.Ended = time.Now()
	st.SaveJob(j)
	s.mu.Lock()
	c, err := s.loadConfig()
	s.mu.Unlock()
	if err != nil || c.Backup == nil || kind == "restore" {
		return
	}
	now := time.Now().UTC().Truncate(time.Second)
	st.Update(id, func(x *backup.State) {
		if kind == "run" {
			x.LastStart, x.LastEnd, x.LastOK = j.Started, j.Ended, j.Ended
			x.Versions = append([]backup.Version{{Format: 1, RouterID: c.Backup.RouterID, RouterName: "router.home.arpa", LAN: c.LAN.IPv4, ID: now.Format("20060102-150405"),
				Created: now, Settings: true, Files: true, Containers: []string{"example-app", "example-db"}, Size: 210 << 30, New: 3 << 30}}, x.Versions...)
		}
		x.Listed, x.Free, x.Total = now, 3<<40, 4<<40
	})
}
