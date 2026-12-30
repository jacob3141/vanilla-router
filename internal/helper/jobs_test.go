// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vanilla-router/internal/config"
	"vanilla-router/internal/servers"
)

const testHostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

// Both tasks at once, chosen while confirming the code.
func TestPairWithTasks(t *testing.T) {
	s := newDryServer(t, nil)
	requestServer(t, s, "02:00:00:00:00:51", "box")
	w := waiting(t, s)[0]
	pair := func(tasks map[string]any) (map[string]any, error) {
		return call(t, s, "servers.pair", map[string]any{"id": w.ID, "code": w.Code, "name": "Big box", "shutdown": "never", "tasks": tasks})
	}
	if _, err := pair(map[string]any{"backup": true, "backup_path": "/srv/x", "jobs": true, "folder": "/srv/x/jobs"}); err == nil {
		t.Fatal("jobs may reach the backups")
	}
	c, _ := s.loadConfig()
	if len(c.Servers) != 0 || c.Backup != nil {
		t.Fatal("half a server was saved")
	}
	m, err := pair(map[string]any{"backup": true, "jobs": true, "docker": true, "parallel": 2})
	if err != nil {
		t.Fatal(err)
	}
	id := m["id"].(string)
	c, _ = s.loadConfig()
	x, b := c.ServerByID(id), c.BackupServerByMAC("02:00:00:00:00:51")
	if x.Name != "Big box" || x.Shutdown != config.ShutdownNever || x.Jobs == nil || x.Jobs.Folder != defaultJobFolder || !x.Jobs.Docker || x.Jobs.Parallel != 2 {
		t.Errorf("server %+v", x)
	}
	if b == nil || b.Path != defaultBackupPath || b.Shutdown != config.ShutdownNever || b.HostKey != "" || !b.Schedule {
		t.Fatalf("backup server %+v", b)
	}
	su, err := call(t, s, "srv.setup", map[string]any{"id": id})
	if err != nil || su["backup"].(map[string]any)["key"] != b.PublicKey || su["jobs"].(map[string]any)["folder"] != defaultJobFolder {
		t.Errorf("setup %v %v", su, err)
	}
	if !setupNeeded(c, *x, nil) {
		t.Error("counts as set up")
	}

	report := func(tasks map[string]any, key string) {
		if _, err := call(t, s, "srv.report", map[string]any{"id": id, "report": map[string]any{"boot": "b1", "host_key": key, "tasks": tasks}}); err != nil {
			t.Fatal(err)
		}
		c, _ = s.loadConfig()
	}
	report(map[string]any{}, testHostKey)
	if c.BackupServerByMAC("02:00:00:00:00:51").HostKey != "" {
		t.Error("key taken from a server that is not set up")
	}
	report(map[string]any{"backup": defaultBackupPath, "jobs": defaultJobFolder, "docker": true}, "rubbish")
	report(map[string]any{"backup": defaultBackupPath, "jobs": defaultJobFolder, "docker": true}, testHostKey)
	if c.BackupServerByMAC("02:00:00:00:00:51").HostKey != testHostKey {
		t.Error("key not taken")
	}
	if st := s.serverStore().Load(id); setupNeeded(c, *c.ServerByID(id), st.Report) {
		t.Error("still counts as not set up")
	}

	// Backups are not given up by unticking a box
	set := map[string]any{"id": id, "name": "Box", "mac": "02:00:00:00:00:51", "shutdown": "woken", "grace": 15, "tasks": map[string]any{"backup": false, "jobs": true}}
	if _, err := call(t, s, "servers.set", set); err == nil || !strings.Contains(err.Error(), "Backup") {
		t.Errorf("backups removed: %v", err)
	}
	set["tasks"] = map[string]any{"backup": true}
	if _, err := call(t, s, "servers.set", set); err != nil {
		t.Fatal(err)
	}
	c, _ = s.loadConfig()
	if c.ServerByID(id).Jobs != nil || c.BackupServerByMAC("02:00:00:00:00:51").Shutdown != config.ShutdownWoken || len(c.Backup.Servers) != 1 {
		t.Errorf("%+v %+v", c.ServerByID(id), c.Backup)
	}
}

func TestJobQueue(t *testing.T) {
	s := newDryServer(t, nil)
	id, _ := pairServer(t, s, "")
	job := map[string]any{"name": "Build", "server": id, "kind": "program", "command": "make", "schedule": true, "time": "02:00"}
	if _, err := call(t, s, "jobs.run", job); err == nil {
		t.Error("a server without the task takes jobs")
	}
	set := map[string]any{"id": id, "name": "Box", "mac": "", "shutdown": "woken", "grace": 15, "tasks": map[string]any{"jobs": true}}
	if _, err := call(t, s, "servers.set", set); err != nil {
		t.Fatal(err)
	}
	m, err := call(t, s, "jobs.save", job)
	if err != nil {
		t.Fatal(err)
	}
	saved := m["id"].(string)
	set["tasks"] = map[string]any{"jobs": false}
	if _, err := call(t, s, "servers.set", set); err == nil {
		t.Error("the task was removed although a job is saved")
	}
	container := map[string]any{"name": "X", "server": id, "kind": "container", "image": "debian"}
	if _, err := call(t, s, "jobs.run", container); err == nil {
		t.Error("a container on a server without Docker")
	}
	if m, err = call(t, s, "jobs.start", map[string]any{"id": saved}); err != nil {
		t.Fatal(err)
	}
	o := orders(t, s, id)
	if len(o.Jobs) != 1 || o.Jobs[0].ID != m["id"] || o.Jobs[0].Command != "make" || o.Jobs[0].Schedule || !o.Need {
		t.Fatalf("orders %+v", o)
	}
	rep := map[string]any{"id": id, "report": map[string]any{"boot": "b1", "going": true}}
	if r, _ := call(t, s, "srv.report", rep); r["stay"] != true {
		t.Error("the server may switch off with a waiting job")
	}

	// It is off and cannot be woken: the job must not wait forever
	s.live.forget(id)
	s.jobStep(map[string]bool{}, time.Now())
	d, _ := s.jobs.Load()
	if r := d.Runs[0]; r.State != servers.JobFailed || r.Error == "" {
		t.Errorf("run %+v", r)
	}
	if _, err := call(t, s, "servers.remove", map[string]any{"id": id}); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.loadConfig(); len(c.Jobs) != 0 {
		t.Error("saved jobs of a removed server stay")
	}
}

// A server that was installed anew has a new key, but keeps its place, its jobs and its backups.
func TestPairAgain(t *testing.T) {
	s := newDryServer(t, nil)
	const mac = "02:00:00:00:00:51"
	id, _ := pairServer(t, s, mac)
	if _, err := call(t, s, "servers.set", map[string]any{"id": id, "name": "Box", "mac": mac, "shutdown": "never", "grace": 30, "tasks": map[string]any{"jobs": true, "folder": "/tank/jobs"}}); err != nil {
		t.Fatal(err)
	}
	key := requestServer(t, s, mac, "fresh")
	w := waiting(t, s)[0]
	if w.Replaces != id {
		t.Errorf("not recognized: %+v", w)
	}
	m, err := call(t, s, "servers.pair", map[string]any{"id": w.ID, "code": w.Code})
	if err != nil || m["id"] != id {
		t.Fatalf("%v %v", m, err)
	}
	c, _ := s.loadConfig()
	x := c.Servers[0]
	if len(c.Servers) != 1 || x.PublicKey != key || x.Name != "Box" || x.Grace != 30 || x.Jobs == nil || x.Jobs.Folder != "/tank/jobs" {
		t.Errorf("%+v", c.Servers)
	}
}

// What is chosen while starting the boot medium fills in the form later, and the remote management gets its server.
func TestPreset(t *testing.T) {
	s := newDryServer(t, nil)
	b := addBMC(t, s, "")
	info := s.Path(mediumInfo)
	os.MkdirAll(filepath.Dir(info), 0o755)
	os.WriteFile(info, []byte(`{"url": "http://127.0.0.1:1/x", "sha256": "`+strings.Repeat("0", 64)+`", "size": 1}`), 0o644)
	if _, err := call(t, s, "bmc.setup", map[string]any{"id": b.ID, "preset": map[string]any{"name": "Box", "shutdown": "always", "tasks": map[string]any{"jobs": true}}}); err != nil {
		t.Fatal(err)
	}
	m, err := call(t, s, "servers.get", nil)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := m["preset"].(map[string]any)
	if p["bmc"] != b.ID || p["shutdown"] != "always" || p["tasks"].(map[string]any)["jobs"] != true {
		t.Fatalf("%+v", p)
	}
	requestServer(t, s, "02:00:00:00:00:51", "box")
	w := waiting(t, s)[0]
	if m, err = call(t, s, "servers.pair", map[string]any{"id": w.ID, "code": w.Code, "name": "Box", "bmc": b.ID, "tasks": map[string]any{"jobs": true}}); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.loadConfig(); c.BMCByID(b.ID).Server != m["id"] {
		t.Error("the remote management has no server")
	}
	if m, _ = call(t, s, "servers.get", nil); m["preset"] != nil {
		t.Error("the choice is still there")
	}
}
