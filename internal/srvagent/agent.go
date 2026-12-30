// SPDX-License-Identifier: AGPL-3.0-or-later

// Package srvagent runs on a server with the package vanilla-server (PLAN.md 3.13). The agent without root rights keeps
// the connection to the router, shows how the server is doing and decides when it switches off. The helper with root
// rights only looks at what needs them and switches off.
package srvagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"vanilla-router/internal/config"
	"vanilla-router/internal/link"
	"vanilla-router/internal/servers"
)

// StateDir holds the key, the router's key and its last orders. StatusFile is for `vr-server status`.
const (
	StateDir   = "/var/lib/vanilla-server"
	StatusFile = "/run/vr-server/status.json"
)

var errRevoked = errors.New("the router no longer knows this server")

const revokedAfter = 3 // a router that restores an old configuration may forget a server for a moment

// Agent is the part without root rights.
type Agent struct {
	Peer        *link.Peer
	Cmd         Commands
	Root        string // prefix for files, empty on a real server
	Boot        string
	Version     string
	Status      string                                                                   // file for the command line, empty = none
	Call        func(ctx context.Context, r Request) (Response, error)                   // the helper
	OpenConsole func(ctx context.Context, c servers.Console) (io.ReadWriteCloser, error) // also the helper, nil = none
	Log         *slog.Logger

	Tick     time.Duration // how often to look, default 30 s
	Fast     time.Duration // while somebody watches, default 5 s
	Every    time.Duration // reports without a change, default 4 min
	Retry    time.Duration // pause after an error, default 10 s
	UpdateAt time.Duration // how often to count updates, default 6 h

	keep     Keeper
	client   *http.Client
	host     string
	lastErr  string
	errAt    time.Time
	updates  [2]int
	counted  time.Time
	reported time.Time
	shown    string
	fresh    bool // the orders come from the router, not from the disk
	jobShown map[string]string
	consoles map[string]bool // already opened
	load     loadHistory
}

func def(d *time.Duration, v time.Duration) {
	if *d == 0 {
		*d = v
	}
}

// saved is the last order on disk. It counts again after a restart of the service, and the choice of the router also
// after a restart of the computer.
type saved struct {
	Boot   string         `json:"boot"`
	At     time.Time      `json:"at"`
	Orders servers.Orders `json:"orders"`
}

func (a *Agent) ordersFile() string { return filepath.Join(a.Peer.Dir, "orders.json") }

func (a *Agent) restoreOrders() {
	var s saved
	b, err := os.ReadFile(a.ordersFile())
	if err != nil || json.Unmarshal(b, &s) != nil {
		return
	}
	o := s.Orders
	if s.Boot != a.Boot {
		o.Woken, o.Need = "", false
	}
	if o.Hold > 0 { // the seconds counted from then
		o.Hold = max(o.Hold-int64(time.Since(s.At).Seconds()), 0)
	}
	// Ask for the orders again, and do not obey a button from before
	o.Revision, o.Off, o.Watch, o.Jobs, o.Consoles = "", nil, false, nil, nil
	a.keep.Order(o, time.Now())
	a.keep.heard = s.At
}

func (a *Agent) saveOrders(o servers.Orders, now time.Time) {
	b, _ := json.Marshal(saved{Boot: a.Boot, At: now, Orders: o})
	if err := config.WriteFileAtomic(a.ordersFile(), b, 0o600); err != nil {
		a.Log.Warn("orders not saved", "err", err)
	}
}

// Run lives as long as the service.
func (a *Agent) Run(ctx context.Context) error {
	def(&a.Tick, 30*time.Second)
	def(&a.Fast, 5*time.Second)
	def(&a.Every, 4*time.Minute)
	def(&a.Retry, 10*time.Second)
	def(&a.UpdateAt, 6*time.Hour)
	a.keep.Boot = a.Boot
	for ctx.Err() == nil {
		pin := a.Peer.RouterKey()
		if pin == nil {
			// Unlike an access point, a server does not ask to be paired by itself: vr-server pair restarts this service
			a.writeStatus(servers.Report{Boot: a.Boot, Version: a.Version, OffIn: -1, Stay: servers.StayNoOrders, Reasons: []servers.Reason{}})
			if err := link.Sleep(ctx, a.Tick); err != nil {
				return err
			}
			continue
		}
		priv, err := a.Peer.Key()
		if err != nil {
			return err
		}
		if a.client, err = a.Peer.Client(priv, pin); err != nil {
			return err
		}
		a.fresh, a.jobShown, a.consoles = false, map[string]string{}, map[string]bool{}
		a.restoreOrders()
		if err := a.paired(ctx); errors.Is(err, errRevoked) {
			a.Log.Warn("removed by the router, the connection ends")
			a.keep.Forget()
			if err := Unpair(a.Peer.Dir); err != nil {
				return err
			}
		} else if err != nil && ctx.Err() == nil {
			return err
		}
	}
	return ctx.Err()
}

// Unpair forgets the router. The own key stays, so that pairing again replaces a waiting request.
func Unpair(dir string) error {
	for _, f := range []string{"router.pub", "orders.json"} {
		if err := os.Remove(filepath.Join(dir, f)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

type news struct {
	host   string
	orders *servers.Orders // nil = nothing new
}

// listen keeps asking for orders and passes on every answer.
func (a *Agent) listen(ctx context.Context, out chan<- news) error {
	have, revoked := "", 0
	for {
		pause := func() error { return link.Sleep(ctx, a.Retry) }
		host, err := a.Peer.Find(ctx, a.client)
		if err != nil {
			a.Log.Info("router not reachable", "err", err)
			if err := pause(); err != nil {
				return err
			}
			continue
		}
		for {
			var o servers.Orders
			st, err := link.Do(ctx, a.client, "GET", "https://"+host+"/v1/server/orders?have="+have, nil, &o)
			if err != nil || st != http.StatusOK && st != http.StatusNoContent && st != http.StatusForbidden {
				if ctx.Err() == nil {
					a.Log.Info("no orders", "status", st, "err", err)
				}
				if err := pause(); err != nil {
					return err
				}
				break // look for the router again
			}
			if st == http.StatusForbidden {
				if revoked++; revoked >= revokedAfter {
					return errRevoked
				}
				if err := pause(); err != nil {
					return err
				}
				continue
			}
			revoked = 0
			n := news{host: host}
			if st == http.StatusOK {
				have, n.orders = o.Revision, &o
			}
			select {
			case out <- n:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

func (a *Agent) paired(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	in, end := make(chan news), make(chan error, 1)
	go func() { end <- a.listen(ctx, in) }()
	next := time.NewTimer(0)
	defer next.Stop()
	for {
		select {
		case err := <-end:
			return err
		case n := <-in:
			a.host = n.host
			if n.orders != nil {
				now := time.Now()
				a.keep.Order(*n.orders, now)
				a.fresh = true
				a.syncConsoles(ctx, n.orders.Consoles)
				if a.load.order(n.orders.History) {
					a.reported = time.Time{}
				}
				a.saveOrders(*n.orders, now)
			} else {
				a.keep.Heard(time.Now())
				continue
			}
		case <-next.C:
		}
		again := a.step(ctx)
		wait := a.Tick
		if again || a.keep.orders != nil && a.keep.orders.Watch {
			wait = a.Fast
		}
		next.Reset(wait)
	}
}

// reasons asks all sources.
func (a *Agent) reasons(ctx context.Context, now time.Time) ([]servers.Reason, Look) {
	rs := a.keep.FromRouter(now)
	unknown := func(what string, err error) {
		a.Log.Warn("could not check", "what", what, "err", err)
		rs = append(rs, servers.Reason{Kind: servers.ReasonUnknown, Detail: what})
	}
	out, err := a.Cmd.Run(ctx, "busctl", "--json=short", "call", "org.freedesktop.login1", "/org/freedesktop/login1", "org.freedesktop.login1.Manager", "ListInhibitors")
	if err == nil {
		var x []servers.Reason
		if x, err = parseInhibitors(out); err == nil {
			rs = append(rs, x...)
		}
	}
	if err != nil {
		unknown("locks", err)
	}
	if out, err = a.Cmd.Run(ctx, "loginctl", "list-sessions", "--json=short"); err == nil {
		var x []servers.Reason
		if x, err = parseSessions(out); err == nil {
			rs = append(rs, x...)
		}
	}
	if err != nil {
		unknown("sessions", err)
	}
	res, err := a.Call(ctx, Request{Action: "look"})
	if err != nil || res.Look == nil {
		unknown("helper", err)
		return rs, Look{}
	}
	return append(rs, res.Look.Reasons...), *res.Look
}

// fail shows an error on the page for a while.
func (a *Agent) fail(s string) { a.lastErr, a.errAt = s, time.Now() }

// step does one round. It returns true if the next one should come soon.
func (a *Agent) step(ctx context.Context) bool {
	now := time.Now()
	if now.Sub(a.errAt) > 15*time.Minute {
		a.lastErr = ""
	}
	rs, look := a.reasons(ctx, now)
	again := a.syncJobs(ctx, look.Jobs, look.Jobs != nil)
	a.keep.Allowed = look.Allowed
	r := servers.Report{Boot: a.Boot, Version: a.Version, Reasons: rs, Stay: a.keep.Stay(), Health: health(a.Root), Error: a.lastErr}
	if r.Reasons == nil {
		r.Reasons = []servers.Reason{}
	}
	r.OffIn = a.keep.Look(rs, now)
	r.Health.Volumes = append(r.Health.Volumes, look.Volumes...)
	r.Health.WOL = look.WOL
	r.Health.Now = a.load.look(a.Root, r.Health, now)
	r.Tasks, r.HostKey = &look.Tasks, hostKey(a.Root)
	a.countUpdates(ctx, now)
	r.Health.Updates, r.Health.Security, r.Health.Checked = a.updates[0], a.updates[1], a.counted

	if force, pressed := a.keep.Button(); pressed {
		switch {
		case !look.Allowed:
			a.fail("Switching off is not allowed on this server.")
		case len(rs) > 0 && !force:
			a.fail("Not switched off: there is a new reason to stay on.")
		default:
			a.off(ctx, r, force)
		}
		r.Error = a.lastErr
		a.reported = time.Time{}
	} else if r.OffIn == 0 && ctx.Err() == nil {
		// Look a second time: something may have started while the first look went through its sources
		if rs, _ := a.reasons(ctx, time.Now()); len(rs) == 0 {
			a.off(ctx, r, false)
			r.Error = a.lastErr
		} else {
			a.keep.Restart()
		}
	}
	a.writeStatus(r)
	a.report(ctx, r, now)
	return again
}

// off tells the router, which may object, and switches off. If the router does not answer, that is no obstacle: nothing
// needs this server.
func (a *Agent) off(ctx context.Context, r servers.Report, force bool) {
	r.Going, r.OffIn = true, 0
	st, err := a.send(ctx, r)
	if err == nil && st == http.StatusConflict && !force {
		a.Log.Info("the router needs this server, staying on")
		a.keep.Restart()
		return
	}
	a.Log.Info("nothing needs this server any more, switching off", "asked", force)
	if _, err := a.Call(ctx, Request{Action: "poweroff", Force: force}); err != nil {
		a.Log.Error("not switched off", "err", err)
		a.fail("The server could not be switched off: " + err.Error())
		a.keep.Restart()
		a.reported = time.Time{} // take the announcement back
		return
	}
	a.lastErr = ""
	link.Sleep(ctx, 5*time.Minute) // systemd ends this service now
	a.keep.Restart()
	a.reported = time.Time{}
}

func (a *Agent) send(ctx context.Context, r servers.Report) (int, error) {
	if a.host == "" {
		return 0, errors.New("router not known yet")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return link.Do(ctx, a.client, "POST", "https://"+a.host+"/v1/server/report", r, nil)
}

// report sends only what the router does not know: changes, and otherwise a sign of life.
func (a *Agent) report(ctx context.Context, r servers.Report, now time.Time) {
	kinds := []string{r.Stay, r.Error, fmt.Sprint(r.OffIn >= 0), fmt.Sprintf("%+v", r.Tasks), r.HostKey}
	for _, x := range r.Reasons {
		kinds = append(kinds, x.Kind+x.Detail)
	}
	slices.Sort(kinds)
	key := fmt.Sprint(kinds)
	watch := a.keep.orders != nil && a.keep.orders.Watch
	if !watch && key == a.shown && now.Sub(a.reported) < a.Every {
		return
	}
	r.Samples = a.load.unsent()
	if st, err := a.send(ctx, r); err != nil || st != http.StatusNoContent {
		if a.host != "" && ctx.Err() == nil {
			a.Log.Info("report not delivered", "status", st, "err", err)
		}
		return
	}
	a.shown, a.reported = key, now
	if n := len(r.Samples); n > 0 {
		a.load.sent = r.Samples[n-1][0]
	}
}

func (a *Agent) countUpdates(ctx context.Context, now time.Time) {
	if !a.counted.IsZero() && now.Sub(a.counted) < a.UpdateAt {
		return
	}
	a.counted = now
	a.updates = [2]int{-1, 0}
	if out, err := a.Cmd.Run(ctx, "apt-get", "-s", "-o", "Debug::NoLocking=1", "dist-upgrade"); err == nil {
		a.updates[0], a.updates[1] = parseUpdates(out)
	} else {
		a.Log.Info("updates not counted", "err", err)
	}
}

// Status is what `vr-server status` shows.
type Status struct {
	Time   time.Time      `json:"time"`
	Paired bool           `json:"paired"`
	Router string         `json:"router"`
	Heard  time.Time      `json:"heard,omitzero"`
	Report servers.Report `json:"report"`
}

func (a *Agent) writeStatus(r servers.Report) {
	if a.Status == "" {
		return
	}
	b, _ := json.MarshalIndent(Status{Time: time.Now(), Paired: a.Peer.RouterKey() != nil, Router: a.host, Heard: a.keep.heard, Report: r}, "", "  ")
	if err := config.WriteFileAtomic(a.Status, append(b, '\n'), 0o644); err != nil {
		a.Log.Warn("status", "err", err)
	}
}
