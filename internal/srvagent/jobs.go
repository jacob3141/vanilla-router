// SPDX-License-Identifier: AGPL-3.0-or-later

package srvagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"vanilla-router/internal/config"
	"vanilla-router/internal/link"
	"vanilla-router/internal/servers"
)

// Jobs (PLAN.md 3.13.3). Each one is a transient systemd unit without root rights. It outlives this program, systemd holds
// its limits, its output and its result until the router has them.

const (
	// TasksFile says what this server was set up for. Only `vr-server setup` writes it (F-SRV-06).
	TasksFile = "/etc/vanilla-server/tasks.json"
	JobUser   = "vr-jobs"
	unitStart = "vr-job-"
)

var jobIDRe = regexp.MustCompile(`^[a-z0-9]{8,32}$`)

// JobState is a job as systemd knows it.
type JobState struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"` // servers.JobRunning, JobDone or JobFailed
	Exit  int    `json:"exit"`
	Error string `json:"error,omitempty"`
}

func loadTasks(p string) (servers.Tasks, error) {
	var t servers.Tasks
	b, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return t, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &t)
	}
	if err != nil {
		return servers.Tasks{}, fmt.Errorf("%s: %w", p, err)
	}
	return t, nil
}

func jobUnit(id string) string { return unitStart + id + ".service" }

// visible lists the folders at the top that every job may see. All others are hidden: that is where data is.
var visible = []string{"bin", "boot", "dev", "etc", "home", "lib", "lib32", "lib64", "libx32", "opt", "proc", "root", "run", "sbin", "snap", "sys", "tmp", "usr", "var"}

func hidden(root string) []string {
	var out []string
	ents, _ := os.ReadDir(root + "/")
	for _, e := range ents {
		if e.IsDir() && !slices.Contains(visible, e.Name()) && !strings.ContainsAny(e.Name(), ": \\%\"'") {
			out = append(out, "/"+e.Name())
		}
	}
	return out
}

// jobArgs builds the call of systemd-run. Everything is an argument of its own, no shell sees it except the job's.
func jobArgs(j config.Job, t servers.Tasks, hide []string, uid, gid string) ([]string, error) {
	a := []string{"--quiet", "--no-block", "--service-type=oneshot", "--remain-after-exit", "--expand-environment=no",
		"--unit=" + jobUnit(j.ID), "--description=" + j.Name}
	p := func(s ...string) {
		for _, x := range s {
			a = append(a, "--property="+x)
		}
	}
	limit := "infinity"
	if j.Timeout > 0 {
		limit = strconv.Itoa(j.Timeout*60) + "s"
	}
	// A backup or somebody at work goes first
	p("TimeoutStartSec="+limit, "TimeoutStopSec=30s", "LogRateLimitIntervalSec=0", "CPUWeight=50", "IOWeight=50", "TasksMax=8192")

	if j.Kind == config.JobContainer {
		args, err := config.SplitArgs(j.Command)
		if err != nil {
			return nil, err
		}
		name := unitStart + j.ID
		p("ExecStopPost=-/bin/sh -c '/usr/bin/docker rm --force " + name + " >/dev/null 2>&1'") // usually it is gone already
		a = append(a, "--", "/usr/bin/docker", "run", "--rm", "--init", "--quiet", "--name="+name, "--network=bridge",
			"--user="+uid+":"+gid, "--cap-drop=ALL", "--security-opt=no-new-privileges", "--pids-limit=8192", "--cpu-shares=512",
			"--env=HOME=/tmp", "--volume="+t.Jobs+":/work", "--workdir=/work")
		if j.CPUs > 0 {
			a = append(a, "--cpus="+strconv.Itoa(j.CPUs))
		}
		if j.Memory > 0 {
			m := strconv.Itoa(j.Memory) + "m"
			a = append(a, "--memory="+m, "--memory-swap="+m)
		}
		return append(append(a, j.Image), args...), nil
	}

	if j.CPUs > 0 {
		p("CPUQuota=" + strconv.Itoa(j.CPUs*100) + "%")
	}
	if j.Memory > 0 {
		p("MemoryMax="+strconv.Itoa(j.Memory)+"M", "MemorySwapMax=0")
	}
	p("User="+JobUser, "Group="+JobUser, "UMask=0002", "WorkingDirectory="+t.Jobs, "Environment=HOME=/tmp",
		"NoNewPrivileges=yes", "CapabilityBoundingSet=", "ProtectSystem=strict", "ProtectHome=yes", "PrivateTmp=yes", "PrivateDevices=yes",
		"ProtectProc=invisible", "ProtectKernelTunables=yes", "ProtectKernelModules=yes", "ProtectKernelLogs=yes", "ProtectControlGroups=yes",
		"ProtectClock=yes", "ProtectHostname=yes", "RestrictSUIDSGID=yes", "RestrictRealtime=yes", "LockPersonality=yes")
	for _, h := range hide {
		p("TemporaryFileSystem=" + h + ":ro")
	}
	p("BindPaths="+t.Jobs, "ReadWritePaths="+t.Jobs)
	if t.Backup != "" && !slices.ContainsFunc(hide, func(h string) bool { return config.Overlap(h, t.Backup) }) {
		p("InaccessiblePaths=-" + t.Backup)
	}
	return append(a, "--", "/bin/bash", "-c", j.Command), nil
}

// startJob checks a job against what this server was set up for, whatever the router says, and starts it.
func (h *Helper) startJob(ctx context.Context, j config.Job) error {
	t, err := loadTasks(h.Root + TasksFile)
	if err != nil {
		return err
	}
	if t.Jobs == "" {
		return errors.New("This server is not set up for jobs. Please run on it: sudo vr-server setup")
	}
	if j.Kind == config.JobContainer && !t.Docker {
		return errors.New("This server is not set up for containers. Please run on it: sudo vr-server setup")
	}
	j.Schedule, j.Time, j.Days = false, "", nil
	if err := config.ValidateJob(j); err != nil {
		return err
	}
	if err := config.CheckJobFolder(t.Jobs); err != nil {
		return err
	}
	if t.Backup != "" && config.Overlap(t.Backup, t.Jobs) {
		return errors.New("Jobs must not reach the folder with the backups.")
	}
	if fi, err := os.Lstat(h.Root + t.Jobs); err != nil || !fi.IsDir() {
		return fmt.Errorf("The folder %s is missing.", t.Jobs)
	}
	uid, gid := "0", "0"
	if h.Root == "" {
		u, err := user.Lookup(JobUser)
		if err != nil {
			return err
		}
		if uid, gid = u.Uid, u.Gid; uid == "0" {
			return fmt.Errorf("the user %s is not usable", JobUser)
		}
	}
	args, err := jobArgs(j, t, hidden(h.Root), uid, gid)
	if err != nil {
		return err
	}
	h.Log.Info("starting job", "id", j.ID, "kind", j.Kind)
	_, err = h.Cmd.Run(ctx, "systemd-run", args...)
	return err
}

// jobStates asks systemd for all jobs of this start.
func (h *Helper) jobStates(ctx context.Context) ([]JobState, error) {
	out, err := h.Cmd.Run(ctx, "systemctl", "show", "--property=Id,Description,ActiveState,Result,ExecMainStatus", unitStart+"*.service")
	if err != nil {
		return nil, err
	}
	return parseJobs(out), nil
}

func parseJobs(out string) []JobState {
	js := []JobState{}
	for block := range strings.SplitSeq(out, "\n\n") {
		m := map[string]string{}
		for l := range strings.SplitSeq(block, "\n") {
			if k, v, ok := strings.Cut(l, "="); ok {
				m[k] = v
			}
		}
		id := strings.TrimSuffix(strings.TrimPrefix(m["Id"], unitStart), ".service")
		if !jobIDRe.MatchString(id) || !strings.HasPrefix(m["Id"], unitStart) {
			continue
		}
		j := JobState{ID: id, Name: m["Description"]}
		j.Exit, _ = strconv.Atoi(m["ExecMainStatus"])
		switch m["ActiveState"] {
		case "active":
			j.State = servers.JobDone
		case "failed":
			j.State = servers.JobFailed
			switch m["Result"] {
			case "timeout":
				j.Error = "The time limit was reached."
			case "oom-kill":
				j.Error = "The job needed more memory than allowed."
			case "signal", "core-dump":
				j.Error = "The program was terminated by a signal."
			case "exit-code":
				if j.Exit >= 200 && j.Exit <= 245 { // systemd's own codes, see systemd.exec(5)
					j.Error = "The job could not be started."
				}
			default:
				j.Error = "The job could not be started."
			}
		case "inactive":
			continue // stopped, about to vanish
		default:
			j.State = servers.JobRunning
		}
		js = append(js, j)
	}
	return js
}

// handleJob does the actions job.*.
func (h *Helper) handleJob(ctx context.Context, r Request) Response {
	if r.Action == "job.start" {
		if r.Job == nil || !jobIDRe.MatchString(r.Job.ID) {
			return Response{Error: "invalid job"}
		}
		if err := h.startJob(ctx, *r.Job); err != nil {
			return Response{Error: err.Error()}
		}
		return Response{}
	}
	if !jobIDRe.MatchString(r.ID) {
		return Response{Error: "invalid job"}
	}
	unit, err := jobUnit(r.ID), error(nil)
	switch r.Action {
	case "job.stop":
		_, err = h.Cmd.Run(ctx, "systemctl", "stop", "--no-block", unit)
	case "job.clean":
		// Of these two the one that fits works: a job that succeeded is still active, one that failed is remembered
		h.Cmd.Run(ctx, "systemctl", "stop", "--no-block", unit)
		h.Cmd.Run(ctx, "systemctl", "reset-failed", unit)
	case "job.log":
		var out string
		out, err = h.Cmd.Run(ctx, "journalctl", "--no-pager", "--quiet", "--output=cat", "--lines=3000", "_SYSTEMD_UNIT="+unit)
		if len(out) > servers.JobLogMax {
			out = out[len(out)-servers.JobLogMax:]
		}
		return Response{Log: strings.ToValidUTF8(out, ""), Error: errText(err)}
	default:
		return Response{Error: "unknown action"}
	}
	return Response{Error: errText(err)}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// syncJobs compares what the router wants with what systemd has, and closes the gap by one step. It repeats itself until both
// agree, so nothing is lost if this program, the connection or the router stops in between.
func (a *Agent) syncJobs(ctx context.Context, have []JobState, known bool) (changed bool) {
	if !a.fresh || a.keep.orders == nil || !known {
		return false // orders from the disk may be out of date
	}
	watch := a.keep.orders.Watch
	call := func(r Request) (Response, error) {
		res, err := a.Call(ctx, r)
		if err != nil {
			a.Log.Warn("job", "action", r.Action, "id", r.ID, "err", err)
		}
		return res, err
	}
	report := func(p servers.JobReport, withLog bool) bool {
		if withLog {
			res, _ := call(Request{Action: "job.log", ID: p.ID})
			p.Log = res.Log
		}
		key := fmt.Sprint(p.State, len(p.Log), p.Log[max(len(p.Log)-200, 0):])
		if a.jobShown[p.ID] == key {
			return true
		}
		if err := a.sendJob(ctx, p); err != nil {
			a.Log.Info("job report not delivered", "id", p.ID, "err", err)
			return false
		}
		a.jobShown[p.ID] = key
		return true
	}
	wanted := map[string]bool{}
	for _, o := range a.keep.orders.Jobs {
		wanted[o.ID] = true
		i := slices.IndexFunc(have, func(j JobState) bool { return j.ID == o.ID })
		if i < 0 {
			switch {
			case o.Cancel:
				report(servers.JobReport{ID: o.ID, State: servers.JobCancelled}, true)
			case o.Started || a.jobShown[o.ID] != "":
				if a.jobShown[o.ID] == "" || strings.HasPrefix(a.jobShown[o.ID], servers.JobRunning) {
					report(servers.JobReport{ID: o.ID, State: servers.JobFailed, Error: "The server was restarted during the job."}, true)
				}
			default:
				j := o.Job
				if res, err := a.Call(ctx, Request{Action: "job.start", Job: &j}); err != nil {
					msg := err.Error()
					if res.Error != "" {
						msg = res.Error
					}
					report(servers.JobReport{ID: o.ID, State: servers.JobFailed, Error: msg}, false)
				} else {
					report(servers.JobReport{ID: o.ID, State: servers.JobRunning}, false)
				}
				changed = true
			}
			continue
		}
		switch j := have[i]; {
		case j.State != servers.JobRunning && o.Cancel:
			report(servers.JobReport{ID: j.ID, State: servers.JobCancelled, Exit: j.Exit}, true)
		case j.State != servers.JobRunning:
			report(servers.JobReport{ID: j.ID, State: j.State, Exit: j.Exit, Error: j.Error}, true)
		case o.Cancel:
			call(Request{Action: "job.stop", ID: j.ID})
			changed = true
		case !o.Started || watch:
			report(servers.JobReport{ID: j.ID, State: servers.JobRunning}, watch)
		}
	}
	for _, j := range have {
		if wanted[j.ID] {
			continue
		}
		// The router has the result, or the job was cancelled at the last moment
		call(Request{Action: "job.clean", ID: j.ID})
		changed = true
	}
	for id := range a.jobShown {
		if !wanted[id] {
			delete(a.jobShown, id)
		}
	}
	return changed
}

func (a *Agent) sendJob(ctx context.Context, p servers.JobReport) error {
	if a.host == "" {
		return errors.New("router not known yet")
	}
	st, err := link.Do(ctx, a.client, "POST", "https://"+a.host+"/v1/server/job", p, nil)
	if err == nil && st != http.StatusNoContent {
		err = fmt.Errorf("status %d", st)
	}
	return err
}

// hostKey is this computer's SSH key, the public part.
func hostKey(root string) string {
	f := strings.Fields(readFile(filepath.Join(root+"/", "etc/ssh/ssh_host_ed25519_key.pub")))
	if len(f) < 2 {
		return ""
	}
	return f[0] + " " + f[1]
}
