// SPDX-License-Identifier: AGPL-3.0-or-later

package bmc

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

// TestIPMISim runs against ipmi_sim of OpenIPMI, an independent implementation: test/bmc/ipmi-sim.sh.
func TestIPMISim(t *testing.T) {
	addr := os.Getenv("VR_IPMI_SIM")
	if addr == "" {
		t.Skip("VR_IPMI_SIM not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()
	if err := probeIPMI(ctx, addr); err != nil {
		t.Fatal("probe:", err)
	}
	a := Access{Address: addr, Protocol: IPMI, User: "ipmiusr", Password: "test"}
	c, err := Open(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	t.Logf("integrity algorithm %d", c.(*ipmi).s.integrity)
	for _, step := range []struct {
		action string
		on     bool
	}{{On, true}, {Off, false}, {On, true}} {
		if err := c.Power(ctx, step.action); err != nil {
			t.Fatal(step.action, err)
		}
		time.Sleep(1500 * time.Millisecond)
		if st, err := c.Status(ctx); err != nil || st.On != step.on {
			t.Fatalf("%s: %+v %v", step.action, st, err)
		}
	}
	if err := c.BootNetwork(ctx); err != nil {
		t.Error("boot network:", err)
	}
	a.Password = "wrong"
	if _, err := Open(ctx, a); !errors.Is(err, ErrLogin) {
		t.Error(err)
	}
}

func TestIPMISilent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := probeIPMI(ctx, "127.0.0.1:9"); err == nil {
		t.Error("nobody is there")
	}
}
