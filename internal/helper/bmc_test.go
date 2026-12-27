// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"vanilla-router/internal/config"
)

// addBMC writes a remote management into the configuration as if it had been added on the page.
func addBMC(t *testing.T, s *Server, server string) config.BMC {
	t.Helper()
	c, err := s.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	_, router, _ := c.LANPrefix()
	b := config.BMC{ID: newID(), Name: "ilo", Address: router.Next().String(), Protocol: "redfish", User: "router", CertSHA256: strings.Repeat("a", 64), Server: server}
	if err := s.secrets().Set(b.SecretRef(), "secret"); err != nil {
		t.Fatal(err)
	}
	if err := s.changeBMCs(func(l []config.BMC) ([]config.BMC, error) { return append(l, b), nil }); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBMCPasswordStays(t *testing.T) {
	s := newDryServer(t, nil)
	b := addBMC(t, s, "")
	// A stored password must not be sent to another address, protocol or certificate, and none leaves the home network
	for _, p := range []map[string]any{
		{"address": strings.TrimSuffix(b.Address, b.Address[strings.LastIndex(b.Address, "."):]) + ".99", "protocol": "redfish", "cert_sha256": b.CertSHA256},
		{"address": b.Address, "protocol": "ipmi", "cert_sha256": b.CertSHA256},
		{"address": b.Address, "protocol": "redfish", "cert_sha256": strings.Repeat("b", 64)},
	} {
		p["id"], p["name"], p["user"], p["password"] = b.ID, "x", "router", ""
		if _, err := call(t, s, "bmc.save", p); err == nil || !strings.Contains(err.Error(), "password again") {
			t.Errorf("%v: %v", p, err)
		}
	}
	for _, a := range []string{"198.51.100.7", "127.0.0.1", "example.org", ""} {
		if _, err := call(t, s, "bmc.probe", map[string]any{"address": a}); err == nil || !strings.Contains(err.Error(), "home network") {
			t.Errorf("%s: %v", a, err)
		}
	}
	m, err := call(t, s, "bmc.get", nil)
	if err != nil || strings.Contains(fmt.Sprint(m), "secret") {
		t.Error(m, err)
	}
	if _, err := call(t, s, "bmc.remove", map[string]any{"id": b.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.secrets().Get(b.SecretRef()); err == nil {
		t.Error("the password is still there")
	}
}

// Removing a server must not make the configuration invalid.
func TestBMCSurvivesServer(t *testing.T) {
	s := newDryServer(t, nil)
	id, _ := pairServer(t, s, "02:00:00:00:00:51")
	b := addBMC(t, s, id)
	if _, err := call(t, s, "servers.remove", map[string]any{"id": id}); err != nil {
		t.Fatal(err)
	}
	c, _ := s.loadConfig()
	if i := slices.IndexFunc(c.Management, func(x config.BMC) bool { return x.ID == b.ID && x.Server == "" }); i < 0 {
		t.Errorf("%+v", c.Management)
	}
}

func TestMedium(t *testing.T) {
	s := newDryServer(t, nil)
	content, loads := strings.Repeat("iso", 1000), 0
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { loads++; io.WriteString(w, content) }))
	defer web.Close()
	if err := s.fetchMedium(context.Background(), func(int) {}); err == nil {
		t.Error("without information about the medium")
	}
	sum := sha256.Sum256([]byte(content))
	info := s.Path(mediumInfo)
	os.MkdirAll(filepath.Dir(info), 0o755)
	write := func(sum string, size int) {
		os.WriteFile(info, fmt.Appendf(nil, `{"url": %q, "sha256": %q, "size": %d}`, web.URL, sum, size), 0o644)
	}
	for _, x := range []struct {
		sum  string
		size int
	}{{strings.Repeat("0", 64), len(content)}, {hex.EncodeToString(sum[:]), len(content) - 1}} {
		write(x.sum, x.size)
		if err := s.fetchMedium(context.Background(), func(int) {}); err == nil || fileSum(s.Path(MediumFile)) != "" {
			t.Errorf("%+v: %v", x, err)
		}
	}
	write(hex.EncodeToString(sum[:]), len(content))
	last := 0
	for range 2 { // the second time it is there already
		if err := s.fetchMedium(context.Background(), func(n int) { last = n }); err != nil {
			t.Fatal(err)
		}
	}
	if left, _ := os.ReadDir(filepath.Dir(s.Path(MediumFile))); last != 100 || loads != 3 || len(left) != 1 {
		t.Errorf("%d %% after %d downloads, %d files", last, loads, len(left))
	}
}

// Waking a server also goes through its remote management, for servers without Wake-on-LAN.
func TestWakeThroughBMC(t *testing.T) {
	s := newDryServer(t, nil)
	id, _ := pairServer(t, s, "02:00:00:00:00:51")
	on := make(chan string, 10)
	web := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); r.URL.Path != "/redfish/v1/" && (u != "router" || p != "secret") {
			w.WriteHeader(401)
			return
		}
		if r.Method == "POST" {
			b, _ := io.ReadAll(r.Body)
			on <- r.URL.Path + " " + string(b)
		}
		io.WriteString(w, map[string]string{
			"/redfish/v1/":        `{"RedfishVersion":"1.0.0","Systems":{"@odata.id":"/redfish/v1/Systems"}}`,
			"/redfish/v1/Systems": `{"Members":[{"@odata.id":"/s"}]}`,
			"/s":                  `{"PowerState":"Off","Actions":{"#ComputerSystem.Reset":{"target":"/reset"}}}`,
			"/reset":              `{}`,
		}[r.URL.Path])
	}))
	defer web.Close()
	b := addBMC(t, s, id)
	c, err := s.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(web.Certificate().Raw)
	m := c.BMCByID(b.ID)
	m.Address, m.CertSHA256 = web.Listener.Addr().String(), hex.EncodeToString(sum[:])
	x := *c.ServerByID(id)
	x.MAC = "" // no wake packet in a test
	lan, router, _ := c.LANPrefix()
	s.wakeOnce(c, x, router, lan)
	select {
	case got := <-on:
		if !strings.HasPrefix(got, "/reset ") || !strings.Contains(got, `"On"`) {
			t.Error(got)
		}
	default:
		t.Error("the remote management was not asked")
	}
}
