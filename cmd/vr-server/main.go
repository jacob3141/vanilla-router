// SPDX-License-Identifier: AGPL-3.0-or-later

// vr-server connects a server in the home network with its vanilla-router (PLAN.md 3.13): the router can wake it and
// shows how it is doing, and it switches itself off when nothing needs it any more.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"vanilla-router/internal/apagent"
	"vanilla-router/internal/apd"
	"vanilla-router/internal/link"
	"vanilla-router/internal/servers"
	"vanilla-router/internal/srvagent"
)

// version is set by the build (-ldflags -X).
var version = "dev"

const (
	serviceUser = "vr-server"
	service     = "vr-server.service"
	routerFile  = srvagent.StateDir + "/router.addr" // only if the router is not the default gateway
)

const usage = `vr-server status                 what keeps this server on, and when it switches off
vr-server hold <time>|off        stay on, for example: vr-server hold 3h
vr-server pair [-router <addr>]  connect with the vanilla-router of this network
vr-server setup [-yes]           prepare this server for the tasks chosen on the router
vr-server unpair                 end the connection
vr-server version

A script keeps the server on while it runs:
  systemd-inhibit --what=shutdown --mode=block <command>
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var err error
	args := os.Args[2:]
	switch os.Args[1] {
	case "run":
		err = cmdRun(ctx, args)
	case "helper":
		err = cmdHelper(ctx)
	case "pair":
		err = cmdPair(ctx, args)
	case "setup":
		err = cmdSetup(ctx, args)
	case "unpair":
		err = cmdUnpair(ctx)
	case "status":
		err = cmdStatus()
	case "hold":
		err = cmdHold(ctx, args)
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "vr-server:", err)
		os.Exit(1)
	}
}

func logger() *slog.Logger { return slog.New(slog.NewTextHandler(os.Stderr, nil)) }

// routers lists where the router may be: as given while pairing, the default gateway, the usual name.
func routers() []string {
	port := strconv.Itoa(apd.Port)
	var out []string
	if b, err := os.ReadFile(routerFile); err == nil {
		out = append(out, strings.TrimSpace(string(b)))
	}
	if gw := apagent.Gateway(); gw != "" {
		out = append(out, net.JoinHostPort(gw, port))
	}
	return append(out, net.JoinHostPort("router.home.arpa", port))
}

func cmdRun(ctx context.Context, args []string) error {
	fl := flag.NewFlagSet("run", flag.ExitOnError)
	dry := fl.String("dry", "", "test: keep the state in this folder and never switch off")
	router := fl.String("router", "", "test: address of the router (host:port)")
	fl.Parse(args)
	a := &srvagent.Agent{
		Peer: &link.Peer{Dir: srvagent.StateDir, Routers: routers}, Cmd: srvagent.System{}, Boot: srvagent.BootID(),
		Version: version, Status: srvagent.StatusFile, Log: logger(),
		Call: func(ctx context.Context, r srvagent.Request) (srvagent.Response, error) {
			return srvagent.CallHelper(ctx, srvagent.HelperSocket, r)
		},
		OpenConsole: func(ctx context.Context, c servers.Console) (io.ReadWriteCloser, error) {
			return srvagent.OpenConsole(ctx, srvagent.HelperSocket, c)
		},
	}
	if *router != "" {
		a.Peer.Routers = func() []string { return []string{*router} }
	}
	if *dry != "" {
		return dryRun(ctx, a, *dry)
	}
	return a.Run(ctx)
}

// dryRun plays a server for the test instance (test/dev/webui.sh).
func dryRun(ctx context.Context, a *srvagent.Agent, dir string) error {
	a.Peer.Dir, a.Status, a.Boot = dir, "", "test-"+strconv.FormatInt(time.Now().Unix(), 10)
	a.Peer.Show = func(s string) { fmt.Fprintln(os.Stderr, s) }
	a.Cmd = srvagent.Dry{}
	pretend := dryJobs{}
	a.OpenConsole = dryConsole
	a.Call = func(_ context.Context, r srvagent.Request) (srvagent.Response, error) {
		if strings.HasPrefix(r.Action, "job.") {
			return pretend.handle(r), nil
		}
		if r.Action != "look" {
			return srvagent.Response{}, errors.New("this is only a test")
		}
		return srvagent.Response{Look: &srvagent.Look{Allowed: true, Tasks: servers.Tasks{Jobs: "/srv/jobs", Docker: true, Console: true}, Jobs: pretend.states(), WOL: "on", Reasons: []servers.Reason{{Kind: servers.ReasonFiles, Detail: "2"}},
			Volumes: []servers.Volume{{Name: "tank", Type: "zfs", State: "ONLINE", Total: 24 << 40, Free: 23 << 40}}}}, nil
	}
	if a.Peer.RouterKey() == nil {
		if err := pair(ctx, a.Peer, "02:00:00:00:00:51", "test-server"); err != nil {
			return err
		}
	}
	return a.Run(ctx)
}

func pair(ctx context.Context, p *link.Peer, mac, host string) error {
	_, model := apagent.Uplink()
	return p.Pair(ctx, "/v1/server/pair", "Open the page \"Servers\" in the router's web interface and compare.", func(c string) any {
		return servers.PairCommit{Commitment: c, MAC: mac, Hostname: host, Model: model, OS: srvagent.OSName()}
	})
}

func needRoot() error {
	if os.Geteuid() != 0 {
		return errors.New("please run this as root (sudo)")
	}
	return nil
}

func systemctl(args ...string) error {
	out, err := exec.Command("systemctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func ids() (uid, gid int, err error) {
	u, err := user.Lookup(serviceUser)
	if err != nil {
		return 0, 0, err
	}
	uid, _ = strconv.Atoi(u.Uid)
	gid, _ = strconv.Atoi(u.Gid)
	if uid <= 0 {
		return 0, 0, fmt.Errorf("the user %s is not usable", serviceUser)
	}
	return uid, gid, nil
}

func cmdPair(ctx context.Context, args []string) error {
	fl := flag.NewFlagSet("pair", flag.ExitOnError)
	router := fl.String("router", "", "address of the router, if it is not the default gateway")
	fl.Parse(args)
	if err := needRoot(); err != nil {
		return err
	}
	uid, gid, err := ids()
	if err != nil {
		return err
	}
	p := &link.Peer{Dir: srvagent.StateDir, Routers: routers, Show: func(s string) { fmt.Println(s) }}
	if p.RouterKey() != nil {
		return errors.New("this server is already connected with a router. To change that, run first: vr-server unpair")
	}
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		return err
	}
	if *router != "" {
		addr := *router
		if _, _, err := net.SplitHostPort(addr); err != nil {
			addr = net.JoinHostPort(addr, strconv.Itoa(apd.Port))
		}
		if err := os.WriteFile(routerFile, []byte(addr+"\n"), 0o600); err != nil {
			return err
		}
	}
	mac, _ := apagent.Uplink()
	host, _ := os.Hostname()
	err = pair(ctx, p, mac, host)
	// The service runs without root and has to read what was just written
	if cerr := filepath.WalkDir(p.Dir, func(f string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(f, uid, gid)
	}); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	// The person at this server has just confirmed the code, and saw on the router what the server is for
	if err := setup(ctx, p, true); err != nil {
		fmt.Println("Connected, but not completely set up:", err)
		fmt.Println("Please repeat it with: sudo vr-server setup")
	}
	if err := systemctl("restart", service); err != nil {
		return err
	}
	// Another computer could have posed as the router. Then the real one does not know this server
	fmt.Println("If this server does not appear on the router's page \"Servers\" now, end the connection with: vr-server unpair")
	return nil
}

// setup prepares this server for its tasks. It only runs when somebody at the server starts it (F-SRV-06).
func setup(ctx context.Context, p *link.Peer, yes bool) error {
	s, err := srvagent.FetchSetup(ctx, p)
	if err != nil {
		return err
	}
	if s == nil {
		return nil // an older router has no tasks
	}
	if err := srvagent.CheckSetup(*s); err != nil {
		return err
	}
	list := srvagent.DescribeSetup(*s)
	if len(list) == 0 {
		if !yes {
			fmt.Println("No tasks are chosen for this server on the router.")
		}
	} else {
		fmt.Println("This server is set up for:")
		for _, l := range list {
			fmt.Println("  -", l)
		}
		if !yes {
			fmt.Print("Go ahead? [y/N] ")
			a, _ := bufio.NewReader(os.Stdin).ReadString('\n')
			if a = strings.ToLower(strings.TrimSpace(a)); a != "y" && a != "yes" && a != "j" && a != "ja" {
				return errors.New("nothing was changed")
			}
		}
	}
	if err := srvagent.ApplySetup(ctx, *s, os.Stdout); err != nil {
		return err
	}
	if len(list) > 0 {
		fmt.Println("The server is ready for its tasks.")
	}
	return nil
}

func cmdSetup(ctx context.Context, args []string) error {
	fl := flag.NewFlagSet("setup", flag.ExitOnError)
	yes := fl.Bool("yes", false, "do not ask")
	fl.Parse(args)
	if err := needRoot(); err != nil {
		return err
	}
	if err := setup(ctx, &link.Peer{Dir: srvagent.StateDir, Routers: routers}, *yes); err != nil {
		return err
	}
	return systemctl("restart", service)
}

func cmdUnpair(ctx context.Context) error {
	if err := needRoot(); err != nil {
		return err
	}
	if err := systemctl("stop", service); err != nil {
		return err
	}
	if err := srvagent.Unpair(srvagent.StateDir); err != nil {
		return err
	}
	if err := os.Remove(routerFile); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := systemctl("start", service); err != nil {
		return err
	}
	fmt.Println("The connection has ended. Please also remove this server on the router's page \"Servers\".")
	return nil
}

func cmdHelper(ctx context.Context) error {
	uid, gid, err := ids()
	if err != nil {
		return err
	}
	h := &srvagent.Helper{Cmd: srvagent.System{}, Socket: srvagent.HelperSocket, UID: uid, GID: gid, Log: logger(), Port: srvagent.Port}
	return h.Serve(ctx)
}

func cmdHold(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New("for example: vr-server hold 3h, or: vr-server hold off")
	}
	if err := needRoot(); err != nil {
		return err
	}
	var until time.Time
	if args[0] != "off" {
		d, err := time.ParseDuration(args[0])
		if err != nil || d <= 0 || d > srvagent.MaxHold {
			return errors.New("please give a time up to 168h, for example 3h or 90m")
		}
		until = time.Now().Add(d)
	}
	if _, err := srvagent.CallHelper(ctx, srvagent.HelperSocket, srvagent.Request{Action: "hold", Until: until}); err != nil {
		return err
	}
	if until.IsZero() {
		fmt.Println("The server may switch off again.")
	} else {
		fmt.Println("The server stays on until", until.Format("2006-01-02 15:04")+".")
	}
	return nil
}

var reasonText = map[string]string{
	servers.ReasonLock: "a program holds a lock", servers.ReasonLogin: "somebody is signed in", servers.ReasonFiles: "open files on the share",
	servers.ReasonUpdates: "packages are being installed", servers.ReasonDisks: "the disks are being checked or rebuilt", servers.ReasonHold: "stay on until",
	servers.ReasonRouter: "the router is working with this server", servers.ReasonJob: "a job of the router is running", servers.ReasonUnknown: "could not be checked",
}

func cmdStatus() error {
	b, err := os.ReadFile(srvagent.StatusFile)
	if err != nil {
		return errors.New("the service is not running: systemctl status vr-server")
	}
	var s srvagent.Status
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	if !s.Paired {
		fmt.Println("Not connected with a router. Connect with: sudo vr-server pair")
		return nil
	}
	fmt.Println("Router:     ", s.Router)
	if !s.Heard.IsZero() {
		fmt.Println("Last answer:", s.Heard.Local().Format(time.DateTime))
	}
	for _, r := range s.Report.Reasons {
		fmt.Printf("Stays on:    %s", reasonText[r.Kind])
		if r.Detail != "" {
			fmt.Printf(" (%s)", r.Detail)
		}
		fmt.Println()
	}
	if len(s.Report.Reasons) > 0 {
		return nil
	}
	switch s.Report.Stay {
	case servers.StayManual:
		fmt.Println("Nothing needs this server. It stays on because the router did not switch it on.")
	case servers.StayNever:
		fmt.Println("Nothing needs this server. It stays on because that is set on the router.")
	case servers.StayForbidden:
		fmt.Println("Nothing needs this server. It stays on because of", srvagent.LocalConfig)
	case servers.StayNoOrders:
		fmt.Println("The router has not answered yet.")
	default:
		left := time.Duration(s.Report.OffIn)*time.Second - time.Since(s.Time)
		fmt.Printf("Nothing needs this server. It switches off in about %d min.\n", max(int(left.Minutes()), 0))
	}
	return nil
}
