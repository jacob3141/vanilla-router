// SPDX-License-Identifier: AGPL-3.0-or-later

// Package servers holds what a router and its servers say to each other (PLAN.md 3.13), and what the router remembers
// about each server. The server always connects, so it needs no open port. It asks for its orders and reports.
package servers

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"vanilla-router/internal/config"
)

// StateDir is where the router remembers its servers, one file per server.
const StateDir = "/var/lib/vanilla-router/servers"

// PairCommit is a server's first message. Its key is the one of the TLS connection.
type PairCommit struct {
	Commitment string `json:"commitment"`
	MAC        string `json:"mac"`
	Hostname   string `json:"hostname"`
	Model      string `json:"model"`
	OS         string `json:"os"`
}

// Orders is what the router wants. Both sides ignore fields they do not know, so a newer router works with an older
// server and the other way round.
type Orders struct {
	Revision string `json:"revision"`
	Shutdown string `json:"shutdown"`       // config.Shutdown…
	Grace    int    `json:"grace"`          // minutes
	Woken    string `json:"woken"`          // boot ID of the start the router caused, empty if somebody else did
	Need     bool   `json:"need"`           // the router is working with this server right now
	Hold     int64  `json:"hold,omitempty"` // seconds the owner wants it to stay on, counted from the answer
	Watch    bool   `json:"watch"`          // somebody looks at the page, report often
	Off      *Off   `json:"off,omitempty"`
	// Jobs are all jobs this server has to do or to cancel right now. What is not in the list may be cleaned up.
	Jobs []JobOrder `json:"jobs,omitempty"`
	// Consoles are the terminals somebody has just opened on the page.
	Consoles []Console `json:"consoles,omitempty"`
	// History names the router's memory of the load. If it changes, the router wants all samples again.
	History string `json:"history,omitempty"`
}

// Console is a terminal to be opened, with its size in characters.
type Console struct {
	ID   string `json:"id"`
	Rows int    `json:"rows"`
	Cols int    `json:"cols"`
}

// ValidSize limits the size of a terminal.
func ValidSize(rows, cols int) bool { return rows >= 2 && rows <= 300 && cols >= 2 && cols <= 500 }

// Sample is the load at one time, short because a day has many: Unix time, processors and memory in thousandths, then bytes
// per second received, sent, read from and written to disks.
type Sample [7]int64

// MaxSamples is a day, one per minute.
const MaxSamples = 24 * 60

// JobOrder is one job for a server. The limits of the server itself still apply (F-SRV-06).
type JobOrder struct {
	config.Job
	Started bool `json:"started"` // the server already reported it as running
	Cancel  bool `json:"cancel,omitempty"`
}

// JobReport is what a server says about one job.
type JobReport struct {
	ID    string `json:"id"`
	State string `json:"state"` // JobRunning, JobDone, JobFailed or JobCancelled
	Exit  int    `json:"exit"`
	Error string `json:"error,omitempty"` // why it failed, if it was not the program itself
	Log   string `json:"log"`             // the end of its output
}

// States of a job.
const (
	JobWaiting   = "waiting"
	JobRunning   = "running"
	JobDone      = "done"
	JobFailed    = "failed"
	JobCancelled = "cancelled"
)

// JobLogMax is how much of a job's output is kept.
const JobLogMax = 128 << 10

// Setup is what a server is to be set up for. It is only fetched and applied by somebody at the server itself: while
// pairing or with `vr-server setup`. A router that was taken over cannot push it.
type Setup struct {
	Backup  *BackupSetup       `json:"backup,omitempty"`
	Jobs    *config.ServerJobs `json:"jobs,omitempty"`
	Console bool               `json:"console,omitempty"` // a login prompt on the page
}

// BackupSetup prepares a server for the router's backups.
type BackupSetup struct {
	User string `json:"user"`
	Path string `json:"path"`
	Key  string `json:"key"`
}

// Tasks is what a server was set up for, as it says itself.
type Tasks struct {
	Backup  string `json:"backup,omitempty"` // folder of the backups
	Jobs    string `json:"jobs,omitempty"`   // folder of the jobs
	Docker  bool   `json:"docker,omitempty"`
	Console bool   `json:"console,omitempty"`
}

// Off is the owner's button "Shut down". Force: despite the reasons the page showed.
type Off struct {
	ID    string `json:"id"`
	Force bool   `json:"force"`
}

// Reasons to stay on.
const (
	ReasonLock    = "lock"    // a program holds a shutdown lock
	ReasonLogin   = "login"   // somebody is signed in
	ReasonFiles   = "files"   // files are open on the share
	ReasonUpdates = "updates" // packages are being installed
	ReasonDisks   = "disks"   // scrub, resilver, rebuild
	ReasonHold    = "hold"    // the owner wants it
	ReasonRouter  = "router"  // the router works with it, for example a backup
	ReasonJob     = "job"     // a job from the router runs, Detail is its name
	ReasonUnknown = "unknown" // something could not be checked, Detail says what
)

// Reason is one thing that keeps a server on.
type Reason struct {
	Kind   string `json:"kind"`
	Detail string `json:"detail,omitempty"`
}

// Why a server without any reason stays on nevertheless.
const (
	StayManual    = "manual"    // the router did not switch it on
	StayNever     = "never"     // set on the router
	StayForbidden = "forbidden" // set on the server
	StayNoOrders  = "no-orders" // never heard from the router
)

// Volume is a file system or pool.
type Volume struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Total int64  `json:"total"`
	Free  int64  `json:"free"`
	State string `json:"state,omitempty"` // as the system calls it, e.g. ONLINE or DEGRADED
	Bad   bool   `json:"bad,omitempty"`
}

// Health is what the page shows about a server.
type Health struct {
	Hostname string    `json:"hostname"`
	OS       string    `json:"os"`
	Uptime   int64     `json:"uptime"`
	CPUs     int       `json:"cpus"`
	Load     float64   `json:"load"`
	MemTotal int64     `json:"mem_total"`
	MemFree  int64     `json:"mem_free"`
	Volumes  []Volume  `json:"volumes"`
	Updates  int       `json:"updates"`  // -1 = unknown
	Security int       `json:"security"` // of these
	Restart  bool      `json:"restart"`  // a restart is needed after updates
	WOL      string    `json:"wol"`      // "on", "off" or "" (unknown)
	Checked  time.Time `json:"checked,omitzero"`
	Now      *Sample   `json:"now,omitempty"` // load since the last look, nil = not measured
}

// Report is what a server says about itself.
type Report struct {
	Boot    string   `json:"boot"`
	Version string   `json:"version"`
	Reasons []Reason `json:"reasons"`
	Stay    string   `json:"stay,omitempty"`
	OffIn   int64    `json:"off_in"` // seconds until it switches off, -1 = not planned
	Going   bool     `json:"going,omitempty"`
	Error   string   `json:"error,omitempty"`
	Health  Health   `json:"health"`
	Tasks   *Tasks   `json:"tasks,omitempty"`    // nil = a version without tasks
	HostKey string   `json:"host_key,omitempty"` // of its SSH server, so that the backups know it without a comparison
	Samples []Sample `json:"samples,omitempty"`  // load the router does not have yet. It is not part of the state
}

// State is what the router remembers about one server.
type State struct {
	Seen     time.Time `json:"seen,omitzero"`
	Report   *Report   `json:"report,omitempty"`
	Woken    string    `json:"woken,omitempty"`    // boot ID of the start the router caused
	WakeSent time.Time `json:"wake_sent,omitzero"` // the router is waiting for this server to start
	Hold     time.Time `json:"hold,omitzero"`      // the owner wants it on until then
	Going    time.Time `json:"going,omitzero"`     // it said that it switches off
}

const (
	wakeWindow    = 30 * time.Minute // a start this long after the first packet still counts as caused by it
	restartWindow = 15 * time.Minute // a server that restarts by itself is back within this time
	goingWindow   = 5 * time.Minute  // after this long, "switching off" is no longer believed
)

// Accept enters a report. A new boot ID is a new start: it was the router's doing if a wake packet went out before, and
// a mere restart keeps the answer from before.
func (st *State) Accept(r Report, now time.Time) {
	if st.Report == nil || st.Report.Boot != r.Boot {
		started := now.Add(-time.Duration(r.Health.Uptime) * time.Second)
		woken := !st.WakeSent.IsZero() && now.Sub(st.WakeSent) < wakeWindow && started.After(st.WakeSent.Add(-time.Minute))
		restarted := st.Report != nil && st.Woken == st.Report.Boot && st.Going.IsZero() && now.Sub(st.Seen) < restartWindow
		if woken || restarted {
			st.Woken = r.Boot
		} else {
			st.Woken = ""
		}
	}
	st.WakeSent = time.Time{}
	st.Going = time.Time{}
	if r.Going {
		st.Going = now
	}
	st.Report, st.Seen = &r, now
}

// IsGoing says whether the server is just switching off.
func (st *State) IsGoing(now time.Time) bool {
	return !st.Going.IsZero() && now.Sub(st.Going) < goingWindow
}

// Alive says whether the server reported recently and is not switching off. Reports come at least every five minutes.
func (st *State) Alive(now time.Time) bool {
	return st.Report != nil && now.Sub(st.Seen) < 7*time.Minute && !st.IsGoing(now)
}

// Store keeps the states. The web interface's helper and a running backup both write.
type Store struct{ Dir string }

func (s Store) file(id string) string { return filepath.Join(s.Dir, id+".json") }

// Load returns the state of a server, empty if there is none.
func (s Store) Load(id string) State {
	var st State
	if b, err := os.ReadFile(s.file(id)); err != nil || json.Unmarshal(b, &st) != nil {
		return State{}
	}
	return st
}

// Update changes the state of a server. An error of f leaves it as it was.
func (s Store) Update(id string, f func(*State) error) error {
	if id == "" {
		return errors.New("no server")
	}
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return err
	}
	l, err := os.OpenFile(filepath.Join(s.Dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer l.Close()
	if err := syscall.Flock(int(l.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	st := s.Load(id)
	if err := f(&st); err != nil {
		return err
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(s.file(id), append(b, '\n'), 0o644)
}

// Remove forgets a server.
func (s Store) Remove(id string) { os.Remove(s.file(id)) }
