// SPDX-License-Identifier: AGPL-3.0-or-later

// Package backup copies the router to other computers and back (F-ADD-03, D-22): settings, file share and containers.
//
// A server needs nothing but SSH and rsync. Every backup is a complete folder of its own; files that did not change
// are hard links to the previous one, so they cost no space, and any version can be deleted or read without this
// program:
//
//	<path>/<router ID>/<version>/meta.json        what the version contains, for the list
//	                             manifest.json    containers, networks and volumes as Docker describes them
//	                             settings/ files/ containers/
//	<path>/<router ID>/incomplete/                 a running or interrupted backup, the next one continues it
//
// The server's user is not root. rsync keeps owners and permissions in extended attributes there (--fake-super).
package backup

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"vanilla-router/internal/config"
)

const (
	StateDir   = "/var/lib/vanilla-router/backup"
	RunDir     = "/run/vr-backup"
	SecretsDir = "/etc/vanilla-router/secrets"

	format     = 1
	incomplete = "incomplete"
	idLayout   = "20060102-150405"
)

var (
	versionRe = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}$`)
	routerRe  = regexp.MustCompile(`^[a-z0-9]{8,32}$`)
)

// Version describes one backup on a server (meta.json).
type Version struct {
	Format     int       `json:"format"`
	RouterID   string    `json:"router_id"`
	RouterName string    `json:"router_name"`
	LAN        string    `json:"lan"` // address of the router, so that the page can say where it will be reachable
	Software   string    `json:"software"`
	ID         string    `json:"id"`
	Created    time.Time `json:"created"`
	Settings   bool      `json:"settings"`
	Files      bool      `json:"files"`
	Containers []string  `json:"containers"` // names, nil = not part of this backup
	Size       int64     `json:"size"`
	New        int64     `json:"new"` // transferred, the rest was already on the server
	Warnings   []string  `json:"warnings,omitempty"`
}

// Valid protects the paths built from a version that a server reported.
func (v Version) Valid() bool {
	return v.Format == format && versionRe.MatchString(v.ID) && routerRe.MatchString(v.RouterID)
}

// State is what the router remembers about a server.
type State struct {
	Since     time.Time `json:"since,omitzero"` // the schedule counts from here
	Running   bool      `json:"running"`
	Attempts  int       `json:"attempts"`
	LastStart time.Time `json:"last_start,omitzero"`
	LastEnd   time.Time `json:"last_end,omitzero"`
	LastOK    time.Time `json:"last_ok,omitzero"`
	Error     string    `json:"error,omitempty"`
	Warnings  []string  `json:"warnings,omitempty"`
	Woken     time.Time `json:"woken,omitzero"` // the router switched the server on, and it still runs
	Versions  []Version `json:"versions"`
	Listed    time.Time `json:"listed,omitzero"`
	Free      int64     `json:"free"`
	Total     int64     `json:"total"`
}

// Job is the running or the last job, for the web interface.
type Job struct {
	Server   string    `json:"server"`
	Kind     string    `json:"kind"` // run, list or restore
	Phase    string    `json:"phase"`
	Percent  int       `json:"percent"` // -1 = unknown
	Bytes    int64     `json:"bytes"`
	Speed    string    `json:"speed,omitempty"`
	Started  time.Time `json:"started"`
	Ended    time.Time `json:"ended,omitzero"`
	Error    string    `json:"error,omitempty"`
	Warnings []string  `json:"warnings,omitempty"`
}

// Request is a job that needs more than a server ID. The helper writes it, vrctl reads it.
type Request struct {
	Kind       string `json:"kind"` // list or restore
	Server     string `json:"server"`
	Router     string `json:"router,omitempty"`
	Version    string `json:"version,omitempty"`
	Settings   bool   `json:"settings,omitempty"`
	Files      bool   `json:"files,omitempty"`
	Containers bool   `json:"containers,omitempty"`
}

// Validate checks a request, regardless of who wrote it.
func (r Request) Validate() error {
	switch r.Kind {
	case "list":
		return nil
	case "restore":
		if !versionRe.MatchString(r.Version) || !routerRe.MatchString(r.Router) {
			return errors.New("Unknown backup.")
		}
		if !r.Settings && !r.Files && !r.Containers {
			return errors.New("Please choose at least one thing to restore.")
		}
		return nil
	}
	return errors.New("Unknown job.")
}

// Store keeps states and the job on disk. The paths differ only in tests and in the test instance.
type Store struct{ State, Run string }

func (s Store) stateFile(id string) string { return filepath.Join(s.State, id+".json") }

func readJSONFile(p string, v any) error {
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func writeJSONFile(p string, v any) error {
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(p, b, 0o600)
}

// Load returns the state of a server, empty if there is none yet.
func (s Store) Load(id string) State {
	var st State
	_ = readJSONFile(s.stateFile(id), &st)
	if st.Versions == nil {
		st.Versions = []Version{}
	}
	return st
}

func (s Store) Save(id string, st State) error { return writeJSONFile(s.stateFile(id), st) }
func (s Store) Remove(id string)               { os.Remove(s.stateFile(id)) }

// Update changes a state. Both the helper and a job write it, so the lock spans reading and writing.
func (s Store) Update(id string, f func(*State)) error {
	unlock, err := flock(filepath.Join(s.Run, "state.lock"), true)
	if err != nil {
		return err
	}
	defer unlock()
	st := s.Load(id)
	f(&st)
	return s.Save(id, st)
}

func (s Store) jobFile() string     { return filepath.Join(s.Run, "job.json") }
func (s Store) requestFile() string { return filepath.Join(s.Run, "request.json") }
func (s Store) cancelFile() string  { return filepath.Join(s.Run, "cancel") }

// Job returns the last job or nil.
func (s Store) Job() *Job {
	var j Job
	if readJSONFile(s.jobFile(), &j) != nil {
		return nil
	}
	return &j
}

func (s Store) SaveJob(j Job) error               { return writeJSONFile(s.jobFile(), j) }
func (s Store) WriteRequest(r Request) error      { return writeJSONFile(s.requestFile(), r) }
func (s Store) ReadRequest() (r Request, e error) { e = readJSONFile(s.requestFile(), &r); return }

// MarkCancelled tells a job that the coming signal is the owner's wish and not a restart of the router.
func (s Store) MarkCancelled() error { return os.WriteFile(s.cancelFile(), nil, 0o600) }
func (s Store) cancelled() bool      { _, err := os.Stat(s.cancelFile()); return err == nil }

// Lock allows one job at a time. With wait it queues.
func (s Store) Lock(wait bool) (unlock func(), err error) {
	return flock(filepath.Join(s.Run, "job.lock"), wait)
}

// Busy says whether a job is running right now.
func (s Store) Busy() bool {
	unlock, err := s.Lock(false)
	if err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK)
	}
	unlock()
	return false
}

func flock(p string, wait bool) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	for {
		err = syscall.Flock(int(f.Fd()), how)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("lock: %w", err)
	}
	return func() { f.Close() }, nil
}
