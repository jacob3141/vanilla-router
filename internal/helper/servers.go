// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"vanilla-router/internal/backup"
	"vanilla-router/internal/bmc"
	"vanilla-router/internal/config"
	"vanilla-router/internal/pairing"
	"vanilla-router/internal/servers"
	"vanilla-router/internal/sys"
)

// Servers with the package vanilla-server (PLAN.md 3.13): the actions of the page "Servers". What the servers
// themselves ask for is in servers_link.go.

const (
	defaultGrace    = 15 // minutes
	onlineWithin    = 30 * time.Second
	watchFor        = 15 * time.Second // the page asks every few seconds while it is open
	offValid        = 3 * time.Minute
	wakeGiveUp      = 15 * time.Minute
	wakePause       = 20 * time.Second
	maxHoldMinutes  = 7 * 24 * 60
	keyringFile     = "/usr/share/keyrings/vanilla-router-archive-keyring.gpg"
	aptSourceFile   = "/etc/apt/sources.list.d/vanilla-router.sources"
	serverPairings  = "/run/vanilla-router/server-pairing"
	maxServerReport = 32 // reasons and volumes that are kept
)

// serverLive is what the helper only keeps in memory: after a restart it knows it again within seconds.
type serverLive struct {
	mu     sync.Mutex
	polled map[string]time.Time // last question for orders
	waking map[string]time.Time
	failed map[string]bool // the last attempt to switch it on got no answer
	off    map[string]offOrder
	watch  time.Time
}

type offOrder struct {
	servers.Off
	at time.Time
}

func newServerLive() *serverLive {
	return &serverLive{polled: map[string]time.Time{}, waking: map[string]time.Time{}, failed: map[string]bool{}, off: map[string]offOrder{}}
}

func (l *serverLive) online(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return time.Since(l.polled[id]) < onlineWithin
}

// forget drops everything about a server that was removed.
func (l *serverLive) forget(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.polled, id)
	delete(l.waking, id)
	delete(l.failed, id)
	delete(l.off, id)
}

func (s *Server) serverStore() servers.Store {
	return servers.Store{Dir: s.Path(servers.StateDir)}
}

// ServerInfo is a server as the page shows it.
type ServerInfo struct {
	config.Server
	Fingerprint string          `json:"fingerprint"`
	Online      bool            `json:"online"`
	Going       bool            `json:"going"`
	Waking      bool            `json:"waking"`
	WakeFailed  bool            `json:"wake_failed"`
	Seen        time.Time       `json:"seen,omitzero"`
	Hold        time.Time       `json:"hold,omitzero"`
	Report      *servers.Report `json:"report"`
	Backup      string          `json:"backup,omitempty"` // name of the backup server that this is
	BMC         string          `json:"bmc,omitempty"`    // ID of its remote management
}

func (s *Server) serverInfo(c *config.Config, x config.Server) ServerInfo {
	now := time.Now()
	st := s.serverStore().Load(x.ID)
	i := ServerInfo{Server: x, Online: s.live.online(x.ID), Going: st.IsGoing(now), Seen: st.Seen, Report: st.Report}
	if k, err := pairing.ParseKey(x.PublicKey); err == nil {
		i.Fingerprint = pairing.Fingerprint(k)
	}
	if i.Going { // its last question was a moment ago, but it is on its way out
		i.Online = false
	}
	if st.Hold.After(now) {
		i.Hold = st.Hold
	}
	if b := c.BackupServerByMAC(x.MAC); b != nil {
		i.Backup = b.Name
	}
	if b := c.BMCByServer(x.ID); b != nil {
		i.BMC = b.ID
	}
	s.live.mu.Lock()
	defer s.live.mu.Unlock()
	_, i.Waking = s.live.waking[x.ID]
	i.WakeFailed = s.live.failed[x.ID] && !i.Online
	return i
}

// server returns the configuration and one server. s.mu must not be held.
func (s *Server) server(id string) (*config.Config, config.Server, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.loadConfig()
	if err != nil {
		return nil, config.Server{}, err
	}
	p := c.ServerByID(id)
	if p == nil {
		return nil, config.Server{}, Userf("This server does not exist (any more).")
	}
	return c, *p, nil
}

// changeServers changes the list and saves it. s.mu must be held.
func (s *Server) changeServers(f func([]config.Server) ([]config.Server, error)) error {
	c, err := s.loadConfig()
	if err != nil {
		return err
	}
	list, err := f(slices.Clone(c.Servers))
	if err != nil {
		return err
	}
	nc := *c
	nc.Servers = list
	nc.Management = slices.Clone(c.Management)
	for i := range nc.Management { // the remote management of a removed server stays, it works without vanilla-server
		if nc.ServerByID(nc.Management[i].Server) == nil {
			nc.Management[i].Server = ""
		}
	}
	_, err = s.commitConfig(&nc, 0)
	return err
}

func (s *Server) registerServers() {
	type idParam struct {
		ID string `json:"id"`
	}

	s.handle("servers.get", func(ctx context.Context, _ json.RawMessage) (any, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		c, err := s.loadConfig()
		if err != nil {
			return nil, err
		}
		s.live.mu.Lock()
		s.live.watch = time.Now()
		s.live.mu.Unlock()
		out := []ServerInfo{}
		for _, x := range c.Servers {
			out = append(out, s.serverInfo(c, x))
		}
		priv, err := s.controllerKey()
		if err != nil {
			return nil, err
		}
		return map[string]any{"servers": out, "pairing": s.serverRequests(c, priv.Public().(ed25519.PublicKey)), "dry_run": s.cfg.DryRun}, nil
	})

	// The overview must not make the servers report every few seconds, so this one does not count as watching.
	s.handle("servers.brief.get", func(ctx context.Context, _ json.RawMessage) (any, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		c, err := s.loadConfig()
		if err != nil {
			return nil, err
		}
		out := []ServerInfo{}
		for _, x := range c.Servers {
			out = append(out, s.serverInfo(c, x))
		}
		priv, err := s.controllerKey()
		if err != nil {
			return nil, err
		}
		return map[string]any{"servers": out, "pairing": s.serverRequests(c, priv.Public().(ed25519.PublicKey))}, nil
	})

	s.handle("servers.script", func(ctx context.Context, _ json.RawMessage) (any, error) {
		key, err1 := os.ReadFile(keyringFile)
		src, err2 := os.ReadFile(aptSourceFile)
		if err1 != nil || err2 != nil {
			if !s.cfg.DryRun {
				return nil, Userf("The package source of vanilla-router is missing on this router.")
			}
			key, src = []byte("test instance"), []byte("# test instance\n")
		}
		return map[string]string{"script": serverSetupScript(key, src)}, nil
	})

	s.handle("servers.pair", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ID   string `json:"id"`
			Code string `json:"code"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		if !pairingIDRe.MatchString(p.ID) {
			return nil, Userf("Invalid parameters.")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		c, err := s.loadConfig()
		if err != nil {
			return nil, err
		}
		priv, err := s.controllerKey()
		if err != nil {
			return nil, err
		}
		reqs := s.serverRequests(c, priv.Public().(ed25519.PublicKey))
		i := slices.IndexFunc(reqs, func(r ServerPairing) bool { return r.ID == p.ID })
		if i < 0 {
			return nil, Userf("This server is no longer waiting. Please run \"vr-server pair\" on it again.")
		}
		r := reqs[i]
		if r.Code != p.Code {
			return nil, Userf("The code has changed. Please compare it again.")
		}
		if len(c.Servers) >= config.MaxServers {
			return nil, Userf("At most %d servers are possible.", config.MaxServers)
		}
		x := config.Server{ID: newID(), Name: serverName(c, r.Hostname), PublicKey: r.publicKey, Shutdown: config.ShutdownWoken, Grace: defaultGrace}
		if m, err := config.NormalizeMAC(r.MAC); err == nil && c.ServerByMAC(m) == nil {
			x.MAC = m
		}
		// Whoever already lets the router switch this backup server off keeps that choice
		if b := c.BackupServerByMAC(x.MAC); b != nil {
			x.Name, x.Shutdown = b.Name, b.Shutdown
		}
		if err := s.changeServers(func(l []config.Server) ([]config.Server, error) { return append(l, x), nil }); err != nil {
			return nil, err
		}
		os.Remove(filepath.Join(s.Path(serverPairings), p.ID+".json"))
		return map[string]string{"id": x.ID, "name": x.Name}, nil
	})

	s.handle("servers.reject", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p idParam
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		if !pairingIDRe.MatchString(p.ID) {
			return nil, Userf("Invalid parameters.")
		}
		if err := os.Remove(filepath.Join(s.Path(serverPairings), p.ID+".json")); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		return nil, nil
	})

	s.handle("servers.set", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ID       string `json:"id"`
			Name     string `json:"name"`
			MAC      string `json:"mac"`
			Shutdown string `json:"shutdown"`
			Grace    int    `json:"grace"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		if p.MAC = strings.TrimSpace(p.MAC); p.MAC != "" {
			m, err := config.NormalizeMAC(p.MAC)
			if err != nil {
				return nil, Userf("%v", err)
			}
			p.MAC = m
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return nil, s.changeServers(func(l []config.Server) ([]config.Server, error) {
			i := slices.IndexFunc(l, func(x config.Server) bool { return x.ID == p.ID })
			if i < 0 {
				return nil, Userf("This server does not exist (any more).")
			}
			l[i].Name, l[i].MAC, l[i].Shutdown, l[i].Grace = strings.TrimSpace(p.Name), p.MAC, p.Shutdown, p.Grace
			return l, nil
		})
	})

	s.handle("servers.remove", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p idParam
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := s.changeServers(func(l []config.Server) ([]config.Server, error) {
			n := slices.DeleteFunc(l, func(x config.Server) bool { return x.ID == p.ID })
			if len(n) == len(l) {
				return nil, Userf("This server does not exist (any more).")
			}
			return n, nil
		}); err != nil {
			return nil, err
		}
		s.serverStore().Remove(p.ID)
		s.live.forget(p.ID)
		return nil, nil
	})

	s.handle("servers.wake", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p idParam
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		c, x, err := s.server(p.ID)
		if err != nil {
			return nil, err
		}
		if x.MAC == "" && c.BMCByServer(x.ID) == nil {
			return nil, Userf("Switching the server on needs its MAC address.")
		}
		return nil, s.wakeServer(c, x)
	})

	s.handle("servers.off", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ID    string `json:"id"`
			Force bool   `json:"force"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		c, x, err := s.server(p.ID)
		if err != nil {
			return nil, err
		}
		if !s.live.online(x.ID) {
			return nil, Userf("The server is not reachable. Is it switched on?")
		}
		if !p.Force && s.backupNeeds(c, x) {
			return nil, Userf("The router is backing up to this server right now.")
		}
		if p.Force { // the owner decided anew
			if err := s.serverStore().Update(x.ID, func(st *servers.State) error { st.Hold = time.Time{}; return nil }); err != nil {
				return nil, err
			}
		}
		s.live.mu.Lock()
		defer s.live.mu.Unlock()
		s.live.off[x.ID] = offOrder{servers.Off{ID: newID(), Force: p.Force}, time.Now()}
		return nil, nil
	})

	s.handle("servers.hold", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ID      string `json:"id"`
			Minutes int    `json:"minutes"` // 0 = no longer
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		if p.Minutes < 0 || p.Minutes > maxHoldMinutes {
			return nil, Userf("Please choose at most seven days.")
		}
		if _, _, err := s.server(p.ID); err != nil {
			return nil, err
		}
		return nil, s.serverStore().Update(p.ID, func(st *servers.State) error {
			st.Hold = time.Time{}
			if p.Minutes > 0 {
				st.Hold = time.Now().Add(time.Duration(p.Minutes) * time.Minute).Truncate(time.Second)
			}
			return nil
		})
	})
}

// wakeServer sends packets until the server asks for its orders. One packet is not enough: it gets lost if the
// server is just switching off.
func (s *Server) wakeServer(c *config.Config, x config.Server) error {
	lan, router, err := c.LANPrefix()
	if err != nil {
		return err
	}
	st := s.serverStore().Load(x.ID)
	if s.live.online(x.ID) && !st.IsGoing(time.Now()) {
		return Userf("The server is already on.")
	}
	started := time.Now()
	s.live.mu.Lock()
	_, busy := s.live.waking[x.ID]
	if !busy {
		s.live.waking[x.ID], s.live.failed[x.ID] = started, false
	}
	s.live.mu.Unlock()
	if busy {
		return nil
	}
	if err := s.serverStore().Update(x.ID, func(st *servers.State) error { st.WakeSent = started; return nil }); err != nil {
		return err
	}
	if s.cfg.DryRun {
		time.AfterFunc(10*time.Second, func() { s.wakeDone(x.ID, true) })
		return nil
	}
	go func() {
		for time.Since(started) < wakeGiveUp {
			s.wakeOnce(c, x, router, lan)
			for next := time.Now().Add(wakePause); time.Now().Before(next); time.Sleep(time.Second) {
				// A report of a new start clears WakeSent
				if s.serverStore().Load(x.ID).WakeSent.IsZero() {
					s.wakeDone(x.ID, true)
					return
				}
			}
		}
		s.wakeDone(x.ID, false)
	}()
	return nil
}

// wakeOnce tries every way to switch the server on. The remote management also works where Wake-on-LAN is off.
func (s *Server) wakeOnce(c *config.Config, x config.Server, router netip.Addr, lan netip.Prefix) {
	if x.MAC != "" {
		if err := sys.SendWOL(context.Background(), router, lan, x.MAC); err != nil {
			s.cfg.Log.Warn("wake packet", "server", x.Name, "err", err)
		}
	}
	if b := c.BMCByServer(x.ID); b != nil {
		if err := s.withBMC(context.Background(), *b, func(ctx context.Context, c bmc.Controller) error { return c.Power(ctx, bmc.On) }); err != nil {
			s.cfg.Log.Warn("remote management", "server", x.Name, "err", err)
		}
	}
}

func (s *Server) wakeDone(id string, ok bool) {
	s.live.mu.Lock()
	defer s.live.mu.Unlock()
	delete(s.live.waking, id)
	s.live.failed[id] = !ok
}

// backupNeeds says whether a backup or restore is running with this server.
func (s *Server) backupNeeds(c *config.Config, x config.Server) bool {
	b := c.BackupServerByMAC(x.MAC)
	if b == nil {
		return false
	}
	st := s.backupStore()
	j := st.Job()
	return j != nil && j.Server == b.ID && j.Ended.IsZero() && st.Busy()
}

// backupManaged says whether a backup server runs vanilla-server and therefore switches itself off.
func (s *Server) backupManaged(c *config.Config, b config.BackupServer) bool {
	x := c.ServerByMAC(b.MAC)
	return x != nil && backup.Managed(s.serverStore(), *x, time.Now())
}

// serverName makes a name from what the server calls itself.
func serverName(c *config.Config, hostname string) string {
	name, _, _ := strings.Cut(strings.TrimSpace(hostname), ".")
	if name == "" {
		name = "server"
	}
	free := func(n string) bool {
		return !slices.ContainsFunc(c.Servers, func(x config.Server) bool { return x.Name == n })
	}
	for i, n := 2, name; ; i++ {
		if free(n) {
			return n
		}
		n = fmt.Sprintf("%s %d", name, i)
	}
}

// serverSetupScript installs the package from the router's own package source and starts pairing. The source and its
// key come from this router, so the server does not have to trust a download.
func serverSetupScript(key, source []byte) string {
	b := func(x []byte) string { return base64.StdEncoding.EncodeToString(x) }
	return strings.NewReplacer("{{KEY}}", b(key), "{{SOURCE}}", b(source), "{{KEYFILE}}", keyringFile, "{{SOURCEFILE}}", aptSourceFile).Replace(`#!/bin/sh
# Connects this computer with vanilla-router. Run as root.
set -eu
[ "$(id -u)" = 0 ] || { echo "Please run this as root (sudo)."; exit 1; }
. /etc/os-release
case "$ID:$VERSION_ID" in
	ubuntu:26.04) ;;
	*) echo "vanilla-server needs Ubuntu 26.04, this is $PRETTY_NAME."; exit 1 ;;
esac
if dpkg-query -W -f '${Status}' vanilla-router 2>/dev/null | grep -q 'ok installed'; then
	echo "This computer is a router itself."; exit 1
fi
umask 022
echo '{{KEY}}' | base64 -d >{{KEYFILE}}
echo '{{SOURCE}}' | base64 -d >{{SOURCEFILE}}
# The script itself comes from standard input, so nothing else may read from there
apt-get update </dev/null
DEBIAN_FRONTEND=noninteractive apt-get install -y -o Dpkg::Options::=--force-confold vanilla-server </dev/null
vr-server pair
`)
}
