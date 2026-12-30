// SPDX-License-Identifier: AGPL-3.0-or-later

package helper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"vanilla-router/internal/bmc"
	"vanilla-router/internal/config"
	"vanilla-router/internal/sys"
)

// Remote management of servers (PLAN.md 3.13.6): switch on and off, and start the boot medium for servers.

const (
	// mediumInfo comes with the package and names the boot medium of the same version. Its checksum is therefore covered
	// by the signature of the package source.
	mediumInfo = "/usr/share/vanilla-router/server-medium.json"
	// MediumFile is served by vr-webui over plain HTTP: the controllers do not trust the router's certificate.
	MediumFile = "/var/cache/vanilla-router/vanilla-server.iso"
	// MediumPath is its address on the router.
	MediumPath = "/vanilla-server.iso"
	mediumMax  = 1 << 30
)

// medium is what mediumInfo says.
type medium struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// bmcJob is a running or finished start of the boot medium.
type bmcJob struct {
	Step    string `json:"step"` // download, insert, start, done
	Percent int    `json:"percent"`
	Error   string `json:"error,omitempty"`
}

type bmcLive struct {
	mu     sync.Mutex
	jobs   map[string]bmcJob
	medium sync.Mutex // one download at a time
}

// finished drops the message about an earlier start once something else happens.
func (l *bmcLive) finished(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if j := l.jobs[id]; j.Step == "done" || j.Error != "" {
		delete(l.jobs, id)
	}
}

// BMCInfo is a remote management as the page shows it.
type BMCInfo struct {
	config.BMC
	Job *bmcJob `json:"job"`
}

func bmcError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, bmc.ErrLicense) {
		err = bmc.ErrLicense
	}
	return Userf("%s", firstLine(strings.ToUpper(err.Error()[:1])+err.Error()[1:]))
}

func (s *Server) bmc(id string) (*config.Config, config.BMC, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.loadConfig()
	if err != nil {
		return nil, config.BMC{}, err
	}
	b := c.BMCByID(id)
	if b == nil {
		return nil, config.BMC{}, Userf("This remote management does not exist (any more).")
	}
	return c, *b, nil
}

func (s *Server) openBMC(ctx context.Context, b config.BMC) (bmc.Controller, error) {
	pw, err := s.secrets().Get(b.SecretRef())
	if err != nil {
		return nil, Userf("The password of the remote management is missing. Please enter it again.")
	}
	return bmc.Open(ctx, bmc.Access{Address: b.Address, Protocol: b.Protocol, User: b.User, Password: pw, CertSHA256: b.CertSHA256})
}

// withBMC opens a controller for one action.
func (s *Server) withBMC(ctx context.Context, b config.BMC, f func(context.Context, bmc.Controller) error) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	c, err := s.openBMC(ctx, b)
	if err != nil {
		var ue *UserError
		if errors.As(err, &ue) {
			return err
		}
		return bmcError(err)
	}
	defer c.Close()
	return bmcError(f(ctx, c))
}

// changeBMCs changes the list and saves it. s.mu must be held.
func (s *Server) changeBMCs(f func([]config.BMC) ([]config.BMC, error)) error {
	c, err := s.loadConfig()
	if err != nil {
		return err
	}
	list, err := f(slices.Clone(c.Management))
	if err != nil {
		return err
	}
	nc := *c
	nc.Management = list
	_, err = s.commitConfig(&nc, 0)
	return err
}

func (s *Server) lanAddress(a string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.loadConfig()
	if err != nil {
		return err
	}
	lan, router, err := c.LANPrefix()
	if err != nil {
		return err
	}
	if ip, err := netip.ParseAddr(a); err != nil || !ip.Is4() || !lan.Contains(ip) || ip == router {
		return Userf("Please enter an IPv4 address in the home network.")
	}
	return nil
}

func (s *Server) registerBMC() {
	type idParam struct {
		ID string `json:"id"`
	}

	s.handle("bmc.get", func(ctx context.Context, _ json.RawMessage) (any, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		c, err := s.loadConfig()
		if err != nil {
			return nil, err
		}
		s.bmcs.mu.Lock()
		defer s.bmcs.mu.Unlock()
		out := []BMCInfo{}
		for _, b := range c.Management {
			i := BMCInfo{BMC: b}
			if j, ok := s.bmcs.jobs[b.ID]; ok {
				i.Job = &j
			}
			out = append(out, i)
		}
		return map[string]any{"list": out}, nil
	})

	s.handle("bmc.status", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p idParam
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		_, b, err := s.bmc(p.ID)
		if err != nil {
			return nil, err
		}
		var st bmc.Status
		err = s.withBMC(ctx, b, func(ctx context.Context, c bmc.Controller) (err error) {
			st, err = c.Status(ctx)
			return err
		})
		return st, err
	})

	// Looks at all known devices of the home network. No credentials are sent.
	s.handle("bmc.find", func(ctx context.Context, _ json.RawMessage) (any, error) {
		s.mu.Lock()
		c, err := s.loadConfig()
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		names := map[string]string{}
		for _, r := range c.DHCP.Reservations {
			names[r.IP] = r.Name
		}
		if l, err := sys.ReadLeases(); err == nil && !s.cfg.DryRun {
			for _, x := range l {
				if x.State == "active" && names[x.IP] == "" {
					names[x.IP] = x.Hostname
				}
			}
		}
		for _, b := range c.Management {
			delete(names, b.Address)
		}
		type found struct {
			bmc.Found
			Name string `json:"name"`
		}
		out := []found{}
		var mu sync.Mutex
		var wg sync.WaitGroup
		slots := make(chan struct{}, 32)
		for ip, name := range names {
			wg.Go(func() {
				slots <- struct{}{}
				defer func() { <-slots }()
				if f, err := bmc.Probe(ctx, ip); err == nil {
					mu.Lock()
					out = append(out, found{f, name})
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		slices.SortFunc(out, func(a, b found) int { return strings.Compare(a.Address, b.Address) })
		return map[string]any{"found": out}, nil
	})

	s.handle("bmc.probe", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Address string `json:"address"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		if err := s.lanAddress(p.Address); err != nil {
			return nil, err
		}
		f, err := bmc.Probe(ctx, p.Address)
		if err != nil {
			return nil, Userf("No remote management answers at this address. Is Redfish or IPMI over LAN turned on in it?")
		}
		return f, nil
	})

	s.handle("bmc.save", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			config.BMC
			Password string `json:"password"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		b := p.BMC
		b.Name, b.User = strings.TrimSpace(b.Name), strings.TrimSpace(b.User)
		if err := s.lanAddress(b.Address); err != nil {
			return nil, err
		}
		pw := p.Password
		if b.ID == "" {
			b.ID = newID()
		} else {
			_, old, err := s.bmc(b.ID)
			if err != nil {
				return nil, err
			}
			if pw == "" {
				// A stored password never goes to another computer than the one it was entered for
				if old.Address != b.Address || old.Protocol != b.Protocol || old.CertSHA256 != b.CertSHA256 {
					return nil, Userf("Please enter the password again.")
				}
				if pw, err = s.secrets().Get(old.SecretRef()); err != nil {
					return nil, Userf("Please enter the password again.")
				}
			}
		}
		if pw == "" || strings.ContainsAny(pw, "\r\n") {
			return nil, Userf("Please enter the password.")
		}
		// Only what works is saved
		tctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		var st bmc.Status
		if c, err := bmc.Open(tctx, bmc.Access{Address: b.Address, Protocol: b.Protocol, User: b.User, Password: pw, CertSHA256: b.CertSHA256}); err != nil {
			return nil, bmcError(err)
		} else {
			defer c.Close()
			if st, err = c.Status(tctx); err != nil {
				return nil, bmcError(err)
			}
		}
		if b.Name == "" {
			if b.Name = strings.TrimSpace(st.Model); b.Name == "" {
				b.Name = b.Address
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		had, hadErr := s.secrets().Get(b.SecretRef())
		if err := s.secrets().Set(b.SecretRef(), pw); err != nil {
			return nil, err
		}
		err := s.changeBMCs(func(l []config.BMC) ([]config.BMC, error) {
			if i := slices.IndexFunc(l, func(x config.BMC) bool { return x.ID == b.ID }); i >= 0 {
				l[i] = b
				return l, nil
			}
			return append(l, b), nil
		})
		if err != nil {
			if hadErr == nil {
				s.secrets().Set(b.SecretRef(), had)
			} else {
				os.Remove(filepath.Join(s.secrets().Dir, b.SecretRef()))
			}
			return nil, err
		}
		return map[string]string{"id": b.ID}, nil
	})

	s.handle("bmc.remove", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p idParam
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		_, b, err := s.bmc(p.ID)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := s.changeBMCs(func(l []config.BMC) ([]config.BMC, error) {
			return slices.DeleteFunc(l, func(x config.BMC) bool { return x.ID == p.ID }), nil
		}); err != nil {
			return nil, err
		}
		os.Remove(filepath.Join(s.secrets().Dir, b.SecretRef()))
		s.bmcs.mu.Lock()
		delete(s.bmcs.jobs, p.ID)
		s.bmcs.mu.Unlock()
		return nil, nil
	})

	s.handle("bmc.power", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ID     string `json:"id"`
			Action string `json:"action"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		if !slices.Contains([]string{bmc.On, bmc.Shutdown, bmc.Off, bmc.Restart}, p.Action) {
			return nil, Userf("Invalid parameters.")
		}
		_, b, err := s.bmc(p.ID)
		if err != nil {
			return nil, err
		}
		s.bmcs.finished(b.ID)
		return nil, s.withBMC(ctx, b, func(ctx context.Context, c bmc.Controller) error { return c.Power(ctx, p.Action) })
	})

	s.handle("bmc.eject", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p idParam
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		_, b, err := s.bmc(p.ID)
		if err != nil {
			return nil, err
		}
		s.bmcs.finished(b.ID)
		return nil, s.withBMC(ctx, b, func(ctx context.Context, c bmc.Controller) error { return c.Eject(ctx) })
	})

	// Starts the server from the boot medium. The medium asks at the server's screen before it erases a disk.
	s.handle("bmc.setup", func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			ID     string        `json:"id"`
			Preset *ServerPreset `json:"preset"` // what the new server is for
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		c, b, err := s.bmc(p.ID)
		if err != nil {
			return nil, err
		}
		if _, err := s.readMediumInfo(); err != nil {
			return nil, err
		}
		_, router, err := c.LANPrefix()
		if err != nil {
			return nil, err
		}
		s.bmcs.mu.Lock()
		defer s.bmcs.mu.Unlock()
		if j, ok := s.bmcs.jobs[b.ID]; ok && j.Step != "done" && j.Error == "" {
			return nil, Userf("This is already running.")
		}
		s.bmcs.jobs[b.ID] = bmcJob{Step: "download"}
		if p.Preset != nil {
			p.Preset.at, p.Preset.BMC = time.Now(), b.ID
			s.live.mu.Lock()
			s.live.preset = p.Preset
			s.live.mu.Unlock()
		}
		go func() {
			if err := s.startMedium(context.Background(), b, "http://"+router.String()+MediumPath); err != nil {
				s.bmcStep(b.ID, func(j *bmcJob) { j.Error = err.Error() })
				s.cfg.Log.Warn("boot medium", "management", b.Name, "err", err)
			}
		}()
		return nil, nil
	})
}

func (s *Server) bmcStep(id string, f func(*bmcJob)) {
	s.bmcs.mu.Lock()
	defer s.bmcs.mu.Unlock()
	if j, ok := s.bmcs.jobs[id]; ok { // it may have been removed meanwhile
		f(&j)
		s.bmcs.jobs[id] = j
	}
}

func (s *Server) startMedium(ctx context.Context, b config.BMC, url string) error {
	if err := s.fetchMedium(ctx, func(n int) { s.bmcStep(b.ID, func(j *bmcJob) { j.Percent = n }) }); err != nil {
		return err
	}
	s.bmcStep(b.ID, func(j *bmcJob) { j.Step, j.Percent = "insert", 0 })
	return s.withBMC(ctx, b, func(ctx context.Context, c bmc.Controller) error {
		if err := c.Insert(ctx, url); err != nil {
			return err
		}
		if err := c.BootMedia(ctx); err != nil {
			return err
		}
		s.bmcStep(b.ID, func(j *bmcJob) { j.Step = "start" })
		st, err := c.Status(ctx)
		if err != nil {
			return err
		}
		action := bmc.On
		if st.On {
			action = bmc.Restart
		}
		if err := c.Power(ctx, action); err != nil {
			return err
		}
		s.bmcStep(b.ID, func(j *bmcJob) { j.Step = "done" })
		return nil
	})
}

func (s *Server) readMediumInfo() (medium, error) {
	var m medium
	b, err := os.ReadFile(s.Path(mediumInfo))
	if err != nil {
		return m, Userf("This version of vanilla-router has no boot medium for servers.")
	}
	if err := json.Unmarshal(b, &m); err != nil || len(m.SHA256) != 64 || m.Size <= 0 || m.Size > mediumMax {
		return m, fmt.Errorf("%s is damaged", mediumInfo)
	}
	return m, nil
}

func fileSum(name string) string {
	f, err := os.Open(name)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// fetchMedium makes sure that the boot medium of this version is there. It only gets its name once the checksum fits.
func (s *Server) fetchMedium(ctx context.Context, progress func(int)) error {
	s.bmcs.medium.Lock()
	defer s.bmcs.medium.Unlock()
	m, err := s.readMediumInfo()
	if err != nil {
		return err
	}
	file := s.Path(MediumFile)
	if fileSum(file) == m.SHA256 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", m.URL, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return Userf("The boot medium could not be downloaded. Is the internet reachable?")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return Userf("The boot medium could not be downloaded (%s).", res.Status)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(file), ".medium-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	h := sha256.New()
	n := int64(0)
	buf := make([]byte, 1<<20)
	for {
		k, err := res.Body.Read(buf)
		if n += int64(k); n > m.Size {
			return Userf("The boot medium does not match its checksum.")
		}
		h.Write(buf[:k])
		if _, werr := f.Write(buf[:k]); werr != nil {
			return werr
		}
		progress(int(n * 100 / m.Size))
		if err == io.EOF {
			break
		}
		if err != nil {
			return Userf("The download was interrupted. Please try again.")
		}
	}
	if hex.EncodeToString(h.Sum(nil)) != m.SHA256 {
		return Userf("The boot medium does not match its checksum.")
	}
	if err := f.Chmod(0o644); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), file)
}
