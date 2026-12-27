// SPDX-License-Identifier: AGPL-3.0-or-later

package backup

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"vanilla-router/internal/config"
)

func berlin(t *testing.T) *time.Location {
	t.Helper()
	l, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("no time zone data")
	}
	return l
}

func server() config.BackupServer {
	return config.BackupServer{ID: "0123456789abcdef", Name: "s", Host: "192.0.2.10", Port: 22, User: "vr-backup", Path: "/srv/router-backup",
		HostKey: "ssh-ed25519 AAAA", PublicKey: "ssh-ed25519 AAAA vanilla-router-backup", Schedule: true, Time: "02:30", KeepDaily: 3, KeepWeekly: 2, KeepMonthly: 2}
}

func TestSchedule(t *testing.T) {
	loc := berlin(t)
	s := server()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, loc) // a Wednesday
	last := time.Date(2026, 12, 30, 2, 30, 0, 0, loc)
	old := State{Since: now.AddDate(0, -1, 0)}
	with := func(f func(*State)) State { x := old; f(&x); return x }

	if n := Next(s, now); !n.Equal(last.AddDate(0, 0, 1)) {
		t.Errorf("next = %v", n)
	}
	if !Due(s, old, now) {
		t.Error("a missed backup is not made up for")
	}
	if Due(s, with(func(x *State) { x.LastStart = last.Add(time.Minute) }), now) {
		t.Error("starts twice")
	}
	if Due(s, State{Since: last.Add(time.Hour)}, now) {
		t.Error("a new schedule starts at once")
	}
	if !Due(s, with(func(x *State) { x.LastStart, x.Running, x.Attempts = last, true, 1 }), now) {
		t.Error("an interrupted backup is not continued")
	}
	if Due(s, with(func(x *State) { x.LastStart, x.Running, x.Attempts = last, true, maxAttempts }), now) {
		t.Error("continues forever")
	}
	s.Days = []int{int(time.Monday)}
	if n := Next(s, now); n.Weekday() != time.Monday || n.Sub(now) > 7*24*time.Hour {
		t.Errorf("next Monday = %v", n)
	}
	if Due(s, with(func(x *State) { x.LastStart = last.AddDate(0, 0, -2) }), now) {
		t.Error("due on the wrong day")
	}
	// The same weekday, a minute too late for today: a whole week
	s.Days = []int{int(time.Wednesday)}
	if n := Next(s, last); !n.Equal(last.AddDate(0, 0, 7)) {
		t.Errorf("next Wednesday = %v", n)
	}
	// The hour that the change to daylight saving time skips: exactly one start that day
	s.Days = nil
	day := time.Date(2027, 3, 28, 0, 0, 0, 0, loc)
	n := Next(s, day)
	if n.Day() != 28 || Next(s, n).Day() != 29 {
		t.Errorf("daylight saving time: %v, then %v", n, Next(s, n))
	}
	s.HostKey = ""
	if Due(s, old, now) {
		t.Error("starts without a confirmed fingerprint")
	}
}

func TestExpired(t *testing.T) {
	v := func(id string) Version {
		c, err := time.Parse(idLayout, id)
		if err != nil {
			t.Fatal(err)
		}
		return Version{ID: id, Created: c}
	}
	var vs []Version
	for _, id := range []string{"20261230-030000", "20261230-020000", "20261230-010000", "20261230-000000", "20261229-010000", "20261228-010000", "20261227-010000", "20261220-010000", "20261115-010000", "20261001-010000"} {
		vs = append(vs, v(id))
	}
	// Days 30, 29, 28 · weeks: 30 (week 53), 27 (week 52) · months: December, November
	want := []string{"20261230-000000", "20261220-010000", "20261001-010000"}
	if got := Expired(server(), vs, time.UTC); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	// The newest three always stay
	s := server()
	s.KeepDaily, s.KeepWeekly, s.KeepMonthly = 0, 0, 0
	if got := Expired(s, vs, time.UTC); len(got) != len(vs)-3 || slices.Contains(got, vs[0].ID) {
		t.Error(got)
	}
}

func TestVersionValid(t *testing.T) {
	ok := Version{Format: 1, RouterID: "0123456789abcdef", ID: "20261230-010000"}
	if !ok.Valid() {
		t.Error("rejected")
	}
	for _, mod := range []func(*Version){func(v *Version) { v.ID = "../x" }, func(v *Version) { v.RouterID = "a/b" }, func(v *Version) { v.Format = 2 }} {
		v := ok
		mod(&v)
		if v.Valid() {
			t.Errorf("accepted: %+v", v)
		}
	}
	if (Request{Kind: "restore", Router: "0123456789abcdef", Version: "20261230-010000;id", Files: true}).Validate() == nil {
		t.Error("request accepted")
	}
}

func TestParseProgress(t *testing.T) {
	if n, _, _, ok := parseProgress("    301,039,616B  95%    301MB/s    0:00:00  "); !ok || n != 301039616 {
		t.Error("format of rsync 3.5", n, ok)
	}
	n, p, speed, ok := parseProgress("  1,234,567  45%   12.34MB/s    0:01:02 (xfr#5, to-chk=10/20)")
	if !ok || n != 1234567 || p != 45 || speed != "12.34MB/s" {
		t.Error(n, p, speed, ok)
	}
	if _, _, _, ok := parseProgress("Number of files: 12"); ok {
		t.Error("not a progress line")
	}
	if n, ok := statValue("Total file size: 1,000,001 bytes", "Total file size:"); !ok || n != 1000001 {
		t.Error(n, ok)
	}
}

func TestMounts(t *testing.T) {
	ms := parseMounts(`29 1 0:26 /@ / rw,noatime shared:1 - btrfs /dev/sda2 rw,subvol=/@
30 29 0:27 / /proc rw - proc proc rw
40 29 0:26 /@state /var/lib/vanilla-router rw - btrfs /dev/sda2 rw
41 29 8:17 / /media/shares/guest/big\040disk rw - ext4 /dev/sdb1 rw`)
	if len(ms) != 3 {
		t.Fatalf("%+v", ms)
	}
	for p, want := range map[string]string{"/var/lib/vanilla-router/webui": "/var/lib/vanilla-router", "/var/lib/vanilla-routerx": "/", "/media/shares/guest/big disk/a": "/media/shares/guest/big disk"} {
		if got := mountOf(ms, p).path; got != want {
			t.Errorf("%s: %s", p, got)
		}
	}
	s := &snapshots{mounts: ms}
	if got := s.below("/media/shares"); len(got) != 1 || got[0] != "/media/shares/guest/big disk" {
		t.Errorf("%q", got)
	}
}

func TestWantBind(t *testing.T) {
	for p, want := range map[string]bool{"/docker/app": true, "/home/user/app": true, "/": false, "/etc/localtime": false, "/run/docker.sock": false,
		"/var/run/docker.sock": false, "/var/lib/docker/volumes/x/_data": false, "/etc/vanilla-router/secrets": false, "/docker/../etc/passwd": false, "/media/shares/guest": true} {
		if got, _ := wantBind(p, false); got != want {
			t.Errorf("%s: %v", p, got)
		}
	}
	if got, _ := wantBind("/media/shares/guest/x", true); got {
		t.Error("the file share is backed up twice")
	}
}

func adaptConfigs() (old, cur *config.Config) {
	old = &config.Config{WAN: config.WAN{MatchMAC: "02:00:00:00:00:01"}, LAN: config.LAN{Members: []string{"02:00:00:00:00:02"}, IPv4: "10.0.0.1/8"},
		WiFi: &config.WiFi{Enabled: true, Interface: "wlp3s0"}}
	cur = &config.Config{WAN: config.WAN{MatchMAC: "02:00:00:00:00:0a"}, LAN: config.LAN{Members: []string{"02:00:00:00:00:0b", "02:00:00:00:00:0c"}, IPv4: "192.168.42.1/24"}}
	return old, cur
}

func TestAdaptHardware(t *testing.T) {
	old, cur := adaptConfigs()
	same := map[string]bool{"02:00:00:00:00:01": true, "02:00:00:00:00:02": true}
	c := adapt(old, cur, same, func(string) bool { return true })
	if c.WAN.MatchMAC != old.WAN.MatchMAC || len(c.LAN.Members) != 1 || !c.WiFi.Enabled {
		t.Errorf("same computer: %+v", c)
	}
	// One known port is not enough: a mixture would leave the home network without a port
	c = adapt(old, cur, map[string]bool{"02:00:00:00:00:01": true}, func(string) bool { return false })
	if c.WAN.MatchMAC != cur.WAN.MatchMAC || len(c.LAN.Members) != 2 || c.LAN.IPv4 != "10.0.0.1/8" || c.WiFi.Enabled {
		t.Errorf("other computer: %+v", c)
	}
	if !old.WiFi.Enabled {
		t.Error("changed the original")
	}
}

func TestMergeBackup(t *testing.T) {
	a, b := server(), server()
	b.ID, b.Host, b.Schedule = "bbbbbbbbbbbbbbbb", "192.0.2.11", true
	newKey := a
	newKey.PublicKey, newKey.Schedule = "ssh-ed25519 NEW", false
	byHand := a // added by hand on a new router, really the same server
	byHand.ID = "cccccccccccccccc"
	later := a
	later.ID, later.Host = "dddddddddddddddd", "192.0.2.12"

	got := mergeBackup(&config.Backup{RouterID: "old", Servers: []config.BackupServer{a, b}}, &config.Backup{RouterID: "new", Servers: []config.BackupServer{newKey, byHand, later}})
	if got.RouterID != "old" || len(got.Servers) != 3 {
		t.Fatalf("%+v", got)
	}
	if s := got.Servers[0]; s.PublicKey != "ssh-ed25519 NEW" || !s.Schedule {
		t.Errorf("%+v", s)
	}
	if got.Servers[1].ID != b.ID || got.Servers[2].ID != later.ID {
		t.Errorf("%+v", got.Servers)
	}
}

func TestCreateSpec(t *testing.T) {
	raw := json.RawMessage(`{"Id":"0123456789abcdef","Name":"/app","Image":"sha256:aa",
	 "Config":{"Hostname":"0123456789ab","Image":"example/app:1","Env":["A=b"],"Labels":{"com.docker.compose.project":"p"}},
	 "HostConfig":{"NetworkMode":"home","Memory":9007199254740993,"Binds":["data:/data:z","/docker/app:/conf:ro"],"RestartPolicy":{"Name":"always"}},
	 "NetworkSettings":{"Networks":{"home":{"IPAMConfig":{"IPv4Address":"192.0.2.5"},"Aliases":["app","0123456789ab"],"MacAddress":"","NetworkID":"x","IPAddress":"192.0.2.5"}}},
	 "Mounts":[{"Type":"volume","Name":"data","Destination":"/data","RW":true},{"Type":"volume","Name":"f00","Destination":"/cache","RW":true},{"Type":"bind","Source":"/docker/app","Destination":"/conf"}]}`)
	spec, err := createSpec(raw, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(spec)
	s := string(b)
	for _, want := range []string{`"Binds":["data:/data:z","/docker/app:/conf:ro","f00:/cache"]`, `"Memory":9007199254740993`, `"IPv4Address":"192.0.2.5"`, `"Aliases":["app"]`, `"Image":"example/app:1"`} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %s in %s", want, s)
		}
	}
	for _, bad := range []string{`"Hostname"`, `"NetworkID"`, `"IPAddress"`} {
		if strings.Contains(s, bad) {
			t.Errorf("%s in %s", bad, s)
		}
	}
	side := json.RawMessage(`{"Id":"ff","Name":"/side","Config":{"Hostname":"0123456789ab"},"HostConfig":{"NetworkMode":"container:0123456789abcdef"}}`)
	spec, err = createSpec(side, map[string]string{"0123456789abcdef": "app"}, "x")
	if err != nil || spec["HostConfig"].(map[string]any)["NetworkMode"] != "container:app" || spec["Hostname"] != nil || spec["NetworkingConfig"] != nil {
		t.Errorf("%v %v", spec, err)
	}
}

func TestRecoveryFile(t *testing.T) {
	r := Recovery{RouterName: "router.home.arpa", LAN: "192.168.42.1/24", Backup: config.Backup{RouterID: "0123456789abcdef", Servers: []config.BackupServer{server()}},
		Keys: map[string]string{server().ID: "PRIVATE"}}
	if _, err := r.Seal("short"); err == nil {
		t.Error("short password accepted")
	}
	f, err := r.Seal("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(f)
	if strings.Contains(string(b), "PRIVATE") || strings.Contains(string(b), "192.0.2.10") {
		t.Error("not encrypted")
	}
	var back SealedRecovery
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if _, err := back.Open("wrong horse battery"); err == nil {
		t.Error("wrong password accepted")
	}
	got, err := back.Open("correct horse battery")
	if err != nil || got.Keys[server().ID] != "PRIVATE" || got.Backup.Servers[0].Host != "192.0.2.10" {
		t.Errorf("%+v %v", got, err)
	}
}

// The scripts that run on the server, with a real shell.
func TestScripts(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	if out, err := exec.Command(sh, "-n", "-c", SetupScript(server())).CombinedOutput(); err != nil {
		t.Errorf("setup script: %v %s", err, out)
	}
	if out, _ := exec.Command(sh, "-c", "printf %s "+quote(`a'b $(id) "c"`)).Output(); string(out) != `a'b $(id) "c"` {
		t.Errorf("quote: %s", out)
	}
	dir := t.TempDir()
	for _, p := range []string{"files/x", "containers/volumes/keep/f", "containers/volumes/old/f", "containers/images/a.tar", "containers/images/b.tar.part"} {
		os.MkdirAll(filepath.Join(dir, filepath.Dir(p)), 0o755)
		os.WriteFile(filepath.Join(dir, p), nil, 0o600)
	}
	m := &Manifest{Version: Version{Settings: true}, Docker: &DockerManifest{Data: []string{"keep"}, Images: []image{{File: "a.tar"}}}}
	if out, err := exec.Command(sh, "-c", cleanScript(dir, m)).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	for p, want := range map[string]bool{"files": false, "containers/volumes/keep/f": true, "containers/volumes/old": false, "containers/images/a.tar": true, "containers/images/b.tar.part": false} {
		if exists(filepath.Join(dir, p)) != want {
			t.Errorf("%s: expected %v", p, want)
		}
	}
}
