// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"strings"
	"testing"
)

func testBackupServer() BackupServer {
	return BackupServer{ID: "0123456789abcdef", Name: "Server in the basement", Host: "192.168.42.20", Port: 22, User: "vr-backup", Path: "/srv/router-backup",
		PublicKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA vanilla-router-backup",
		MAC:       "02:00:00:00:00:10", Wake: true, Shutdown: ShutdownWoken, Settings: true, Files: true, Containers: true,
		Schedule: true, Time: "02:00", KeepDaily: 7, KeepWeekly: 4, KeepMonthly: 6}
}

func TestBackupValidate(t *testing.T) {
	check := func(mod func(*BackupServer)) error {
		c := testConfig(t)
		s := testBackupServer()
		mod(&s)
		c.Backup = &Backup{RouterID: "fedcba9876543210", Servers: []BackupServer{s}}
		return c.Validate()
	}
	if err := check(func(*BackupServer) {}); err != nil {
		t.Fatal(err)
	}
	// Host, user and path become arguments of ssh and rsync
	for name, mod := range map[string]func(*BackupServer){
		"host":     func(s *BackupServer) { s.Host = "-oProxyCommand=id" },
		"host ":    func(s *BackupServer) { s.Host = "a b" },
		"user":     func(s *BackupServer) { s.User = "-l" },
		"path":     func(s *BackupServer) { s.Path = "/srv/../etc" },
		"path ":    func(s *BackupServer) { s.Path = "/srv/$(id)" },
		"path  ":   func(s *BackupServer) { s.Path = "/" },
		"id":       func(s *BackupServer) { s.ID = "../../x" },
		"host_key": func(s *BackupServer) { s.HostKey = "x\ny" },
		"mac":      func(s *BackupServer) { s.MAC = "" },
		"time":     func(s *BackupServer) { s.Time = "24:00" },
		"days":     func(s *BackupServer) { s.Days = []int{7} },
		"shutdown": func(s *BackupServer) { s.Shutdown = "" },
		"settings": func(s *BackupServer) { s.Settings, s.Files, s.Containers = false, false, false },
		"keep_":    func(s *BackupServer) { s.KeepDaily, s.KeepWeekly, s.KeepMonthly = 0, 0, 0 },
	} {
		if err := check(mod); err == nil || !strings.Contains(err.Error(), "."+strings.TrimSpace(name)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := check(func(s *BackupServer) { s.Host = "fd01::20" }); err != nil {
		t.Error(err)
	}
}
