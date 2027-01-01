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
	Disks    []string // /dev/sda, or two that mirror each other (RAID 1)
	RootGiB  int      // size of the system partition, 0 = the whole disk. The rest stays free
	UEFI     bool     // how the medium was started, the installed system starts the same way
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
	ByID     string // folder with stable disk names, /dev/disk/by-id inside the target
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
func SfdiskScript(rootGiB int, mirror bool) string {
	size, kind := "", disk.TypeRootX64
	if rootGiB > 0 {
		size = fmt.Sprintf("size=%dGiB, ", rootGiB)
	}
	if mirror {
		kind = typeRAID
	}
	return fmt.Sprintf("label: gpt\nsize=1MiB, type=21686148-6449-6E6F-744E-656564454649, name=\"BIOS\"\n"+
		"size=%dMiB, type=%s, name=\"%s\"\n%stype=%s, name=\"root\"\n", disk.ESPSizeMiB, disk.TypeESP, disk.ESPLabel, size, kind)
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
func Packages(uefi, mirror bool) []string {
	p := []string{"ubuntu-minimal", "ubuntu-standard", "ubuntu-server", "linux-generic", "linux-firmware", "intel-microcode", "amd64-microcode",
		"systemd-sysv", "systemd-resolved", "netplan.io", "openssh-server", "unattended-upgrades", "ca-certificates", "sudo"}
	if mirror {
		p = append(p, "mdadm")
	}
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
	if len(p.Disks) < 1 || len(p.Disks) > 2 {
		return errors.New("one or two disks are possible")
	}
	mirror := len(p.Disks) == 2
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
	esp, root := disk.PartPath(p.Disks[0], 2), disk.PartPath(p.Disks[0], 3)
	var roots []string
	for _, d := range p.Disks {
		if err := run(nil, "wipefs", "--all", "--force", d); err != nil {
			return err
		}
		if err := run([]byte(SfdiskScript(p.RootGiB, mirror)), "sfdisk", "--wipe", "always", "--wipe-partitions", "always", d); err != nil {
			return err
		}
		if err := run(nil, "mkfs.vfat", "-F", "32", "-n", disk.ESPLabel, disk.PartPath(d, 2)); err != nil {
			return err
		}
		roots = append(roots, disk.PartPath(d, 3))
	}
	if mirror {
		root = mirrorDev
		in.Run.Run(nil, nil, "modprobe", "raid1")
		if err := run(nil, "mdadm", append([]string{"--create", root, "--run", "--level=1", "--raid-devices=2", "--metadata=1.2", "--homehost=any", "--name=root"}, roots...)...); err != nil {
			return err
		}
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
			in.stopMirror(p)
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
	if mirror { // before the packages, so that the first initramfs already knows the array
		out, err := in.Run.Run([]string{"LC_ALL=C"}, nil, "mdadm", "--detail", "--scan")
		if err != nil {
			return fmt.Errorf("mdadm --detail: %v", err)
		}
		if err := os.MkdirAll(filepath.Join(T, "etc/mdadm"), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(T, "etc/mdadm/mdadm.conf"), append([]byte("HOMEHOST <system>\nMAILADDR root\n"), out...), 0o644); err != nil {
			return err
		}
		// Ubuntu starts with dracut. It leaves RAID out because it cannot see from this chroot that the system needs it
		if err := os.MkdirAll(filepath.Join(T, "etc/dracut.conf.d"), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(T, "etc/dracut.conf.d/90-vr-mirror.conf"), []byte("# The system disk is mirrored (RAID 1)\nadd_dracutmodules+=\" mdraid \"\nadd_drivers+=\" raid1 \"\nmdadmconf=\"yes\"\n"), 0o644); err != nil {
			return err
		}
		// and it only assembles the arrays that are named on the kernel's command line
		id := arrayID.FindSubmatch(out)
		if id == nil {
			return errors.New("mdadm did not name the new array")
		}
		if err := os.MkdirAll(filepath.Join(T, "etc/default/grub.d"), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(T, "etc/default/grub.d/vr-mirror.cfg"), fmt.Appendf(nil, "# The system disk is mirrored (RAID 1)\nGRUB_CMDLINE_LINUX=\"$GRUB_CMDLINE_LINUX rd.md.uuid=%s\"\n", id[1]), 0o644); err != nil {
			return err
		}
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
	if err := chroot("apt-get", append(append([]string{"install"}, apt...), Packages(p.UEFI, mirror)...)...); err != nil {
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
	// remember tells updates of GRUB where it is installed
	remember := func(question string, devs ...string) error {
		dir := in.ByID
		if dir == "" {
			dir = filepath.Join(T, "dev/disk/by-id")
		}
		var names []string
		for _, d := range devs {
			names = append(names, stableName(dir, d))
		}
		return run([]byte(question+" multiselect "+strings.Join(names, ", ")+"\n"), "chroot", T, "debconf-set-selections")
	}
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
		if mirror { // the second disk also starts alone
			second := disk.PartPath(p.Disks[1], 2)
			if err := chroot("mount", second, "/mnt"); err != nil {
				return err
			}
			// Both again: the signed GRUB looks for its settings in EFI/ubuntu, even if it was started from the standard path
			g := []string{"--target=x86_64-efi", "--efi-directory=/mnt", "--uefi-secure-boot", "--no-nvram"}
			err := chroot("grub-install", append(g, "--bootloader-id=ubuntu")...)
			if err == nil {
				err = chroot("grub-install", append(g, "--removable")...)
			}
			if err2 := chroot("umount", "/mnt"); err == nil {
				err = err2
			}
			if err != nil {
				return err
			}
			if err := remember("grub-efi-amd64 grub-efi/install_devices", esp, second); err != nil {
				return err
			}
		}
	} else {
		for _, d := range p.Disks {
			if err := chroot("grub-install", "--target=i386-pc", d); err != nil {
				return err
			}
		}
		// Updates of GRUB have to know the disk, otherwise they stop with a question
		if err := remember("grub-pc grub-pc/install_devices", p.Disks...); err != nil {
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
	in.stopMirror(p)
	return nil
}

// stopMirror writes the state of the array to the disks. An interrupted first synchronisation goes on after the restart.
func (in *Installer) stopMirror(p Plan) {
	if len(p.Disks) == 2 {
		in.Run.Run(nil, nil, "mdadm", "--stop", mirrorDev)
	}
}

var arrayID = regexp.MustCompile(`\bUUID=([0-9a-f:]{35})`)

const (
	mirrorDev = "/dev/md0"
	typeRAID  = "A19D880F-05FC-4D3B-A006-743F0F84911E"
)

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
	espOpts := "umask=0077"
	if len(p.Disks) == 2 { // the server must also start when the first disk is broken
		espOpts += ",nofail,x-systemd.device-timeout=10s"
	}
	hosts := fmt.Sprintf("127.0.0.1\tlocalhost\n127.0.1.1\t%s\n::1\tlocalhost ip6-localhost ip6-loopback\n", p.Hostname)
	for _, f := range []struct {
		rel     string
		mode    os.FileMode
		content string
	}{
		{"etc/fstab", 0o644, fmt.Sprintf("UUID=%s  /          ext4  defaults,noatime  0 1\nUUID=%s  /boot/efi  vfat  %s  0 1\n", rootID, espID, espOpts)},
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
