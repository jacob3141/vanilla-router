// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"syscall"

	"vanilla-router/internal/pty"
	"vanilla-router/internal/servers"
)

// dryConsole is a shell of the test instance's own user instead of a login prompt.
func dryConsole(ctx context.Context, c servers.Console) (io.ReadWriteCloser, error) {
	master, slave, err := pty.Open()
	if err != nil {
		return nil, err
	}
	defer slave.Close()
	pty.SetSize(master, c.Rows, c.Cols)
	cmd := exec.CommandContext(ctx, "sh")
	cmd.Env = append(os.Environ(), "TERM=xterm-256color")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		master.Close()
		return nil, err
	}
	go cmd.Wait()
	return master, nil
}
