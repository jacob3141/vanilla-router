// SPDX-License-Identifier: AGPL-3.0-or-later

package servers

import (
	"errors"
	"testing"
	"time"
)

func TestAcceptWoken(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	rep := func(boot string, uptime time.Duration) Report {
		return Report{Boot: boot, Health: Health{Uptime: int64(uptime.Seconds())}}
	}

	var st State
	st.Accept(rep("a", time.Hour), now)
	if st.Woken != "" {
		t.Error("switched on by hand, but counted as woken")
	}
	// Somebody presses "switch on" while the server runs, then the agent starts for the first time
	st = State{WakeSent: now.Add(-time.Minute)}
	st.Accept(rep("a", time.Hour), now)
	if st.Woken != "" {
		t.Error("ran before the packet, but counted as woken")
	}
	st = State{WakeSent: now.Add(-4 * time.Minute)}
	st.Accept(rep("b", time.Minute), now)
	if st.Woken != "b" || !st.WakeSent.IsZero() {
		t.Errorf("woken server not recognized: %+v", st)
	}
	// Later reports of the same start keep it
	st.Accept(rep("b", time.Hour), now.Add(time.Hour))
	if st.Woken != "b" {
		t.Error("forgotten within the same start")
	}
	// A restart after updates is still the router's start
	st.Accept(rep("c", time.Minute), now.Add(time.Hour+5*time.Minute))
	if st.Woken != "c" {
		t.Error("a restart lost the mark")
	}
	// Switched off by itself, then switched on by hand shortly after
	going := rep("c", time.Hour)
	going.Going = true
	st.Accept(going, now.Add(2*time.Hour))
	if !st.IsGoing(now.Add(2*time.Hour + time.Minute)) {
		t.Error("switching off not noticed")
	}
	st.Accept(rep("d", time.Minute), now.Add(2*time.Hour+5*time.Minute))
	if st.Woken != "" {
		t.Error("switched on by hand after switching off, but counted as woken")
	}
	// A packet from long ago does not count
	st = State{WakeSent: now.Add(-time.Hour)}
	st.Accept(rep("e", time.Minute), now)
	if st.Woken != "" {
		t.Error("an old packet counted")
	}
}

func TestStore(t *testing.T) {
	s := Store{Dir: t.TempDir() + "/servers"}
	if st := s.Load("x"); st.Report != nil {
		t.Error("state out of nowhere")
	}
	if err := s.Update("x", func(st *State) error { st.Woken = "a"; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.Update("x", func(st *State) error { st.Woken = "b"; return errors.New("no") }); err == nil {
		t.Error("error swallowed")
	}
	if st := s.Load("x"); st.Woken != "a" {
		t.Errorf("got %q", st.Woken)
	}
	s.Remove("x")
	if st := s.Load("x"); st.Woken != "" {
		t.Error("not removed")
	}
}
