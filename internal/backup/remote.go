// SPDX-License-Identifier: AGPL-3.0-or-later

package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"vanilla-router/internal/config"
	"vanilla-router/internal/sys"
)

// Servers with a long self-test need several minutes until SSH answers.
const (
	wakeTimeout  = 15 * time.Minute
	wakeInterval = 20 * time.Second
	dialTimeout  = 3 * time.Second
)

// Remote is a server whose address is known. All connections use the key made for it and accept only the pinned host key.
type Remote struct {
	Srv        config.BackupServer
	Addr       string
	Secrets    string
	knownHosts string
}

// NewKey creates the key pair for a server and returns the public key. An old one is replaced.
func NewKey(ctx context.Context, secrets string, srv config.BackupServer) (string, error) {
	if err := os.MkdirAll(secrets, 0o700); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(secrets, ".backup-key")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	tmp := filepath.Join(dir, "key")
	if out, err := command(ctx, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "vanilla-router-backup", "-f", tmp).CombinedOutput(); err != nil {
		return "", fmt.Errorf("ssh-keygen: %w: %s", err, bytes.TrimSpace(out))
	}
	pub, err := os.ReadFile(tmp + ".pub")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(pub)), os.Rename(tmp, filepath.Join(secrets, srv.KeyRef()))
}

// Fingerprint in the form that ssh-keygen -l shows.
func Fingerprint(key string) string {
	f := strings.Fields(key)
	if len(f) < 2 {
		return ""
	}
	b, err := base64.StdEncoding.DecodeString(f[1])
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// ScanHostKey asks a server for its key. What it says is only trusted after the owner compared the fingerprint.
func ScanHostKey(ctx context.Context, addr string, port int) (string, error) {
	out, _ := command(ctx, "ssh-keyscan", "-T", "5", "-p", strconv.Itoa(port), "-t", "ed25519,ecdsa,rsa", addr).Output()
	best := ""
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Fields(l)
		if len(f) != 3 || strings.HasPrefix(l, "#") {
			continue
		}
		if best == "" || f[1] == "ssh-ed25519" {
			best = f[1] + " " + f[2]
		}
	}
	if best == "" {
		return "", errors.New("The server does not answer. Is it switched on, and does it run an SSH server?")
	}
	return best, nil
}

func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C.UTF-8", "HOME=/nonexistent"}
	// First ask politely, so that rsync can clean up its temporary file on the other side
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 10 * time.Second
	return cmd
}

func answers(ctx context.Context, addr string, port int) bool {
	d := net.Dialer{Timeout: dialTimeout}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(addr, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// Find returns the address at which a server answers. If its configured address does not, the router looks for its MAC:
// a new router may have given the server another address.
func Find(ctx context.Context, srv config.BackupServer) (string, bool) {
	tried := map[string]bool{}
	try := func(a string) bool {
		if a == "" || tried[a] {
			return false
		}
		tried[a] = true
		return answers(ctx, a, srv.Port)
	}
	if try(srv.Host) {
		return srv.Host, true
	}
	if srv.MAC == "" {
		return "", false
	}
	if ls, err := sys.ReadLeases(); err == nil {
		for _, l := range ls {
			if l.MAC == srv.MAC && try(l.IP) {
				return l.IP, true
			}
		}
	}
	if ns, err := sys.Neighbors(ctx, "lan0"); err == nil {
		for _, n := range ns {
			if a, err := netip.ParseAddr(n.IP); n.MAC == srv.MAC && err == nil && a.Is4() && try(n.IP) {
				return n.IP, true
			}
		}
	}
	return "", false
}

// Wake sends the Wake-on-LAN packet.
func Wake(ctx context.Context, c *config.Config, srv config.BackupServer) error {
	lan, router, err := c.LANPrefix()
	if err != nil {
		return err
	}
	if srv.MAC == "" {
		return errors.New("Switching the server on needs its MAC address.")
	}
	return sys.SendWOL(ctx, router, lan, srv.MAC)
}

// Open prepares connections to a server at an address.
func Open(srv config.BackupServer, addr, secrets, dir string) (*Remote, error) {
	if srv.HostKey == "" {
		return nil, errors.New("Please confirm the server's fingerprint first.")
	}
	r := &Remote{Srv: srv, Addr: addr, Secrets: secrets, knownHosts: filepath.Join(dir, "known_hosts-"+srv.ID)}
	return r, config.WriteFileAtomic(r.knownHosts, []byte(r.alias()+" "+srv.HostKey+"\n"), 0o600)
}

func (r *Remote) alias() string { return "vr-backup-" + r.Srv.ID }

func (r *Remote) sshArgs() []string {
	return []string{"-F", "/dev/null", "-p", strconv.Itoa(r.Srv.Port), "-i", filepath.Join(r.Secrets, r.Srv.KeyRef()),
		"-o", "BatchMode=yes", "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none", "-o", "StrictHostKeyChecking=yes",
		"-o", "UserKnownHostsFile=" + r.knownHosts, "-o", "GlobalKnownHostsFile=/dev/null", "-o", "HostKeyAlias=" + r.alias(),
		"-o", "ConnectTimeout=15", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=8", "-o", "LogLevel=ERROR"}
}

// target is user@host, with IPv6 addresses as rsync and ssh want them.
func (r *Remote) target(brackets bool) string {
	a := r.Addr
	if brackets && strings.Contains(a, ":") {
		a = "[" + a + "]"
	}
	return r.Srv.User + "@" + a
}

// Sh runs a script on the server. Values must go through quote.
func (r *Remote) Sh(ctx context.Context, script string, in io.Reader, out io.Writer) error {
	cmd := command(ctx, "ssh", append(r.sshArgs(), "--", r.target(false), "exec sh -c "+quote(script))...)
	cmd.Stdin, cmd.Stdout = in, out
	var stderr tail
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return sshError(err, stderr.String())
	}
	return nil
}

// Output runs a script and returns what it prints.
func (r *Remote) Output(ctx context.Context, script string) (string, error) {
	var b bytes.Buffer
	err := r.Sh(ctx, script, nil, &b)
	return b.String(), err
}

func sshError(err error, stderr string) error {
	switch {
	case strings.Contains(stderr, "Permission denied"):
		return errors.New("The server does not accept the router's key. Please run the setup command on the server.")
	case strings.Contains(stderr, "Host key verification failed"), strings.Contains(stderr, "REMOTE HOST IDENTIFICATION HAS CHANGED"):
		return errors.New("The server identifies itself with another key than the one you confirmed. If it was reinstalled, please check its fingerprint again.")
	}
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	if l := strings.TrimSpace(lines[len(lines)-1]); l != "" {
		return fmt.Errorf("Error on the server: %s", l)
	}
	return fmt.Errorf("The connection to the server failed: %w", err)
}

// quote makes a value safe for sh.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// tail keeps the end of an error output.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 8192 {
		t.b = append([]byte(nil), t.b[len(t.b)-4096:]...)
	}
	return len(p), nil
}
func (t *tail) String() string { return string(t.b) }

// Versions lists all backups on the server, also those of other routers: after a replacement the new router has to find
// the old one's.
func (r *Remote) Versions(ctx context.Context) ([]Version, error) {
	out, err := r.Output(ctx, "cd "+quote(r.Srv.Path)+` 2>/dev/null || exit 0
for f in */[0-9]*/meta.json; do [ -f "$f" ] && { cat "$f"; echo; }; done; exit 0`)
	if err != nil {
		return nil, err
	}
	vs := []Version{}
	for _, l := range strings.Split(out, "\n") {
		var v Version
		if json.Unmarshal([]byte(l), &v) == nil && v.Valid() {
			vs = append(vs, v)
		}
	}
	sort.Slice(vs, func(i, j int) bool { return vs[i].ID > vs[j].ID })
	return vs, nil
}

// Space returns free and total bytes of the backup folder's file system.
func (r *Remote) Space(ctx context.Context) (free, total int64) {
	out, err := r.Output(ctx, "df -Pk "+quote(r.Srv.Path)+" | tail -n 1")
	if f := strings.Fields(out); err == nil && len(f) >= 4 {
		total, _ = strconv.ParseInt(f[1], 10, 64)
		free, _ = strconv.ParseInt(f[3], 10, 64)
	}
	return free * 1024, total * 1024
}

// powerOff is run through sh. The setup command allows exactly this one command with sudo.
const (
	powerOff   = `if [ "$(id -u)" = 0 ]; then systemctl poweroff; else sudo -n /usr/bin/systemctl poweroff; fi`
	powerCheck = `if [ "$(id -u)" = 0 ]; then echo yes; elif sudo -n -l /usr/bin/systemctl poweroff >/dev/null 2>&1; then echo yes; else echo no; fi`
)

// PowerOff shuts the server down. The connection may break before the command ends.
func (r *Remote) PowerOff(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err := r.Sh(ctx, powerOff, nil, nil)
	if err == nil {
		return nil
	}
	for range 10 { // the server is already going down
		if !answers(ctx, r.Addr, r.Srv.Port) {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(2 * time.Second):
		}
	}
	return err
}

// Check is the result of a connection test.
type Check struct {
	Address string `json:"address"`
	Rsync   bool   `json:"rsync"`
	Folder  bool   `json:"folder"`
	Power   bool   `json:"power"`
	Free    int64  `json:"free"`
	Total   int64  `json:"total"`
	MAC     string `json:"mac"`
}

// Check tests everything a backup will need.
func (r *Remote) Check(ctx context.Context) (*Check, error) {
	p := quote(r.Srv.Path)
	out, err := r.Output(ctx, `command -v rsync >/dev/null && echo rsync=yes
mkdir -p `+p+` 2>/dev/null; [ -d `+p+` ] && [ -w `+p+` ] && echo folder=yes
echo power=$(`+powerCheck+`)`)
	if err != nil {
		return nil, err
	}
	c := &Check{Address: r.Addr, Rsync: strings.Contains(out, "rsync=yes"), Folder: strings.Contains(out, "folder=yes"), Power: strings.Contains(out, "power=yes")}
	c.Free, c.Total = r.Space(ctx)
	if ns, err := sys.Neighbors(ctx, "lan0"); err == nil {
		for _, n := range ns {
			if n.IP == r.Addr {
				c.MAC = n.MAC
			}
		}
	}
	return c, nil
}
