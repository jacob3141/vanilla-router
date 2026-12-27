// SPDX-License-Identifier: AGPL-3.0-or-later

package srvagent

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"vanilla-router/internal/servers"
)

var btrfsScrub = regexp.MustCompile(`(?m)^Status:\s+running`)

type mount struct{ path, fs string }

// mounts lists real file systems, each device once.
func mounts(root string) []mount {
	b, err := os.ReadFile(root + "/proc/self/mounts")
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []mount
	for l := range strings.SplitSeq(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) < 3 || seen[f[0]] || !slices.Contains([]string{"ext4", "ext3", "xfs", "btrfs", "f2fs"}, f[2]) {
			continue
		}
		seen[f[0]] = true
		out = append(out, mount{strings.NewReplacer(`\040`, " ", `\011`, "\t", `\134`, `\`).Replace(f[1]), f[2]})
	}
	return out
}

func space(p string) (total, free int64) {
	var s syscall.Statfs_t
	if syscall.Statfs(p, &s) != nil {
		return 0, 0
	}
	return int64(s.Blocks) * int64(s.Bsize), int64(s.Bavail) * int64(s.Bsize)
}

func readFile(p string) string {
	b, _ := os.ReadFile(p)
	return strings.TrimSpace(string(b))
}

func osName(root string) string {
	for l := range strings.SplitSeq(readFile(root+"/etc/os-release"), "\n") {
		if v, ok := strings.CutPrefix(l, "PRETTY_NAME="); ok {
			return strings.Trim(v, `"`)
		}
	}
	return "Linux"
}

// health reads what needs no rights. Pools come from the helper, updates are counted separately because that takes long.
func health(root string) servers.Health {
	h := servers.Health{OS: osName(root), CPUs: runtime.NumCPU(), Volumes: []servers.Volume{}, Updates: -1}
	h.Hostname, _ = os.Hostname()
	if f := strings.Fields(readFile(root + "/proc/uptime")); len(f) > 0 {
		s, _ := strconv.ParseFloat(f[0], 64)
		h.Uptime = int64(s)
	}
	if f := strings.Fields(readFile(root + "/proc/loadavg")); len(f) > 0 {
		h.Load, _ = strconv.ParseFloat(f[0], 64)
	}
	for l := range strings.SplitSeq(readFile(root+"/proc/meminfo"), "\n") {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		n, _ := strconv.ParseInt(f[1], 10, 64)
		switch f[0] {
		case "MemTotal:":
			h.MemTotal = n * 1024
		case "MemAvailable:":
			h.MemFree = n * 1024
		}
	}
	for _, m := range mounts(root) {
		if m.fs == "btrfs" { // comes with its state from the helper
			continue
		}
		v := servers.Volume{Name: m.path, Type: m.fs}
		v.Total, v.Free = space(root + m.path)
		h.Volumes = append(h.Volumes, v)
	}
	_, err := os.Stat(root + "/run/reboot-required")
	h.Restart = err == nil
	return h
}

// BootID names this start of the computer.
func BootID() string { return readFile("/proc/sys/kernel/random/boot_id") }

// Port finds the network port toward the router. For a bridge or a bond that is its first physical port.
func Port() string {
	for l := range strings.SplitSeq(readFile("/proc/net/route"), "\n") {
		f := strings.Fields(l)
		if len(f) < 2 || f[1] != "00000000" {
			continue
		}
		if physical(f[0]) {
			return f[0]
		}
		lower, _ := filepath.Glob("/sys/class/net/" + f[0] + "/lower_*")
		for _, p := range lower {
			if n := strings.TrimPrefix(filepath.Base(p), "lower_"); physical(n) {
				return n
			}
		}
	}
	return ""
}

func physical(dev string) bool {
	_, err := os.Stat("/sys/class/net/" + dev + "/device")
	return err == nil
}

// OSName is the name of the operating system as people know it.
func OSName() string { return osName("") }

// Dry stands in for the computer in a test: no locks, nobody signed in, no updates.
type Dry struct{}

// Run answers without starting anything.
func (Dry) Run(_ context.Context, name string, _ ...string) (string, error) {
	switch name {
	case "busctl":
		return `{"type":"a(ssssuu)","data":[[]]}`, nil
	case "loginctl":
		return "[]", nil
	}
	return "", nil
}
