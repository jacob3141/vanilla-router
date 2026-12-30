// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"vanilla-router/internal/backup"
	"vanilla-router/internal/config"
	"vanilla-router/internal/pairing"
	"vanilla-router/internal/servers"
)

// requestServer does what vr-apd does for a server that wants to pair and returns its key.
func requestServer(t *testing.T, s *Server, mac, host string) string {
	t.Helper()
	pub, _, err := pairing.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	router, _ := pairing.Nonce()
	own, _ := pairing.Nonce()
	key := pairing.FormatKey(pub)
	if _, err := call(t, s, "srv.pairing.add", map[string]any{"public_key": key, "mac": mac, "hostname": host, "model": "Test", "os": "Ubuntu",
		"router_nonce": hex.EncodeToString(router), "nonce": hex.EncodeToString(own), "commitment": hex.EncodeToString(pairing.Commit(own))}); err != nil {
		t.Fatal(err)
	}
	return key
}

func waiting(t *testing.T, s *Server) []ServerPairing {
	t.Helper()
	c, err := s.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	priv, err := s.controllerKey()
	if err != nil {
		t.Fatal(err)
	}
	return s.serverRequests(c, priv.Public().(ed25519.PublicKey))
}

func pairServer(t *testing.T, s *Server, mac string) (id, key string) {
	t.Helper()
	key = requestServer(t, s, mac, "box.example.org")
	w := waiting(t, s)
	if len(w) != 1 {
		t.Fatalf("%d requests", len(w))
	}
	m, err := call(t, s, "servers.pair", map[string]any{"id": w[0].ID, "code": w[0].Code})
	if err != nil {
		t.Fatal(err)
	}
	return m["id"].(string), key
}

func orders(t *testing.T, s *Server, id string) servers.Orders {
	t.Helper()
	m, err := call(t, s, "srv.orders", map[string]any{"id": id})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(m)
	var o servers.Orders
	if err := json.Unmarshal(b, &o); err != nil {
		t.Fatal(err)
	}
	return o
}

func TestServerPairing(t *testing.T) {
	s := newDryServer(t, nil)
	key := requestServer(t, s, "02:00:00:00:00:51", "box.example.org")
	if m, _ := call(t, s, "srv.pairing.status", map[string]any{"public_key": key}); m["state"] != "waiting" {
		t.Errorf("status %v", m)
	}
	if m, _ := call(t, s, "srv.authorize", map[string]any{"public_key": key}); m["id"] != "" {
		t.Error("authorized before the owner agreed")
	}
	w := waiting(t, s)
	if len(w) != 1 || w[0].Hostname != "box.example.org" {
		t.Fatalf("requests %+v", w)
	}
	if _, err := call(t, s, "servers.pair", map[string]any{"id": w[0].ID, "code": "000 000"}); err == nil {
		t.Error("wrong code accepted")
	}
	m, err := call(t, s, "servers.pair", map[string]any{"id": w[0].ID, "code": w[0].Code})
	if err != nil {
		t.Fatal(err)
	}
	id := m["id"].(string)
	c, _ := s.loadConfig()
	x := c.ServerByID(id)
	if x == nil || x.Name != "box" || x.MAC != "02:00:00:00:00:51" || x.Shutdown != config.ShutdownWoken || x.Grace != defaultGrace {
		t.Fatalf("saved %+v", x)
	}
	if m, _ := call(t, s, "srv.authorize", map[string]any{"public_key": key}); m["id"] != id {
		t.Errorf("not authorized: %v", m)
	}
	if m, _ := call(t, s, "ap.authorize", map[string]any{"public_key": key}); m["id"] != "" {
		t.Error("a server counts as an access point")
	}
	if len(waiting(t, s)) != 0 {
		t.Error("request still waiting")
	}
	if _, err := call(t, s, "servers.remove", map[string]any{"id": id}); err != nil {
		t.Fatal(err)
	}
	if m, _ := call(t, s, "srv.authorize", map[string]any{"public_key": key}); m["id"] != "" {
		t.Error("removed server still authorized")
	}
	if _, err := call(t, s, "srv.orders", map[string]any{"id": id}); err == nil {
		t.Error("orders for a removed server")
	}
}

func TestServerPairingLimits(t *testing.T) {
	s := newDryServer(t, nil)
	for range maxPendingPairings {
		requestServer(t, s, "", "x")
	}
	own, _ := pairing.Nonce()
	pub, _, _ := pairing.NewKey()
	p := map[string]any{"public_key": pairing.FormatKey(pub), "mac": "", "hostname": "x", "model": "", "os": "", "router_nonce": hex.EncodeToString(own),
		"nonce": hex.EncodeToString(own), "commitment": hex.EncodeToString(pairing.Commit(own))}
	if _, err := call(t, s, "srv.pairing.add", p); err == nil {
		t.Error("no limit for waiting servers")
	}
	p["commitment"] = strings.Repeat("00", 32)
	if _, err := call(t, s, "srv.pairing.add", p); err == nil {
		t.Error("wrong commitment accepted")
	}
}

func TestServerOrders(t *testing.T) {
	s := newDryServer(t, nil)
	id, _ := pairServer(t, s, "02:00:00:00:00:51")
	a := orders(t, s, id)
	if a.Shutdown != config.ShutdownWoken || a.Grace != defaultGrace || a.Woken != "" || a.Need || a.Watch || a.Off != nil || a.Hold != 0 {
		t.Errorf("first orders %+v", a)
	}
	if b := orders(t, s, id); b.Revision != a.Revision {
		t.Error("revision changes without a reason")
	}

	if _, err := call(t, s, "servers.hold", map[string]any{"id": id, "minutes": 60}); err != nil {
		t.Fatal(err)
	}
	h := orders(t, s, id)
	if h.Hold < 3500 || h.Hold > 3601 || h.Revision == a.Revision {
		t.Errorf("hold %+v", h)
	}
	time.Sleep(1100 * time.Millisecond)
	if again := orders(t, s, id); again.Revision != h.Revision {
		t.Error("the passing of time changes the revision")
	}
	// It wants to switch off while the owner holds it
	rep := map[string]any{"id": id, "report": map[string]any{"boot": "b1", "going": true, "health": map[string]any{"uptime": 100}}}
	if m, err := call(t, s, "srv.report", rep); err != nil || m["stay"] != true {
		t.Errorf("may go despite the hold: %v %v", m, err)
	}
	if st := s.serverStore().Load(id); !st.Going.IsZero() {
		t.Error("counts as switching off")
	}
	call(t, s, "servers.hold", map[string]any{"id": id, "minutes": 0})
	if m, _ := call(t, s, "srv.report", rep); m["stay"] != false {
		t.Error("must stay without a reason")
	}

	call(t, s, "servers.get", nil)
	if !orders(t, s, id).Watch {
		t.Error("an open page is not noticed")
	}
}

func TestServerOffAndBackup(t *testing.T) {
	s := newDryServer(t, nil)
	id, _ := pairServer(t, s, "02:00:00:00:00:51")
	if _, err := call(t, s, "servers.off", map[string]any{"id": id}); err == nil {
		t.Error("a server that never answered can be switched off")
	}
	orders(t, s, id)

	// It is also a backup server, and a backup is running
	m, err := call(t, s, "backup.server.set", map[string]any{"name": "Box", "host": "192.168.42.50", "port": 22, "user": "vr-backup", "path": "/srv/b", "mac": "02:00:00:00:00:51",
		"wake": true, "shutdown": "woken", "settings": true, "schedule": false, "time": "02:00", "keep_daily": 1})
	if err != nil {
		t.Skip("needs ssh-keygen: ", err)
	}
	st := s.backupStore()
	unlock, err := st.Lock(false)
	if err != nil {
		t.Fatal(err)
	}
	st.SaveJob(backup.Job{Server: m["id"].(string), Kind: "run", Started: time.Now()})
	if !orders(t, s, id).Need {
		t.Error("a running backup does not keep the server on")
	}
	if _, err := call(t, s, "servers.off", map[string]any{"id": id}); err == nil {
		t.Error("switched off during a backup without asking")
	}
	unlock()
	if orders(t, s, id).Need {
		t.Error("still needed after the backup")
	}
	if _, err := call(t, s, "servers.off", map[string]any{"id": id, "force": true}); err != nil {
		t.Fatal(err)
	}
	if o := orders(t, s, id); o.Off == nil || !o.Off.Force {
		t.Errorf("order missing: %+v", o)
	}
	// The router only leaves switching off to a server that reports
	c, _ := s.loadConfig()
	b := *c.BackupServerByMAC("02:00:00:00:00:51")
	if s.backupManaged(c, b) {
		t.Error("managed without a report")
	}
	call(t, s, "srv.report", map[string]any{"id": id, "report": map[string]any{"boot": "b1"}})
	if !s.backupManaged(c, b) {
		t.Error("not managed despite a report")
	}
}

func TestCleanReport(t *testing.T) {
	r := servers.Report{Error: strings.Repeat("ä", 1000), Reasons: make([]servers.Reason, 1000)}
	r.Health.Volumes = make([]servers.Volume, 1000)
	c := cleanReport(r)
	if len([]rune(c.Error)) != 300 || len(c.Reasons) != maxServerReport || len(c.Health.Volumes) != maxServerReport {
		t.Errorf("%d %d %d", len(c.Error), len(c.Reasons), len(c.Health.Volumes))
	}
}

func TestServerScript(t *testing.T) {
	sc := serverSetupScript([]byte("KEY"), []byte("SRC"))
	for _, w := range []string{"S0VZ", "U1JD", "vanilla-server </dev/null", "vr-server pair"} {
		if !strings.Contains(sc, w) {
			t.Errorf("%q missing", w)
		}
	}
	if strings.Contains(sc, "{{") {
		t.Error("placeholder left")
	}
}

func TestLoadHistory(t *testing.T) {
	l, now := newServerLive(), time.Unix(1_800_000_000, 0)
	at := func(minutes int) int64 { return now.Add(time.Duration(minutes) * time.Minute).Unix() }
	l.addLoad("a", []servers.Sample{{at(-3000), 1}, {at(-3), 1}, {at(-2), 5000}, {at(-1), 3, 0, -5}, {at(-1), 7}, {at(60), 9}}, now)
	l.addLoad("a", []servers.Sample{{at(-3), 1}, {at(0), 8}}, now) // the first one is known
	if got := l.load["a"]; len(got) != 3 || got[1][1] != 7 || got[2][1] != 8 {
		t.Errorf("%v", got)
	}
	var day []servers.Sample
	for i := range servers.MaxSamples {
		day = append(day, servers.Sample{at(i - servers.MaxSamples), int64(i % 5)})
	}
	got := thin(day, at(-60))
	if len(got) < 60+276 || len(got) > 60+278 || got[10][1] != 2 || got[len(got)-1] != day[len(day)-1] {
		t.Errorf("%d %v", len(got), got[10])
	}
	l.forget("a")
	if len(l.load) != 0 {
		t.Error("not forgotten")
	}
}

// Nobody can read a console for ever that no browser looks at, and one no server answers ends.
func TestConsoleSweep(t *testing.T) {
	tt := termTable{sessions: map[string]*termSession{}}
	a, _ := tt.add(&termSession{server: "x"})
	b, _ := tt.add(&termSession{server: "x"})
	tt.sessions[b].attached = true
	if list, open := tt.waiting("x"); len(list) != 1 || list[0].ID != a || !open {
		t.Errorf("%v %v", list, open)
	}
	if list, open := tt.waiting("y"); len(list) != 0 || open {
		t.Error("another server gets it")
	}
	tt.sweep(time.Now().Add(time.Minute))
	if tt.sessions[a].alive || !tt.sessions[b].alive || len(tt.sessions[a].buf) == 0 {
		t.Error("a server that does not answer")
	}
	tt.sweep(time.Now().Add(time.Hour))
	if len(tt.sessions) != 0 {
		t.Error("forgotten consoles stay open")
	}
}
