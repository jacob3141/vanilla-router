// SPDX-License-Identifier: AGPL-3.0-or-later

package srvagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"

	"vanilla-router/internal/backup"
	"vanilla-router/internal/config"
	"vanilla-router/internal/link"
	"vanilla-router/internal/servers"
)

// FetchSetup asks the router what this server is to be set up for. nil = the router is too old to know.
func FetchSetup(ctx context.Context, p *link.Peer) (*servers.Setup, error) {
	pin := p.RouterKey()
	if pin == nil {
		return nil, errors.New("this server is not connected with a router. Connect it first: sudo vr-server pair")
	}
	priv, err := p.Key()
	if err != nil {
		return nil, err
	}
	c, err := p.Client(priv, pin)
	if err != nil {
		return nil, err
	}
	host, err := p.Find(ctx, c)
	if err != nil {
		return nil, err
	}
	var s servers.Setup
	switch st, err := link.Do(ctx, c, "GET", "https://"+host+"/v1/server/setup", nil, &s); {
	case err != nil:
		return nil, err
	case st == http.StatusNotFound:
		return nil, nil
	case st != http.StatusOK:
		return nil, fmt.Errorf("the router did not answer as expected (%d)", st)
	}
	return &s, nil
}

// CheckSetup refuses what must never happen on a server, whoever asks for it.
func CheckSetup(s servers.Setup) error {
	if s.Backup != nil {
		if err := config.CheckBackupTarget(s.Backup.User, s.Backup.Path, s.Backup.Key); err != nil {
			return err
		}
		if s.Backup.User == "root" || s.Backup.User == JobUser {
			return errors.New("the backups need a user of their own")
		}
	}
	if s.Jobs != nil {
		if err := config.CheckJobFolder(s.Jobs.Folder); err != nil {
			return err
		}
		if s.Backup != nil && config.Overlap(s.Backup.Path, s.Jobs.Folder) {
			return errors.New("jobs must not reach the folder with the backups")
		}
	}
	return nil
}

// DescribeSetup says in words what will happen.
func DescribeSetup(s servers.Setup) []string {
	var out []string
	if s.Backup != nil {
		out = append(out, fmt.Sprintf("Backups: the router may write into %s over SSH, as the user %s", s.Backup.Path, s.Backup.User))
	}
	if s.Jobs != nil {
		out = append(out, fmt.Sprintf("Processing: the router may start programs here, without root and only with the folder %s", s.Jobs.Folder))
		if s.Jobs.Docker {
			out = append(out, "Processing in containers: Docker gets installed (from Ubuntu universe)")
		}
	}
	if s.Console {
		out = append(out, "Console: the router's web interface may open a login prompt here. Signing in needs a user and password of this server")
	}
	return out
}

// scriptEnd is where the script begins to show the fingerprint for the comparison on the page Backup.
const scriptEnd = "\necho\necho \"Done. Fingerprint"

// ApplySetup sets this computer up. It needs root, can be repeated, and never deletes data.
func ApplySetup(ctx context.Context, s servers.Setup, out io.Writer) error {
	if err := CheckSetup(s); err != nil {
		return err
	}
	run := func(in, name string, args ...string) error {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive", "LC_ALL=C.UTF-8")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(in), out, out
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	}
	t := servers.Tasks{Console: s.Console}
	if b := s.Backup; b != nil {
		// The same preparation as for a backup server without vanilla-server. It comes from this package, not from the router
		script := backup.SetupScript(config.BackupServer{User: b.User, Path: b.Path, PublicKey: b.Key})
		script, _, _ = strings.Cut(script, scriptEnd) // the router gets the key over this connection, nobody has to compare it
		if err := run(script, "/bin/sh"); err != nil {
			return fmt.Errorf("backups: %w", err)
		}
		t.Backup = b.Path
	}
	if j := s.Jobs; j != nil {
		if err := jobFolder(j.Folder); err != nil {
			return err
		}
		t.Jobs = j.Folder
		if j.Docker {
			if _, err := os.Stat("/usr/bin/docker"); err != nil {
				if err := run("", "apt-get", "update"); err != nil {
					return err
				}
				if o, _ := exec.CommandContext(ctx, "apt-cache", "madison", "docker.io").Output(); strings.TrimSpace(string(o)) == "" {
					// Only main is set up, as after an installation with our boot medium
					if err := dockerSource(); err != nil {
						return err
					}
					if err := run("", "apt-get", "update"); err != nil {
						return err
					}
				}
				if err := run("", "apt-get", "install", "-y", "--no-install-recommends", "docker.io"); err != nil {
					return fmt.Errorf("Docker: %w", err)
				}
			}
			t.Docker = true
		}
	}
	b, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(TasksFile, append(b, '\n'), 0o644)
}

// On a server without universe only Docker may come from there (D-20). A server that already uses universe stays as it is.
const (
	dockerSources = `# Written by "vr-server setup": Docker for the jobs of the router comes from universe.
Types: deb
URIs: http://archive.ubuntu.com/ubuntu
Suites: resolute resolute-updates resolute-security
Components: universe
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
`
	dockerPin = `# Written by "vr-server setup": from universe only Docker may be installed.
# If you want to use universe for other programs, delete this file.
Package: *
Pin: release c=universe
Pin-Priority: -1

Package: docker.io
Pin: release c=universe
Pin-Priority: 500
`
)

func dockerSource() error {
	if err := config.WriteFileAtomic("/etc/apt/preferences.d/vanilla-server-docker.pref", []byte(dockerPin), 0o644); err != nil {
		return err
	}
	return config.WriteFileAtomic("/etc/apt/sources.list.d/vanilla-server-docker.sources", []byte(dockerSources), 0o644)
}

func jobFolder(p string) error {
	u, err := user.Lookup(JobUser)
	if err != nil {
		return err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	if fi, err := os.Stat(p); err == nil {
		if !fi.IsDir() {
			return fmt.Errorf("%s is not a folder", p)
		}
		return nil // it may hold data with rights the owner chose
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(p, 0o755); err != nil {
		return err
	}
	if err := os.Chown(p, uid, gid); err != nil {
		return err
	}
	return os.Chmod(p, 0o2775|os.ModeSetgid)
}
