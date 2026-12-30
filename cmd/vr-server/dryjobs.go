// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"fmt"
	"strings"
	"time"

	"vanilla-router/internal/servers"
	"vanilla-router/internal/srvagent"
)

// dryJobs plays jobs for the test instance: each takes 20 seconds, and one that contains "exit 1" fails.
type dryJobs map[string]*dryJob

type dryJob struct {
	name, command string
	start         time.Time
}

func (d dryJobs) states() []srvagent.JobState {
	out := []srvagent.JobState{}
	for id, j := range d {
		s := srvagent.JobState{ID: id, Name: j.name, State: servers.JobRunning}
		if time.Since(j.start) > 20*time.Second {
			s.State = servers.JobDone
			if strings.Contains(j.command, "exit 1") {
				s.State, s.Exit = servers.JobFailed, 1
			}
		}
		out = append(out, s)
	}
	return out
}

func (d dryJobs) handle(r srvagent.Request) srvagent.Response {
	switch r.Action {
	case "job.start":
		d[r.Job.ID] = &dryJob{r.Job.Name, r.Job.Command + r.Job.Image, time.Now()}
	case "job.stop", "job.clean":
		delete(d, r.ID)
	case "job.log":
		if j := d[r.ID]; j != nil {
			var b strings.Builder
			for i := range min(int(time.Since(j.start).Seconds()), 20) {
				fmt.Fprintf(&b, "step %d of 20\n", i+1)
			}
			return srvagent.Response{Log: b.String()}
		}
	}
	return srvagent.Response{}
}
