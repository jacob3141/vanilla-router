// SPDX-License-Identifier: AGPL-3.0-or-later

package srvagent

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"vanilla-router/internal/apd"
	"vanilla-router/internal/config"
	"vanilla-router/internal/helper"
	"vanilla-router/internal/link"
	"vanilla-router/internal/servers"
)

// fakeServer is a server whose reasons the test sets.
type fakeServer struct {
	Dry
	mu      sync.Mutex
	reasons []servers.Reason
	allowed bool
	offs    []bool // force of each poweroff
	refuse  error
	tasks   servers.Tasks
	jobs    map[string]*JobState // what systemd would know
	started []config.Job
}

func (f *fakeServer) call(_ context.Context, r Request) (Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Action == "poweroff" {
		if f.refuse != nil {
			return Response{}, f.refuse
		}
		f.offs = append(f.offs, r.Force)
		return Response{}, nil
	}
	switch r.Action {
	case "job.start":
		if r.Job.Command == "refused" {
			return Response{Error: "no"}, errors.New("no")
		}
		f.started = append(f.started, *r.Job)
		f.jobs[r.Job.ID] = &JobState{ID: r.Job.ID, Name: r.Job.Name, State: servers.JobRunning}
		return Response{}, nil
	case "job.stop", "job.clean":
		delete(f.jobs, r.ID)
		return Response{}, nil
	case "job.log":
		return Response{Log: "log of " + r.ID + "\n"}, nil
	}
	l := &Look{Allowed: f.allowed, Reasons: append([]servers.Reason{}, f.reasons...), Tasks: f.tasks, Jobs: []JobState{}}
	for _, j := range f.jobs {
		l.Jobs = append(l.Jobs, *j)
	}
	return Response{Look: l}, nil
}

func (f *fakeServer) set(rs ...servers.Reason) { f.mu.Lock(); f.reasons = rs; f.mu.Unlock() }
func (f *fakeServer) went() int                { f.mu.Lock(); defer f.mu.Unlock(); return len(f.offs) }

// network is a real helper and a real vr-apd in a dry run.
type network struct {
	t    *testing.T
	cl   *helper.Client
	ts   *httptest.Server
	peer *link.Peer
	code chan string
	id   string
}

func newNetwork(t *testing.T) *network {
	t.Helper()
	root := t.TempDir()
	c, err := config.Default(config.DefaultInput{WANMAC: "02:00:00:00:00:01", LANMACs: []string{"02:00:00:00:00:02"}, Rand: strings.NewReader("12345")})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Save(filepath.Join(root, config.Path)); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(root, "h.sock")
	h := helper.NewServer(helper.Config{DryRun: true, Root: root, Socket: sock, AllowUID: os.Getuid(), APDUID: os.Getuid(), Log: slog.New(slog.DiscardHandler)})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.Run(ctx)
	n := &network{t: t, cl: &helper.Client{Socket: sock}, code: make(chan string, 1)}
	for i := 0; ; i++ {
		if n.cl.Call(ctx, "health", nil, nil) == nil {
			break
		}
		if i > 100 {
			t.Fatal("helper does not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	var id struct {
		Seed string `json:"seed"`
	}
	n.must("ap.identity", nil, &id)
	seed, _ := hex.DecodeString(id.Seed)
	as := &apd.Server{Backend: n.cl, Key: ed25519.NewKeyFromSeed(seed), Poll: 20 * time.Millisecond, Wait: 500 * time.Millisecond}
	tc, err := as.TLSConfig()
	if err != nil {
		t.Fatal(err)
	}
	n.ts = httptest.NewUnstartedServer(as.Handler())
	n.ts.TLS = tc
	n.ts.StartTLS()
	t.Cleanup(n.ts.Close)
	n.peer = &link.Peer{Dir: t.TempDir(), Routers: func() []string { return []string{strings.TrimPrefix(n.ts.URL, "https://")} },
		Show: func(s string) {
			if _, c, ok := strings.Cut(s, "Code: "); ok {
				n.code <- c
			}
		}}
	return n
}

func (n *network) must(action string, params, out any) {
	n.t.Helper()
	if err := n.cl.Call(context.Background(), action, params, out); err != nil {
		n.t.Fatalf("%s: %v", action, err)
	}
}

type page struct {
	Servers []helper.ServerInfo    `json:"servers"`
	Pairing []helper.ServerPairing `json:"pairing"`
}

func (n *network) page() (p page) { n.t.Helper(); n.must("servers.get", nil, &p); return p }

func (n *network) pair() {
	n.t.Helper()
	done := make(chan error, 1)
	go func() {
		done <- n.peer.Pair(context.Background(), "/v1/server/pair", "Compare.", func(c string) any {
			return servers.PairCommit{Commitment: c, MAC: "02:00:00:00:00:51", Hostname: "box", OS: "Test"}
		})
	}()
	var code string
	select {
	case code = <-n.code:
	case err := <-done:
		n.t.Fatal("pairing: ", err)
	}
	p := n.page()
	if len(p.Pairing) != 1 || p.Pairing[0].Code != code {
		n.t.Fatalf("the page shows %+v, the server %q", p.Pairing, code)
	}
	var res struct {
		ID string `json:"id"`
	}
	n.must("servers.pair", map[string]string{"id": p.Pairing[0].ID, "code": code}, &res)
	n.id = res.ID
	if err := <-done; err != nil {
		n.t.Fatal(err)
	}
}

func (n *network) agent(f *fakeServer, boot string) (stop func()) {
	a := &Agent{Peer: n.peer, Cmd: f, Boot: boot, Version: "1", Call: f.call, Log: slog.New(slog.DiscardHandler),
		Tick: 50 * time.Millisecond, Fast: 50 * time.Millisecond, Retry: 50 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.Run(ctx); close(done) }()
	stop = func() { cancel(); <-done }
	n.t.Cleanup(stop)
	return stop
}

func (n *network) until(what string, ok func() bool) {
	n.t.Helper()
	for range 200 {
		if ok() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	n.t.Fatalf("does not happen: %s", what)
}

func (n *network) one() helper.ServerInfo { n.t.Helper(); return n.page().Servers[0] }

func TestPairReportAndButton(t *testing.T) {
	n := newNetwork(t)
	n.pair()
	f := &fakeServer{allowed: true}
	n.agent(f, "b1")
	n.until("a report arrives", func() bool { s := n.one(); return s.Online && s.Report != nil && s.Report.Stay == servers.StayManual })

	f.set(servers.Reason{Kind: servers.ReasonFiles, Detail: "3"})
	n.until("the reason appears", func() bool { r := n.one().Report.Reasons; return len(r) == 1 && r[0].Detail == "3" })
	// Without force a reason wins, and the page says so
	n.must("servers.off", map[string]any{"id": n.id}, nil)
	n.until("the refusal appears", func() bool { return strings.Contains(n.one().Report.Error, "new reason") })
	if f.went() != 0 {
		t.Fatal("switched off despite a reason")
	}
	n.must("servers.off", map[string]any{"id": n.id, "force": true}, nil)
	n.until("it switches off", func() bool { return f.went() == 1 })
	if s := n.one(); !s.Going || s.Online {
		t.Errorf("the page does not know: %+v", s)
	}
}

func TestForbiddenOnTheServer(t *testing.T) {
	n := newNetwork(t)
	n.pair()
	f := &fakeServer{}
	n.agent(f, "b1")
	n.until("a report arrives", func() bool { s := n.one(); return s.Online && s.Report != nil })
	n.must("servers.off", map[string]any{"id": n.id, "force": true}, nil)
	n.until("the refusal appears", func() bool { return strings.Contains(n.one().Report.Error, "not allowed") })
	if f.went() != 0 {
		t.Error("the router got its way against the server's own setting")
	}
}

func TestPoweroffFails(t *testing.T) {
	n := newNetwork(t)
	n.pair()
	f := &fakeServer{allowed: true, refuse: errors.New("no")}
	n.agent(f, "b1")
	n.until("a report arrives", func() bool { s := n.one(); return s.Online && s.Report != nil })
	n.must("servers.off", map[string]any{"id": n.id}, nil)
	n.until("the error appears and the announcement is taken back", func() bool {
		s := n.one()
		return !s.Going && s.Online && strings.Contains(s.Report.Error, "could not be switched off")
	})
}

func TestRevoked(t *testing.T) {
	n := newNetwork(t)
	n.pair()
	n.agent(&fakeServer{allowed: true}, "b1")
	n.until("online", func() bool { return n.one().Online })
	n.must("servers.remove", map[string]any{"id": n.id}, nil)
	n.until("the server forgets the router", func() bool { return n.peer.RouterKey() == nil })
}

func TestUnknownKeyIsRefused(t *testing.T) {
	n := newNetwork(t)
	n.pair()
	stranger := &link.Peer{Dir: t.TempDir(), Routers: n.peer.Routers}
	k, _ := stranger.Key()
	c, _ := stranger.Client(k, n.peer.RouterKey())
	for _, x := range [][2]string{{"GET", "/v1/server/orders"}, {"POST", "/v1/server/report"}, {"GET", "/v1/bundle"}} {
		if st, err := link.Do(context.Background(), c, x[0], n.ts.URL+x[1], servers.Report{}, nil); err != nil || st != 403 {
			t.Errorf("%s: %d %v", x[1], st, err)
		}
	}
	// A paired server is no access point
	k, _ = n.peer.Key()
	c, _ = n.peer.Client(k, n.peer.RouterKey())
	if st, _ := link.Do(context.Background(), c, "GET", n.ts.URL+"/v1/bundle", nil, nil); st != 403 {
		t.Errorf("bundle: %d", st)
	}
}

// Fields of a newer version on either side must not break the connection.
func TestOtherVersions(t *testing.T) {
	n := newNetwork(t)
	n.pair()
	k, _ := n.peer.Key()
	c, _ := n.peer.Client(k, n.peer.RouterKey())
	newer := map[string]any{"boot": "b1", "version": "9", "reasons": []any{map[string]any{"kind": "moon", "phase": 3}}, "future": map[string]any{"x": 1}}
	if st, err := link.Do(context.Background(), c, "POST", n.ts.URL+"/v1/server/report", newer, nil); err != nil || st != 204 {
		t.Errorf("newer server: %d %v", st, err)
	}
	var o servers.Orders
	if err := json.Unmarshal([]byte(`{"revision":"1","shutdown":"woken","moons":[1,2],"grace":5}`), &o); err != nil || o.Grace != 5 {
		t.Errorf("newer router: %v", err)
	}
}

// keeps its decision over a restart of the service, but not over a restart of the computer.
func TestRestoreOrders(t *testing.T) {
	dir := t.TempDir()
	mk := func(boot string) *Agent {
		a := &Agent{Peer: &link.Peer{Dir: dir}, Boot: boot, Log: slog.New(slog.DiscardHandler)}
		a.keep = Keeper{Boot: boot, Allowed: true}
		return a
	}
	o := servers.Orders{Shutdown: "woken", Grace: 5, Woken: "b1", Need: true, Hold: 600, Off: &servers.Off{ID: "x"}}
	mk("b1").saveOrders(o, time.Now().Add(-5*time.Minute))
	a := mk("b1")
	a.restoreOrders()
	if a.keep.Stay() != "" {
		t.Errorf("stay %q", a.keep.Stay())
	}
	if _, pressed := a.keep.Button(); pressed {
		t.Error("an old button press counts again")
	}
	if left := time.Until(a.keep.hold); left < 4*time.Minute || left > 6*time.Minute {
		t.Errorf("hold %v", left)
	}
	b := mk("b2")
	b.restoreOrders()
	if b.keep.Stay() != servers.StayManual || len(b.keep.FromRouter(time.Now())) != 1 {
		t.Errorf("after a restart of the computer: %q %+v", b.keep.Stay(), b.keep.FromRouter(time.Now()))
	}
}

func TestLocked(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lock")
	if held, err := locked(p); held || err != nil {
		t.Errorf("missing file: %v %v", held, err)
	}
	os.WriteFile(p, nil, 0o600)
	if held, err := locked(p); held || err != nil {
		t.Errorf("free: %v %v", held, err)
	}
	// A lock of this same process never counts for F_GETLK, an open file description lock does
	f, _ := os.OpenFile(p, os.O_RDWR, 0)
	defer f.Close()
	const setOFD = 37 // F_OFD_SETLK
	if err := syscall.FcntlFlock(f.Fd(), setOFD, &syscall.Flock_t{Type: syscall.F_WRLCK}); err != nil {
		t.Skip(err)
	}
	if held, err := locked(p); !held || err != nil {
		t.Errorf("held: %v %v", held, err)
	}
}

// recorder answers programs from a table.
type recorder struct {
	out map[string]string
	log []string
}

func (r *recorder) Run(_ context.Context, name string, args ...string) (string, error) {
	r.log = append(r.log, name+" "+strings.Join(args, " "))
	if o, ok := r.out[name]; ok {
		return o, nil
	}
	return "", errors.New("does not work")
}

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestHelperLook(t *testing.T) {
	root := t.TempDir()
	r := &recorder{out: map[string]string{}}
	h := &Helper{Cmd: r, Root: root, Log: slog.New(slog.DiscardHandler)}
	if l := h.look(context.Background()); l.Allowed || len(l.Reasons) != 0 {
		t.Errorf("empty computer: %+v", l)
	}
	// smbd runs, but smbstatus does not answer: that keeps the server on
	write(t, root+"/usr/bin/smbstatus", "")
	write(t, root+"/proc/77/comm", "smbd\n")
	write(t, root+"/sys/module/zfs/x", "")
	write(t, root+"/usr/sbin/zpool", "")
	write(t, root+LocalConfig, `{"allow_poweroff": true}`)
	l := h.look(context.Background())
	if !l.Allowed || len(l.Reasons) != 2 || l.Reasons[0].Kind != servers.ReasonUnknown || l.Reasons[1].Detail != "zfs" {
		t.Errorf("%+v", l)
	}
	r.out["smbstatus"] = `{"version":"4","open_files":{"a":{"service_path":"/srv","filename":"a.txt"}}}`
	r.out["zpool"] = ""
	if l := h.look(context.Background()); len(l.Reasons) != 1 || l.Reasons[0] != (servers.Reason{Kind: servers.ReasonFiles, Detail: "1"}) {
		t.Errorf("%+v", l)
	}
}

func TestHelperRights(t *testing.T) {
	root := t.TempDir()
	r := &recorder{out: map[string]string{"systemctl": ""}}
	h := &Helper{Cmd: r, Root: root, Log: slog.New(slog.DiscardHandler)}
	ctx := context.Background()
	if res := h.handle(ctx, 5, Request{Action: "poweroff", Force: true}); res.Error == "" {
		t.Error("switched off without a setting that allows it")
	}
	write(t, root+LocalConfig, `{"allow_poweroff": false}`)
	if res := h.handle(ctx, 5, Request{Action: "poweroff", Force: true}); res.Error == "" || len(r.log) != 0 {
		t.Error("switched off although forbidden")
	}
	write(t, root+LocalConfig, `{"allow_poweroff": true, "typo": 1}`)
	if res := h.handle(ctx, 5, Request{Action: "poweroff"}); res.Error == "" {
		t.Error("a setting that cannot be read allows it")
	}
	write(t, root+LocalConfig, `{"allow_poweroff": true}`)
	if res := h.handle(ctx, 5, Request{Action: "poweroff"}); res.Error != "" || r.log[len(r.log)-1] != "systemctl poweroff" {
		t.Errorf("%+v %v", res, r.log)
	}
	if res := h.handle(ctx, 5, Request{Action: "poweroff", Force: true}); res.Error != "" || !strings.HasSuffix(r.log[len(r.log)-1], "poweroff.target") {
		t.Errorf("%+v %v", res, r.log)
	}
	if res := h.handle(ctx, 5, Request{Action: "hold", Until: time.Now().Add(time.Hour)}); res.Error == "" {
		t.Error("the agent may hold")
	}
	if res := h.handle(ctx, 0, Request{Action: "hold", Until: time.Now().Add(time.Hour)}); res.Error != "" {
		t.Error(res.Error)
	}
	if l := h.look(ctx); len(l.Reasons) != 1 || l.Reasons[0].Kind != servers.ReasonHold {
		t.Errorf("%+v", l.Reasons)
	}
	if res := h.handle(ctx, 0, Request{Action: "hold", Until: time.Now().Add(30 * 24 * time.Hour)}); res.Error == "" {
		t.Error("held for a month")
	}
	if res := h.handle(ctx, 0, Request{Action: "sh"}); res.Error == "" {
		t.Error("unknown action accepted")
	}
}

func TestParseWOL(t *testing.T) {
	for in, want := range map[string]string{"\tSupports Wake-on: pumbg\n\tWake-on: g\n": "on", "\tSupports Wake-on: g\n\tWake-on: d\n": "off", "Settings for eth0:\n": "off"} {
		if got := parseWOL(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}
