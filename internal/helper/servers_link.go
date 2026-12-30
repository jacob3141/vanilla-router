// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"vanilla-router/internal/apd"
	"vanilla-router/internal/config"
	"vanilla-router/internal/servers"
)

// The fixed actions srv.* for vr-apd, which speaks with the servers. Like ap.*, only its user may call them, and each
// checks its parameters itself: they come from the network.

// ServerRequest is a server that waits for the owner.
type ServerRequest struct {
	ID          string    `json:"id"`
	PublicKey   string    `json:"public_key"`
	MAC         string    `json:"mac"`
	Hostname    string    `json:"hostname"`
	Model       string    `json:"model"`
	OS          string    `json:"os"`
	Address     string    `json:"address"` // where it was when it asked
	RouterNonce string    `json:"router_nonce"`
	Nonce       string    `json:"nonce"`
	Commitment  string    `json:"commitment"`
	Received    time.Time `json:"received"`
}

// ServerPairing is such a server with the code the owner compares.
type ServerPairing struct {
	ID        string    `json:"id"`
	Code      string    `json:"code"`
	MAC       string    `json:"mac"`
	Hostname  string    `json:"hostname"`
	Model     string    `json:"model"`
	OS        string    `json:"os"`
	Received  time.Time `json:"received"`
	Address   string    `json:"address"`
	Backup    string    `json:"backup,omitempty"`   // folder, if it already is a backup server
	Replaces  string    `json:"replaces,omitempty"` // ID of a connected server with the same MAC address: it was installed anew
	publicKey string
}

func serverRequestID(publicKey string) string {
	sum := sha256.Sum256([]byte(publicKey))
	return "s" + hex.EncodeToString(sum[:6])
}

func (r ServerRequest) code(router ed25519.PublicKey) (string, error) {
	mac := r.MAC
	if mac == "" { // allowed for a server, then the router cannot wake it until the owner enters one
		mac = "00:00:00:00:00:00"
	}
	return pairingCode(PairingRequest{PublicKey: r.PublicKey, MAC: mac, RouterNonce: r.RouterNonce, APNonce: r.Nonce, Commitment: r.Commitment}, router)
}

// serverRequests lists valid, fresh requests of servers that are not paired yet.
func (s *Server) serverRequests(c *config.Config, router ed25519.PublicKey) []ServerPairing {
	out := []ServerPairing{}
	dir := s.Path(serverPairings)
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !pairingIDRe.MatchString(id) {
			continue
		}
		r, err := readJSONFile[ServerRequest](filepath.Join(dir, e.Name()))
		if err != nil || r.ID != id || time.Since(r.Received) > pairingMaxAge {
			continue
		}
		if slices.ContainsFunc(c.Servers, func(x config.Server) bool { return x.PublicKey == r.PublicKey }) {
			continue
		}
		code, err := r.code(router)
		if err != nil {
			s.cfg.Log.Warn("pairing request refused", "id", id, "err", err)
			continue
		}
		folder, replaces := "", ""
		if m, err := config.NormalizeMAC(r.MAC); err == nil {
			if b := c.BackupServerByMAC(m); b != nil {
				folder = b.Path
			}
			if o := c.ServerByMAC(m); o != nil {
				replaces = o.ID
			}
		}
		out = append(out, ServerPairing{Backup: folder, Replaces: replaces, ID: r.ID, Code: code, MAC: r.MAC, Hostname: r.Hostname, Model: r.Model, OS: r.OS, Received: r.Received, Address: r.Address, publicKey: r.PublicKey})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Received.Before(out[j].Received) })
	return out
}

// ordersFor puts together what the router wants from a server at this moment.
func (s *Server) ordersFor(c *config.Config, x config.Server, now time.Time) servers.Orders {
	st := s.serverStore().Load(x.ID)
	o := servers.Orders{Shutdown: x.Shutdown, Grace: x.Grace, Woken: st.Woken, Need: s.backupNeeds(c, x)}
	if x.Jobs != nil {
		if d, err := s.jobs.Load(); err == nil {
			o.Jobs = d.Orders(x.ID, x.Jobs.Parallel)
			o.Need = o.Need || len(d.Active(x.ID)) > 0
		}
	}
	consoles, open := s.terms.waiting(x.ID)
	o.Consoles, o.Need = consoles, o.Need || open
	s.live.mu.Lock()
	o.History = s.live.history
	o.Watch = now.Sub(s.live.watch) < watchFor
	if off, ok := s.live.off[x.ID]; ok {
		if now.Sub(off.at) < offValid {
			o.Off = &off.Off
		} else {
			delete(s.live.off, x.ID)
		}
	}
	s.live.mu.Unlock()
	// The revision names the content. The remaining seconds change all the time, so the deadline stands in for them.
	b, _ := json.Marshal(struct {
		servers.Orders
		Until int64
	}{o, max(st.Hold.Unix(), 0)})
	sum := sha256.Sum256(b)
	o.Revision = hex.EncodeToString(sum[:8])
	if left := st.Hold.Sub(now); left > 0 {
		o.Hold = int64(left.Seconds()) + 1
	}
	return o
}

func clip(s string, n int) string {
	s = strings.TrimSpace(strings.ToValidUTF8(s, ""))
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// cleanReport keeps what a server may say within bounds.
func cleanReport(r servers.Report) servers.Report {
	r.Boot, r.Version, r.Error, r.Stay = clip(r.Boot, 64), clip(r.Version, 64), clip(r.Error, 300), clip(r.Stay, 32)
	if len(r.Reasons) > maxServerReport {
		r.Reasons = r.Reasons[:maxServerReport]
	}
	r.Reasons = slices.Clone(r.Reasons)
	for i := range r.Reasons {
		r.Reasons[i].Kind, r.Reasons[i].Detail = clip(r.Reasons[i].Kind, 32), clip(r.Reasons[i].Detail, 200)
	}
	r.HostKey = clip(r.HostKey, 200)
	if r.Tasks != nil {
		r.Tasks = &servers.Tasks{Backup: clip(r.Tasks.Backup, 200), Jobs: clip(r.Tasks.Jobs, 200), Docker: r.Tasks.Docker, Console: r.Tasks.Console}
	}
	h := &r.Health
	h.Hostname, h.OS, h.WOL = clip(h.Hostname, 64), clip(h.OS, 64), clip(h.WOL, 8)
	if len(h.Volumes) > maxServerReport {
		h.Volumes = h.Volumes[:maxServerReport]
	}
	h.Volumes = slices.Clone(h.Volumes)
	for i := range h.Volumes {
		v := &h.Volumes[i]
		v.Name, v.Type, v.State = clip(v.Name, 100), clip(v.Type, 16), clip(v.State, 100)
	}
	return r
}

func (s *Server) registerServerLink() {
	s.handle("srv.authorize", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p apd.KeyParam
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		c, err := s.loadConfig()
		if err != nil {
			return nil, err
		}
		for _, x := range c.Servers {
			if x.PublicKey == p.PublicKey {
				return apd.Authorized{ID: x.ID}, nil
			}
		}
		return apd.Authorized{}, nil
	})

	s.handle("srv.pairing.add", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p apd.AddServerPairing
		if err := decode(raw, &p); err != nil {
			return nil, err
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
		// The same server asking again replaces its own request
		r := ServerRequest{ID: serverRequestID(p.PublicKey), PublicKey: p.PublicKey, MAC: clip(p.MAC, 17), Hostname: clip(p.Hostname, 64), Model: clip(p.Model, 64),
			OS: clip(p.OS, 64), Address: clip(p.Address, 64), RouterNonce: p.RouterNonce, Nonce: p.Nonce, Commitment: p.Commitment, Received: time.Now()}
		pub := priv.Public().(ed25519.PublicKey)
		if _, err := r.code(pub); err != nil {
			return nil, Userf("Invalid pairing request: %v", err)
		}
		reqs := s.serverRequests(c, pub)
		if len(reqs) >= maxPendingPairings && !slices.ContainsFunc(reqs, func(x ServerPairing) bool { return x.ID == r.ID }) {
			return nil, Userf("Too many servers are waiting.")
		}
		b, err := json.MarshalIndent(r, "", "  ")
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(s.Path(serverPairings), 0o755); err != nil {
			return nil, err
		}
		return nil, config.WriteFileAtomic(filepath.Join(s.Path(serverPairings), r.ID+".json"), b, 0o644)
	})

	s.handle("srv.pairing.status", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p apd.KeyParam
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		c, err := s.loadConfig()
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(c.Servers, func(x config.Server) bool { return x.PublicKey == p.PublicKey }) {
			return apd.PairStatus{State: apd.PairPaired}, nil
		}
		r, err := readJSONFile[ServerRequest](filepath.Join(s.Path(serverPairings), serverRequestID(p.PublicKey)+".json"))
		if err == nil && time.Since(r.Received) < pairingMaxAge {
			return apd.PairStatus{State: apd.PairWaiting}, nil
		}
		return apd.PairStatus{State: apd.PairUnknown}, nil
	})

	s.handle("srv.orders", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ID string `json:"id"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		s.mu.Lock()
		c, err := s.loadConfig()
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		x := c.ServerByID(p.ID)
		if x == nil {
			return nil, Userf("unknown server")
		}
		now := time.Now()
		s.live.mu.Lock()
		s.live.polled[x.ID] = now
		s.live.mu.Unlock()
		return s.ordersFor(c, *x, now), nil
	})

	s.handle("srv.report", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p apd.ServerReport
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		s.mu.Lock()
		c, err := s.loadConfig()
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		x := c.ServerByID(p.ID)
		if x == nil {
			return nil, Userf("unknown server")
		}
		rep, now, stay := cleanReport(p.Report), time.Now(), false
		s.live.addLoad(x.ID, rep.Samples, now)
		rep.Samples = nil
		err = s.serverStore().Update(x.ID, func(st *servers.State) error {
			stay = rep.Going && (st.Hold.After(now) || s.backupNeeds(c, *x) || s.jobsNeed(*x) || s.consoleOpen(x.ID))
			rep.Going = rep.Going && !stay
			st.Accept(rep, now)
			return nil
		})
		if rep.Going {
			s.live.mu.Lock()
			delete(s.live.off, x.ID)
			s.live.mu.Unlock()
		}
		s.takeHostKey(c, *x, rep)
		return apd.ServerReportReply{Stay: stay}, err
	})
}
