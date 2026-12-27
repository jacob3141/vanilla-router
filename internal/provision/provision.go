// SPDX-License-Identifier: AGPL-3.0-or-later

// Package provision installs Ubuntu Server with vanilla-server on an empty computer (PLAN.md 3.13.5). It runs on the
// small boot medium (image/server). The medium itself contains no Ubuntu: the base system is downloaded, checked against
// Ubuntu's signature and completed with apt inside the new system.
package provision

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"vanilla-router/internal/config"
	"vanilla-router/internal/disk"
	"vanilla-router/internal/install"
)

// Release is the Ubuntu release that gets installed, BaseURL where its base system is.
const (
	Release = "26.04"
	BaseURL = "https://cdimage.ubuntu.com/ubuntu-base/releases/" + Release + "/release/"
	Keyring = "/usr/share/keyrings/ubuntu-archive-keyring.gpg"
	User    = "admin"
)

// Steps are the names of the steps for the progress display.
var Steps = []string{
	"Download the base system and check its signature",
	"Prepare the disk",
	"Unpack the base system",
	"Download and install Ubuntu Server",
	"Install the boot loader",
	"Finish",
}

// Plan is what gets installed.
type Plan struct {
	Disk     string // /dev/sda
	UEFI     bool   // how the medium was started, the installed system starts the same way
	Hostname string
	MAC      string // network port with the connection, it also gets the wake packet
	Password string
	Deb      string // package vanilla-server on the medium
	Target   string
	Work     string // folder for downloads
}

// Installer runs a plan.
type Installer struct {
	Run      install.Runner
	Get      func(ctx context.Context, url string, w io.Writer) error
	Progress func(n, total int, step string)
	BaseURL  string
	Disks    string // folder with stable disk names, /dev/disk/by-id inside the target
}

// Get downloads over HTTPS.
func Get(ctx context.Context, url string, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, res.Status)
	}
	_, err = io.Copy(w, res.Body)
	return err
}

// Password creates the first password. It only has characters that are in the same place on a German and an English
// keyboard, because the new system starts with the English layout.
func Password() string {
	const alphabet = "abcdefghjkmnpqrstuvwx23456789" // 29 characters
	out := make([]byte, 0, 16)
	for b := make([]byte, 1); len(out) < 16; {
		rand.Read(b)
		if b[0] < 232 { // 8 * 29, so that every character is equally likely
			out = append(out, alphabet[int(b[0])%len(alphabet)])
		}
	}
	return string(out)
}

// Hostname makes a name from the network card, so that several servers do not get the same one.
func Hostname(mac string) string {
	s := strings.ReplaceAll(strings.ToLower(mac), ":", "")
	if len(s) != 12 {
		return "server"
	}
	return "server-" + s[6:]
}

var baseName = regexp.MustCompile(`^([0-9a-f]{64}) [ *](ubuntu-base-` + regexp.QuoteMeta(Release) + `(?:\.(\d+))?-base-amd64\.tar\.gz)$`)

// pickBase returns checksum and name of the newest base system in SHA256SUMS.
func pickBase(sums string) (sum, name string, err error) {
	best := -1
	for _, l := range strings.Split(sums, "\n") {
		m := baseName.FindStringSubmatch(strings.TrimSpace(l))
		if m == nil {
			continue
		}
		if n, _ := strconv.Atoi(m[3]); n > best {
			best, sum, name = n, m[1], m[2]
		}
	}
	if best < 0 {
		return "", "", errors.New("no base system in the signed list")
	}
	return sum, name, nil
}

func (in *Installer) save(ctx context.Context, url, file string) (sum string, err error) {
	f, err := os.Create(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if err := in.Get(ctx, url, io.MultiWriter(f, h)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), f.Close()
}

// fetchBase downloads the base system. Only what Ubuntu signed is ever unpacked.
func (in *Installer) fetchBase(ctx context.Context, dir string) (string, error) {
	base := in.BaseURL
	if base == "" {
		base = BaseURL
	}
	sums, sig := filepath.Join(dir, "SHA256SUMS"), filepath.Join(dir, "SHA256SUMS.gpg")
	if _, err := in.save(ctx, base+"SHA256SUMS", sums); err != nil {
		return "", err
	}
	if _, err := in.save(ctx, base+"SHA256SUMS.gpg", sig); err != nil {
		return "", err
	}
	// gpgv also fails if a second signature is by an unknown key. One valid signature by a key of the keyring is enough.
	out, _ := in.Run.Run([]string{"LC_ALL=C"}, nil, "gpgv", "--status-fd", "1", "--keyring", Keyring, sig, sums)
	if !strings.Contains(string(out), "[GNUPG:] VALIDSIG ") || strings.Contains(string(out), "[GNUPG:] BADSIG ") {
		return "", fmt.Errorf("the signature of the Ubuntu base system is not valid:\n%s", strings.TrimSpace(string(out)))
	}
	b, err := os.ReadFile(sums)
	if err != nil {
		return "", err
	}
	want, name, err := pickBase(string(b))
	if err != nil {
		return "", err
	}
	file := filepath.Join(dir, "base.tar.gz")
	got, err := in.save(ctx, base+name, file)
	if err != nil {
		return "", err
	}
	if got != want {
		os.Remove(file)
		return "", errors.New("the downloaded base system does not match its checksum")
	}
	return file, nil
}

// SfdiskScript has room for both ways of starting, so that the disk also starts after a change in the firmware setup
// once the other boot loader is installed.
func SfdiskScript() string {
	return fmt.Sprintf("label: gpt\nsize=1MiB, type=21686148-6449-6E6F-744E-656564454649, name=\"BIOS\"\n"+
		"size=%dMiB, type=%s, name=\"%s\"\ntype=%s, name=\"root\"\n", disk.ESPSizeMiB, disk.TypeESP, disk.ESPLabel, disk.TypeRootX64)
}

// Netplan sets up all ports by DHCP. Only the port in use delays the start, and it reacts to the wake packet.
func Netplan(mac string) string {
	return fmt.Sprintf(`# Written by vanilla-server during installation
network:
  version: 2
  ethernets:
    uplink:
      match: {macaddress: "%s"}
      dhcp4: true
      dhcp-identifier: mac
      wakeonlan: true
    others:
      match: {name: "e*"}
      dhcp4: true
      dhcp-identifier: mac
      optional: true
`, mac)
}

// Packages of the new system beyond the base system.
func Packages(uefi bool) []string {
	p := []string{"ubuntu-minimal", "ubuntu-standard", "ubuntu-server", "linux-generic", "linux-firmware", "intel-microcode", "amd64-microcode",
		"systemd-sysv", "systemd-resolved", "netplan.io", "openssh-server", "unattended-upgrades", "ca-certificates", "sudo"}
	if uefi {
		return append(p, "grub-efi-amd64", "grub-efi-amd64-signed", "shim-signed")
	}
	return append(p, "grub-pc")
}

// Install erases the disk and installs. Everything that can fail without touching the disk comes first.
func (in *Installer) Install(ctx context.Context, p Plan) (err error) {
	if p.Target == "" {
		p.Target = "/mnt/target"
	}
	if p.Work == "" {
		p.Work = "/tmp"
	}
	T := p.Target
	run := func(stdin []byte, name string, args ...string) error {
		out, err := in.Run.Run([]string{"LC_ALL=C.UTF-8", "DEBIAN_FRONTEND=noninteractive", "DEBCONF_NONINTERACTIVE_SEEN=true"}, stdin, name, args...)
		if err != nil {
			s := strings.TrimSpace(string(out))
			if l := strings.Split(s, "\n"); len(l) > 12 { // apt says a lot before it says what is wrong
				s = strings.Join(l[len(l)-12:], "\n")
			}
			return fmt.Errorf("%s %s: %v\n%s", name, strings.Join(args, " "), err, s)
		}
		return nil
	}
	chroot := func(name string, args ...string) error {
		return run(nil, "chroot", append([]string{T, name}, args...)...)
	}
	step := 0
	next := func() {
		step++
		if in.Progress != nil {
			in.Progress(step, len(Steps), Steps[step-1])
		}
	}

	next() // Download
	if _, err := os.Stat(p.Deb); err != nil {
		return err
	}
	base, err := in.fetchBase(ctx, p.Work)
	if err != nil {
		return err
	}

	next() // Disk
	esp, root := disk.PartPath(p.Disk, 2), disk.PartPath(p.Disk, 3)
	if err := run(nil, "wipefs", "--all", "--force", p.Disk); err != nil {
		return err
	}
	if err := run([]byte(SfdiskScript()), "sfdisk", "--wipe", "always", "--wipe-partitions", "always", p.Disk); err != nil {
		return err
	}
	if err := run(nil, "mkfs.vfat", "-F", "32", "-n", disk.ESPLabel, esp); err != nil {
		return err
	}
	if err := run(nil, "mkfs.ext4", "-F", "-q", "-L", "root", root); err != nil {
		return err
	}
	if err := os.MkdirAll(T, 0o755); err != nil {
		return err
	}
	if err := run(nil, "mount", root, T); err != nil {
		return err
	}
	mounted := true
	// What the kernel provides below the target may stay busy, that says nothing about the installation. The target
	// itself is unmounted strictly at the end: only then is everything on the disk.
	defer func() {
		if mounted {
			in.detach(T)
			in.Run.Run(nil, nil, "umount", filepath.Join(T, "boot/efi"))
			in.Run.Run(nil, nil, "umount", T)
		}
	}()

	next() // Base system
	if err := run(nil, "tar", "-xzpf", base, "--numeric-owner", "-C", T); err != nil {
		return err
	}
	os.Remove(base)
	uuid := func(dev string) (string, error) {
		out, err := in.Run.Run([]string{"LC_ALL=C"}, nil, "blkid", "-p", "-s", "UUID", "-o", "value", dev)
		u := strings.TrimSpace(string(out))
		if err != nil || u == "" {
			return "", fmt.Errorf("UUID of %s not readable: %v", dev, err)
		}
		return u, nil
	}
	rootID, err := uuid(root)
	if err != nil {
		return err
	}
	espID, err := uuid(esp)
	if err != nil {
		return err
	}
	if err := writeFiles(T, p, rootID, espID); err != nil {
		return err
	}
	if err := run(nil, "mount", "-o", "umask=0077", esp, filepath.Join(T, "boot/efi")); err != nil {
		return err
	}
	for _, m := range [][]string{{"-t", "proc", "proc"}, {"-t", "sysfs", "sys"}, {"-t", "devtmpfs", "dev"}, {"-t", "tmpfs", "run"}} {
		if err := run(nil, "mount", m[0], m[1], m[2], filepath.Join(T, m[2][:min(len(m[2]), 4)])); err != nil {
			return err
		}
	}
	if p.UEFI {
		if err := run(nil, "mount", "-t", "efivarfs", "efivarfs", filepath.Join(T, "sys/firmware/efi/efivars")); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Join(T, "dev/pts"), 0o755); err != nil {
		return err
	}
	if err := run(nil, "mount", "-t", "devpts", "devpts", filepath.Join(T, "dev/pts")); err != nil {
		return err
	}

	next() // Ubuntu Server
	apt := []string{"-y", "-o", "Acquire::Retries=3", "-o", "Dpkg::Options::=--force-confold", "--no-install-recommends"}
	if err := chroot("apt-get", "update"); err != nil {
		return err
	}
	if err := chroot("apt-get", append([]string{"dist-upgrade"}, apt...)...); err != nil {
		return err
	}
	if err := chroot("apt-get", append(append([]string{"install"}, apt...), Packages(p.UEFI)...)...); err != nil {
		return err
	}
	const deb = "/var/cache/vanilla-server.deb"
	if err := run(nil, "cp", p.Deb, filepath.Join(T, deb)); err != nil {
		return err
	}
	if err := chroot("apt-get", append(append([]string{"install"}, apt...), deb)...); err != nil {
		return err
	}
	os.Remove(filepath.Join(T, deb))
	if err := chroot("apt-get", "clean"); err != nil {
		return err
	}

	next() // Boot loader
	// udev of the new system creates /dev/disk, which GRUB needs for names that do not change
	if err := chroot("/usr/lib/systemd/systemd-udevd", "--daemon"); err != nil {
		return err
	}
	if err := chroot("env", udevEnv, "udevadm", "trigger", "--action=add", "--subsystem-match=block"); err != nil {
		return err
	}
	if err := chroot("env", udevEnv, "udevadm", "settle", "--timeout=30"); err != nil {
		return err
	}
	if p.UEFI {
		g := []string{"--target=x86_64-efi", "--efi-directory=/boot/efi", "--uefi-secure-boot"}
		if err := chroot("grub-install", append(g, "--bootloader-id=ubuntu")...); err != nil {
			return err
		}
		// Also under the standard path: some firmware forgets its entries
		if err := chroot("grub-install", append(g, "--removable", "--no-nvram")...); err != nil {
			return err
		}
	} else {
		if err := chroot("grub-install", "--target=i386-pc", p.Disk); err != nil {
			return err
		}
		// Updates of GRUB have to know the disk, otherwise they stop with a question
		dir := in.Disks
		if dir == "" {
			dir = filepath.Join(T, "dev/disk/by-id")
		}
		sel := fmt.Sprintf("grub-pc grub-pc/install_devices multiselect %s\n", stableName(dir, p.Disk))
		if err := run([]byte(sel), "chroot", T, "debconf-set-selections"); err != nil {
			return err
		}
	}
	if err := chroot("update-grub"); err != nil {
		return err
	}

	next() // Finish
	if err := chroot("useradd", "--create-home", "--shell", "/bin/bash", "--groups", "sudo,adm", User); err != nil {
		return err
	}
	if err := run([]byte(User+":"+p.Password+"\n"), "chroot", T, "chpasswd"); err != nil {
		return err
	}
	if err := chroot("passwd", "--lock", "root"); err != nil {
		return err
	}
	if err := chroot("systemctl", "enable", "systemd-networkd.service", "systemd-resolved.service", "ssh.socket"); err != nil {
		return err
	}
	mounted = false // from here on Close unmounts, pairing still needs the new system
	return nil
}

// Close unmounts the new system. Only without an error is everything on the disk.
func (in *Installer) Close(p Plan) error {
	T := p.Target
	if T == "" {
		T = "/mnt/target"
	}
	resolv := filepath.Join(T, "etc/resolv.conf")
	os.Remove(resolv)
	if err := os.Symlink("../run/systemd/resolve/stub-resolv.conf", resolv); err != nil {
		return err
	}
	in.detach(T)
	in.Run.Run(nil, nil, "sync")
	for _, d := range []string{"boot/efi", ""} {
		if out, err := in.Run.Run(nil, nil, "umount", filepath.Join(T, d)); err != nil {
			return fmt.Errorf("umount %s: %v\n%s", filepath.Join(T, d), err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// udevEnv: otherwise udevadm does nothing in a chroot and still reports success.
const udevEnv = "SYSTEMD_IGNORE_CHROOT=1"

// detach ends what still runs in the new system and unmounts what the kernel provides there.
func (in *Installer) detach(T string) {
	in.Run.Run(nil, nil, "chroot", T, "env", udevEnv, "udevadm", "control", "--exit")
	roots, _ := filepath.Glob("/proc/[0-9]*/root")
	for _, r := range roots { // for example an agent that a package started
		if to, err := os.Readlink(r); err == nil && to == T {
			if pid, _ := strconv.Atoi(filepath.Base(filepath.Dir(r))); pid > 1 {
				syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	}
	for _, d := range []string{"proc", "sys", "dev", "run"} {
		in.Run.Run(nil, nil, "umount", "-l", filepath.Join(T, d))
	}
}

// stableName finds the name of a disk that stays the same when disks are added.
func stableName(dir, dev string) string {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents { // sorted, the first is as good as any
		if to, err := os.Readlink(filepath.Join(dir, e.Name())); err == nil && filepath.Base(to) == filepath.Base(dev) {
			return "/dev/disk/by-id/" + e.Name()
		}
	}
	return dev
}

func writeFiles(T string, p Plan, rootID, espID string) error {
	hosts := fmt.Sprintf("127.0.0.1\tlocalhost\n127.0.1.1\t%s\n::1\tlocalhost ip6-localhost ip6-loopback\n", p.Hostname)
	for _, f := range []struct {
		rel     string
		mode    os.FileMode
		content string
	}{
		{"etc/fstab", 0o644, fmt.Sprintf("UUID=%s  /          ext4  defaults,noatime  0 1\nUUID=%s  /boot/efi  vfat  umask=0077        0 1\n", rootID, espID)},
		{"etc/hostname", 0o644, p.Hostname + "\n"},
		{"etc/hosts", 0o644, hosts},
		{"etc/machine-id", 0o444, ""}, // created at the first start
		{"etc/netplan/50-vanilla-server.yaml", 0o600, Netplan(p.MAC)},
		{"etc/cloud/cloud-init.disabled", 0o644, ""}, // this is no cloud, and it would write a network configuration of its own
	} {
		file := filepath.Join(T, f.rel)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		if err := config.WriteFileAtomic(file, []byte(f.content), f.mode); err != nil {
			return err
		}
	}
	// Name resolution while installing. Close replaces it by systemd-resolved
	resolv := filepath.Join(T, "etc/resolv.conf")
	b, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return err
	}
	os.Remove(resolv)
	if err := os.WriteFile(resolv, b, 0o644); err != nil {
		return err
	}
	return os.MkdirAll(filepath.Join(T, "boot/efi"), 0o755)
}

// Content says what is on a disk, so that nobody erases the wrong one. Empty means nothing was found.
func Content(r install.Runner, sysRoot, name string) string {
	devs := []string{"/dev/" + name}
	ents, _ := os.ReadDir(filepath.Join(sysRoot, "block", name))
	for _, e := range ents {
		if _, err := os.Stat(filepath.Join(sysRoot, "block", name, e.Name(), "partition")); err == nil {
			devs = append(devs, "/dev/"+e.Name())
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, d := range devs {
		b, _ := r.Run([]string{"LC_ALL=C"}, nil, "blkid", "-p", "-o", "export", d)
		v := map[string]string{}
		for _, l := range strings.Split(string(b), "\n") {
			if k, val, ok := strings.Cut(l, "="); ok {
				v[k] = val
			}
		}
		s := kinds[v["TYPE"]]
		if s == "" {
			s = v["TYPE"]
		}
		if s == "" {
			continue
		}
		if l := v["LABEL"]; l != "" {
			s += " \"" + l + "\""
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if len(out) == 0 && len(devs) > 1 {
		return fmt.Sprintf("%d partitions", len(devs)-1)
	}
	return strings.Join(out, ", ")
}

var kinds = map[string]string{
	"zfs_member": "ZFS pool", "linux_raid_member": "RAID", "LVM2_member": "LVM", "crypto_LUKS": "encrypted data", "ntfs": "Windows data", "vfat": "FAT",
}

// SetClock corrects a clock that is clearly wrong (empty battery). Otherwise no certificate and no signature is valid.
// built is when the medium was made, nothing earlier is believed.
func SetClock(now, server, built time.Time) (time.Time, bool) {
	d := now.Sub(server)
	return server, server.After(built.Add(-24*time.Hour)) && (d > 10*time.Minute || d < -10*time.Minute)
}
