// SPDX-License-Identifier: AGPL-3.0-or-later

// vr-provision is the assistant on the boot medium for servers (PLAN.md 3.13.5): it installs Ubuntu Server with
// vanilla-server from the internet and connects the server with the router. Like vr-install it needs only the arrow keys and
// Enter, and writes nothing before the disk is confirmed. The medium starts it again whenever it ends.
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"vanilla-router/internal/disk"
	"vanilla-router/internal/install"
	"vanilla-router/internal/netboot"
	"vanilla-router/internal/provision"
	"vanilla-router/internal/tui"
)

// Set by the build (-ldflags -X).
var (
	version = "dev"
	built   = "0" // Unix time
)

const (
	deb    = "/usr/share/vanilla-server.deb"
	target = "/mnt/target"
)

var errAgain = errors.New("again")

func main() {
	if filepath.Base(os.Args[0]) == "chroot" {
		fmt.Fprintln(os.Stderr, "chroot:", chroot(os.Args[1:]))
		os.Exit(127)
	}
	restore := func() {}
	if tui.IsTerminal(0) {
		restore = tui.RawMode(0)
	}
	p := tui.New(os.Stdin, os.Stdout, false)
	cmdline, _ := os.ReadFile("/proc/cmdline")
	rem := newRemote(netboot.FromCmdline(string(cmdline)))
	err := assistant(p, rem)
	if err != nil && !errors.Is(err, errAgain) {
		p.Say("\nSorry, that did not work:\n  %v\n", err)
		if rem != nil {
			rem.failed(p, err)
			restore()
			return
		}
		p.WaitEnter("Press Enter to start over.")
	}
	restore()
}

// chroot replaces the one of busybox, which prefers its own small versions of passwd and others to those of the new system.
// It only returns if something went wrong.
func chroot(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: chroot <folder> <program> [arguments]")
	}
	if err := syscall.Chroot(args[0]); err != nil {
		return err
	}
	if err := os.Chdir("/"); err != nil {
		return err
	}
	prog, err := exec.LookPath(args[1])
	if err != nil {
		return err
	}
	return syscall.Exec(prog, args[1:], os.Environ())
}

func assistant(p *tui.Prompt, rem *remote) error {
	ctx := context.Background()
	run := install.ExecRunner{}
	p.Clear()
	p.Banner("vanilla-server "+version, "Set up a server")
	p.Say("This computer is about to become a server for your vanilla-router.")
	p.Say("Ubuntu Server %s is downloaded from the internet. You only choose the disk.", provision.Release)
	if rem != nil {
		p.Say("It was started by your router. Continue there, on the page \"Servers\".")
	}

	p.Heading("Network")
	stop := p.StartSpinner("Looking for a connection")
	port, err := connect(run, rem.cards())
	if err == nil {
		err = checkClock(ctx)
	}
	stop()
	if err != nil {
		return fmt.Errorf("%w.\n  Please connect this computer to your home network with a cable. Nothing was changed", err)
	}
	p.Say("Connected through %s.", port.Name)

	p.Heading("Hard disk")
	mac, hostname := port.HardwareAddr.String(), ""
	var disks []string
	root := 0
	if rem != nil {
		rem.base = netboot.Report{MAC: mac, Address: port.Addr}
		c, err := rem.choose(p, run)
		if err != nil {
			return err
		}
		disks, root, hostname = c.Disks, c.RootGiB, c.Hostname
	} else if disks, err = chooseDisks(p, run); err != nil {
		return err
	}
	if hostname == "" {
		hostname = provision.Hostname(mac)
	}

	p.Heading("Installation")
	p.Say("About 1.5 GB are downloaded. That takes between five minutes and an hour, depending on your connection.")
	_, err = os.Stat("/sys/firmware/efi")
	plan := provision.Plan{Disks: disks, RootGiB: root, UEFI: err == nil, Hostname: hostname, MAC: mac, Password: provision.Password(), Deb: deb, Target: "/mnt/target"}
	syscall.Sethostname([]byte(plan.Hostname))
	spin := func() {}
	in := &provision.Installer{Run: run, Get: provision.Get, Progress: func(n, total int, s string) {
		spin()
		p.Say("  [%d/%d] %s …", n, total, s)
		rem.say(netboot.Report{Step: netboot.StepInstall, N: n, Total: total, Text: s})
		spin = p.StartSpinner("Please wait")
	}}
	start := time.Now()
	err = in.Install(ctx, plan)
	spin()
	if err != nil {
		return fmt.Errorf("%w\n\nThe installation is incomplete, this computer will not start from its disk yet", err)
	}
	p.Say("Done after %s.", time.Since(start).Round(time.Second))

	p.Heading("Connect with the router")
	paired := pair(p, rem)
	if err := in.Close(plan); err != nil {
		return err
	}

	p.Heading("All done")
	p.Say("  Name:      %s", plan.Hostname)
	p.Say("  Address:   %s", port.Addr)
	p.Say("  User:      %s", provision.User)
	p.Say("  Password:  %s\n", plan.Password)
	p.Say("Write the password down, it is shown only here. Change it later with: passwd")
	if !paired {
		p.Say("The server is not connected with your router yet. Sign in and run: sudo vr-server pair")
	}
	if rem != nil {
		rem.done(p, netboot.Report{Step: netboot.StepDone, Hostname: plan.Hostname, User: provision.User, Password: plan.Password})
		p.Say("\nRestarting …")
	} else {
		p.WaitEnter("\nRemove the boot medium and press Enter to restart.")
	}
	syscall.Sync()
	return syscall.Reboot(syscall.LINUX_REBOOT_CMD_RESTART)
}

// port is a network port with an address.
type port struct {
	net.Interface
	Addr string
}

// connect asks for an address on every port with a cable and takes the first that gets one.
// only: the cards the router listens to, if it started this computer.
func connect(run install.Runner, only []string) (port, error) {
	ifs, err := physical()
	if err != nil {
		return port{}, err
	}
	known := slices.DeleteFunc(slices.Clone(ifs), func(i net.Interface) bool { return !slices.Contains(only, i.HardwareAddr.String()) })
	if len(known) > 0 {
		ifs = known
	}
	if len(ifs) == 0 {
		return port{}, errors.New("no network port found")
	}
	for _, i := range ifs {
		run.Run(nil, nil, "ip", "link", "set", i.Name, "up")
	}
	tried := map[string]bool{}
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(time.Second) { // a link takes a few seconds
		for _, i := range ifs {
			b, _ := os.ReadFile("/sys/class/net/" + i.Name + "/carrier")
			if tried[i.Name] || strings.TrimSpace(string(b)) != "1" {
				continue
			}
			tried[i.Name] = true
			if _, err := run.Run(nil, nil, "udhcpc", "-i", i.Name, "-n", "-q", "-t", "8", "-T", "2", "-s", "/etc/udhcpc.sh"); err != nil {
				continue
			}
			addrs, _ := i.Addrs()
			for _, a := range addrs {
				if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
					return port{i, n.IP.String()}, nil
				}
			}
		}
		if len(tried) == len(ifs) {
			break
		}
	}
	if len(tried) == 0 {
		return port{}, errors.New("no network cable is plugged in")
	}
	return port{}, errors.New("no address received from the router")
}

// physical lists network cards. A card without a device in sysfs is virtual.
func physical() ([]net.Interface, error) {
	all, err := net.Interfaces()
	var out []net.Interface
	for _, i := range all {
		if _, err := os.Stat("/sys/class/net/" + i.Name + "/device"); err == nil && len(i.HardwareAddr) == 6 {
			out = append(out, i)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, err
}

// checkClock also shows whether the internet is there. It uses plain HTTP: with a wrong clock HTTPS does not work.
func checkClock(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "HEAD", "http://archive.ubuntu.com/ubuntu/", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return errors.New("there is no connection to the internet")
	}
	res.Body.Close()
	server, err := http.ParseTime(res.Header.Get("Date"))
	if err != nil {
		return nil
	}
	b, _ := strconv.ParseInt(built, 10, 64)
	if t, wrong := provision.SetClock(time.Now(), server, time.Unix(b, 0)); wrong {
		tv := syscall.NsecToTimeval(t.UnixNano())
		return syscall.Settimeofday(&tv)
	}
	return nil
}

// candidates lists the disks for the system with what is on them.
func candidates(run install.Runner) ([]disk.Disk, map[string]string, error) {
	all, err := disk.List("/sys", mediumDisk(run))
	if err != nil {
		return nil, nil, err
	}
	ds := disk.Candidates(all)
	if len(ds) == 0 {
		return nil, nil, errors.New("There is no disk with at least 16 GB (the boot medium itself does not count)")
	}
	// The large disks of a server are usually those with the data: offer empty ones first, then small ones
	content := map[string]string{}
	for _, d := range ds {
		content[d.Name] = provision.Content(run, "/sys", d.Name)
	}
	sort.SliceStable(ds, func(a, b int) bool {
		if ea, eb := content[ds[a].Name] == "", content[ds[b].Name] == ""; ea != eb {
			return ea
		}
		return ds[a].SizeBytes < ds[b].SizeBytes
	})
	return ds, content, nil
}

func chooseDisks(p *tui.Prompt, run install.Runner) ([]string, error) {
	ds, content, err := candidates(run)
	if err != nil {
		return nil, err
	}
	label := func(d disk.Disk) string {
		c := content[d.Name]
		if c == "" {
			c = "empty"
		}
		return fmt.Sprintf("%s: %s, %s", d.Name, d.Label(), c)
	}
	p.Say("Which disk should Ubuntu Server go on? All other disks stay as they are.")
	labels := []string{"None, cancel"}
	for _, d := range ds {
		labels = append(labels, label(d))
	}
	i, err := p.Menu(labels, 0)
	if err != nil {
		return nil, err
	}
	if i == 0 {
		return nil, cancelled(p)
	}
	chosen := []disk.Disk{ds[i-1]}
	rest := append(append([]disk.Disk{}, ds[:i-1]...), ds[i:]...)
	if len(rest) > 0 {
		p.Say("Should a second disk mirror it (RAID 1)? Then the server keeps running when one of them breaks.")
		labels = []string{"No, only one disk"}
		for _, d := range rest {
			labels = append(labels, label(d))
		}
		if i, err = p.Menu(labels, 0); err != nil {
			return nil, err
		}
		if i > 0 {
			chosen = append(chosen, rest[i-1])
		}
	}
	var names, paths []string
	for _, d := range chosen {
		names, paths = append(names, "    "+label(d)), append(paths, d.Path)
	}
	p.Say("WARNING: All data on this will be erased:\n\n%s\n", strings.Join(names, "\n"))
	if i, err = p.Menu([]string{"No, cancel", "Yes, erase everything and install"}, 0); err != nil {
		return nil, err
	}
	if i == 0 {
		return nil, cancelled(p)
	}
	return paths, nil
}

func cancelled(p *tui.Prompt) error {
	p.Say("\nCancelled. Nothing was changed.")
	i, err := p.Menu([]string{"Start over", "Turn the computer off"}, 0)
	if err != nil {
		return err
	}
	if i == 1 {
		syscall.Sync()
		return syscall.Reboot(syscall.LINUX_REBOOT_CMD_POWER_OFF)
	}
	return errAgain
}

// mediumDisk finds the stick by its label. The system runs from memory, so there is no mount to follow.
func mediumDisk(run install.Runner) string {
	ds, _ := disk.List("/sys", "")
	for _, d := range ds {
		if out, _ := run.Run(nil, nil, "blkid", "-p", "-s", "LABEL", "-o", "value", d.Path); strings.TrimSpace(string(out)) == "VANILLA_SERVER" {
			return d.Name
		}
	}
	return ""
}

// pair runs `vr-server pair` in the new system and shows its code. Connecting later is always possible.
func pair(p *tui.Prompt, rem *remote) bool {
	cmd := exec.Command("chroot", target, "vr-server", "pair")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return false
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		p.Say("Not possible right now: %v", err)
		return false
	}
	lines := make(chan string)
	go func() {
		for sc := bufio.NewScanner(out); sc.Scan(); {
			lines <- sc.Text()
		}
		close(lines)
	}()
	first, ok := <-lines
	if !ok || !strings.Contains(first, "Code: ") {
		cmd.Wait()
		p.Say("No vanilla-router with support for servers answered (%s).", strings.TrimPrefix(first, "vr-server: "))
		return false
	}
	p.Say("%s\n", first)
	if rem != nil {
		_, code, _ := strings.Cut(first, "Code: ")
		rem.say(netboot.Report{Step: netboot.StepPair, Code: strings.TrimSpace(code)})
	}
	choice, cancel := p.MenuAsync([]string{"Connect later"}, 0)
	confirmed, incomplete := false, false
	for {
		select {
		case <-choice:
			cmd.Process.Kill()
			for range lines {
			}
			cmd.Wait()
			return false
		case l, open := <-lines:
			if open {
				if !confirmed { // from here on it prepares the tasks chosen on the router, which can install packages
					confirmed, choice = true, nil
					cancel()
					p.Say("Connected. Preparing the server for its tasks …")
				}
				incomplete = incomplete || strings.HasPrefix(l, "Connected, but not completely set up")
				continue
			}
			cancel()
			cmd.Wait()
			// The key of the router is the proof, not the exit code: there is no running system to restart the service in
			if _, err := os.Stat(filepath.Join(target, "var/lib/vanilla-server/router.pub")); err != nil {
				p.Say("The router refused, or the request has expired.")
				return false
			}
			if incomplete {
				p.Say("The server is not ready for its tasks yet. Sign in after the restart and run: sudo vr-server setup")
			}
			p.Say("Connected with the router.")
			return true
		}
	}
}
