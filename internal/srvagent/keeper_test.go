// SPDX-License-Identifier: AGPL-3.0-or-later

package srvagent

import (
	"testing"
	"time"

	"vanilla-router/internal/config"
	"vanilla-router/internal/servers"
)

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func woken() servers.Orders {
	return servers.Orders{Revision: "1", Shutdown: config.ShutdownWoken, Grace: 15, Woken: "b"}
}

func TestStay(t *testing.T) {
	for name, tc := range map[string]struct {
		k    Keeper
		o    *servers.Orders
		want string
	}{
		"woken by the router":  {Keeper{Boot: "b", Allowed: true}, &servers.Orders{Shutdown: "woken", Woken: "b"}, ""},
		"by hand":              {Keeper{Boot: "b", Allowed: true}, &servers.Orders{Shutdown: "woken"}, servers.StayManual},
		"an earlier start":     {Keeper{Boot: "b", Allowed: true}, &servers.Orders{Shutdown: "woken", Woken: "a"}, servers.StayManual},
		"unknown boot":         {Keeper{Allowed: true}, &servers.Orders{Shutdown: "woken"}, servers.StayManual},
		"always":               {Keeper{Boot: "b", Allowed: true}, &servers.Orders{Shutdown: "always"}, ""},
		"never":                {Keeper{Boot: "b", Allowed: true}, &servers.Orders{Shutdown: "never", Woken: "b"}, servers.StayNever},
		"from a newer router":  {Keeper{Boot: "b", Allowed: true}, &servers.Orders{Shutdown: "sometimes", Woken: "b"}, servers.StayNever},
		"forbidden here":       {Keeper{Boot: "b"}, &servers.Orders{Shutdown: "always"}, servers.StayForbidden},
		"never heard anything": {Keeper{Boot: "b", Allowed: true}, nil, servers.StayNoOrders},
	} {
		if tc.o != nil {
			tc.k.Order(*tc.o, t0)
		}
		if got := tc.k.Stay(); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

func TestGrace(t *testing.T) {
	k := Keeper{Boot: "b", Allowed: true}
	k.Order(woken(), t0)
	reason := []servers.Reason{{Kind: servers.ReasonLogin}}
	at := func(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }
	for _, tc := range []struct {
		min  int
		rs   []servers.Reason
		want int64
	}{
		{0, nil, 900}, {10, nil, 300},
		{12, reason, -1}, // somebody signs in: everything starts over
		{13, nil, 900}, {27, nil, 60}, {28, nil, 0}, {40, nil, 0},
	} {
		if got := k.Look(tc.rs, at(tc.min)); got != tc.want {
			t.Errorf("minute %d: got %d, want %d", tc.min, got, tc.want)
		}
	}
	k.Restart()
	if got := k.Look(nil, at(41)); got != 900 {
		t.Errorf("after the router objected: %d", got)
	}
	// The clock is set back, for example by the first time synchronization
	if got := k.Look(nil, t0); got != 900 {
		t.Errorf("clock set back: %d", got)
	}
}

func TestRouterReasons(t *testing.T) {
	k := Keeper{Boot: "b", Allowed: true}
	o := woken()
	o.Need, o.Hold = true, 600
	k.Order(o, t0)
	if rs := k.FromRouter(t0.Add(time.Minute)); len(rs) != 2 {
		t.Errorf("got %+v", rs)
	}
	// The deadline passes even if the router is silent, and after an hour it no longer counts as needed
	if rs := k.FromRouter(t0.Add(11 * time.Minute)); len(rs) != 1 || rs[0].Kind != servers.ReasonRouter {
		t.Errorf("got %+v", rs)
	}
	if rs := k.FromRouter(t0.Add(61 * time.Minute)); len(rs) != 0 {
		t.Errorf("a silent router keeps the server on: %+v", rs)
	}
	k.Heard(t0.Add(60 * time.Minute))
	if rs := k.FromRouter(t0.Add(61 * time.Minute)); len(rs) != 1 {
		t.Errorf("a router that still answers is not believed: %+v", rs)
	}
}

func TestButton(t *testing.T) {
	k := Keeper{Boot: "b", Allowed: true}
	if _, p := k.Button(); p {
		t.Error("pressed without orders")
	}
	o := woken()
	o.Off = &servers.Off{ID: "x", Force: true}
	k.Order(o, t0)
	if f, p := k.Button(); !p || !f {
		t.Error("not noticed")
	}
	if _, p := k.Button(); p {
		t.Error("noticed twice")
	}
}
