// SPDX-License-Identifier: AGPL-3.0-or-later

package srvagent

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"

	"vanilla-router/internal/servers"
)

// Reading what programs print. Everything here fails on output it does not understand: "could not be checked" keeps
// the server on (L-17), a silent zero would switch it off.

// parseInhibitors reads logind's list (busctl --json=short … ListInhibitors) and returns the locks that forbid shutting
// down. Mode "delay" only postpones it for seconds, unattended-upgrades always holds one.
func parseInhibitors(out string) ([]servers.Reason, error) {
	var d struct {
		Type string                `json:"type"`
		Data [][][]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		return nil, err
	}
	if d.Type != "a(ssssuu)" || len(d.Data) != 1 {
		return nil, fmt.Errorf("unexpected answer %q", d.Type)
	}
	var rs []servers.Reason
	for _, l := range d.Data[0] {
		var f [4]string // what, who, why, mode
		if len(l) != 6 {
			return nil, fmt.Errorf("unexpected entry with %d fields", len(l))
		}
		for i := range f {
			if err := json.Unmarshal(l[i], &f[i]); err != nil {
				return nil, err
			}
		}
		for w := range strings.SplitSeq(f[0], ":") {
			if w == "shutdown" && strings.HasPrefix(f[3], "block") {
				rs = append(rs, servers.Reason{Kind: servers.ReasonLock, Detail: strings.Trim(f[1]+": "+f[2], ": ")})
			}
		}
	}
	return rs, nil
}

// parseSessions reads `loginctl list-sessions --json=short`. Managers and background jobs are no people.
func parseSessions(out string) ([]servers.Reason, error) {
	if strings.TrimSpace(out) == "" {
		return nil, fmt.Errorf("no answer")
	}
	var list []struct {
		User  string  `json:"user"`
		Class *string `json:"class"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, err
	}
	seen := map[string]int{}
	var names []string
	for _, s := range list {
		if s.Class == nil {
			return nil, fmt.Errorf("session without a class")
		}
		if !strings.HasPrefix(*s.Class, "user") {
			continue
		}
		if seen[s.User]++; seen[s.User] == 1 {
			names = append(names, s.User)
		}
	}
	var rs []servers.Reason
	for _, n := range names {
		rs = append(rs, servers.Reason{Kind: servers.ReasonLogin, Detail: n})
	}
	return rs, nil
}

// parseSMB counts the open files in `smbstatus --json`. Windows keeps a connection and the shown folder open for days,
// so neither connections nor folders count.
func parseSMB(out string, isDir func(string) bool) (int, error) {
	var d struct {
		Version string `json:"version"`
		Files   map[string]struct {
			Service string `json:"service_path"`
			Name    string `json:"filename"`
		} `json:"open_files"`
	}
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		return 0, err
	}
	if d.Version == "" {
		return 0, fmt.Errorf("unexpected answer")
	}
	n := 0
	for _, f := range d.Files {
		if f.Name != "" && !isDir(path.Join(f.Service, f.Name)) {
			n++
		}
	}
	return n, nil
}

var mdBusy = regexp.MustCompile(`(resync|recovery|reshape|check|repair)\s*=\s*[0-9.]+%`)
var mdArray = regexp.MustCompile(`^(md\S*) : (\S+)`)
var mdDisks = regexp.MustCompile(`\[([U_]+)\]`)

// parseMdstat reads /proc/mdstat: the arrays, and those that are being checked or rebuilt.
func parseMdstat(s string) (vols []servers.Volume, busy []servers.Reason) {
	for l := range strings.SplitSeq(s, "\n") {
		if m := mdArray.FindStringSubmatch(l); m != nil {
			vols = append(vols, servers.Volume{Name: m[1], Type: "raid", State: m[2], Bad: m[2] != "active"})
			continue
		}
		if len(vols) == 0 {
			continue
		}
		v := &vols[len(vols)-1]
		if m := mdDisks.FindStringSubmatch(l); m != nil {
			v.State += " " + m[0]
			v.Bad = v.Bad || strings.Contains(m[1], "_")
		}
		if m := mdBusy.FindStringSubmatch(l); m != nil {
			busy = append(busy, servers.Reason{Kind: servers.ReasonDisks, Detail: v.Name + ": " + m[1]})
		}
	}
	return vols, busy
}

// parseZpoolList reads `zpool list -H -p -o name,health,size,free`.
func parseZpoolList(out string) ([]servers.Volume, error) {
	var vols []servers.Volume
	for l := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if l == "" || strings.Contains(l, "no pools available") {
			continue
		}
		f := strings.Split(l, "\t")
		if len(f) != 4 {
			return nil, fmt.Errorf("unexpected line %q", l)
		}
		size, _ := strconv.ParseInt(f[2], 10, 64)
		free, _ := strconv.ParseInt(f[3], 10, 64)
		vols = append(vols, servers.Volume{Name: f[0], Type: "zfs", State: f[1], Bad: f[1] != "ONLINE", Total: size, Free: free})
	}
	return vols, nil
}

// parseZpoolStatus finds pools with a running scrub or resilver. A paused scrub does not need the server.
func parseZpoolStatus(out string) []servers.Reason {
	var rs []servers.Reason
	pool := ""
	for l := range strings.SplitSeq(out, "\n") {
		l = strings.TrimSpace(l)
		if p, ok := strings.CutPrefix(l, "pool: "); ok {
			pool = p
		}
		for _, w := range []string{"scrub", "resilver"} {
			if strings.HasPrefix(l, "scan: "+w+" in progress") {
				rs = append(rs, servers.Reason{Kind: servers.ReasonDisks, Detail: pool + ": " + w})
			}
		}
	}
	return rs
}

// parseUpdates counts what `apt-get -s dist-upgrade` would install, and how much of it closes security holes.
func parseUpdates(out string) (all, security int) {
	for l := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(l, "Inst ") {
			all++
			if strings.Contains(l, "-security") {
				security++
			}
		}
	}
	return all, security
}

// btrfsErrors adds up the counters of `btrfs device stats`.
func btrfsErrors(out string) (n int64) {
	for l := range strings.SplitSeq(out, "\n") {
		if f := strings.Fields(l); len(f) == 2 && strings.HasPrefix(f[0], "[") {
			x, _ := strconv.ParseInt(f[1], 10, 64)
			n += x
		}
	}
	return n
}
