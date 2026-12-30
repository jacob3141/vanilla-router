// SPDX-License-Identifier: AGPL-3.0-or-later

package srvagent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"vanilla-router/internal/config"
	"vanilla-router/internal/servers"
)

// consoleHelper is the real helper with a shell instead of a login prompt.
func consoleHelper(t *testing.T, tasks string) (socket string, r *recorder) {
	t.Helper()
	root := t.TempDir()
	write(t, root+TasksFile, tasks)
	r = &recorder{out: map[string]string{"systemctl": ""}}
	h := &Helper{Cmd: r, Root: root, Socket: filepath.Join(root, "s"), UID: os.Getuid(), GID: os.Getgid(), Log: slog.New(slog.DiscardHandler)}
	h.startConsole = func(unit, tty string, c servers.Console) *exec.Cmd {
		f, err := os.OpenFile(tty, os.O_RDWR|syscall.O_NOCTTY, 0)
		if err != nil {
			t.Error(err)
			return exec.Command("false")
		}
		t.Cleanup(func() { f.Close() })
		cmd := exec.Command("sh")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = f, f, f
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		return cmd
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.Serve(ctx)
	for range 100 {
		if c, err := net.Dial("unix", h.Socket); err == nil {
			c.Close()
			return h.Socket, r
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("helper does not start")
	return "", nil
}

func (n *network) consoleOn() {
	n.t.Helper()
	n.must("servers.set", map[string]any{"id": n.id, "name": "box", "mac": "02:00:00:00:00:51", "shutdown": config.ShutdownWoken, "grace": 15, "tasks": map[string]any{"console": true}}, nil)
}

// From the page through router and connection to a real terminal on the server, and back.
func TestConsole(t *testing.T) {
	n := newNetwork(t)
	n.pair()
	sock, _ := consoleHelper(t, `{"console": true}`)
	f := &fakeServer{allowed: true, tasks: servers.Tasks{}}
	a := &Agent{Peer: n.peer, Cmd: f, Boot: "b1", Version: "1", Call: f.call, Log: slog.New(slog.DiscardHandler),
		Tick: 50 * time.Millisecond, Fast: 50 * time.Millisecond, Retry: 50 * time.Millisecond,
		OpenConsole: func(ctx context.Context, c servers.Console) (io.ReadWriteCloser, error) {
			return OpenConsole(ctx, sock, c)
		}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	n.until("online", func() bool { return n.one().Online && n.one().Report != nil })

	open := func() (string, error) {
		var r struct {
			ID string `json:"id"`
		}
		err := n.cl.Call(ctx, "servers.console.open", map[string]any{"server": n.id, "rows": 28, "cols": 110}, &r)
		return r.ID, err
	}
	if _, err := open(); err == nil {
		t.Fatal("opened although turned off on the router")
	}
	n.consoleOn()
	if _, err := open(); err == nil || !strings.Contains(err.Error(), "vr-server setup") {
		t.Fatalf("opened although not allowed on the server: %v", err)
	}
	if !n.one().Setup {
		t.Error("the page does not say that the server has to be set up")
	}
	f.mu.Lock()
	f.tasks.Console = true
	f.mu.Unlock()
	n.until("allowed", func() bool { r := n.one().Report; return r.Tasks != nil && r.Tasks.Console && !n.one().Setup })

	id, err := open()
	if err != nil {
		t.Fatal(err)
	}
	type reply struct {
		Data  []byte `json:"data"`
		Alive bool   `json:"alive"`
	}
	var all bytes.Buffer
	read := func() reply {
		var r reply
		n.must("servers.console.read", map[string]string{"id": id}, &r)
		all.Write(r.Data)
		return r
	}
	typed := func(s string) { n.must("servers.console.write", map[string]any{"id": id, "data": []byte(s)}, nil) }
	until := func(want string) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !strings.Contains(all.String(), want); {
			if time.Now().After(end) || !read().Alive {
				t.Fatalf("%q is missing in %q", want, all.String())
			}
		}
	}
	typed("stty size; echo mark$((40+2))\n")
	until("28 110")
	until("mark42")
	if err := n.cl.Call(ctx, "docker.term.write", map[string]any{"id": id, "data": []byte("x")}, nil); err == nil {
		t.Error("reachable as the terminal of a container")
	}
	// Nothing gets lost, however much it is
	typed("i=0; while [ $i -lt 30000 ]; do echo line-$i-0123456789; i=$((i+1)); done; echo the-$((1+1))-end\n")
	until("the-2-end")
	if c := strings.Count(all.String(), "-0123456789\r"); c != 30000 {
		t.Errorf("%d lines instead of 30000", c)
	}
	if len(ordersOf(n).Consoles) != 0 || !ordersOf(n).Need {
		t.Error("an open console does not keep the server on")
	}
	typed("exit\n")
	for r := read(); r.Alive; r = read() {
	}
	n.until("no longer needed", func() bool { return !ordersOf(n).Need })

	// Closed in the browser
	if id, err = open(); err != nil {
		t.Fatal(err)
	}
	all.Reset()
	typed("echo here$((1+1))\n")
	until("here2")
	n.must("servers.console.close", map[string]string{"id": id}, nil)
	if err := n.cl.Call(ctx, "servers.console.read", map[string]string{"id": id}, nil); err == nil {
		t.Error("still readable")
	}
}

func ordersOf(n *network) (o servers.Orders) {
	n.t.Helper()
	n.must("srv.orders", map[string]string{"id": n.id}, &o)
	return o
}

// A router that was taken over gets nothing the owner did not allow.
func TestConsoleRefused(t *testing.T) {
	ctx, size := context.Background(), servers.Console{Rows: 24, Cols: 80}
	sock, _ := consoleHelper(t, `{"jobs": "/srv/jobs"}`)
	if _, err := OpenConsole(ctx, sock, size); err == nil || !strings.Contains(err.Error(), "allowed") {
		t.Errorf("opened: %v", err)
	}
	sock, r := consoleHelper(t, `{"console": true}`)
	if _, err := OpenConsole(ctx, sock, servers.Console{Rows: 1, Cols: 80000}); err == nil {
		t.Error("absurd size accepted")
	}
	var open []io.Closer
	for range maxConsoles {
		c, err := OpenConsole(ctx, sock, size)
		if err != nil {
			t.Fatal(err)
		}
		open = append(open, c)
	}
	if _, err := OpenConsole(ctx, sock, size); err == nil {
		t.Error("no limit")
	}
	// The other actions still work meanwhile, and a closed connection ends its unit
	if _, err := CallHelper(ctx, sock, Request{Action: "look"}); err != nil {
		t.Error(err)
	}
	for _, c := range open {
		c.Close()
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		c, err := OpenConsole(ctx, sock, size)
		if err == nil {
			c.Close()
			break
		}
		if time.Now().After(end) {
			t.Fatal("closed consoles still count")
		}
	}
	if len(r.log) == 0 || !strings.HasPrefix(r.log[0], "systemctl stop vr-console-") {
		t.Errorf("%v", r.log)
	}
}

func TestConsoleArgs(t *testing.T) {
	a := consoleArgs("u.service", "/dev/pts/7", servers.Console{Rows: 28, Cols: 110})
	for _, w := range []string{"--unit=u.service", "--property=TTYPath=/dev/pts/7", "--property=TTYRows=28", "--property=TTYColumns=110"} {
		if !slices.Contains(a, w) {
			t.Errorf("%s is missing", w)
		}
	}
	if a[len(a)-2] != "--" || a[len(a)-1] != "/usr/bin/login" {
		t.Errorf("%v", a) // login without arguments always asks for user and password
	}
}

func TestLoad(t *testing.T) {
	root := t.TempDir()
	set := func(busy, idle, rx, sectors string) {
		write(t, root+"/proc/stat", "cpu  "+busy+" 0 0 "+idle+" 0 0 0 0 0 0\ncpu0 1 1 1 1 1 1 1 1\n")
		write(t, root+"/proc/net/dev", "Inter-|\n face |bytes\n  eno1: "+rx+" 1 0 0 0 0 0 0 500 1 0\n  br0: 999999 1 0 0 0 0 0 0 999999 1 0\n")
		write(t, root+"/proc/diskstats", "8 0 sda 1 0 "+sectors+" 0 1 0 0 0 0 0 0\n8 1 sda1 1 0 99999 0 1 0 99999 0 0 0 0\n")
	}
	write(t, root+"/sys/class/net/eno1/device/x", "")
	write(t, root+"/sys/class/net/br0/x", "")
	write(t, root+"/sys/block/sda/device/x", "")
	h := servers.Health{MemTotal: 1000, MemFree: 250}
	start := time.Unix(1_800_000_000, 0)
	var l loadHistory
	set("100", "100", "1000", "0")
	if l.look(root, h, start) != nil {
		t.Error("a value out of nothing")
	}
	set("125", "175", "11000", "20")
	s := l.look(root, h, start.Add(10*time.Second))
	if s == nil || *s != (servers.Sample{1_800_000_010, 250, 750, 1000, 0, 1024, 0}) {
		t.Fatalf("%v", s)
	}
	set("0", "0", "0", "0") // counters that start again
	if s := l.look(root, h, start.Add(20*time.Second)); s[1] != 0 || s[3] != 0 {
		t.Errorf("%v", s)
	}
	for i := range 3000 {
		l.look(root, h, start.Add(time.Duration(i+1)*time.Minute))
	}
	if len(l.list) != servers.MaxSamples || l.unsent() != nil {
		t.Errorf("%d samples, unsent %d without a router that wants them", len(l.list), len(l.unsent()))
	}
	if !l.order("a") || l.order("a") || len(l.unsent()) != servers.MaxSamples {
		t.Error("a new router does not get everything")
	}
	l.sent = l.list[len(l.list)-3][0]
	if len(l.unsent()) != 2 {
		t.Errorf("%d", len(l.unsent()))
	}
	if b, _ := json.Marshal(servers.Report{Samples: l.list}); len(b) > 200<<10 {
		t.Errorf("a day needs %d bytes, vr-apd takes 256 KiB", len(b))
	}
}

// The samples reach the page, survive a restart of the router's service, and are not kept in the server's state.
func TestLoadReachesThePage(t *testing.T) {
	n := newNetwork(t)
	n.pair()
	f := &fakeServer{allowed: true}
	now := time.Now().Unix()
	a := &Agent{Peer: n.peer, Cmd: f, Boot: "b1", Version: "1", Call: f.call, Log: slog.New(slog.DiscardHandler),
		Tick: 50 * time.Millisecond, Fast: 50 * time.Millisecond, Retry: 50 * time.Millisecond}
	a.load.list = []servers.Sample{{now - 120, 100, 200, 3, 4, 5, 6}, {now - 60, 110, 200, 3, 4, 5, 6}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	n.until("history", func() bool {
		var m map[string][]servers.Sample
		n.must("servers.load.get", nil, &m)
		return len(m[n.id]) == 2 && m[n.id][1][1] == 110
	})
	n.until("current value", func() bool { r := n.one().Report; return r != nil && r.Health.Now != nil })
	if n.one().Report.Samples != nil {
		t.Error("the state holds the samples")
	}
}
