// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"vanilla-router/internal/config"
	"vanilla-router/internal/netboot"
	"vanilla-router/internal/sys"
)

const freshMAC = "02:00:00:00:00:51"

// armed puts an installation where netRun leaves it.
func armed(t *testing.T, s *Server, name, bmc string) {
	t.Helper()
	p := ServerPreset{Name: name, Shutdown: "always", Tasks: TaskChoice{Jobs: true, Folder: "/srv/jobs", Parallel: 1}}
	s.net.job = &NetInstall{ID: "one", Name: name, BMC: bmc, Step: netWait, MACs: []string{freshMAC}, Disks: []netboot.Disk{}, token: "secret", preset: &p, started: time.Now(), armed: true, cancel: func() {}}
	if err := s.armDNSmasq(netboot.DNSmasqArgs("lan0", netbootDir, []string{freshMAC})); err != nil {
		t.Fatal(err)
	}
}

func report(t *testing.T, s *Server, r netboot.Report) netboot.Answer {
	t.Helper()
	if r.Token == "" {
		r.Token = "secret"
	}
	r.MAC = freshMAC
	a, err := s.netReport(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestNetInstall(t *testing.T) {
	s := newDryServer(t, nil)
	b := addBMC(t, s, "")
	armed(t, s, "Cellar Box", b.ID)
	job := s.net.job
	disks := netboot.Report{Step: netboot.StepDisks, Disks: []netboot.Disk{{Name: "sda", Size: 100 << 30}, {Name: "sdb", Size: 60 << 30}}}

	// Without the token nothing happens, and the caller learns nothing
	if a := report(t, s, netboot.Report{Token: "guess", Step: netboot.StepDone, Password: "x"}); !a.Cancel || job.Step != netWait || job.Password != "" {
		t.Error(a, job.Step)
	}
	if a := report(t, s, disks); a.Install != nil || a.Cancel {
		t.Error(a)
	}
	if _, err := os.Stat(s.Path(netbootEnv)); err == nil {
		t.Error("the router still hands out the boot medium")
	}
	for _, bad := range []map[string]any{{"disks": []string{}}, {"disks": []string{"sdc"}}, {"disks": []string{"../x"}}, {"disks": []string{"sda", "sda"}}, {"disks": []string{"sda", "sdb"}, "root_gib": 80}, {"disks": []string{"sda"}, "root_gib": 1}} {
		bad["id"] = "one"
		if _, err := call(t, s, "netboot.choose", bad); err == nil || job.Chosen {
			t.Errorf("accepted: %v", bad)
		}
	}
	if _, err := call(t, s, "netboot.choose", map[string]any{"id": "one", "disks": []string{"sda", "sdb"}, "root_gib": 40}); err != nil {
		t.Fatal(err)
	}
	if a := report(t, s, disks); a.Install == nil || len(a.Install.Disks) != 2 || a.Install.RootGiB != 40 || a.Install.Hostname != "cellar-box" {
		t.Errorf("%+v", a.Install)
	}
	if _, err := call(t, s, "netboot.cancel", map[string]any{"id": "one"}); err == nil {
		t.Error("cancelled while the disk is being erased")
	}
	// Another installation must not push this one aside
	if _, err := s.readMediumInfo(); err == nil {
		t.Fatal("unexpected medium")
	}

	// An error, and the owner tries again: the disk is asked for anew
	if a := report(t, s, netboot.Report{Step: netboot.StepError, Error: "no internet"}); a.Retry {
		t.Error(a)
	}
	call(t, s, "netboot.retry", map[string]any{"id": "one"})
	if a := report(t, s, netboot.Report{Step: netboot.StepError, Error: "no internet"}); !a.Retry {
		t.Error(a)
	}
	if a := report(t, s, disks); a.Install != nil || job.Chosen || job.Error != "" {
		t.Errorf("%+v %+v", a, job)
	}

	// Somebody else's request with another code is not accepted in its place
	report(t, s, netboot.Report{Step: netboot.StepPair, Code: "000000"})
	requestServer(t, s, freshMAC, "cellar-box")
	code := waiting(t, s)[0].Code
	wrong := "111111"
	if code == wrong {
		wrong = "222222"
	}
	report(t, s, netboot.Report{Step: netboot.StepPair, Code: wrong})
	if job.Paired || len(loadCfg(t, s).Servers) != 0 {
		t.Fatal("paired with the wrong code")
	}
	report(t, s, netboot.Report{Step: netboot.StepPair, Code: code})
	c := loadCfg(t, s)
	if !job.Paired || job.PairErr != "" || len(c.Servers) != 1 || c.Servers[0].Name != "Cellar Box" || c.Servers[0].Shutdown != config.ShutdownAlways || c.Servers[0].Jobs == nil || c.BMCByID(b.ID).Server != c.Servers[0].ID {
		t.Errorf("%+v %+v", job, c.Servers)
	}
	report(t, s, netboot.Report{Step: netboot.StepDone, Hostname: "cellar-box", User: "admin", Password: "pw"})
	if m, err := call(t, s, "netboot.get", nil); err != nil || m["install"].(map[string]any)["password"] != "pw" || m["install"].(map[string]any)["token"] != nil {
		t.Error(m, err)
	}
	if _, err := call(t, s, "netboot.cancel", map[string]any{"id": "one"}); err != nil || s.net.job != nil {
		t.Error(err)
	}
}

// Another computer that read the token must not get in.
func TestOwnCard(t *testing.T) {
	l := []sys.Neighbor{{IP: "192.0.2.5", MAC: "02:00:00:00:00:99"}, {IP: "192.0.2.6", MAC: freshMAC}}
	for peer, want := range map[string]bool{"192.0.2.5": false, "192.0.2.6": true, "192.0.2.7": false, "": false} {
		if ownCard(l, peer, []string{freshMAC}) != want {
			t.Error(peer)
		}
	}
}

func TestHostnameFrom(t *testing.T) {
	for in, want := range map[string]string{"Cellar Box": "cellar-box", "server2": "server2", "--": "", "Büro 1": "buero-1", strings.Repeat("a", 80): strings.Repeat("a", 60)} {
		if got := hostnameFrom(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

// Without an address nobody knows which computer may start, and the home network must stay as it is.
func TestNetInstallNeedsAddress(t *testing.T) {
	s := newDryServer(t, nil)
	os.MkdirAll(s.Path("/usr/share/vanilla-router"), 0o755)
	os.WriteFile(s.Path(mediumInfo), []byte(`{"url":"https://example.org/x.iso","sha256":"`+strings.Repeat("a", 64)+`","size":1}`), 0o644)
	for _, p := range []map[string]any{{}, {"mac": "nonsense"}, {"mac": "ff:ff:ff:ff:ff:ff"}, {"server": "gone"}, {"bmc": "gone"}} {
		if _, err := call(t, s, "netboot.start", p); err == nil {
			t.Errorf("started with %v", p)
		}
	}
	if s.net.job != nil {
		t.Error("an installation is running")
	}
}

// medium puts a small image with the files for the network where the download would have left it.
func putMedium(t *testing.T, s *Server) {
	t.Helper()
	const sector = 2048
	b := make([]byte, 30*sector)
	entry := func(at int, name string, lba, size int, dir bool) int {
		n := 33 + len(name)
		n += n % 2
		b[at] = byte(n)
		binary.LittleEndian.PutUint32(b[at+2:], uint32(lba))
		binary.LittleEndian.PutUint32(b[at+10:], uint32(size))
		if dir {
			b[at+25] = 2
		}
		b[at+32] = byte(len(name))
		copy(b[at+33:], name)
		return at + n
	}
	copy(b[16*sector:], "\x01CD001")
	entry(16*sector+156, "\x00", 18, sector, true)
	entry(entry(18*sector, "BOOT", 19, sector, true), "NETBOOT", 20, sector, true)
	entry(entry(19*sector, "INITRD.;1", 21, 6, false), "VMLINUZ.;1", 22, 6, false)
	entry(entry(entry(20*sector, "BIOS.0;1", 23, 6, false), "GRUBX64.EFI;1", 24, 6, false), "SHIMX64.EFI;1", 25, 6, false)
	for i := 21; i < 26; i++ {
		fmt.Fprintf(writerAt{b, i * sector}, "file%d", i%10)
	}
	sum := sha256.Sum256(b)
	for name, content := range map[string][]byte{MediumFile: b, mediumInfo: fmt.Appendf(nil, `{"url":"http://127.0.0.1:1/x.iso","sha256":"%s","size":%d}`, hex.EncodeToString(sum[:]), len(b))} {
		os.MkdirAll(filepath.Dir(s.Path(name)), 0o755)
		if err := os.WriteFile(s.Path(name), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

type writerAt struct {
	b  []byte
	at int
}

func (w writerAt) Write(p []byte) (int, error) { return copy(w.b[w.at:], p), nil }

// From the button to the restart of the server, with a remote management that has no license for a virtual drive.
func TestNetInstallThroughBMC(t *testing.T) {
	s := newDryServer(t, nil)
	putMedium(t, s)
	b := addBMC(t, s, "")
	var mu sync.Mutex
	var log []string
	offers := `["None","Pxe","Hdd"]`
	web := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != "GET" {
			x, _ := io.ReadAll(r.Body)
			log = append(log, r.Method+" "+r.URL.Path+" "+string(x))
		}
		io.WriteString(w, map[string]string{
			"/redfish/v1/":        `{"RedfishVersion":"1.0.0","Systems":{"@odata.id":"/redfish/v1/Systems"}}`,
			"/redfish/v1/Systems": `{"Members":[{"@odata.id":"/s"}]}`,
			"/s":                  `{"PowerState":"On","HostCorrelation":{"HostMACAddress":["02:00:00:00:00:51","02:00:00:00:00:52"]},"Boot":{"BootSourceOverrideTarget@Redfish.AllowableValues":` + offers + `},"Actions":{"#ComputerSystem.Reset":{"ResetType@Redfish.AllowableValues":["On","ForceRestart"],"target":"/reset"}}}`,
			"/reset":              `{}`,
		}[r.URL.Path])
	}))
	defer web.Close()
	c := loadCfg(t, s)
	sum := sha256.Sum256(web.Certificate().Raw)
	m := *c.BMCByID(b.ID)
	m.Address, m.CertSHA256 = web.Listener.Addr().String(), hex.EncodeToString(sum[:])

	run := func() *NetInstall {
		armed(t, s, "Box", b.ID)
		s.disarm()
		s.net.job.Step = netDownload
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		mu.Lock()
		log = nil
		mu.Unlock()
		if err := s.netRun(ctx, c, "one", &m, nil); err != nil {
			t.Fatal(err)
		}
		return s.net.job
	}
	j := run()
	if j.Step != netWait || j.Note != "" || !slices.Equal(j.MACs, []string{"02:00:00:00:00:51", "02:00:00:00:00:52"}) {
		t.Errorf("%+v", j)
	}
	if len(log) != 2 || !strings.Contains(log[0], `"Pxe"`) || !strings.Contains(log[0], `"Once"`) || !strings.Contains(log[1], "ForceRestart") {
		t.Error(log)
	}
	env, _ := os.ReadFile(s.Path(netbootEnv))
	cfg, _ := os.ReadFile(filepath.Join(s.Path(netbootDir), netboot.ConfigFile))
	kernel, _ := os.ReadFile(filepath.Join(s.Path(netbootDir), "vmlinuz"))
	if !strings.HasPrefix(string(env), "VR_NETBOOT=--enable-tftp=lan0 ") || strings.Count(string(env), "--dhcp-mac=") != 2 || !strings.Contains(string(cfg), "vr.token=secret ") || string(kernel) != "file2\x00" {
		t.Errorf("%s\n%s\n%q", env, cfg, kernel)
	}
	// The remote management cannot choose the network: the server is restarted all the same and the page says what to do
	offers = `["None","Hdd"]`
	if j := run(); j.Note == "" || len(log) != 1 || !strings.Contains(log[0], "ForceRestart") {
		t.Error(j.Note, log)
	}
}
