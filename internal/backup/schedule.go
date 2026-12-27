// SPDX-License-Identifier: AGPL-3.0-or-later

package backup

import (
	"fmt"
	"slices"
	"sort"
	"time"

	"vanilla-router/internal/config"
)

const maxAttempts = 4 // starts of the same backup after interruptions (restart of the router)

// at returns the scheduled moment on the day that is off days away from now, ok = false if that weekday is not chosen.
func at(s config.BackupServer, now time.Time, off int) (time.Time, bool) {
	var hh, mm int
	if _, err := fmt.Sscanf(s.Time, "%d:%d", &hh, &mm); err != nil {
		return time.Time{}, false
	}
	t := time.Date(now.Year(), now.Month(), now.Day()+off, hh, mm, 0, 0, now.Location())
	return t, len(s.Days) == 0 || slices.Contains(s.Days, int(t.Weekday()))
}

// Next is the next scheduled start after now, zero without a schedule. now must be in the router's time zone.
func Next(s config.BackupServer, now time.Time) time.Time {
	if !s.Schedule {
		return time.Time{}
	}
	for off := 0; off <= 8; off++ {
		if t, ok := at(s, now, off); ok && t.After(now) {
			return t
		}
	}
	return time.Time{}
}

// Due says whether a backup has to start now. A missed start (router off) is made up for as soon as possible, an
// interrupted backup is continued.
func Due(s config.BackupServer, st State, now time.Time) bool {
	if !s.Schedule || s.HostKey == "" {
		return false
	}
	if st.Running { // nobody holds the lock (the caller checked), so it was interrupted
		return st.Attempts < maxAttempts
	}
	for off := 0; off >= -8; off-- {
		if t, ok := at(s, now, off); ok && !t.After(now) {
			return st.LastStart.Before(t) && st.Since.Before(t)
		}
	}
	return false
}

// Expired returns the IDs that the retention rules no longer keep: the newest version of each of the last n days, weeks
// and months stays, and always the newest three, so that several backups on one day do not replace each other. Only periods that have a version count, so a server that was off for long does not lose its history.
func Expired(s config.BackupServer, vs []Version, loc *time.Location) []string {
	vs = slices.Clone(vs)
	sort.Slice(vs, func(i, j int) bool { return vs[i].ID > vs[j].ID })
	keep := map[string]bool{}
	for _, v := range vs[:min(3, len(vs))] {
		keep[v.ID] = true
	}
	period := func(n int, key func(time.Time) string) {
		seen := map[string]bool{}
		for _, v := range vs {
			k := key(v.Created.In(loc))
			if !seen[k] && len(seen) < n {
				seen[k] = true
				keep[v.ID] = true
			}
		}
	}
	period(s.KeepDaily, func(t time.Time) string { return t.Format("2006-01-02") })
	period(s.KeepWeekly, func(t time.Time) string { y, w := t.ISOWeek(); return fmt.Sprintf("%d-%d", y, w) })
	period(s.KeepMonthly, func(t time.Time) string { return t.Format("2006-01") })
	var out []string
	for _, v := range vs {
		if !keep[v.ID] {
			out = append(out, v.ID)
		}
	}
	return out
}
