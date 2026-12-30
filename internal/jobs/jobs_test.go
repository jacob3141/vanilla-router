// SPDX-License-Identifier: AGPL-3.0-or-later

package jobs

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"vanilla-router/internal/config"
	"vanilla-router/internal/servers"
)

func job(name string) config.Job {
	return config.Job{Name: name, Server: "srv1", Kind: config.JobProgram, Command: "true"}
}

func ids(o []servers.JobOrder) string {
	var s []string
	for _, x := range o {
		s = append(s, fmt.Sprintf("%s:%v:%v", x.ID, x.Started, x.Cancel))
	}
	return strings.Join(s, " ")
}

func TestQueue(t *testing.T) {
	s := &Store{Dir: t.TempDir()}
	now := time.Now()
	orders := func(n int) string {
		d, err := s.Load()
		if err != nil {
			t.Fatal(err)
		}
		return ids(d.Orders("srv1", n))
	}
	if err := s.Update(func(d *Data) error {
		for _, n := range []string{"a", "b", "c"} {
			if err := d.Add(n, job(n), false, now); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := orders(1); got != "a:false:false" {
		t.Errorf("one at a time: %s", got)
	}
	if got := orders(2); got != "a:false:false b:false:false" {
		t.Errorf("two at a time: %s", got)
	}
	s.Accept("other", servers.JobReport{ID: "a", State: servers.JobDone}, now)
	if got := orders(1); got != "a:false:false" {
		t.Errorf("another server ended the job: %s", got)
	}
	if err := s.Accept("srv1", servers.JobReport{ID: "a", State: servers.JobRunning, Log: "one\x1b[31m\n"}, now); err != nil {
		t.Fatal(err)
	}
	if got := orders(1); got != "a:true:false" || s.Log("a") != "one[31m\n" {
		t.Errorf("running: %s, log %q", got, s.Log("a"))
	}
	s.Update(func(d *Data) error { d.Cancel("b", now); return d.Cancel("a", now) })
	if got := orders(2); got != "a:true:true c:false:false" {
		t.Errorf("cancelled: %s", got)
	}
	if err := s.Remove("a"); err == nil {
		t.Error("a running job was removed")
	}
	s.Accept("srv1", servers.JobReport{ID: "a", State: servers.JobCancelled}, now)
	s.Accept("srv1", servers.JobReport{ID: "a", State: servers.JobDone}, now)
	d, _ := s.Load()
	if d.find("a").State != servers.JobCancelled || d.find("b").State != servers.JobCancelled {
		t.Errorf("%+v", d.Runs)
	}
	if err := s.Remove("a"); err != nil || s.Log("a") != "" {
		t.Error("not removed", err)
	}
	if err := s.Accept("srv1", servers.JobReport{ID: "c", State: "strange"}, now); err == nil {
		t.Error("unknown state accepted")
	}
}

func TestPrune(t *testing.T) {
	d := Data{}
	for i := range keepRuns + 5 {
		d.Runs = append(d.Runs, Run{ID: fmt.Sprint(i), State: servers.JobDone})
	}
	d.Runs[0].State = servers.JobRunning
	if gone := d.prune(); len(gone) != 4 || gone[0] != "1" || len(d.Runs) != keepRuns+1 {
		t.Errorf("gone %v, %d left", gone, len(d.Runs))
	}
}

func TestPlan(t *testing.T) {
	j := job("nightly")
	j.ID, j.Schedule, j.Time = "abcdefgh12", true, "02:00"
	d := Data{Marks: map[string]Mark{}}
	n := 0
	id := func() string { n++; return fmt.Sprint(n) }
	day := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	plan := func(at time.Time) int { return d.Plan([]config.Job{j}, id, at) }
	if plan(day) != 0 || plan(day.Add(time.Hour)) != 0 {
		t.Error("a new schedule is made up for")
	}
	if plan(day.Add(14*time.Hour)) != 1 || plan(day.Add(14*time.Hour+time.Minute)) != 0 {
		t.Error("not started exactly once at its time")
	}
	if plan(day.Add(38*time.Hour)) != 0 {
		t.Error("started while the last run is not finished")
	}
	d.Runs[0].State = servers.JobDone
	if plan(day.Add(39*time.Hour)) != 0 {
		t.Error("a skipped start is made up for")
	}
	if plan(day.Add(90*time.Hour)) != 1 {
		t.Error("missed starts are not made up for")
	}
	d.Plan(nil, id, day)
	if len(d.Marks) != 0 {
		t.Error("marks of removed jobs stay")
	}
}
