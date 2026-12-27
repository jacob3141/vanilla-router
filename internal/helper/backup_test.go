// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"os"
	"path/filepath"
	"testing"
)

func backupForm() map[string]any {
	return map[string]any{"name": "Server", "host": "192.0.2.10", "port": 22, "user": "vr-backup", "path": "/srv/router-backup/", "mac": "02-00-00-00-00-10",
		"wake": true, "shutdown": "woken", "settings": true, "files": true, "containers": true, "schedule": true, "time": "02:00", "keep_daily": 7}
}

func TestBackupServers(t *testing.T) {
	s := newDryServer(t, nil)
	m, err := call(t, s, "backup.server.set", backupForm())
	if err != nil {
		t.Skipf("ssh-keygen: %v", err)
	}
	id := m["id"].(string)
	c := loadCfg(t, s)
	srv := c.BackupServerByID(id)
	if srv == nil || srv.PublicKey == "" || srv.MAC != "02:00:00:00:00:10" || srv.Path != "/srv/router-backup" || c.Backup.RouterID == "" {
		t.Fatalf("%+v", c.Backup)
	}
	key := filepath.Join(s.backupSecrets(), srv.KeyRef())
	if fi, err := os.Stat(key); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("private key: %v %v", fi, err)
	}
	if _, err := call(t, s, "backup.run", map[string]any{"id": id}); err == nil {
		t.Error("runs without a confirmed fingerprint")
	}
	// The form must not smuggle in keys
	f := backupForm()
	f["id"], f["name"], f["host_key"], f["public_key"] = id, "Other", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEvil", "x"
	if _, err := call(t, s, "backup.server.set", f); err != nil {
		t.Fatal(err)
	}
	if n := loadCfg(t, s).BackupServerByID(id); n.Name != "Other" || n.HostKey != "" || n.PublicKey != srv.PublicKey {
		t.Errorf("%+v", n)
	}
	if _, err := call(t, s, "backup.restore", map[string]any{"server": id, "router": "../..", "version": "20261230-010000", "files": true}); err == nil {
		t.Error("path in the request accepted")
	}

	// The recovery file on a new router
	sealed, err := call(t, s, "backup.recovery.export", map[string]any{"password": "correct horse battery"})
	if err != nil {
		t.Fatal(err)
	}
	n := newDryServer(t, nil)
	if _, err := call(t, n, "backup.recovery.import", map[string]any{"file": sealed, "password": "wrong horse battery"}); err == nil {
		t.Error("wrong password accepted")
	}
	if _, err := call(t, n, "backup.recovery.import", map[string]any{"file": sealed, "password": "correct horse battery"}); err != nil {
		t.Fatal(err)
	}
	nc := loadCfg(t, n)
	if x := nc.BackupServerByID(id); x == nil || x.Schedule || nc.Backup.RouterID != c.Backup.RouterID {
		t.Fatalf("%+v", nc.Backup)
	}
	a, _ := os.ReadFile(key)
	b, err := os.ReadFile(filepath.Join(n.backupSecrets(), srv.KeyRef()))
	if err != nil || string(a) != string(b) {
		t.Errorf("key not taken over: %v", err)
	}

	if _, err := call(t, s, "backup.server.delete", map[string]any{"id": id}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(key); !os.IsNotExist(err) {
		t.Error("private key left behind")
	}
}
