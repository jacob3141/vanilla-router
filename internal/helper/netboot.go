// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"vanilla-router/internal/bmc"
	"vanilla-router/internal/config"
	"vanilla-router/internal/gen"
	"vanilla-router/internal/netboot"
	"vanilla-router/internal/sys"
)

// Installing a server over the network (PLAN.md 3.13.5): the router hands the boot medium to exactly one server that the owner
// chose, and only until it has started. The server then reports what it does, and the owner chooses the disk on the page.

const (
	netbootDir = "/var/cache/vanilla-router/netboot"
	netbootEnv = "/run/vanilla-router/netboot.env" // read by vr-dnsmasq.service
	certFile   = "/etc/vanilla-router/tls/cert.pem"
	// A server needs several minutes until it looks for the network, and somebody may have to press a key there
	netbootOpen = 30 * time.Minute
	// An installation that nobody continues is forgotten
	netbootKeep = 24 * time.Hour
	minRootGiB  = 32
)

// Steps before the server reports. Afterwards they are those of the package netboot.
const (
	netDownload = "download"
	netPrepare  = "prepare"
	netWait     = "wait"
)

// NetInstall is the installation as the page shows it. There is one at a time.
type NetInstall struct {
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Server   string         `json:"server,omitempty"` // ID of a connected server that is installed anew
	BMC      string         `json:"bmc,omitempty"`
	MACs     []string       `json:"macs"`
	Step     string         `json:"step"`
	Percent  int            `json:"percent"`
	Note     string         `json:"note,omitempty"` // something the owner has to do
	N        int            `json:"n"`
	Total    int            `json:"total"`
	Text     string         `json:"text,omitempty"`
	Disks    []netboot.Disk `json:"disks"`
	Chosen   bool           `json:"chosen"`
	Address  string         `json:"address,omitempty"`
	Hostname string         `json:"hostname,omitempty"`
	User     string         `json:"user,omitempty"`
	Password string         `json:"password,omitempty"` // only in memory, until the owner closes the message
	Paired   bool           `json:"paired"`
	PairErr  string         `json:"pair_error,omitempty"`
	Error    string         `json:"error,omitempty"`
	Seen     time.Time      `json:"seen,omitzero"`

	token   string
	choice  *netboot.Choice
	retry   bool
	preset  *ServerPreset
	started time.Time
	armed   bool
	cancel  context.CancelFunc
}

type netLive struct {
	mu  sync.Mutex
	job *NetInstall
	arm sync.Mutex // one change of dnsmasq at a time
}

// running says whether a new installation would interrupt this one.
func (j *NetInstall) running() bool {
	return j != nil && j.Error == "" && j.Step != netboot.StepDone && time.Since(j.started) < netbootKeep
}

// change updates the installation if it still is the same one.
func (s *Server) netChange(id string, f func(*NetInstall)) bool {
	s.net.mu.Lock()
	defer s.net.mu.Unlock()
	if s.net.job == nil || s.net.job.ID != id {
		return false
	}
	f(s.net.job)
	return true
}

func (s *Server) registerNetboot() {
	s.handle("netboot.get", func(ctx context.Context, _ json.RawMessage) (any, error) {
		s.net.mu.Lock()
		defer s.net.mu.Unlock()
		if s.net.job != nil && time.Since(s.net.job.started) > netbootKeep {
			s.net.job = nil
		}
		if s.net.job == nil {
			return map[string]any{"install": nil}, nil
		}
		j := *s.net.job
		return map[string]any{"install": j}, nil
	})

	s.handle("netboot.start", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Server string       `json:"server"`
			BMC    string       `json:"bmc"`
			MAC    string       `json:"mac"`
			Preset ServerPreset `json:"preset"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		s.mu.Lock()
		c, err := s.loadConfig()
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if _, err := s.readMediumInfo(); err != nil {
			return nil, err
		}
		j := &NetInstall{ID: newID(), Name: strings.TrimSpace(p.Preset.Name), Step: netDownload, Disks: []netboot.Disk{}, MACs: []string{}, started: time.Now(), preset: &p.Preset}
		if len(j.Name) > 60 {
			return nil, Userf("The name is too long.")
		}
		var b *config.BMC
		if p.BMC != "" {
			if b = c.BMCByID(p.BMC); b == nil {
				return nil, Userf("This remote management does not exist (any more).")
			}
			p.Server = b.Server
		}
		if p.Server != "" {
			x := c.ServerByID(p.Server)
			if x == nil {
				return nil, Userf("This server does not exist (any more).")
			}
			j.Server = x.ID
			if x.MAC != "" {
				j.MACs = append(j.MACs, x.MAC)
			}
			if b == nil {
				b = c.BMCByServer(x.ID)
			}
			if j.Name == "" {
				j.Name = x.Name
			}
			if s.backupNeeds(c, *x) {
				return nil, Userf("The router is backing up to this server right now.")
			}
		}
		if p.MAC = strings.TrimSpace(p.MAC); p.MAC != "" {
			m, err := config.NormalizeMAC(p.MAC)
			if err != nil {
				return nil, Userf("%v", err)
			}
			if !slices.Contains(j.MACs, m) {
				j.MACs = append(j.MACs, m)
			}
		}
		if b == nil && len(j.MACs) == 0 {
			return nil, Userf("Please enter the MAC address of the server.")
		}
		if b != nil {
			j.BMC = b.ID
			s.bmcs.finished(b.ID)
		}
		if j.Name == "" && b != nil {
			j.Name = b.Name
		}
		tok := make([]byte, 24)
		rand.Read(tok)
		j.token = hex.EncodeToString(tok)
		jctx, cancel := context.WithCancel(context.Background())
		j.cancel = cancel

		s.net.mu.Lock()
		if s.net.job.running() {
			s.net.mu.Unlock()
			cancel()
			return nil, Userf("Another server is being installed. Please wait until it is done, or cancel that first.")
		}
		if s.net.job != nil {
			s.net.job.cancel()
		}
		s.net.job = j
		s.net.mu.Unlock()
		go func() {
			if err := s.netRun(jctx, c, j.ID, b, slices.Clone(j.MACs)); err != nil && jctx.Err() == nil {
				s.cfg.Log.Warn("network installation", "err", err)
				s.netChange(j.ID, func(j *NetInstall) { j.Error = firstLine(err.Error()) })
				s.disarm()
			}
		}()
		return map[string]string{"id": j.ID}, nil
	})

	s.handle("netboot.choose", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ID      string   `json:"id"`
			Disks   []string `json:"disks"`
			RootGiB int      `json:"root_gib"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		var err error
		ok := s.netChange(p.ID, func(j *NetInstall) { err = j.choose(p.Disks, p.RootGiB) })
		if !ok {
			return nil, Userf("This installation does not exist (any more).")
		}
		return nil, err
	})

	s.handle("netboot.retry", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ID string `json:"id"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		s.netChange(p.ID, func(j *NetInstall) { j.retry = true })
		return nil, nil
	})

	// Ends an installation or closes its last message.
	s.handle("netboot.cancel", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ID string `json:"id"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		s.net.mu.Lock()
		j := s.net.job
		if j == nil || j.ID != p.ID {
			s.net.mu.Unlock()
			return nil, nil
		}
		if j.Chosen && j.running() {
			s.net.mu.Unlock()
			return nil, Userf("The disk is already being erased, this can no longer be cancelled.")
		}
		j.cancel()
		s.net.job = nil
		s.net.mu.Unlock()
		s.disarm()
		return nil, nil
	})

	// The only action here that is not for the owner: it needs the token that the started server was given.
	s.handle("netboot.report", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var r netboot.Report
		if err := decode(raw, &r); err != nil {
			return nil, err
		}
		if !s.cfg.DryRun && !s.fromInstall(ctx, r.Peer) {
			return netboot.Answer{Cancel: true}, nil
		}
		return s.netReport(ctx, r)
	})
}

func (j *NetInstall) choose(names []string, rootGiB int) error {
	if j.Step != netboot.StepDisks || j.Chosen {
		return Userf("The server is not waiting for a disk.")
	}
	if len(names) < 1 || len(names) > 2 || len(names) == 2 && names[0] == names[1] {
		return Userf("Please choose one disk, or two that mirror each other.")
	}
	var least int64
	paths := []string{}
	for _, n := range names {
		i := slices.IndexFunc(j.Disks, func(d netboot.Disk) bool { return d.Name == n })
		if i < 0 {
			return Userf("This disk does not exist.")
		}
		if d := j.Disks[i]; least == 0 || d.Size < least {
			least = d.Size
		}
		paths = append(paths, n)
	}
	if rootGiB != 0 && (rootGiB < minRootGiB || int64(rootGiB)<<30 > least-4<<30) {
		return Userf("The system needs at least %d GB and has to fit on the disk.", minRootGiB)
	}
	j.Chosen = true
	j.choice = &netboot.Choice{Disks: paths, RootGiB: rootGiB, Hostname: hostnameFrom(j.Name)}
	return nil
}

var notHost = regexp.MustCompile(`[^a-z0-9]+`)

// hostnameFrom makes a host name from the name on the page. Empty: the server takes its own.
func hostnameFrom(name string) string {
	h := strings.NewReplacer("ä", "ae", "ö", "oe", "ü", "ue", "ß", "ss").Replace(strings.ToLower(name))
	h = strings.Trim(notHost.ReplaceAllString(h, "-"), "-")
	if len(h) > 60 {
		h = strings.Trim(h[:60], "-")
	}
	return h
}

// netRun gets a server to start from the network. It returns once the server is on its way.
func (s *Server) netRun(ctx context.Context, c *config.Config, id string, b *config.BMC, macs []string) error {
	if err := s.fetchMedium(ctx, func(n int) { s.netChange(id, func(j *NetInstall) { j.Percent = n }) }); err != nil {
		return err
	}
	s.netChange(id, func(j *NetInstall) { j.Step, j.Percent = netPrepare, 0 })
	dir := s.Path(netbootDir)
	if err := netboot.Unpack(s.Path(MediumFile), dir); err != nil {
		return err
	}
	if b != nil {
		err := s.withBMC(ctx, *b, func(ctx context.Context, c bmc.Controller) error {
			found, err := c.MACs(ctx)
			for _, m := range found {
				if m, err := config.NormalizeMAC(m); err == nil && !slices.Contains(macs, m) && len(macs) < 32 {
					macs = append(macs, m)
				}
			}
			return err
		})
		if err != nil {
			return err
		}
		if len(macs) == 0 {
			return Userf("The remote management does not know the MAC address of the server. Please enter it under \"Edit\" or start the installation with the address.")
		}
	}
	_, router, err := c.LANPrefix()
	if err != nil {
		return err
	}
	pin, err := s.certPin()
	if err != nil {
		return err
	}
	token := ""
	if !s.netChange(id, func(j *NetInstall) { token, j.MACs = j.token, macs }) {
		return nil
	}
	if err := netboot.WriteConfig(dir, netboot.Params{Router: "https://" + router.String(), Pin: pin, Token: token, MACs: macs}); err != nil {
		return err
	}
	if err := s.armDNSmasq(netboot.DNSmasqArgs(gen.LANIf, netbootDir, macs)); err != nil {
		return err
	}
	if !s.netChange(id, func(j *NetInstall) { j.Step, j.armed = netWait, true }) { // cancelled meanwhile
		s.disarm()
		return nil
	}
	go s.netTimeout(ctx, id)
	note := ""
	if b != nil {
		if err := s.withBMC(ctx, *b, startFromNetwork(&note)); err != nil {
			return err
		}
	} else {
		note = "Please start the server now and choose the network in its boot menu (often F12 or F11)."
		for _, m := range macs {
			if lan, _, err := c.LANPrefix(); err == nil && !s.cfg.DryRun {
				sys.SendWOL(ctx, router, lan, m) // helps if it is off and knows Wake-on-LAN
			}
		}
	}
	s.netChange(id, func(j *NetInstall) {
		if j.Step == netWait {
			j.Note = note
		}
	})
	return nil
}

func startFromNetwork(note *string) func(context.Context, bmc.Controller) error {
	return func(ctx context.Context, c bmc.Controller) error {
		if err := c.BootNetwork(ctx); err != nil {
			if errors.Is(err, bmc.ErrLogin) {
				return err
			}
			*note = "The remote management could not choose the network for the next start. Please choose it in the boot menu of the server (often F12 or F11)."
		}
		st, err := c.Status(ctx)
		if err != nil {
			return err
		}
		if st.On {
			return c.Power(ctx, bmc.Restart)
		}
		return c.Power(ctx, bmc.On)
	}
}

// netTimeout closes the door if the server never came.
func (s *Server) netTimeout(ctx context.Context, id string) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(netbootOpen):
	}
	late := false
	s.netChange(id, func(j *NetInstall) {
		if late = j.Step == netWait && j.Error == ""; late {
			j.Error = "The server did not start over the network. Is this turned on in its BIOS, and is the cable in the right port?"
		}
	})
	if late {
		s.disarm()
	}
}

func (s *Server) certPin() (string, error) {
	b, err := os.ReadFile(s.Path(certFile))
	if err != nil {
		if s.cfg.DryRun {
			return strings.Repeat("0", 64), nil
		}
		return "", err
	}
	p, _ := pem.Decode(b)
	if p == nil {
		return "", fmt.Errorf("%s is damaged", certFile)
	}
	return netboot.Pin(p.Bytes), nil
}

// armDNSmasq restarts dnsmasq with more arguments. If it does not run with them it gets its old ones back at once, the home
// network needs it more than a server needs its installation.
func (s *Server) armDNSmasq(args []string) error {
	s.net.arm.Lock()
	defer s.net.arm.Unlock()
	file := s.Path(netbootEnv)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	if err := config.WriteFileAtomic(file, []byte("VR_NETBOOT="+strings.Join(args, " ")+"\n"), 0o644); err != nil {
		return err
	}
	if s.cfg.DryRun {
		return nil
	}
	err := restartDNSmasq()
	if err != nil {
		os.Remove(file)
		if err2 := restartDNSmasq(); err2 != nil {
			s.cfg.Log.Error("dnsmasq", "err", err2)
		}
		return fmt.Errorf("DNS and DHCP could not be prepared: %w", err)
	}
	return nil
}

// disarm ends the answers to servers that start over the network. It does nothing if there are none.
func (s *Server) disarm() {
	s.net.arm.Lock()
	defer s.net.arm.Unlock()
	os.Remove(filepath.Join(s.Path(netbootDir), netboot.ConfigFile)) // it contains the token
	if err := os.Remove(s.Path(netbootEnv)); err != nil || s.cfg.DryRun {
		return
	}
	if err := restartDNSmasq(); err != nil {
		s.cfg.Log.Error("dnsmasq", "err", err)
	}
}

func restartDNSmasq() error {
	if out, err := exec.Command("systemctl", "restart", "vr-dnsmasq.service").CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	time.Sleep(700 * time.Millisecond) // it refuses wrong settings right after the start
	if exec.Command("systemctl", "is-active", "--quiet", "vr-dnsmasq.service").Run() != nil {
		return errors.New("dnsmasq does not run")
	}
	return nil
}

// fromInstall says whether a message came from a network card of the server that is being installed. While it starts, anybody in
// the home network can read its token over TFTP, so the token alone must not be enough to get connected in its place.
func (s *Server) fromInstall(ctx context.Context, peer string) bool {
	s.net.mu.Lock()
	var macs []string
	if s.net.job != nil {
		macs = s.net.job.MACs
	}
	s.net.mu.Unlock()
	l, err := sys.Neighbors(ctx, gen.LANIf)
	if err != nil {
		s.cfg.Log.Error("neighbors", "err", err)
		return false
	}
	return ownCard(l, peer, macs)
}

func ownCard(l []sys.Neighbor, peer string, macs []string) bool {
	return slices.ContainsFunc(l, func(n sys.Neighbor) bool {
		return n.IP == peer && slices.ContainsFunc(macs, func(m string) bool { return strings.EqualFold(m, n.MAC) })
	})
}

// netReport takes what the server says. Everything in it is untrusted text for display.
func (s *Server) netReport(ctx context.Context, r netboot.Report) (netboot.Answer, error) {
	var a netboot.Answer
	s.net.mu.Lock()
	j := s.net.job
	if j == nil || subtle.ConstantTimeCompare([]byte(j.token), []byte(r.Token)) != 1 || !j.armed {
		s.net.mu.Unlock()
		a.Cancel = true // cancelled on the page, or the router was restarted
		return a, nil
	}
	first := j.Step == netWait
	j.Seen, j.Note = time.Now(), ""
	if r.Address != "" {
		j.Address = clip(r.Address, 64)
	}
	pair := ""
	switch r.Step {
	case netboot.StepDisks:
		if j.Step != netboot.StepDisks || j.Error != "" { // also after an error and "try again"
			j.Chosen, j.choice, j.Error, j.retry = false, nil, "", false
		}
		j.Step = r.Step
		j.Disks = []netboot.Disk{}
		for _, d := range r.Disks[:min(len(r.Disks), 64)] {
			j.Disks = append(j.Disks, netboot.Disk{Name: clip(d.Name, 32), Label: clip(d.Label, 100), Serial: clip(d.Serial, 64), Content: clip(d.Content, 100), Size: d.Size})
		}
		a.Install = j.choice
	case netboot.StepInstall:
		j.Step, j.N, j.Total, j.Text = r.Step, r.N, r.Total, clip(r.Text, 100)
	case netboot.StepPair:
		j.Step = r.Step
		if !j.Paired {
			pair = r.Code
		}
	case netboot.StepDone:
		j.Step, j.Hostname, j.User, j.Password = r.Step, clip(r.Hostname, 64), clip(r.User, 32), clip(r.Password, 64)
	case netboot.StepError:
		j.Error = clip(r.Error, 600)
		a.Retry = j.retry
	default:
		s.net.mu.Unlock()
		return a, Userf("Invalid parameters.")
	}
	id := j.ID
	s.net.mu.Unlock()
	if first {
		s.disarm() // it has what it needs, and its next start must come from the disk
	}
	if pair != "" {
		ok, err := s.netPair(ctx, id, r.MAC, pair)
		s.netChange(id, func(j *NetInstall) {
			if j.Paired = ok; err != nil {
				j.PairErr = firstLine(err.Error())
			}
		})
	}
	return a, nil
}

// netPair connects the new server. The owner started this installation, and the server names the code over a connection that only
// it can have: the router compares it in the owner's place.
func (s *Server) netPair(ctx context.Context, id, mac, code string) (bool, error) {
	var preset ServerPreset
	var bmcID string
	s.netChange(id, func(j *NetInstall) { preset, bmcID = *j.preset, j.BMC })
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.loadConfig()
	if err != nil {
		return false, err
	}
	priv, err := s.controllerKey()
	if err != nil {
		return false, err
	}
	for _, r := range s.serverRequests(c, priv.Public().(ed25519.PublicKey)) {
		if r.Code != code || !strings.EqualFold(r.MAC, mac) {
			continue
		}
		if b := c.BMCByID(bmcID); b == nil || b.Server != "" {
			bmcID = ""
		}
		_, err := s.pairServer(ctx, pairChoice{ID: r.ID, Code: code, Name: preset.Name, Shutdown: preset.Shutdown, Tasks: &preset.Tasks, BMC: bmcID})
		return err == nil, err
	}
	return false, nil // its request is not here yet, it reports again
}
