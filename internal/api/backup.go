// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"net/http"
	"time"
)

// Backup servers (F-ADD-03). The helper validates everything, private keys never come here.
func (s *Server) registerBackup() {
	s.route("GET /api/backup", s.get("backup.get"))
	for path, a := range map[string][2]string{
		"server":          {"backup.server.set", "Saved."},
		"server/delete":   {"backup.server.delete", "Backup server removed. The backups on it stay."},
		"server/newkey":   {"backup.server.newkey", "New key created. Please run the setup command on the server again."},
		"server/script":   {"backup.server.script", ""},
		"server/scan":     {"backup.server.scan", ""},
		"server/trust":    {"backup.server.trust", "Fingerprint confirmed."},
		"server/check":    {"backup.server.check", ""},
		"server/online":   {"backup.server.online.get", ""},
		"server/wake":     {"backup.server.wake", "Wake packet sent. It can take several minutes until the server answers."},
		"server/poweroff": {"backup.server.poweroff", "The server is shutting down."},
		"run":             {"backup.run", "Backup started."},
		"refresh":         {"backup.refresh", "Reading the backups from the server."},
		"restore":         {"backup.restore", "Restore started."},
		"cancel":          {"backup.cancel", "The job is being cancelled."},
		"recovery/export": {"backup.recovery.export", ""},
		"recovery/import": {"backup.recovery.import", "Recovery file read."},
	} {
		s.route("POST /api/backup/"+path, s.forward(a[0], a[1]))
	}
}

// backupHints reports failed and missing backups on the overview.
func (s *Server) backupHints(r *http.Request, add func(level, title, text, link string)) {
	var b struct {
		Servers []struct {
			Name     string `json:"name"`
			HostKey  string `json:"host_key"`
			Schedule bool   `json:"schedule"`
			State    struct {
				Since    time.Time `json:"since"`
				LastOK   time.Time `json:"last_ok"`
				Error    string    `json:"error"`
				Warnings []string  `json:"warnings"`
			} `json:"state"`
		} `json:"servers"`
	}
	if s.call(r, "backup.get", nil, &b) != nil {
		return
	}
	for _, x := range b.Servers {
		last := x.State.LastOK
		if last.IsZero() {
			last = x.State.Since
		}
		switch {
		case x.HostKey == "":
			add("info", "The backup server "+x.Name+" is not set up yet", "", "#/backup")
		case x.State.Error != "":
			add("warn", "The last backup to "+x.Name+" failed", x.State.Error, "#/backup")
		case x.Schedule && !last.IsZero() && time.Since(last) > 8*24*time.Hour:
			add("warn", "No backup to "+x.Name+" for more than a week", "", "#/backup")
		}
	}
}
