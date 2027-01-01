// SPDX-License-Identifier: AGPL-3.0-or-later

package netboot

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// image writes an ISO with the folder NETBOOT and one file in it.
func image(t *testing.T, name, content string) string {
	t.Helper()
	b := make([]byte, 21*sector)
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
	// A file with the name of the folder comes first and must not be taken for it
	entry(entry(18*sector, "NETBOOT", 20, 3, false), "NETBOOT", 19, sector, true)
	entry(19*sector, name, 20, len(content), false)
	copy(b[20*sector:], content)
	f := filepath.Join(t.TempDir(), "x.iso")
	if err := os.WriteFile(f, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestISO(t *testing.T) {
	f, err := os.Open(image(t, "BIOS.0;1", "hello"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r, err := isoFile(f, "netboot/bios.0")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(r); string(b) != "hello" {
		t.Errorf("%q", b)
	}
	for _, p := range []string{"netboot/other", "bios.0", "netboot/bios.0/x"} {
		if _, err := isoFile(f, p); err == nil {
			t.Error(p)
		}
	}
	// A damaged image must end with an error, not with a crash
	raw, _ := os.ReadFile(f.Name())
	for i := 16 * sector; i < 20*sector; i += 7 {
		for _, v := range []byte{0xff, 1, 40} {
			old := raw[i]
			raw[i] = v
			if r, err := isoFile(strings.NewReader(string(raw)), "netboot/bios.0"); err == nil {
				io.Copy(io.Discard, io.LimitReader(r, 1<<20))
			}
			raw[i] = old
		}
		if i > 16*sector+200 && i < 18*sector {
			i = 18*sector - 7
		} else if i > 18*sector+100 && i < 19*sector {
			i = 19*sector - 7
		} else if i > 19*sector+100 {
			break
		}
	}
}

func TestReport(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var x Report
		json.NewDecoder(r.Body).Decode(&x)
		json.NewEncoder(w).Encode(Answer{Cancel: r.URL.Path != ReportPath || x.Token != "abc"})
	}))
	defer srv.Close()
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "grub"), 0o755)
	if err := WriteConfig(dir, Params{Router: srv.URL, Pin: Pin(srv.Certificate().Raw), Token: "abc", MACs: []string{"02:00:00:00:00:51", "02:00:00:00:00:52"}}); err != nil {
		t.Fatal(err)
	}
	cfg, _ := os.ReadFile(filepath.Join(dir, ConfigFile))
	_, line, _ := strings.Cut(string(cfg), "linux /vmlinuz ")
	line, _, _ = strings.Cut(line, "\n")
	p := FromCmdline("BOOT_IMAGE=/vmlinuz " + line)
	if p == nil || len(p.MACs) != 2 {
		t.Fatal(string(cfg))
	}
	if a, err := p.Send(context.Background(), p.Client(), Report{Step: StepDisks}); err != nil || a.Cancel {
		t.Error(a, err)
	}
	// Somebody else in the home network answers in the router's place
	p.Pin = strings.Repeat("0", 64)
	if _, err := p.Send(context.Background(), p.Client(), Report{}); err == nil || !strings.Contains(err.Error(), "not the router") {
		t.Error(err)
	}
	for _, s := range []string{"", "quiet", "vr.router=http://192.0.2.1 vr.pin=" + p.Pin + " vr.token=x", "vr.router=https://192.0.2.1 vr.token=x"} {
		if FromCmdline(s) != nil {
			t.Error(s)
		}
	}
}

func TestArguments(t *testing.T) {
	a := DNSmasqArgs("lan0", "/x", []string{"02:00:00:00:00:51"})
	s := strings.Join(a, " ")
	if !strings.Contains(s, "--dhcp-mac=set:vrinstall,02:00:00:00:00:51") || len(strings.Fields(s)) != len(a) {
		t.Error(s)
	}
	for _, x := range a {
		if strings.HasPrefix(x, "--dhcp-boot=") && !strings.Contains(x, "tag:vrinstall") {
			t.Error("everybody gets", x)
		}
	}
}
