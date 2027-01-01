// SPDX-License-Identifier: AGPL-3.0-or-later

package apply

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"vanilla-router/internal/config"
)

type completeRunner struct {
	calls []string
	fail  string // first word of the apt-get subcommand that fails
}

func (r *completeRunner) Run(env []string, name string, args ...string) ([]byte, error) {
	call := strings.Join(append([]string{name}, args...), " ")
	r.calls = append(r.calls, call)
	if name == "dpkg-query" {
		return []byte("ii  linux-firmware\nii  linux-firmware-realtek\nii  linux-firmware-intel-wireless\nun  linux-firmware-raspi2\n"), nil
	}
	if name == "apt-get" && r.fail != "" && args[0] == r.fail {
		return []byte("simulated"), errors.New("exit status 100")
	}
	return nil, nil
}

func completeSetup(t *testing.T) (*Applier, *completeRunner, string) {
	t.Helper()
	r := &completeRunner{}
	root := t.TempDir()
	a := &Applier{Root: root, Run: r}
	p := filepath.Join(root, OnlinePackagesFile)
	os.MkdirAll(filepath.Dir(p), 0o755)
	os.WriteFile(p, []byte("ubuntu-server\n"), 0o644)
	os.MkdirAll(filepath.Join(root, filepath.Dir(CompleteStamp)), 0o755)
	return a, r, filepath.Join(root, CompleteStamp)
}

func TestCompleteFetchesPackagesAndAllFirmware(t *testing.T) {
	a, r, stamp := completeSetup(t)
	if err := a.Complete(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stamp); err != nil {
		t.Error("stamp missing:", err)
	}
	has := func(parts ...string) bool {
		return slices.ContainsFunc(r.calls, func(c string) bool {
			for _, p := range parts {
				if !strings.Contains(c, p) {
					return false
				}
			}
			return true
		})
	}
	if has("apt-get update", "Error-Mode=any") {
		t.Error("an unreachable vanilla-router repository would block the step:", r.calls)
	}
	if !has("apt-get install", "ubuntu-server") {
		t.Error("packages not installed:", r.calls)
	}
	// Ubuntu splits the firmware: the package linux-firmware alone would restore almost nothing.
	if !has("apt-get install --reinstall", "linux-firmware-realtek", "linux-firmware-intel-wireless") {
		t.Error("firmware not restored:", r.calls)
	}
	if has("--reinstall", "linux-firmware-raspi2") {
		t.Error("package that is not installed was named:", r.calls)
	}
	if !has("systemctl", "ModemManager.service") {
		t.Error("services of the new packages not turned off again:", r.calls)
	}
}

func TestCompleteWithoutInternetTriesAgainLater(t *testing.T) {
	a, r, stamp := completeSetup(t)
	r.fail = "install" // no candidate without internet
	if err := a.Complete(); err == nil {
		t.Fatal("expected an error so that the timer tries again")
	}
	if _, err := os.Stat(stamp); err == nil {
		t.Error("stamp written although nothing was fetched")
	}
}

func TestCompleteRunsOnlyOnce(t *testing.T) {
	a, r, stamp := completeSetup(t)
	os.WriteFile(stamp, []byte("done\n"), 0o644)
	if err := a.Complete(); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 0 {
		t.Error("ran again:", r.calls)
	}
}

// unitRunner remembers which units systemctl switched on and off, and every unit that was ever switched off.
type unitRunner struct {
	completeRunner
	on, stopped map[string]bool
}

func (r *unitRunner) Run(env []string, name string, args ...string) ([]byte, error) {
	if name == "systemctl" && (args[0] == "enable" || args[0] == "disable") {
		for _, u := range args[1:] {
			r.on[u] = args[0] == "enable"
			if args[0] == "disable" {
				r.stopped[u] = true
			}
		}
	}
	return r.completeRunner.Run(env, name, args...)
}

// The owner may use the router before the rest of the packages has arrived: what is switched on by then stays
// on, without an interruption. Everything else is off.
func TestCompleteKeepsWhatIsSwitchedOn(t *testing.T) {
	sshUnits, fileUnits := []string{"ssh.socket"}, []string{"vr-smbd.service", "vr-webui-files.service"}
	for _, tc := range []struct{ config, ssh, files bool }{
		{false, false, false}, {true, false, false}, {true, true, false}, {true, false, true}, {true, true, true},
	} {
		t.Run(fmt.Sprintf("config=%v ssh=%v files=%v", tc.config, tc.ssh, tc.files), func(t *testing.T) {
			a, _, _ := completeSetup(t)
			r := &unitRunner{on: map[string]bool{}, stopped: map[string]bool{}}
			a.Run = r
			if tc.config {
				_, _, c := setup(t)
				c.Services.SSH = config.SSH{Enabled: tc.ssh, AuthorizedKeys: []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA test"}}
				c.Services.Files = &config.FileShare{Enabled: tc.files}
				b, err := json.Marshal(c)
				if err != nil {
					t.Fatal(err)
				}
				p := a.p(config.Path)
				os.MkdirAll(filepath.Dir(p), 0o755)
				if err := os.WriteFile(p, b, 0o600); err != nil {
					t.Fatal(err)
				}
				if a.current() == nil {
					t.Fatal("the configuration cannot be read")
				}
				for _, u := range sshUnits {
					r.on[u] = tc.ssh
				}
				for _, u := range fileUnits {
					r.on[u] = tc.files
				}
			}
			if err := a.Complete(); err != nil {
				t.Fatal(err)
			}
			check := func(units []string, want bool) {
				for _, u := range units {
					if r.on[u] != want || r.stopped[u] == want {
						t.Errorf("%s: on = %v, was switched off = %v; want on = %v", u, r.on[u], r.stopped[u], want)
					}
				}
			}
			check(sshUnits, tc.ssh)
			if r.stopped["ssh.service"] == tc.ssh { // stopping it would end the sessions
				t.Errorf("ssh.service was switched off = %v with ssh = %v", r.stopped["ssh.service"], tc.ssh)
			}
			check(fileUnits, tc.files)
			check([]string{"smbd.service", "nmbd.service", "samba-ad-dc.service"}, false)
		})
	}
}
