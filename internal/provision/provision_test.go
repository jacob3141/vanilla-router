// SPDX-License-Identifier: AGPL-3.0-or-later

package provision

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type runner struct {
	log  []string
	gpg  string
	fail string
}

func (r *runner) Run(_ []string, stdin []byte, name string, args ...string) ([]byte, error) {
	l := name + " " + strings.Join(args, " ")
	r.log = append(r.log, l)
	if r.fail != "" && strings.Contains(l, r.fail) {
		return []byte("broken"), errors.New("exit status 1")
	}
	switch name {
	case "gpgv":
		return []byte(r.gpg), nil
	case "blkid":
		return []byte("ID-" + args[len(args)-1]), nil
	}
	return nil, nil
}

func (r *runner) has(s string) bool { return strings.Contains(strings.Join(r.log, "\n"), s) }

func setup(t *testing.T) (*Installer, *runner, Plan) {
	t.Helper()
	dir := t.TempDir()
	deb := filepath.Join(dir, "x.deb")
	os.WriteFile(deb, nil, 0o644)
	os.MkdirAll(filepath.Join(dir, "work"), 0o755)
	sum := sha256.Sum256([]byte("base"))
	r := &runner{gpg: "[GNUPG:] VALIDSIG abc"}
	in := &Installer{Run: r, Disks: filepath.Join(dir, "by-id"), Get: func(_ context.Context, url string, w io.Writer) error {
		s := "base"
		if strings.HasSuffix(url, "SHA256SUMS") {
			s = strings.Repeat("0", 64) + " *ubuntu-base-26.04-base-amd64.tar.gz\n" + hex.EncodeToString(sum[:]) + " *ubuntu-base-26.04.1-base-amd64.tar.gz\n"
		}
		_, err := io.WriteString(w, s)
		return err
	}}
	os.MkdirAll(in.Disks, 0o755)
	os.Symlink("../../sdb", filepath.Join(in.Disks, "ata-other"))
	os.Symlink("../../sda", filepath.Join(in.Disks, "ata-system"))
	return in, r, Plan{Disk: "/dev/sda", Hostname: "server-000051", MAC: "02:00:00:00:00:51", Password: "pw", Deb: deb,
		Target: filepath.Join(dir, "target"), Work: filepath.Join(dir, "work")}
}

func TestInstall(t *testing.T) {
	if _, err := os.Stat("/etc/resolv.conf"); err != nil {
		t.Skip("no resolv.conf")
	}
	for _, uefi := range []bool{false, true} {
		in, r, p := setup(t)
		p.UEFI = uefi
		if err := in.Install(context.Background(), p); err != nil {
			t.Fatal(err)
		}
		if r.has("grub-install --target=i386-pc /dev/sda") == uefi || r.has("--uefi-secure-boot") != uefi || r.has("/dev/sdb") {
			t.Errorf("uefi %v:\n%s", uefi, strings.Join(r.log, "\n"))
		}
		fstab, _ := os.ReadFile(filepath.Join(p.Target, "etc/fstab"))
		if !strings.Contains(string(fstab), "UUID=ID-/dev/sda3  /  ") {
			t.Error(string(fstab))
		}
		// The password must not show up in the arguments of a program
		if r.has("admin:pw") {
			t.Error("password in the arguments")
		}
		if err := in.Close(p); err != nil || r.log[len(r.log)-1] != "umount "+p.Target {
			t.Error(err, r.log[len(r.log)-1])
		}
	}
	if stableName(filepath.Join(t.TempDir()), "/dev/sda") != "/dev/sda" {
		t.Error("without a stable name")
	}
}

// Nothing touches the disk before the signature and the checksum are right.
func TestBadDownload(t *testing.T) {
	for name, change := range map[string]func(*Installer, *runner){
		"no signature":  func(_ *Installer, r *runner) { r.gpg = "[GNUPG:] NO_PUBKEY abc" },
		"bad signature": func(_ *Installer, r *runner) { r.gpg = "[GNUPG:] BADSIG abc\n[GNUPG:] VALIDSIG def" },
		"other content": func(in *Installer, _ *runner) {
			get := in.Get
			in.Get = func(ctx context.Context, url string, w io.Writer) error {
				if strings.HasSuffix(url, ".tar.gz") {
					_, err := io.WriteString(w, "evil")
					return err
				}
				return get(ctx, url, w)
			}
		},
	} {
		in, r, p := setup(t)
		change(in, r)
		if err := in.Install(context.Background(), p); err == nil || r.has("wipefs") || r.has("sfdisk") {
			t.Errorf("%s: %v\n%v", name, err, r.log)
		}
	}
}

func TestFailureUnmounts(t *testing.T) {
	in, r, p := setup(t)
	r.fail = "apt-get update"
	if err := in.Install(context.Background(), p); err == nil || r.log[len(r.log)-1] != "umount "+p.Target {
		t.Error(err, r.log[len(r.log)-1])
	}
}

func TestNames(t *testing.T) {
	if h := Hostname("02:00:00:AB:00:51"); h != "server-ab0051" {
		t.Error(h)
	}
	if a, b := Password(), Password(); len(a) != 16 || a == b || strings.ContainsAny(a+b, "yz01lo-") {
		t.Error(a, b)
	}
	built := time.Unix(1e9, 0)
	for _, x := range []struct {
		now, server time.Duration
		wrong       bool
	}{{0, time.Hour, true}, {time.Hour, time.Hour, false}, {time.Hour, -48 * time.Hour, false}, {1000 * time.Hour, time.Hour, true}} {
		if _, wrong := SetClock(built.Add(x.now), built.Add(x.server), built); wrong != x.wrong {
			t.Errorf("%+v", x)
		}
	}
}
