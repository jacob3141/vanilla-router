// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"vanilla-router/internal/disk"
	"vanilla-router/internal/install"
	"vanilla-router/internal/netboot"
	"vanilla-router/internal/tui"
)

// remote reports to the router if the medium was started over the network. The owner then answers on the page "Servers"
// instead of at this screen. All methods also work on nil: then nobody listens.
type remote struct {
	p    *netboot.Params
	c    *http.Client
	base netboot.Report

	quiet func() // ends the message that is being repeated
}

const askEvery = 2 * time.Second

var errCancelled = errors.New("the installation was cancelled on the router. Nothing was changed")

func newRemote(p *netboot.Params) *remote {
	if p == nil {
		return nil
	}
	return &remote{p: p, c: p.Client(), quiet: func() {}}
}

func (r *remote) cards() []string {
	if r == nil {
		return nil
	}
	return r.p.MACs
}

func (r *remote) send(ctx context.Context, x netboot.Report) (netboot.Answer, error) {
	x.MAC, x.Address = r.base.MAC, r.base.Address
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return r.p.Send(ctx, r.c, x)
}

// say tells the router what happens from now on and repeats it, so that the router also knows that the server still works.
// It ends with the next message. Only one goroutine reports, messages cannot overtake each other.
func (r *remote) say(x netboot.Report) {
	if r == nil {
		return
	}
	r.quiet()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r.quiet = func() {
		cancel()
		<-done
	}
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			r.send(ctx, x)
			select {
			case <-ctx.Done():
			case <-time.After(askEvery):
			}
		}
	}()
}

// choose shows the disks on the page and waits for the owner.
func (r *remote) choose(p *tui.Prompt, run install.Runner) (*netboot.Choice, error) {
	ds, content, err := candidates(run)
	if err != nil {
		return nil, err
	}
	x := netboot.Report{Step: netboot.StepDisks}
	for _, d := range ds {
		x.Disks = append(x.Disks, netboot.Disk{Name: d.Name, Label: d.Label(), Serial: disk.Serial("/sys", d.Name), Content: content[d.Name], Size: d.SizeBytes})
	}
	p.Say("Please choose the disk on the page \"Servers\" of your router. Nothing is erased before that.")
	stop := p.StartSpinner("Waiting")
	defer stop()
	var down time.Time // since when the router does not answer
	for ; ; time.Sleep(askEvery) {
		a, err := r.send(context.Background(), x)
		switch {
		case err != nil:
			if down.IsZero() {
				down = time.Now()
			}
			if time.Since(down) > 10*time.Minute {
				return nil, err
			}
			continue
		case a.Cancel:
			return nil, errCancelled
		case a.Install != nil:
			c := *a.Install
			c.Disks = nil
			for _, n := range a.Install.Disks { // only what was offered here
				if !slices.ContainsFunc(ds, func(d disk.Disk) bool { return d.Name == n }) {
					return nil, errors.New("the router chose a disk that does not exist")
				}
				c.Disks = append(c.Disks, filepath.Join("/dev", n))
			}
			return &c, nil
		}
		down = time.Time{}
	}
}

// done hands over the password. Without it nobody could sign in, so it waits until the router has it.
func (r *remote) done(p *tui.Prompt, x netboot.Report) {
	r.quiet()
	for end := time.Now().Add(10 * time.Minute); time.Now().Before(end); time.Sleep(askEvery) {
		if a, err := r.send(context.Background(), x); err == nil && !a.Cancel {
			return
		}
	}
	p.WaitEnter("\nThe router does not answer. Please write the password down and press Enter to restart.")
}

// failed shows the error on the page until the owner wants to try again.
func (r *remote) failed(p *tui.Prompt, err error) {
	r.quiet()
	if errors.Is(err, errCancelled) { // back to what was on the disk before
		p.Say("Restarting …")
		time.Sleep(5 * time.Second)
		syscall.Sync()
		syscall.Reboot(syscall.LINUX_REBOOT_CMD_RESTART)
		return
	}
	p.Say("Your router shows this too, on the page \"Servers\". There you can try again.")
	for last := time.Now(); time.Since(last) < 2*time.Minute; time.Sleep(askEvery) {
		a, serr := r.send(context.Background(), netboot.Report{Step: netboot.StepError, Error: err.Error()})
		if serr != nil {
			continue
		}
		if a.Retry {
			return
		}
		if a.Cancel {
			break
		}
		last = time.Now()
	}
	p.WaitEnter("Press Enter to start over.")
}
