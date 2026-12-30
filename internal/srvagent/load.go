// SPDX-License-Identifier: AGPL-3.0-or-later

package srvagent

import (
	"os"
	"strconv"
	"strings"
	"time"

	"vanilla-router/internal/servers"
)

// counters are the totals since the start, as the kernel keeps them.
type counters struct {
	at                    time.Time
	busy, total           int64 // processor time
	rx, tx, read, written int64 // bytes
}

func readCounters(root string, now time.Time) counters {
	c := counters{at: now}
	for l := range strings.SplitSeq(readFile(root+"/proc/stat"), "\n") {
		f := strings.Fields(l)
		if len(f) < 6 || f[0] != "cpu" {
			continue
		}
		for i, x := range f[1:min(len(f), 9)] { // what guests use is already part of the first two
			n, _ := strconv.ParseInt(x, 10, 64)
			c.total += n
			if i != 3 && i != 4 { // idle, waiting for a disk
				c.busy += n
			}
		}
		break
	}
	exists := func(p string) bool { _, err := os.Stat(root + p); return err == nil }
	// Only real ports and disks: bridges, containers and pools would count the same bytes again
	for l := range strings.SplitSeq(readFile(root+"/proc/net/dev"), "\n") {
		dev, rest, ok := strings.Cut(l, ":")
		f := strings.Fields(rest)
		if dev = strings.TrimSpace(dev); !ok || len(f) < 9 || !exists("/sys/class/net/"+dev+"/device") {
			continue
		}
		rx, _ := strconv.ParseInt(f[0], 10, 64)
		tx, _ := strconv.ParseInt(f[8], 10, 64)
		c.rx, c.tx = c.rx+rx, c.tx+tx
	}
	for l := range strings.SplitSeq(readFile(root+"/proc/diskstats"), "\n") {
		f := strings.Fields(l)
		if len(f) < 10 || !exists("/sys/block/"+f[2]+"/device") {
			continue
		}
		r, _ := strconv.ParseInt(f[5], 10, 64)
		w, _ := strconv.ParseInt(f[9], 10, 64)
		c.read, c.written = c.read+r*512, c.written+w*512
	}
	return c
}

// sample is the average between two readings.
func sample(a, b counters, h servers.Health) servers.Sample {
	s := servers.Sample{b.at.Unix()}
	share := func(part, whole int64) int64 {
		if whole <= 0 {
			return 0
		}
		return min(max(part*1000/whole, 0), 1000)
	}
	s[1] = share(b.busy-a.busy, b.total-a.total)
	s[2] = share(h.MemTotal-h.MemFree, h.MemTotal)
	ms := b.at.Sub(a.at).Milliseconds()
	for i, d := range []int64{b.rx - a.rx, b.tx - a.tx, b.read - a.read, b.written - a.written} {
		if ms > 0 && d > 0 { // a port that went away makes the total smaller
			s[3+i] = int64(float64(d) * 1000 / float64(ms))
		}
	}
	return s
}

// loadHistory keeps one sample per minute for a day, in memory. The router gets what it does not have yet.
type loadHistory struct {
	last, minute counters
	list         []servers.Sample
	sent         int64  // time of the last sample the router has
	token        string // names the router's memory, which starts empty after its restart
}

func (l *loadHistory) look(root string, h servers.Health, now time.Time) *servers.Sample {
	c := readCounters(root, now)
	first := l.last.at.IsZero()
	prev := l.last
	l.last = c
	if first {
		l.minute = c
		return nil
	}
	if now.Sub(l.minute.at) >= time.Minute {
		l.list = append(l.list, sample(l.minute, c, h))
		if n := len(l.list) - servers.MaxSamples; n > 0 {
			l.list = append([]servers.Sample{}, l.list[n:]...)
		}
		l.minute = c
	}
	s := sample(prev, c, h)
	return &s
}

// order says whether the router has to get everything again.
func (l *loadHistory) order(token string) bool {
	if token == l.token {
		return false
	}
	l.token, l.sent = token, 0
	return token != ""
}

func (l *loadHistory) unsent() []servers.Sample {
	if l.token == "" { // a router that does not keep them
		return nil
	}
	for i, s := range l.list {
		if s[0] > l.sent {
			return l.list[i:]
		}
	}
	return nil
}
