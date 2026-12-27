// SPDX-License-Identifier: AGPL-3.0-or-later

package srvagent

import (
	"time"

	"vanilla-router/internal/config"
	"vanilla-router/internal/servers"
)

// needTrust is how long "the router needs you" is believed after the router fell silent. A router that restarts in the
// middle of a backup continues it, one that is gone must not keep the server on forever.
const needTrust = time.Hour

// Keeper decides when this server switches off: whoever is last turns off the light (PLAN.md 3.13.2). It has no clock
// and no side effects of its own.
type Keeper struct {
	Boot    string // this start
	Allowed bool   // this server's own setting

	orders  *servers.Orders
	heard   time.Time // last answer of the router
	hold    time.Time // from the router
	idle    time.Time // since when there is no reason, zero = there is one
	lastOff string    // the button press already dealt with
}

// Order takes over what the router said at a moment.
func (k *Keeper) Order(o servers.Orders, now time.Time) {
	k.orders, k.heard = &o, now
	k.hold = time.Time{}
	if o.Hold > 0 {
		k.hold = now.Add(time.Duration(o.Hold) * time.Second)
	}
}

// Heard notes that the router answered without anything new.
func (k *Keeper) Heard(now time.Time) { k.heard = now }

// Forget drops the orders of a router that no longer knows this server.
func (k *Keeper) Forget() { k.orders, k.hold, k.idle = nil, time.Time{}, time.Time{} }

// FromRouter lists the reasons that come from the router.
func (k *Keeper) FromRouter(now time.Time) []servers.Reason {
	if k.orders == nil {
		return nil
	}
	var out []servers.Reason
	if k.orders.Need && now.Sub(k.heard) < needTrust {
		out = append(out, servers.Reason{Kind: servers.ReasonRouter})
	}
	if k.hold.After(now) {
		out = append(out, servers.Reason{Kind: servers.ReasonHold, Detail: k.hold.UTC().Format(time.RFC3339)})
	}
	return out
}

// Stay says why the server stays on although nothing needs it, empty if it may switch off.
func (k *Keeper) Stay() string {
	switch {
	case !k.Allowed:
		return servers.StayForbidden
	case k.orders == nil:
		return servers.StayNoOrders
	case k.orders.Shutdown == config.ShutdownAlways:
		return ""
	case k.orders.Shutdown == config.ShutdownWoken:
		if k.orders.Woken != "" && k.orders.Woken == k.Boot {
			return ""
		}
		return servers.StayManual
	}
	return servers.StayNever // also for values of a newer router
}

func (k *Keeper) grace() time.Duration {
	if k.orders == nil || k.orders.Grace < 1 {
		return 15 * time.Minute
	}
	return time.Duration(k.orders.Grace) * time.Minute
}

// Look enters what was found at a moment and returns the seconds until switching off, -1 = not planned.
func (k *Keeper) Look(reasons []servers.Reason, now time.Time) int64 {
	if len(reasons) > 0 || k.Stay() != "" {
		k.idle = time.Time{}
		return -1
	}
	if k.idle.IsZero() || k.idle.After(now) { // the clock may have been set back
		k.idle = now
	}
	return max(int64((k.grace()-now.Sub(k.idle))/time.Second), 0)
}

// Restart begins the grace period anew, for example after the router objected.
func (k *Keeper) Restart() { k.idle = time.Time{} }

// Button returns the owner's wish to switch off, once per press.
func (k *Keeper) Button() (force, pressed bool) {
	if k.orders == nil || k.orders.Off == nil || k.orders.Off.ID == k.lastOff {
		return false, false
	}
	k.lastOff = k.orders.Off.ID
	return k.orders.Off.Force, true
}
