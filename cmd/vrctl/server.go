// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"vanilla-router/internal/helper"
)

const serverUsage = `Usage: vrctl server list               show the servers with vanilla-server
       vrctl server wake <server>      switch a server on
       vrctl server off [-force] <server>  switch it off, -force also if something needs it
       vrctl server hold <server> <time>|off   keep it on, for example 3h
<server> is the name or the ID from the list. Needs root.`

// cmdServer uses the same actions as the web interface, so both always agree.
func cmdServer(args []string) error {
	if len(args) == 0 {
		return errors.New(serverUsage)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cl := &helper.Client{Socket: "/run/vr-webui/helper.sock"}
	var l struct {
		Servers []helper.ServerInfo `json:"servers"`
	}
	if err := cl.Call(ctx, "servers.brief.get", nil, &l); err != nil {
		return err
	}
	if args[0] == "list" && len(args) == 1 {
		if len(l.Servers) == 0 {
			fmt.Println("No servers.")
		}
		for _, x := range l.Servers {
			state := "off or not reachable"
			switch {
			case x.Going:
				state = "switching off"
			case x.Online:
				state = "on"
			case x.Waking:
				state = "being switched on"
			}
			fmt.Printf("%s  %s  %s\n", x.ID, x.Name, state)
			if x.Online && x.Report != nil {
				for _, r := range x.Report.Reasons {
					fmt.Printf("  needed: %s %s\n", r.Kind, r.Detail)
				}
			}
		}
		return nil
	}
	action, rest, force := args[0], args[1:], false
	if len(rest) > 0 && rest[0] == "-force" {
		force, rest = true, rest[1:]
	}
	if len(rest) == 0 {
		return errors.New(serverUsage)
	}
	id := ""
	for _, x := range l.Servers {
		if x.ID == rest[0] || x.Name == rest[0] {
			id = x.ID
		}
	}
	if id == "" {
		return fmt.Errorf("unknown server %q", rest[0])
	}
	switch {
	case action == "wake" && len(rest) == 1:
		return cl.Call(ctx, "servers.wake", map[string]any{"id": id}, nil)
	case action == "off" && len(rest) == 1:
		return cl.Call(ctx, "servers.off", map[string]any{"id": id, "force": force}, nil)
	case action == "hold" && len(rest) == 2:
		min := 0
		if rest[1] != "off" {
			d, err := time.ParseDuration(rest[1])
			if err != nil || d < time.Minute {
				return errors.New("please give a time, for example 3h or 90m")
			}
			min = int(d.Minutes())
		}
		return cl.Call(ctx, "servers.hold", map[string]any{"id": id, "minutes": min}, nil)
	}
	return errors.New(serverUsage)
}
