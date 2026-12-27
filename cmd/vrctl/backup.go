// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"vanilla-router/internal/backup"
	"vanilla-router/internal/config"
)

const backupUsage = `Usage: vrctl backup list          show the servers and the backups on them (as of the last connection)
       vrctl backup run <server>  back up now, <server> is the ID from the list
       vrctl backup job           run the job written down by the web interface (for vr-backup-job.service)`

func cmdBackup(args []string) error {
	if len(args) == 0 {
		return errors.New(backupUsage)
	}
	st := backup.Store{State: backup.StateDir, Run: backup.RunDir}
	if args[0] == "list" && len(args) == 1 {
		c, err := config.Load(config.Path)
		if err != nil {
			return err
		}
		if c.Backup == nil {
			fmt.Println("No backup servers.")
			return nil
		}
		for _, s := range c.Backup.Servers {
			x := st.Load(s.ID)
			fmt.Printf("%s  %s (%s)\n", s.ID, s.Name, s.Host)
			if x.Error != "" {
				fmt.Printf("  last error: %s\n", x.Error)
			}
			for _, v := range x.Versions {
				fmt.Printf("  %s  %s  %s\n", v.Created.Local().Format(time.DateTime), v.RouterName, v.ID)
			}
		}
		return nil
	}
	if os.Geteuid() != 0 {
		return errors.New("backup needs root")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	e := &backup.Engine{Store: st, Secrets: backup.SecretsDir, Version: version,
		Log: func(f string, a ...any) { fmt.Printf(f+"\n", a...) }}
	switch {
	case args[0] == "run" && len(args) == 2:
		return e.Run(ctx, args[1])
	case args[0] == "job" && len(args) == 1:
		return e.Request(ctx)
	}
	return errors.New(backupUsage)
}
