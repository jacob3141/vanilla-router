// SPDX-License-Identifier: AGPL-3.0-or-later

package apd

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"time"

	"vanilla-router/internal/pairing"
	"vanilla-router/internal/servers"
)

// Servers with the package vanilla-server (PLAN.md 3.13) use the same listener as the access points, with paths and
// helper actions (srv.*) of their own: a key paired as an AP is no server and the other way round.

// Helper parameters and results (internal/helper/servers_link.go).
type (
	// AddServerPairing is the parameter of srv.pairing.add.
	AddServerPairing struct {
		servers.PairCommit
		PublicKey   string `json:"public_key"`
		RouterNonce string `json:"router_nonce"`
		Nonce       string `json:"nonce"`
		Address     string `json:"address"`
	}
	// ServerJob is the parameter of srv.job.
	ServerJob struct {
		ID     string            `json:"id"`
		Report servers.JobReport `json:"report"`
	}
	// ServerReport is the parameter of srv.report.
	ServerReport struct {
		ID     string         `json:"id"`
		Report servers.Report `json:"report"`
	}
	// ServerReportReply says whether a server that wants to switch off has to stay after all.
	ServerReportReply struct {
		Stay bool `json:"stay"`
	}
)

type serverSession struct {
	commit servers.PairCommit
	nonce  string
	made   time.Time
}

func (s *Server) registerServers(m *http.ServeMux) {
	s.serverSessions = map[string]*serverSession{}
	m.HandleFunc("POST /v1/server/pair/commit", s.withKey(s.serverCommit))
	m.HandleFunc("POST /v1/server/pair/reveal", s.withKey(s.serverReveal))
	m.HandleFunc("GET /v1/server/pair/status", s.withKey(s.serverPairStatus))
	m.HandleFunc("GET /v1/server/orders", s.withPaired("srv.authorize", s.serverOrders))
	m.HandleFunc("POST /v1/server/report", s.withPaired("srv.authorize", s.serverReport))
	m.HandleFunc("GET /v1/server/setup", s.withPaired("srv.authorize", s.serverSetup))
	m.HandleFunc("POST /v1/server/job", s.withPaired("srv.authorize", s.serverJob))
	m.HandleFunc("GET /v1/server/console", s.withPaired("srv.authorize", s.serverConsole))
}

// serverSetup tells a server what it is for. It is asked by a person at that server, never by the service.
func (s *Server) serverSetup(w http.ResponseWriter, r *http.Request, id string) {
	var o servers.Setup
	if err := s.Backend.Call(r.Context(), "srv.setup", map[string]string{"id": id}, &o); err != nil {
		s.Log.Warn("setup", "server", id, "err", err)
		fail(w, http.StatusServiceUnavailable, "try again later")
		return
	}
	reply(w, o)
}

// maxJobBody: JSON writes some characters of the output as six.
const maxJobBody = 6*servers.JobLogMax + 8<<10

func (s *Server) serverJob(w http.ResponseWriter, r *http.Request, id string) {
	var p servers.JobReport
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJobBody)).Decode(&p); err != nil {
		fail(w, http.StatusBadRequest, "unreadable request")
		return
	}
	if err := s.Backend.Call(r.Context(), "srv.job", ServerJob{ID: id, Report: p}, nil); err != nil {
		s.Log.Warn("job", "server", id, "err", err)
		fail(w, http.StatusServiceUnavailable, "try again later")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// readLoose accepts unknown fields: servers and router are updated at different times.
func readLoose(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(v); err != nil {
		fail(w, http.StatusBadRequest, "unreadable request")
		return false
	}
	return true
}

func (s *Server) serverCommit(w http.ResponseWriter, r *http.Request, key string) {
	var p servers.PairCommit
	if !readLoose(w, r, &p) {
		return
	}
	if b, err := hex.DecodeString(p.Commitment); err != nil || len(b) != 32 {
		fail(w, http.StatusBadRequest, "invalid commitment")
		return
	}
	n, err := pairing.Nonce()
	if err != nil {
		fail(w, http.StatusInternalServerError, "no random values")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, se := range s.serverSessions {
		if time.Since(se.made) > sessionAge {
			delete(s.serverSessions, k)
		}
	}
	if _, again := s.serverSessions[key]; !again && len(s.serverSessions) >= maxSessions {
		fail(w, http.StatusTooManyRequests, "too many waiting servers")
		return
	}
	se := &serverSession{commit: p, nonce: hex.EncodeToString(n), made: time.Now()}
	s.serverSessions[key] = se
	reply(w, PairCommitReply{RouterNonce: se.nonce})
}

func (s *Server) serverReveal(w http.ResponseWriter, r *http.Request, key string) {
	var p PairReveal
	if !readLoose(w, r, &p) {
		return
	}
	s.mu.Lock()
	se := s.serverSessions[key]
	delete(s.serverSessions, key) // one try per commitment
	s.mu.Unlock()
	if se == nil {
		fail(w, http.StatusConflict, "no pairing in progress")
		return
	}
	req := AddServerPairing{PairCommit: se.commit, PublicKey: key, RouterNonce: se.nonce, Nonce: p.APNonce}
	req.Address, _, _ = net.SplitHostPort(r.RemoteAddr)
	if err := s.Backend.Call(r.Context(), "srv.pairing.add", req, nil); err != nil {
		s.Log.Warn("pairing refused", "err", err)
		fail(w, http.StatusBadRequest, "pairing refused")
		return
	}
	reply(w, PairStatus{State: PairWaiting})
}

func (s *Server) serverPairStatus(w http.ResponseWriter, r *http.Request, key string) {
	var st PairStatus
	if err := s.Backend.Call(r.Context(), "srv.pairing.status", KeyParam{key}, &st); err != nil {
		fail(w, http.StatusServiceUnavailable, "try again later")
		return
	}
	reply(w, st)
}

// serverOrders is a long poll: it answers as soon as the orders are other than those the server has.
func (s *Server) serverOrders(w http.ResponseWriter, r *http.Request, id string) {
	have := r.URL.Query().Get("have")
	ctx, cancel := context.WithTimeout(r.Context(), s.Wait)
	defer cancel()
	for {
		var o servers.Orders
		if err := s.Backend.Call(r.Context(), "srv.orders", map[string]string{"id": id}, &o); err != nil {
			if r.Context().Err() == nil {
				s.Log.Warn("orders", "server", id, "err", err)
			}
			fail(w, http.StatusServiceUnavailable, "try again later")
			return
		}
		if o.Revision != have {
			reply(w, o)
			return
		}
		select {
		case <-ctx.Done():
			w.WriteHeader(http.StatusNoContent)
			return
		case <-time.After(s.Poll):
		}
	}
}

// serverReport answers 409 if a server announces that it switches off, but the router needs it.
func (s *Server) serverReport(w http.ResponseWriter, r *http.Request, id string) {
	var p servers.Report
	if !readLoose(w, r, &p) {
		return
	}
	var res ServerReportReply
	if err := s.Backend.Call(r.Context(), "srv.report", ServerReport{ID: id, Report: p}, &res); err != nil {
		s.Log.Warn("report", "server", id, "err", err)
		fail(w, http.StatusServiceUnavailable, "try again later")
		return
	}
	if res.Stay {
		fail(w, http.StatusConflict, "please stay on")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
