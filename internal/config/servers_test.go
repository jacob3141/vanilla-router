// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"strings"
	"testing"

	"vanilla-router/internal/pairing"
)

func serverKey(t *testing.T) string {
	t.Helper()
	pub, _, err := pairing.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	return pairing.FormatKey(pub)
}

func TestValidateServers(t *testing.T) {
	good := Server{ID: "abcdefgh12", Name: "Server", MAC: "02:00:00:00:00:51", PublicKey: serverKey(t), Shutdown: ShutdownWoken, Grace: 15}
	other := good
	other.ID, other.MAC, other.PublicKey = "abcdefgh13", "02:00:00:00:00:52", serverKey(t)
	check := func(ss ...Server) string {
		v := &validator{}
		(&Config{Servers: ss}).validateServers(v)
		return v.errs.Error()
	}
	if got := check(good, other); got != "" {
		t.Errorf("valid servers refused: %s", got)
	}
	for want, f := range map[string]func(*Server){
		"servers[1].id":         func(s *Server) { s.ID = good.ID },
		"servers[1].name":       func(s *Server) { s.Name = " " },
		"servers[1].public_key": func(s *Server) { s.PublicKey = good.PublicKey },
		"servers[1].mac":        func(s *Server) { s.MAC = good.MAC },
		"servers[1].shutdown":   func(s *Server) { s.Shutdown = "sometimes" },
		"servers[1].grace":      func(s *Server) { s.Grace = 0 },
	} {
		bad := other
		f(&bad)
		if got := check(good, bad); !strings.Contains(got, want) {
			t.Errorf("%s: got %q", want, got)
		}
	}
}

func TestServerByMAC(t *testing.T) {
	c := &Config{Servers: []Server{{ID: "a"}, {ID: "b", MAC: "02:00:00:00:00:51"}}, Backup: &Backup{Servers: []BackupServer{{ID: "x"}, {ID: "y", MAC: "02:00:00:00:00:51"}}}}
	if s := c.ServerByMAC("02:00:00:00:00:51"); s == nil || s.ID != "b" {
		t.Error("server not found")
	}
	if s := c.BackupServerByMAC("02:00:00:00:00:51"); s == nil || s.ID != "y" {
		t.Error("backup server not found")
	}
	if c.ServerByMAC("") != nil || c.BackupServerByMAC("") != nil {
		t.Error("an empty address must match nothing")
	}
}
