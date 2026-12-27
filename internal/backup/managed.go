// SPDX-License-Identifier: AGPL-3.0-or-later

package backup

import (
	"context"
	"time"

	"vanilla-router/internal/config"
	"vanilla-router/internal/servers"
)

// A backup server that also runs vanilla-server decides itself when it switches off (PLAN.md 3.13): only it knows what
// else is running on it. All others are switched off by the router as before.

// Managed says whether the server x takes care of switching off. Without a recent report the router does it itself.
func Managed(st servers.Store, x config.Server, now time.Time) bool {
	s := st.Load(x.ID)
	return s.Alive(now)
}

func (e *Engine) serverStore() servers.Store {
	if e.Servers.Dir == "" {
		return servers.Store{Dir: servers.StateDir}
	}
	return e.Servers
}

// markWaking lets the server recognize later that the router switched it on.
func (e *Engine) markWaking(srv config.BackupServer) {
	if x := e.cfg.ServerByMAC(srv.MAC); x != nil {
		e.serverStore().Update(x.ID, func(s *servers.State) error { s.WakeSent = time.Now(); return nil })
	}
}

// waitGoing waits while the server is switching off. It still answers then, and the connection would break.
func (e *Engine) waitGoing(ctx context.Context, srv config.BackupServer) error {
	x := e.cfg.ServerByMAC(srv.MAC)
	if x == nil {
		return nil
	}
	for {
		s := e.serverStore().Load(x.ID)
		if !s.IsGoing(time.Now()) {
			return nil
		}
		if _, on := Find(ctx, srv); !on {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}
