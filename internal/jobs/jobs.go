// SPDX-License-Identifier: AGPL-3.0-or-later

// Package jobs is the router's queue of work for its servers (PLAN.md 3.13.3). It survives a restart of either side: the
// router remembers what it wants, the server what it is doing, and the two are compared again and again.
package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"vanilla-router/internal/backup"
	"vanilla-router/internal/config"
	"vanilla-router/internal/servers"
)

// StateDir holds the queue and the output of the jobs, only for root.
const StateDir = "/var/lib/vanilla-router/jobs"

const (
	keepRuns   = 100 // finished runs that are kept with their output
	maxWaiting = 100
)

// Run is one execution of a job. It keeps its own copy of the job, a change afterwards does not touch it.
type Run struct {
	ID        string     `json:"id"`
	Job       config.Job `json:"job"` // Job.ID is only set for a saved job
	State     string     `json:"state"`
	Created   time.Time  `json:"created"`
	Started   time.Time  `json:"started,omitzero"`
	Ended     time.Time  `json:"ended,omitzero"`
	Exit      int        `json:"exit"`
	Error     string     `json:"error,omitempty"`
	Cancel    bool       `json:"cancel,omitempty"`
	Scheduled bool       `json:"scheduled,omitempty"`
}

// Active says whether the server still has something to do for it.
func (r Run) Active() bool { return r.State == servers.JobWaiting || r.State == servers.JobRunning }

// Mark remembers when a schedule was last looked at.
type Mark struct {
	Since time.Time `json:"since"`
	Last  time.Time `json:"last,omitzero"`
}

// Data is the whole queue, oldest run first.
type Data struct {
	Runs  []Run           `json:"runs"`
	Marks map[string]Mark `json:"marks,omitempty"`
}

// Store keeps the queue. Only the helper of the web interface writes.
type Store struct {
	Dir string
	mu  sync.Mutex
}

func (s *Store) file() string             { return filepath.Join(s.Dir, "queue.json") }
func (s *Store) logFile(id string) string { return filepath.Join(s.Dir, id+".log") }

func (s *Store) load() (Data, error) {
	d := Data{Runs: []Run{}, Marks: map[string]Mark{}}
	b, err := os.ReadFile(s.file())
	if os.IsNotExist(err) {
		return d, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &d)
	}
	if err != nil {
		return d, fmt.Errorf("%s: %w", s.file(), err)
	}
	if d.Marks == nil {
		d.Marks = map[string]Mark{}
	}
	return d, nil
}

// Load returns the queue.
func (s *Store) Load() (Data, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.load()
}

// Update changes the queue. An error of f leaves it as it was.
func (s *Store) Update(f func(*Data) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.load()
	if err != nil {
		return err
	}
	if err := f(&d); err != nil {
		return err
	}
	for _, id := range d.prune() {
		os.Remove(s.logFile(id))
	}
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	return config.WriteFileAtomic(s.file(), append(b, '\n'), 0o600)
}

// prune drops the oldest finished runs and returns their IDs.
func (d *Data) prune() []string {
	done := 0
	for _, r := range d.Runs {
		if !r.Active() {
			done++
		}
	}
	var gone []string
	d.Runs = slices.DeleteFunc(d.Runs, func(r Run) bool {
		if r.Active() || done <= keepRuns {
			return false
		}
		done--
		gone = append(gone, r.ID)
		return true
	})
	return gone
}

// Log returns the output of a run, empty if there is none.
func (s *Store) Log(id string) string {
	b, _ := os.ReadFile(s.logFile(id))
	return string(b)
}

// Add puts a job at the end of the queue.
func (d *Data) Add(id string, j config.Job, scheduled bool, now time.Time) error {
	n := 0
	for _, r := range d.Runs {
		if r.State == servers.JobWaiting {
			n++
		}
	}
	if n >= maxWaiting {
		return errors.New("Too many jobs are waiting.")
	}
	d.Runs = append(d.Runs, Run{ID: id, Job: j, State: servers.JobWaiting, Created: now, Scheduled: scheduled})
	return nil
}

func (d *Data) find(id string) *Run {
	for i := range d.Runs {
		if d.Runs[i].ID == id {
			return &d.Runs[i]
		}
	}
	return nil
}

// Active lists the unfinished runs of a server, oldest first.
func (d *Data) Active(server string) []Run {
	var out []Run
	for _, r := range d.Runs {
		if r.Job.Server == server && r.Active() {
			out = append(out, r)
		}
	}
	return out
}

// Orders is what a server has to do now: what is running, and waiting jobs as long as there is room.
func (d *Data) Orders(server string, parallel int) []servers.JobOrder {
	var out []servers.JobOrder
	busy := 0
	for _, r := range d.Active(server) {
		if r.State == servers.JobRunning {
			busy++
		}
	}
	for _, r := range d.Active(server) {
		if r.State == servers.JobWaiting {
			if busy >= max(parallel, 1) {
				continue
			}
			busy++
		}
		o := servers.JobOrder{Job: r.Job, Started: r.State == servers.JobRunning, Cancel: r.Cancel}
		o.ID = r.ID
		o.Server, o.Schedule, o.Time, o.Days = "", false, "", nil // not the server's business
		out = append(out, o)
	}
	return out
}

// Cancel stops a run. One that is still waiting never starts.
func (d *Data) Cancel(id string, now time.Time) error {
	r := d.find(id)
	if r == nil || !r.Active() {
		return errors.New("This job is no longer running.")
	}
	r.Cancel = true
	if r.State == servers.JobWaiting {
		// The server may have started it this very moment: then it is no longer in its list and gets stopped
		r.State, r.Ended = servers.JobCancelled, now
	}
	return nil
}

// Remove forgets a finished run.
func (s *Store) Remove(id string) error {
	err := s.Update(func(d *Data) error {
		r := d.find(id)
		if r == nil {
			return nil
		}
		if r.Active() {
			return errors.New("This job is still running.")
		}
		d.Runs = slices.DeleteFunc(d.Runs, func(x Run) bool { return x.ID == id })
		return nil
	})
	if err == nil {
		os.Remove(s.logFile(id))
	}
	return err
}

// Fail ends all unfinished runs of a server, for example because it was removed.
func (d *Data) Fail(server, why string, now time.Time) {
	for i := range d.Runs {
		if r := &d.Runs[i]; r.Job.Server == server && r.Active() {
			r.State, r.Error, r.Ended = servers.JobFailed, why, now
		}
	}
}

// Accept enters what a server says about one of its runs. Anything else is ignored: the server may only speak about its own
// work, and what has ended stays as it is.
func (s *Store) Accept(server string, p servers.JobReport, now time.Time) error {
	if !slices.Contains([]string{servers.JobRunning, servers.JobDone, servers.JobFailed, servers.JobCancelled}, p.State) {
		return errors.New("unknown state")
	}
	known := false
	err := s.Update(func(d *Data) error {
		r := d.find(p.ID)
		if r == nil || r.Job.Server != server || !r.Active() {
			return nil
		}
		known = true
		r.State = p.State
		if r.Started.IsZero() && p.State == servers.JobRunning {
			r.Started = now
		}
		if !r.Active() {
			r.Ended, r.Exit, r.Error = now, p.Exit, clean(p.Error, 500)
		}
		return nil
	})
	if err != nil || !known || p.Log == "" {
		return err
	}
	return config.WriteFileAtomic(s.logFile(p.ID), []byte(clean(p.Log, servers.JobLogMax)), 0o600)
}

// clean keeps the end of a text and drops control characters, colors for example.
func clean(s string, n int) string {
	if len(s) > n {
		s = s[len(s)-n:]
	}
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || r >= ' ' && r != 0x7f && (r < 0x80 || r > 0x9f) {
			return r
		}
		return -1
	}, strings.ToValidUTF8(s, ""))
}

// timing expresses a job's schedule as that of a backup: the rules are the same, a missed start is made up for once.
func timing(j config.Job) config.BackupServer {
	return config.BackupServer{Schedule: j.Schedule, Time: j.Time, Days: j.Days, HostKey: "-"}
}

// Next is the next scheduled start of a saved job. now must be in the router's time zone.
func Next(j config.Job, now time.Time) time.Time { return backup.Next(timing(j), now) }

// Plan puts due jobs into the queue. A job whose last run is not finished yet waits for its next time.
func (d *Data) Plan(saved []config.Job, newID func() string, now time.Time) (added int) {
	for id := range d.Marks {
		if !slices.ContainsFunc(saved, func(j config.Job) bool { return j.ID == id && j.Schedule }) {
			delete(d.Marks, id)
		}
	}
	for _, j := range saved {
		if !j.Schedule {
			continue
		}
		m, ok := d.Marks[j.ID]
		if !ok { // counts from now on, nothing is made up for
			d.Marks[j.ID] = Mark{Since: now}
			continue
		}
		if !backup.Due(timing(j), backup.State{Since: m.Since, LastStart: m.Last}, now) {
			continue
		}
		m.Last = now
		d.Marks[j.ID] = m
		if slices.ContainsFunc(d.Runs, func(r Run) bool { return r.Job.ID == j.ID && r.Active() }) {
			continue
		}
		if d.Add(newID(), j, true, now) == nil {
			added++
		}
	}
	return added
}

// Restamp makes a changed schedule count from now.
func (d *Data) Restamp(id string, now time.Time) { d.Marks[id] = Mark{Since: now} }
