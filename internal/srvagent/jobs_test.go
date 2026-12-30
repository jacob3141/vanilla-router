// SPDX-License-Identifier: AGPL-3.0-or-later

package srvagent

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"vanilla-router/internal/backup"
	"vanilla-router/internal/config"
	"vanilla-router/internal/helper"
	"vanilla-router/internal/jobs"
	"vanilla-router/internal/servers"
)

func (n *network) runs() []helper.JobRun {
	n.t.Helper()
	var l struct {
		Runs []helper.JobRun `json:"runs"`
	}
	n.must("jobs.get", nil, &l)
	return l.Runs
}

// The whole way of jobs through a real helper and a real vr-apd.
func TestJobs(t *testing.T) {
	n := newNetwork(t)
	n.pair()
	f := &fakeServer{allowed: true, jobs: map[string]*JobState{}, tasks: servers.Tasks{Jobs: "/srv/jobs"}}
	stop := n.agent(f, "b1")
	x := n.one()
	n.must("servers.set", map[string]any{"id": n.id, "name": x.Name, "mac": x.MAC, "shutdown": "woken", "grace": 15,
		"tasks": map[string]any{"jobs": true, "folder": "", "parallel": 1}}, nil)
	n.until("server is set up", func() bool { x := n.one(); return x.Jobs != nil && !x.Setup && x.Online })

	run := func(command string) string {
		var r struct {
			ID string `json:"id"`
		}
		n.must("jobs.run", map[string]any{"name": "Test", "server": n.id, "kind": "program", "command": command}, &r)
		return r.ID
	}
	state := func(id string) jobs.Run {
		for _, r := range n.runs() {
			if r.ID == id {
				return r.Run
			}
		}
		return jobs.Run{}
	}
	has := func(id string) bool { f.mu.Lock(); defer f.mu.Unlock(); return f.jobs[id] != nil }
	end := func(id, st string, exit int) {
		f.mu.Lock()
		f.jobs[id].State, f.jobs[id].Exit = st, exit
		f.mu.Unlock()
	}

	a, b := run("one"), run("two")
	n.until("first job runs", func() bool { return state(a).State == servers.JobRunning })
	if state(b).State != servers.JobWaiting || has(b) {
		t.Error("the second job did not wait")
	}
	end(a, servers.JobDone, 0)
	n.until("second job runs, first is cleaned up", func() bool {
		return state(a).State == servers.JobDone && state(b).State == servers.JobRunning && !has(a)
	})
	var l struct {
		Log string `json:"log"`
	}
	n.must("jobs.log.get", map[string]string{"id": a}, &l)
	if l.Log != "log of "+a+"\n" {
		t.Errorf("log %q", l.Log)
	}
	end(b, servers.JobFailed, 3)
	n.until("second job failed", func() bool { return state(b).State == servers.JobFailed && state(b).Exit == 3 && !has(b) })

	c := run("three")
	n.until("third job runs", func() bool { return state(c).State == servers.JobRunning && has(c) })
	n.must("jobs.cancel", map[string]string{"id": c}, nil)
	n.until("cancelled", func() bool { return state(c).State == servers.JobCancelled && !has(c) })

	d := run("refused")
	n.until("not started", func() bool { return state(d).State == servers.JobFailed && state(d).Error == "no" })

	// The service restarts: the job goes on. The computer restarts: the job is lost, and says so
	e := run("four")
	n.until("fourth job runs", func() bool { return state(e).State == servers.JobRunning })
	stop()
	stop = n.agent(f, "b1")
	end(e, servers.JobDone, 0)
	n.until("result after a restart of the service", func() bool { return state(e).State == servers.JobDone })
	g := run("five")
	n.until("fifth job runs", func() bool { return state(g).State == servers.JobRunning })
	stop()
	f.mu.Lock()
	delete(f.jobs, g)
	f.mu.Unlock()
	stop = n.agent(f, "b2")
	defer stop()
	n.until("lost job", func() bool { return state(g).State == servers.JobFailed && state(g).Error != "" })
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.started) != 5 {
		t.Errorf("%d starts instead of 5", len(f.started))
	}
}

func TestJobArgs(t *testing.T) {
	tasks := servers.Tasks{Jobs: "/srv/jobs", Backup: "/var/backups/router"}
	j := config.Job{ID: "abcdefgh12", Name: "A %n $HOME", Kind: config.JobProgram, Command: "echo \"$HOME\" %h; exit 1", CPUs: 2, Memory: 512, Timeout: 5}
	a, err := jobArgs(j, tasks, []string{"/srv", "/tank"}, "990", "991")
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"--property=User=vr-jobs", "--property=CPUQuota=200%", "--property=MemoryMax=512M", "--property=TimeoutStartSec=300s",
		"--property=TemporaryFileSystem=/tank:ro", "--property=BindPaths=/srv/jobs", "--property=InaccessiblePaths=-/var/backups/router", "--property=NoNewPrivileges=yes"} {
		if !slices.Contains(a, w) {
			t.Errorf("%s missing", w)
		}
	}
	if n := len(a); !slices.Equal(a[n-4:], []string{"--", "/bin/bash", "-c", j.Command}) {
		t.Errorf("command %q", a[n-4:])
	}
	j.Kind, j.Image, j.Command = config.JobContainer, "debian:stable", "ls '-l x'"
	if a, err = jobArgs(j, tasks, nil, "990", "991"); err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"--user=990:991", "--cap-drop=ALL", "--volume=/srv/jobs:/work", "--cpus=2", "--memory=512m"} {
		if !slices.Contains(a, w) {
			t.Errorf("%s missing", w)
		}
	}
	if n := len(a); !slices.Equal(a[n-3:], []string{"debian:stable", "ls", "-l x"}) {
		t.Errorf("container %q", a[n-3:])
	}
}

// Whatever the router says: without the setup on the server nothing starts.
func TestServerHasTheLastWord(t *testing.T) {
	root := t.TempDir()
	r := &recorder{out: map[string]string{"systemd-run": ""}}
	h := &Helper{Cmd: r, Root: root, Log: slog.New(slog.DiscardHandler)}
	start := func(f func(*config.Job)) string {
		j := config.Job{ID: "abcdefgh12", Name: "x", Kind: config.JobProgram, Command: "true"}
		if f != nil {
			f(&j)
		}
		return h.handle(context.Background(), 990, Request{Action: "job.start", Job: &j}).Error
	}
	if start(nil) == "" {
		t.Error("a job without the setup")
	}
	write(t, root+TasksFile, `{"jobs":"/srv/jobs","backup":"/srv/router-backup"}`)
	if start(nil) == "" {
		t.Error("a job without its folder")
	}
	if err := os.MkdirAll(filepath.Join(root, "srv/jobs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if e := start(nil); e != "" {
		t.Errorf("refused: %s", e)
	}
	if e := start(func(j *config.Job) { j.Kind, j.Image, j.Command = config.JobContainer, "debian", "" }); !strings.Contains(e, "containers") {
		t.Errorf("a container without the setup: %q", e)
	}
	if start(func(j *config.Job) { j.ID = "../../x" }) == "" || start(func(j *config.Job) { j.Name = "a\nb" }) == "" {
		t.Error("invalid job accepted")
	}
	for _, bad := range []string{`{"jobs":"/srv","backup":"/srv/router-backup"}`, `{"jobs":"/srv/router-backup/x","backup":"/srv/router-backup"}`, `{"jobs":"/etc/x"}`, `broken`} {
		write(t, root+TasksFile, bad)
		if start(nil) == "" {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestCheckSetup(t *testing.T) {
	key := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA x"
	good := servers.Setup{Backup: &servers.BackupSetup{User: "vr-backup", Path: "/srv/b", Key: key}, Jobs: &config.ServerJobs{Folder: "/srv/jobs"}}
	if err := CheckSetup(good); err != nil {
		t.Error(err)
	}
	for _, b := range []servers.Setup{
		{Backup: &servers.BackupSetup{User: "root", Path: "/srv/b", Key: key}},
		{Backup: &servers.BackupSetup{User: "vr-backup", Path: "/srv/b'; reboot; '", Key: key}},
		{Backup: &servers.BackupSetup{User: "vr-backup", Path: "/srv/b", Key: key + "\nssh-rsa AAAA"}},
		{Backup: good.Backup, Jobs: &config.ServerJobs{Folder: "/srv/b/jobs"}},
		{Jobs: &config.ServerJobs{Folder: "/usr/bin"}},
	} {
		if CheckSetup(b) == nil {
			t.Errorf("%+v accepted", b)
		}
	}
}

func TestParseJobs(t *testing.T) {
	js := parseJobs(`Id=vr-job-aaaaaaaa.service
Description=A = B
ActiveState=activating
Result=success
ExecMainStatus=0

Id=vr-job-bbbbbbbb.service
ActiveState=active
Result=success
ExecMainStatus=0

Id=vr-job-cccccccc.service
ActiveState=failed
Result=timeout
ExecMainStatus=15

Id=vr-job-dddddddd.service
ActiveState=failed
Result=exit-code
ExecMainStatus=7

Id=ssh.service
ActiveState=active
`)
	if len(js) != 4 || js[0].State != servers.JobRunning || js[0].Name != "A = B" || js[1].State != servers.JobDone ||
		js[2].State != servers.JobFailed || js[2].Error == "" || js[3].Exit != 7 || js[3].Error != "" {
		t.Errorf("%+v", js)
	}
}

// The end of the script asks to compare a fingerprint, which would be wrong here.
func TestSetupScriptEnd(t *testing.T) {
	if !strings.Contains(backup.SetupScript(config.BackupServer{User: "vr-backup", Path: "/srv/b", PublicKey: "x"}), scriptEnd) {
		t.Error("the end of the script is no longer found")
	}
}
