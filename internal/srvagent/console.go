// SPDX-License-Identifier: AGPL-3.0-or-later

package srvagent

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"vanilla-router/internal/apd"
	"vanilla-router/internal/pty"
	"vanilla-router/internal/servers"
)

// The console (PLAN.md 3.13.8) is the login prompt of this computer, as on its own screen. The router neither gets nor needs
// an account here. Only if the owner allowed it with `vr-server setup`.

const maxConsoles = 4

// syncConsoles opens the consoles the router asks for. Each lives on its own until one side ends it.
func (a *Agent) syncConsoles(ctx context.Context, list []servers.Console) {
	if a.OpenConsole == nil {
		return
	}
	for _, c := range list {
		if a.consoles[c.ID] {
			continue
		}
		a.consoles[c.ID] = true
		client, host := *a.client, a.host
		client.Timeout = 0 // a console may last for hours
		go func() {
			if err := a.console(ctx, &client, host, c); err != nil && ctx.Err() == nil {
				a.Log.Warn("console", "err", err)
			}
		}()
	}
}

func (a *Agent) console(ctx context.Context, client *http.Client, host string, c servers.Console) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+host+"/v1/server/console?id="+url.QueryEscape(c.ID), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", apd.ConsoleProtocol)
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	router, ok := res.Body.(io.ReadWriteCloser)
	if res.StatusCode != http.StatusSwitchingProtocols || !ok {
		return fmt.Errorf("the router did not answer as expected (%d)", res.StatusCode)
	}
	local, err := a.OpenConsole(ctx, c)
	if err != nil {
		fmt.Fprintf(router, "%s\r\n", err)
		return err
	}
	defer local.Close()
	a.Log.Info("console opened from the router")
	join(router, local)
	a.Log.Info("console closed")
	return nil
}

// join passes everything on in both directions until one side ends.
func join(x, y io.ReadWriteCloser) {
	var wg sync.WaitGroup
	for _, d := range [][2]io.ReadWriteCloser{{x, y}, {y, x}} {
		wg.Go(func() {
			io.Copy(d[0], d[1])
			x.Close()
			y.Close()
		})
	}
	wg.Wait()
}

type consoleConn struct {
	io.Reader
	net.Conn
}

func (c consoleConn) Read(b []byte) (int, error) { return c.Reader.Read(b) }

// OpenConsole asks the helper for a console. After its answer the connection is the terminal itself.
func OpenConsole(ctx context.Context, socket string, size servers.Console) (io.ReadWriteCloser, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, err
	}
	c.SetDeadline(time.Now().Add(30 * time.Second))
	r := bufio.NewReader(c)
	var res Response
	if err = json.NewEncoder(c).Encode(Request{Action: "console", Console: &size}); err == nil {
		var l []byte
		if l, err = r.ReadSlice('\n'); err == nil {
			err = json.Unmarshal(l, &res)
		}
	}
	if err == nil && res.Error != "" {
		err = errors.New(res.Error)
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	c.SetDeadline(time.Time{})
	return consoleConn{r, c}, nil
}

// consoleArgs starts a login prompt in a unit of its own, like the one on the screen (getty@.service): this service has far
// too few rights for somebody who signs in.
func consoleArgs(unit, tty string, c servers.Console) []string {
	a := []string{"--quiet", "--wait", "--collect", "--service-type=exec", "--unit=" + unit, "--description=Console from the router",
		"--setenv=TERM=xterm-256color"}
	for _, p := range []string{"StandardInput=tty", "StandardOutput=tty", "StandardError=tty", "TTYPath=" + tty, "TTYRows=" + strconv.Itoa(c.Rows),
		"TTYColumns=" + strconv.Itoa(c.Cols), "KillMode=process", "SendSIGHUP=yes", "IgnoreSIGPIPE=no", "TimeoutStopSec=5s"} {
		a = append(a, "--property="+p)
	}
	return append(a, "--", "/usr/bin/login")
}

// serveConsole answers the request "console" and then is the terminal until one side ends.
func (h *Helper) serveConsole(ctx context.Context, conn net.Conn, r io.Reader, size *servers.Console) {
	fail := func(s string) { json.NewEncoder(conn).Encode(Response{Error: s}) }
	t, err := loadTasks(h.Root + TasksFile)
	switch {
	case err != nil || !t.Console:
		fail("The console has to be allowed on the server first: sudo vr-server setup")
		return
	case size == nil || !servers.ValidSize(size.Rows, size.Cols):
		fail("invalid size")
		return
	}
	if h.consoles.Add(1) > maxConsoles {
		h.consoles.Add(-1)
		fail("Too many open terminals, please close one.")
		return
	}
	defer h.consoles.Add(-1)
	master, slave, err := pty.Open()
	if err != nil {
		h.Log.Error("console", "err", err)
		fail("No terminal could be opened.")
		return
	}
	defer master.Close()
	defer slave.Close()
	pty.SetSize(master, size.Rows, size.Cols)
	var b [6]byte
	rand.Read(b[:])
	unit := "vr-console-" + hex.EncodeToString(b[:]) + ".service"
	start := h.startConsole
	if start == nil {
		start = func(unit, tty string, c servers.Console) *exec.Cmd {
			cmd := exec.Command("systemd-run", consoleArgs(unit, tty, c)...)
			cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C.UTF-8"}
			return cmd
		}
	}
	cmd := start(unit, slave.Name(), *size)
	if err := cmd.Start(); err != nil {
		h.Log.Error("console", "err", err)
		fail("The terminal could not be started.")
		return
	}
	h.Log.Info("console", "unit", unit)
	var ended atomic.Bool
	done := make(chan struct{})
	go func() {
		cmd.Wait()
		ended.Store(true)
		time.Sleep(200 * time.Millisecond) // the last output
		close(done)
	}()
	json.NewEncoder(conn).Encode(Response{})
	conn.SetDeadline(time.Time{})
	gone := make(chan struct{})
	go func() { // typed → terminal
		defer close(gone)
		io.Copy(master, r)
	}()
	go func() {
		b := make([]byte, 32<<10)
		for {
			n, err := master.Read(b)
			if n > 0 {
				if _, err := conn.Write(b[:n]); err != nil {
					return
				}
			}
			if err != nil {
				if ended.Load() || ctx.Err() != nil {
					return
				}
				time.Sleep(50 * time.Millisecond) // login takes the terminal away from everybody for a moment (vhangup)
			}
		}
	}()
	select {
	case <-done:
	case <-gone:
	case <-ctx.Done():
	}
	if !ended.Load() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if _, err := h.Cmd.Run(sctx, "systemctl", "stop", unit); err != nil {
			h.Log.Warn("console", "unit", unit, "err", err)
		}
	}
	h.Log.Info("console closed", "unit", unit)
}
