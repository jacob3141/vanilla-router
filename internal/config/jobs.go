// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Kinds of jobs.
const (
	JobProgram   = "program"   // shell commands, without root and without a container
	JobContainer = "container" // a Docker image
)

// MaxJobs limits the saved jobs.
const MaxJobs = 100

// ServerJobs is the task "processing" of a server (PLAN.md 3.13.3). Backup is the other task, it is known by its entry
// under backup.servers with the same MAC address. A server can have both.
type ServerJobs struct {
	Folder   string `json:"folder"`           // the only data on the server that jobs can reach
	Docker   bool   `json:"docker,omitempty"` // containers as well
	Parallel int    `json:"parallel"`         // jobs at the same time
}

// Job is work for a server: started once, or saved here with an optional schedule.
type Job struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Server  string `json:"server"`
	Kind    string `json:"kind"`
	Command string `json:"command,omitempty"` // program: for the shell. container: arguments, empty = what the image wants
	Image   string `json:"image,omitempty"`
	CPUs    int    `json:"cpus,omitempty"`    // 0 = no limit
	Memory  int    `json:"memory,omitempty"`  // MiB, 0 = no limit
	Timeout int    `json:"timeout,omitempty"` // minutes, 0 = no limit

	Schedule bool   `json:"schedule,omitempty"`
	Time     string `json:"time,omitempty"` // HH:MM in the router's time zone
	Days     []int  `json:"days,omitempty"` // 0 = Sunday … 6 = Saturday, empty = every day
}

// JobByID returns a saved job or nil.
func (c *Config) JobByID(id string) *Job {
	for i := range c.Jobs {
		if c.Jobs[i].ID == id {
			return &c.Jobs[i]
		}
	}
	return nil
}

var (
	// name[:tag][@digest], optionally with a registry. No leading dash, it would be an option of docker.
	imageRe  = regexp.MustCompile(`^[a-z0-9][a-zA-Z0-9._:/-]*(@sha256:[0-9a-f]{64})?$`)
	folderRe = regexp.MustCompile(`^/[A-Za-z0-9_-]+(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*$`)
)

// system folders are never given to jobs or backups.
var systemFolders = []string{"bin", "boot", "dev", "etc", "home", "lib", "lib32", "lib64", "libx32", "proc", "root", "run", "sbin", "sys", "tmp", "usr", "var"}

// CheckJobFolder says whether jobs may get a folder. Router and server both ask, the server has the last word.
func CheckJobFolder(p string) error {
	if len(p) > 200 || !folderRe.MatchString(p) {
		return errors.New("please enter a full path such as /srv/jobs (letters, digits, . _ -)")
	}
	top, below, _ := strings.Cut(p[1:], "/")
	for _, s := range systemFolders {
		if top == s {
			return fmt.Errorf("/%s belongs to the system, please choose another folder such as /srv/jobs", s)
		}
	}
	if below == "" {
		return errors.New("please choose a folder of its own such as /srv/jobs")
	}
	return nil
}

// CheckBackupTarget says whether user and folder of a backup server are well formed.
func CheckBackupTarget(user, path, key string) error {
	if !backupUserRe.MatchString(user) || len(path) > 200 || !backupPathRe.MatchString(path) || !sshKeyRe.MatchString(key) {
		return errors.New("invalid user, folder or key for the backups")
	}
	return nil
}

// ValidHostKey says whether s is an SSH public key.
func ValidHostKey(s string) bool { return sshKeyRe.MatchString(s) }

// Overlap says whether one folder is the other or lies in it.
func Overlap(a, b string) bool {
	a, b = strings.TrimRight(a, "/")+"/", strings.TrimRight(b, "/")+"/"
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

// ValidateJob checks one job without its server.
func ValidateJob(j Job) error {
	v := &validator{}
	validateJob(v, j, func(name string) string { return name })
	if len(v.errs) > 0 {
		return v.errs
	}
	return nil
}

func validateJob(v *validator, j Job, f func(string) string) {
	if !idRe.MatchString(j.ID) {
		v.add(f("id"), "invalid or duplicate ID")
	}
	if strings.TrimSpace(j.Name) == "" {
		v.add(f("name"), "please enter a name")
	}
	v.comment(f("name"), j.Name)
	if len(j.Command) > 16<<10 || strings.ContainsRune(j.Command, 0) {
		v.add(f("command"), "the command is too long")
	}
	switch j.Kind {
	case JobProgram:
		if strings.TrimSpace(j.Command) == "" {
			v.add(f("command"), "please enter a command")
		}
		if j.Image != "" {
			v.add(f("image"), "only for containers")
		}
	case JobContainer:
		if len(j.Image) > 300 || !imageRe.MatchString(j.Image) {
			v.add(f("image"), "please enter the name of an image, for example debian:stable")
		}
		if _, err := SplitArgs(j.Command); err != nil {
			v.add(f("command"), "%s", err)
		}
	default:
		v.add(f("kind"), "unknown value %q", j.Kind)
	}
	if j.CPUs < 0 || j.CPUs > 1024 {
		v.add(f("cpus"), "please choose between 0 and 1024")
	}
	if j.Memory != 0 && (j.Memory < 64 || j.Memory > 16<<20) {
		v.add(f("memory"), "please choose at least 64 MB, or 0 for no limit")
	}
	if j.Timeout < 0 || j.Timeout > 30*24*60 {
		v.add(f("timeout"), "please choose at most 30 days")
	}
	if j.Schedule && !hhmmRe.MatchString(j.Time) {
		v.add(f("time"), "please give the time as HH:MM")
	}
	for _, d := range j.Days {
		if d < 0 || d > 6 {
			v.add(f("days"), "weekday %d is unknown", d)
		}
	}
}

func (c *Config) validateJobs(v *validator) {
	if len(c.Jobs) > MaxJobs {
		v.add("jobs", "at most %d saved jobs are possible", MaxJobs)
	}
	ids := map[string]bool{}
	for i, j := range c.Jobs {
		f := func(name string) string { return fmt.Sprintf("jobs[%d].%s", i, name) }
		validateJob(v, j, f)
		if ids[j.ID] {
			v.add(f("id"), "invalid or duplicate ID")
		}
		ids[j.ID] = true
		if x := c.ServerByID(j.Server); x == nil || x.Jobs == nil {
			v.add(f("server"), "this server does not take jobs")
		} else if j.Kind == JobContainer && !x.Jobs.Docker {
			v.add(f("server"), "this server does not run containers")
		}
	}
}

// SplitArgs splits a command line into words like a shell does, with quotes and backslash but without anything else.
func SplitArgs(s string) ([]string, error) {
	var out []string
	var w strings.Builder
	in, quote, esc := false, rune(0), false
	for _, r := range s {
		switch {
		case esc:
			w.WriteRune(r)
			esc = false
		case r == '\\' && quote != '\'':
			in, esc = true, true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				w.WriteRune(r)
			}
		case r == '\'' || r == '"':
			in, quote = true, r
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			if in {
				out = append(out, w.String())
				w.Reset()
				in = false
			}
		default:
			in = true
			w.WriteRune(r)
		}
	}
	if quote != 0 || esc {
		return nil, errors.New("a quotation mark is not closed")
	}
	if in {
		out = append(out, w.String())
	}
	return out, nil
}
