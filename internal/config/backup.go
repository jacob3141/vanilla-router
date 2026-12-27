// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"fmt"
	"net/netip"
	"regexp"
	"strings"
)

// Backup lists the servers the router backs itself up to (F-ADD-03, D-22). The private SSH keys are under
// secrets/backup-<server ID> (0600), everything here is safe to export.
type Backup struct {
	// RouterID is this router's folder on the servers. It is random, so that several routers can share a server,
	// and it survives a restore, so that a replaced router continues the same series.
	RouterID string         `json:"router_id"`
	Servers  []BackupServer `json:"servers"`
}

// When a server is shut down after a job.
const (
	ShutdownNever  = "never"
	ShutdownWoken  = "woken"  // only if the router switched it on itself
	ShutdownAlways = "always" // even if it was already running
)

// BackupServer is one computer with an SSH server and rsync.
type BackupServer struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Host      string `json:"host"` // IP address or name
	Port      int    `json:"port"`
	User      string `json:"user"`
	Path      string `json:"path"` // folder for the backups
	PublicKey string `json:"public_key"`
	// HostKey is the server's own key, pinned when the owner confirmed its fingerprint. Without it nothing connects.
	HostKey string `json:"host_key,omitempty"`

	MAC      string `json:"mac,omitempty"` // for Wake-on-LAN, and to find the server if its address changed
	Wake     bool   `json:"wake"`
	Shutdown string `json:"shutdown"`

	Settings   bool `json:"settings"`
	Files      bool `json:"files"`
	Containers bool `json:"containers"`

	Schedule bool   `json:"schedule"`
	Time     string `json:"time"`           // HH:MM in the router's time zone
	Days     []int  `json:"days,omitempty"` // 0 = Sunday … 6 = Saturday, empty = every day

	KeepDaily   int `json:"keep_daily"`
	KeepWeekly  int `json:"keep_weekly"`
	KeepMonthly int `json:"keep_monthly"`
}

// KeyRef is the name of the private key under secrets/.
func (s BackupServer) KeyRef() string { return "backup-" + s.ID }

// BackupServerByID returns a server or nil.
func (c *Config) BackupServerByID(id string) *BackupServer {
	if c.Backup == nil {
		return nil
	}
	for i := range c.Backup.Servers {
		if c.Backup.Servers[i].ID == id {
			return &c.Backup.Servers[i]
		}
	}
	return nil
}

var (
	backupUserRe = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	backupPathRe = regexp.MustCompile(`^(/[A-Za-z0-9_-][A-Za-z0-9._-]*)+$`)
	backupHostRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62})(\.[a-z0-9]([a-z0-9-]{0,62}))*$`)
)

// ValidateBackup checks only this section.
func (c *Config) ValidateBackup() error {
	v := &validator{}
	c.validateBackup(v)
	if len(v.errs) > 0 {
		return v.errs
	}
	return nil
}

func (c *Config) validateBackup(v *validator) {
	if c.Backup == nil {
		return
	}
	if !idRe.MatchString(c.Backup.RouterID) {
		v.add("backup.router_id", "invalid ID")
	}
	seen := map[string]bool{}
	for i, s := range c.Backup.Servers {
		f := func(name string) string { return fmt.Sprintf("backup.servers[%d].%s", i, name) }
		if !idRe.MatchString(s.ID) || seen[s.ID] {
			v.add(f("id"), "invalid or duplicate ID")
		}
		seen[s.ID] = true
		if strings.TrimSpace(s.Name) == "" {
			v.add(f("name"), "please enter a name")
		}
		v.comment(f("name"), s.Name)
		if _, err := netip.ParseAddr(s.Host); err != nil && (len(s.Host) > 253 || !backupHostRe.MatchString(s.Host)) {
			v.add(f("host"), "please enter an IP address or a name")
		}
		v.port(f("port"), s.Port)
		if !backupUserRe.MatchString(s.User) {
			v.add(f("user"), "please enter a user name (lowercase letters, digits, - and _)")
		}
		if len(s.Path) > 200 || !backupPathRe.MatchString(s.Path) {
			v.add(f("path"), "please enter a full path such as /srv/router-backup (letters, digits, . _ -)")
		}
		if !sshKeyRe.MatchString(s.PublicKey) {
			v.add(f("public_key"), "invalid key")
		}
		if s.HostKey != "" && !sshKeyRe.MatchString(s.HostKey) {
			v.add(f("host_key"), "invalid key")
		}
		if s.MAC != "" {
			v.mac(f("mac"), s.MAC)
		}
		if s.Wake && s.MAC == "" {
			v.add(f("mac"), "switching the server on needs its MAC address")
		}
		switch s.Shutdown {
		case ShutdownNever, ShutdownWoken, ShutdownAlways:
		default:
			v.add(f("shutdown"), "unknown value %q", s.Shutdown)
		}
		if !s.Settings && !s.Files && !s.Containers {
			v.add(f("settings"), "please choose at least one thing to back up")
		}
		if !hhmmRe.MatchString(s.Time) {
			v.add(f("time"), "please give the time as HH:MM")
		}
		for _, d := range s.Days {
			if d < 0 || d > 6 {
				v.add(f("days"), "weekday %d is unknown", d)
			}
		}
		for _, k := range []int{s.KeepDaily, s.KeepWeekly, s.KeepMonthly} {
			if k < 0 || k > 366 {
				v.add(f("keep_daily"), "please choose between 0 and 366 versions")
				break
			}
		}
		if s.KeepDaily+s.KeepWeekly+s.KeepMonthly == 0 {
			v.add(f("keep_daily"), "at least one version must be kept")
		}
	}
}
