// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"fmt"
	"strings"

	"vanilla-router/internal/pairing"
)

// MaxServers limits how many servers a router looks after.
const MaxServers = 32

// Server is a computer in the home network that runs the package vanilla-server (PLAN.md 3.13). It connects to the
// router by itself and is known by its key. When it may switch off is decided here, whether it does is decided there.
type Server struct {
	ID        string      `json:"id"`
	Name      string      `json:"name"`
	MAC       string      `json:"mac,omitempty"`     // for Wake-on-LAN, and to recognize a backup server
	PublicKey string      `json:"public_key"`        // ed25519:<base64>
	Shutdown  string      `json:"shutdown"`          // ShutdownWoken, ShutdownAlways (when idle) or ShutdownNever
	Grace     int         `json:"grace"`             // minutes without any reason to stay on
	Jobs      *ServerJobs `json:"jobs,omitempty"`    // the task "processing", nil = it takes no jobs
	Console   bool        `json:"console,omitempty"` // a login prompt on the page Servers
}

// ServerByID returns a server or nil.
func (c *Config) ServerByID(id string) *Server {
	for i := range c.Servers {
		if c.Servers[i].ID == id {
			return &c.Servers[i]
		}
	}
	return nil
}

// ServerByMAC finds the server a backup server is, nil if it does not run vanilla-server.
func (c *Config) ServerByMAC(mac string) *Server {
	for i := range c.Servers {
		if mac != "" && c.Servers[i].MAC == mac {
			return &c.Servers[i]
		}
	}
	return nil
}

// BackupServerByMAC is the way back.
func (c *Config) BackupServerByMAC(mac string) *BackupServer {
	if c.Backup == nil || mac == "" {
		return nil
	}
	for i := range c.Backup.Servers {
		if c.Backup.Servers[i].MAC == mac {
			return &c.Backup.Servers[i]
		}
	}
	return nil
}

func (c *Config) validateServers(v *validator) {
	if len(c.Servers) > MaxServers {
		v.add("servers", "at most %d servers are possible", MaxServers)
	}
	ids, keys, macs := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i, s := range c.Servers {
		f := func(name string) string { return fmt.Sprintf("servers[%d].%s", i, name) }
		if !idRe.MatchString(s.ID) || ids[s.ID] {
			v.add(f("id"), "invalid or duplicate ID")
		}
		if strings.TrimSpace(s.Name) == "" {
			v.add(f("name"), "please enter a name")
		}
		v.comment(f("name"), s.Name)
		if _, err := pairing.ParseKey(s.PublicKey); err != nil || keys[s.PublicKey] {
			v.add(f("public_key"), "invalid or duplicate key")
		}
		if s.MAC != "" {
			v.mac(f("mac"), s.MAC)
			if macs[s.MAC] {
				v.add(f("mac"), "two servers have the same MAC address")
			}
		}
		switch s.Shutdown {
		case ShutdownNever, ShutdownWoken, ShutdownAlways:
		default:
			v.add(f("shutdown"), "unknown value %q", s.Shutdown)
		}
		if s.Grace < 1 || s.Grace > 1440 {
			v.add(f("grace"), "please choose between 1 and 1440 minutes")
		}
		if s.Jobs != nil {
			if err := CheckJobFolder(s.Jobs.Folder); err != nil {
				v.add(f("jobs.folder"), "%s", err)
			} else if b := c.BackupServerByMAC(s.MAC); b != nil && Overlap(b.Path, s.Jobs.Folder) {
				v.add(f("jobs.folder"), "jobs must not reach the folder with the backups")
			}
			if s.Jobs.Parallel < 1 || s.Jobs.Parallel > 16 {
				v.add(f("jobs.parallel"), "please choose between 1 and 16")
			}
		}
		ids[s.ID], keys[s.PublicKey], macs[s.MAC] = true, true, true
	}
}
