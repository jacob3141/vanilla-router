// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"vanilla-router/internal/config"
	"vanilla-router/internal/helper"
	"vanilla-router/internal/servers"
)

const jobUsage = `Usage: vrctl job list                     show the jobs, the newest last
       vrctl job run [options] <server> [-- <arguments>]   start a job
       vrctl job log <job>                 show its output
       vrctl job cancel <job>              stop it
       vrctl job start <job>               start a saved job, or repeat one from the list
<server> is a name or an ID, <job> an ID from the list. Needs root.
A program is read from standard input, a container is named with -image:
  echo 'make -C project' | vrctl job run -name Build -wait server1
  vrctl job run -image debian:stable server1 -- ls -l /work
Options of run:`

// cmdJob uses the same actions as the web interface.
func cmdJob(args []string) error {
	fl := flag.NewFlagSet("run", flag.ContinueOnError)
	name := fl.String("name", "", "name for the list")
	image := fl.String("image", "", "run this container image")
	cpus := fl.Int("cpus", 0, "at most this many processors, 0 = no limit")
	memory := fl.Int("memory", 0, "at most this much memory in MB, 0 = no limit")
	timeout := fl.Duration("timeout", 0, "stop after this time, for example 2h, 0 = no limit")
	wait := fl.Bool("wait", false, "wait for the end, show the output, and fail if the job failed")
	usage := func() error {
		var b strings.Builder
		fl.SetOutput(&b)
		fl.PrintDefaults()
		return errors.New(jobUsage + "\n" + strings.TrimRight(b.String(), "\n"))
	}
	if len(args) == 0 {
		return usage()
	}
	ctx := context.Background()
	cl := &helper.Client{Socket: "/run/vr-webui/helper.sock"}
	var l struct {
		Servers []struct{ ID, Name string } `json:"servers"`
		Saved   []helper.SavedJob           `json:"saved"`
		Runs    []helper.JobRun             `json:"runs"`
	}
	load := func() error { return cl.Call(ctx, "jobs.get", nil, &l) }
	if err := load(); err != nil {
		return err
	}
	action, rest := args[0], args[1:]
	switch {
	case action == "list" && len(rest) == 0:
		for _, j := range l.Saved {
			when := ""
			if !j.Next.IsZero() {
				when = "next " + j.Next.Format("2006-01-02 15:04")
			}
			fmt.Printf("%s  saved      %-24s %s\n", j.ID, j.Name, when)
		}
		for _, r := range slices.Backward(l.Runs) {
			fmt.Printf("%s  %-9s  %-24s %s  %s\n", r.ID, r.State, r.Job.Name, r.Created.Local().Format("2006-01-02 15:04"), r.ServerName)
		}
		return nil
	case slices.Contains([]string{"cancel", "start"}, action) && len(rest) == 1:
		return cl.Call(ctx, "jobs."+action, map[string]string{"id": rest[0]}, nil)
	case action == "log" && len(rest) == 1:
		return printJobLog(ctx, cl, rest[0])
	case action != "run":
		return usage()
	}
	fl.SetOutput(io.Discard)
	if err := fl.Parse(rest); err != nil || fl.NArg() < 1 {
		return usage()
	}
	j := config.Job{Name: *name, Kind: config.JobProgram, Image: *image, CPUs: *cpus, Memory: *memory, Timeout: int((*timeout + time.Minute - 1) / time.Minute)}
	i := slices.IndexFunc(l.Servers, func(x struct{ ID, Name string }) bool { return x.ID == fl.Arg(0) || x.Name == fl.Arg(0) })
	if i < 0 {
		return fmt.Errorf("the server %q does not take jobs", fl.Arg(0))
	}
	j.Server = l.Servers[i].ID
	words := fl.Args()[1:]
	if len(words) > 0 && words[0] == "--" {
		words = words[1:]
	}
	if j.Image != "" {
		j.Kind = config.JobContainer
		for i, w := range words {
			words[i] = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
		}
		j.Command = strings.Join(words, " ")
	} else {
		if len(words) > 0 {
			return errors.New("a program is read from standard input")
		}
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 64<<10))
		if err != nil {
			return err
		}
		j.Command = string(b)
	}
	if j.Name == "" {
		j.Name = "vrctl " + time.Now().Format("2006-01-02 15:04")
	}
	var res struct {
		ID string `json:"id"`
	}
	if err := cl.Call(ctx, "jobs.run", j, &res); err != nil {
		return err
	}
	if !*wait {
		fmt.Println(res.ID)
		return nil
	}
	for {
		time.Sleep(2 * time.Second)
		if err := load(); err != nil {
			return err
		}
		i := slices.IndexFunc(l.Runs, func(r helper.JobRun) bool { return r.ID == res.ID })
		if i < 0 {
			return errors.New("the job was removed")
		}
		r := l.Runs[i]
		if r.Active() {
			continue
		}
		if err := printJobLog(ctx, cl, r.ID); err != nil {
			return err
		}
		if r.State != servers.JobDone {
			return fmt.Errorf("job %s: exit code %d %s", r.State, r.Exit, r.Error)
		}
		return nil
	}
}

func printJobLog(ctx context.Context, cl *helper.Client, id string) error {
	var res struct {
		Log string `json:"log"`
	}
	if err := cl.Call(ctx, "jobs.log.get", map[string]string{"id": id}, &res); err != nil {
		return err
	}
	fmt.Print(res.Log)
	return nil
}
