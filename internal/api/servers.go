// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"fmt"
	"net/http"

	"vanilla-router/internal/netboot"
	"vanilla-router/internal/servers"
)

// Servers with vanilla-server (PLAN.md 3.13). The helper validates everything.
func (s *Server) registerServers() {
	s.route("GET /api/servers", s.get("servers.get"))
	s.route("GET /api/servers/load", s.get("servers.load.get"))
	s.route("GET /api/servers/script", s.get("servers.script"))
	for path, a := range map[string][2]string{
		"pair":   {"servers.pair", "The server is connected."},
		"reject": {"servers.reject", "Request rejected."},
		"set":    {"servers.set", "Saved."},
		"remove": {"servers.remove", "Server removed."},
		"wake":   {"servers.wake", "The server is being switched on. That can take several minutes."},
		"off":    {"servers.off", "The server is asked to switch off."},
		"hold":   {"servers.hold", "Saved."},

		"console/open":  {"servers.console.open", ""},
		"console/read":  {"servers.console.read", ""},
		"console/write": {"servers.console.write", ""},
		"console/close": {"servers.console.close", ""},
	} {
		s.route("POST /api/servers/"+path, s.forward(a[0], a[1]))
	}
}

// Jobs for the servers (PLAN.md 3.13.3).
func (s *Server) registerJobs() {
	s.route("GET /api/jobs", s.get("jobs.get"))
	for path, a := range map[string][2]string{
		"run":    {"jobs.run", "The job is in the queue."},
		"save":   {"jobs.save", "Saved."},
		"delete": {"jobs.delete", "Job deleted."},
		"start":  {"jobs.start", "The job is in the queue."},
		"cancel": {"jobs.cancel", "The job is being cancelled."},
		"remove": {"jobs.remove", "Removed."},
		"log":    {"jobs.log.get", ""},
	} {
		s.route("POST /api/jobs/"+path, s.forward(a[0], a[1]))
	}
}

// Remote management: iLO, iDRAC and others (PLAN.md 3.13.6).
func (s *Server) registerBMC() {
	s.route("GET /api/bmc", s.get("bmc.get"))
	for path, a := range map[string][2]string{
		"status": {"bmc.status", ""},
		"find":   {"bmc.find", ""},
		"probe":  {"bmc.probe", ""},
		"save":   {"bmc.save", "Saved."},
		"remove": {"bmc.remove", "Remote management removed."},
		"power":  {"bmc.power", "Done. The server may need a moment."},
		"eject":  {"bmc.eject", "The boot medium was removed."},
		"setup":  {"bmc.setup", "The server is being started from the boot medium."},
	} {
		s.route("POST /api/bmc/"+path, s.forward(a[0], a[1]))
	}
}

// Installing a server over the network (PLAN.md 3.13.5).
func (s *Server) registerNetboot() {
	s.route("GET /api/netboot", s.get("netboot.get"))
	for path, a := range map[string][2]string{
		"start":  {"netboot.start", "The installation is being prepared."},
		"choose": {"netboot.choose", "The installation begins."},
		"retry":  {"netboot.retry", "The server tries again."},
		"cancel": {"netboot.cancel", ""},
	} {
		s.route("POST /api/netboot/"+path, s.forward(a[0], a[1]))
	}
	// From the server that is being installed, without login: the helper checks the token it was started with
	s.mux.HandleFunc("POST "+netboot.ReportPath, func(w http.ResponseWriter, r *http.Request) {
		var in netboot.Report
		if !readJSON(w, r, &in) {
			return
		}
		in.Peer = clientIP(r)
		var out netboot.Answer
		if err := s.call(r, "netboot.report", in, &out); err != nil {
			s.helperError(w, err)
			return
		}
		writeJSON(w, out)
	})
}

// serverHints reports broken disks and waiting servers on the overview.
func (s *Server) serverHints(r *http.Request, add func(level, title, text, link string)) {
	var b struct {
		Pairing []struct{} `json:"pairing"`
		Servers []struct {
			Name   string          `json:"name"`
			Report *servers.Report `json:"report"`
		} `json:"servers"`
	}
	if s.call(r, "servers.brief.get", nil, &b) != nil {
		return
	}
	if len(b.Pairing) > 0 {
		add("info", "A server wants to connect", "", "#/servers")
	}
	for _, x := range b.Servers {
		if x.Report == nil {
			continue
		}
		for _, v := range x.Report.Health.Volumes {
			if v.Bad {
				add("warn", fmt.Sprintf("Disk problem on the server %s", x.Name), v.Name+": "+v.State, "#/servers")
			}
		}
	}
}
