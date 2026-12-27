// SPDX-License-Identifier: AGPL-3.0-or-later

package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"vanilla-router/internal/apply"
	"vanilla-router/internal/config"
)

// restore brings back the chosen parts of a version.
//
// The order matters: everything that needs the server comes first, because the restored settings may give the router
// another address, and then the server is out of reach until it has asked for a new one. The containers start last, their
// networks need the ports from the restored settings.
func (e *Engine) restore(ctx context.Context, srv config.BackupServer, q Request) error {
	a := &apply.Applier{Root: "/", Run: apply.ExecRunner{}}
	if q.Settings && a.Pending() != nil {
		return errors.New("A change of the settings is still waiting for confirmation. Please confirm or revert it first.")
	}
	stage, err := os.MkdirTemp(e.Store.State, "stage-") // same file system as the target, readable by root only
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)

	var m Manifest
	var next *config.Config
	images := map[string]string{} // image ID → name to start the container with
	started := false              // from here on something has changed
	err = e.withServer(ctx, srv, true, func(r *Remote) error {
		e.phase("Reading the backup")
		src := path.Join(srv.Path, q.Router, q.Version)
		out, err := r.Output(ctx, "cat "+quote(src+"/manifest.json"))
		if err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(out), &m); err != nil || !m.Valid() {
			return errors.New("This backup cannot be read. It may come from a newer version of vanilla-router.")
		}
		if q.Settings && !m.Settings || q.Files && !m.Files || q.Containers && m.Docker == nil {
			return errors.New("This backup does not contain everything you chose.")
		}
		remote := r.target(true) + ":" + src + "/"
		// Everything that can fail without consequences comes before the first change
		if q.Settings {
			e.phase("Fetching the settings")
			if _, err := e.rsync(ctx, r, append(accountMaps(m), "--", remote+"settings/", stage+"/")...); err != nil {
				return err
			}
			if next, err = stagedConfig(filepath.Join(stage, "config/config.json"), e.cfg, localMACs(), exists); err != nil {
				return err
			}
		}
		if q.Containers {
			if err := e.docker.call(ctx, "GET", "/version", nil, nil); err != nil {
				return err
			}
			e.phase("Fetching the container images")
			if err := e.loadImages(ctx, r, m.Docker, src, images); err != nil {
				return err
			}
		}
		e.phase("Keeping the state before the restore")
		e.keepBefore(ctx)
		started = true
		if q.Files {
			if err := e.restoreFiles(ctx, r, m, remote); err != nil {
				return err
			}
		}
		if q.Containers {
			return e.restoreContainerData(ctx, r, m.Docker, src, remote)
		}
		return nil
	})
	if err != nil {
		if started {
			return fmt.Errorf("%w The restore is incomplete, please start it again.", dot(err))
		}
		return err
	}

	// From here on the server is no longer needed, and stopping halfway would be worse than finishing
	ctx = context.WithoutCancel(ctx)
	var errs []error
	if q.Settings {
		e.phase("Applying the settings")
		if err := e.restoreSettings(a, stage, next); err != nil {
			errs = append(errs, fmt.Errorf("The settings were not restored: %w", err))
		}
	}
	if q.Containers {
		e.phase("Creating the containers")
		if err := e.createContainers(ctx, m.Docker, images); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func dot(err error) error {
	if s := err.Error(); !strings.HasSuffix(s, ".") {
		return fmt.Errorf("%w.", err)
	}
	return err
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

// localMACs lists the MAC addresses of this computer's ports.
func localMACs() map[string]bool {
	out := map[string]bool{}
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		out[i.HardwareAddr.String()] = true
	}
	return out
}

// accountMaps translates the owners of files: the same accounts may have other numbers on this installation.
func accountMaps(m Manifest) []string {
	mk := func(flag string, ids map[string]int, look func(string) (string, error)) string {
		var l []string
		for name, id := range ids {
			if now, err := look(name); err == nil && now != strconv.Itoa(id) {
				l = append(l, fmt.Sprintf("%d:%s", id, now))
			}
		}
		if len(l) == 0 {
			return ""
		}
		slices.Sort(l)
		return flag + strings.Join(l, ",")
	}
	var out []string
	if f := mk("--usermap=", m.Users, func(n string) (string, error) {
		u, err := user.Lookup(n)
		if err != nil {
			return "", err
		}
		return u.Uid, nil
	}); f != "" {
		out = append(out, f)
	}
	if f := mk("--groupmap=", m.Groups, func(n string) (string, error) {
		g, err := user.LookupGroup(n)
		if err != nil {
			return "", err
		}
		return g.Gid, nil
	}); f != "" {
		out = append(out, f)
	}
	return out
}

func stagedConfig(p string, cur *config.Config, macs map[string]bool, exists func(string) bool) (*config.Config, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, errors.New("The settings are missing in this backup.")
	}
	old, err := config.Parse(b)
	if err != nil {
		return nil, fmt.Errorf("The settings in this backup cannot be read. If they come from a newer version, please update this router first. (%w)", err)
	}
	c := adapt(old, cur, macs, func(ifc string) bool { return exists("/sys/class/net/" + ifc) })
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("The settings in this backup are not valid: %w", err)
	}
	return c, nil
}

// adapt fits the settings of a backup to this computer. On the same hardware they stay as they are.
func adapt(old, cur *config.Config, macs map[string]bool, hasIf func(string) bool) *config.Config {
	c := *old
	same := macs[old.WAN.MatchMAC]
	for _, m := range old.LAN.Members {
		same = same && macs[m]
	}
	if !same {
		// Another computer: which port leads where was found out when it was installed
		c.WAN.MatchMAC = cur.WAN.MatchMAC
		c.LAN.Members = slices.Clone(cur.LAN.Members)
	}
	if old.WiFi != nil && !hasIf(old.WiFi.Interface) {
		w := *old.WiFi
		w.Enabled = false
		c.WiFi = &w
	}
	c.Backup = mergeBackup(old.Backup, cur.Backup)
	return &c
}

// mergeBackup keeps the series of the restored router, and the servers as they are now: an old backup must neither lose
// a server that was added later nor bring back a replaced key.
func mergeBackup(old, cur *config.Backup) *config.Backup {
	if old == nil {
		return cur
	}
	if cur == nil {
		return old
	}
	out := config.Backup{RouterID: old.RouterID}
	for _, s := range old.Servers {
		for _, now := range cur.Servers {
			if now.ID == s.ID {
				// Whether it runs on schedule comes from the backup: reading a recovery file switches that off
				now.Schedule = now.Schedule || s.Schedule
				s = now
				break
			}
		}
		out.Servers = append(out.Servers, s)
	}
	for _, now := range cur.Servers {
		if !slices.ContainsFunc(out.Servers, func(s config.BackupServer) bool {
			return s.ID == now.ID || s.Path == now.Path && (s.Host == now.Host || s.MAC != "" && s.MAC == now.MAC)
		}) {
			out.Servers = append(out.Servers, now)
		}
	}
	return &out
}

func systemctl(args ...string) error {
	out, err := apply.ExecRunner{}.Run(nil, "systemctl", args...)
	if err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func active(unit string) bool { return systemctl("is-active", "--quiet", unit) == nil }

// restoreFiles brings the file share back. Files that are not in the backup stay.
func (e *Engine) restoreFiles(ctx context.Context, r *Remote, m Manifest, remote string) error {
	e.phase("Restoring the file share")
	maps := accountMaps(m)
	if _, err := e.rsync(ctx, r, append(maps, "--", remote+"files/shares/", sharesRoot+"/")...); err != nil {
		return err
	}
	if out, err := r.Output(ctx, "ls "+quote(path.Join(r.Srv.Path, m.RouterID, m.ID, "files/samba"))+" 2>/dev/null || true"); err != nil || strings.TrimSpace(out) == "" {
		return err
	}
	on := active("vr-smbd.service")
	if on {
		systemctl("stop", "vr-smbd.service") // it keeps the password database open
	}
	// Into place at once, because Samba's folder has more in it
	_, err := e.rsync(ctx, r, append(maps, "--ignore-times", "--", remote+"files/samba/", sambaDir+"/")...)
	if on {
		if serr := systemctl("start", "vr-smbd.service"); err == nil && serr != nil {
			e.warn("The file share did not start again: %v", serr)
		}
	}
	return err
}

func (e *Engine) loadImages(ctx context.Context, r *Remote, d *DockerManifest, src string, names map[string]string) error {
	for _, i := range d.Images {
		if id, err := e.docker.imageID(ctx, i.Ref); err == nil && id == i.ID {
			names[i.ID+" "+i.Ref] = i.Ref
			continue
		}
		pr, pw := io.Pipe()
		go func() {
			pw.CloseWithError(r.Sh(ctx, "exec cat "+quote(path.Join(src, "containers/images", i.File)), nil, pw))
		}()
		loaded, err := e.docker.load(ctx, &countReader{r: pr, f: func(n int64) { e.progress(-1, n, "") }})
		pr.Close()
		if err != nil {
			return fmt.Errorf("The image %s could not be loaded: %w", i.Ref, err)
		}
		if id, _ := e.docker.imageID(ctx, i.Ref); id != "" && loaded == i.Ref {
			names[i.ID+" "+i.Ref] = i.Ref
			continue
		}
		names[i.ID+" "+i.Ref] = loaded
		if strings.HasPrefix(i.Ref, "sha256:") || strings.Contains(i.Ref, "@") {
			continue // such a reference is no name that could be given
		}
		if err := e.docker.tag(ctx, loaded, i.Ref); err == nil {
			names[i.ID+" "+i.Ref] = i.Ref
		}
	}
	return nil
}

// restoreContainerData replaces the containers' data. Containers that use it are stopped, those from the backup are
// removed and created again later.
func (e *Engine) restoreContainerData(ctx context.Context, r *Remote, d *DockerManifest, src, remote string) error {
	e.phase("Restoring the containers' data")
	names := map[string]bool{}
	for _, raw := range d.Containers {
		if c, err := parseContainer(raw); err == nil {
			names[c.name()] = true
		}
	}
	raws, err := e.docker.containers(ctx)
	if err != nil {
		return err
	}
	for _, raw := range raws {
		c, err := parseContainer(raw)
		if err != nil {
			continue
		}
		uses := slices.ContainsFunc(c.Mounts, func(m mountPoint) bool {
			return m.Type == "volume" && slices.Contains(d.Data, m.Name) ||
				m.Type == "bind" && slices.ContainsFunc(d.Binds, func(b bind) bool { return within(m.Source, b.Path) || within(b.Path, m.Source) })
		})
		if c.State.Running && (uses || names[c.name()]) {
			if err := e.docker.stop(ctx, c.ID); err != nil {
				return err
			}
			if !names[c.name()] {
				e.warn("The container %s was stopped, because it uses restored data. Please start it again.", c.name())
			}
		}
		if names[c.name()] {
			if err := e.docker.remove(ctx, c.ID); err != nil {
				return err
			}
		}
	}
	for _, v := range d.Volumes {
		now, err := e.docker.ensureVolume(ctx, v)
		if err != nil {
			return err
		}
		if slices.Contains(d.Data, v.Name) && now.local() {
			if _, err := e.rsync(ctx, r, "--delete", "--", remote+"containers/volumes/"+v.Name+"/", now.Mountpoint+"/"); err != nil {
				return err
			}
		}
	}
	for _, b := range d.Binds {
		if want, _ := wantBind(b.Path, false); !want && !within(b.Path, sharesRoot) {
			continue // the backup is data from another computer, it does not decide about parts of this system
		}
		if b.File {
			_, err = e.rsync(ctx, r, "--", remote+"containers/binds/"+b.Dir+"/"+path.Base(b.Path), path.Dir(b.Path)+"/")
		} else {
			_, err = e.rsync(ctx, r, "--delete", "--", remote+"containers/binds/"+b.Dir+"/", b.Path+"/")
		}
		if err != nil {
			return err
		}
	}
	have, err := r.Output(ctx, "cd "+quote(src)+"; for d in state login; do [ ! -d containers/$d ] || echo $d; done")
	if err != nil {
		return err
	}
	for _, x := range strings.Fields(have) {
		dst := map[string]string{"state": stateRoot, "login": dockerLogin}[x]
		// The top folders themselves keep their owner and mode
		if _, err := e.rsync(ctx, r, "--omit-dir-times", "--", remote+"containers/"+x+"/", dst+"/"); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) createContainers(ctx context.Context, d *DockerManifest, images map[string]string) error {
	var failed []string
	for _, n := range d.Networks {
		if err := e.docker.ensureNetwork(ctx, n); err != nil {
			e.warn("The Docker network %s could not be created: %v", n.Name, err)
		}
	}
	names := map[string]string{}
	var todo []container
	raws := map[string]json.RawMessage{}
	for _, raw := range d.Containers {
		c, err := parseContainer(raw)
		if err != nil {
			return err
		}
		names[c.ID], raws[c.ID] = c.name(), raw
		todo = append(todo, c)
	}
	// Containers can depend on each other (shared network or volumes), so go round until nothing works any more
	reason := map[string]error{}
	round := func(l []container, f func(container) error) []container {
		for {
			var left []container
			for _, c := range l {
				if err := f(c); err != nil {
					reason[c.ID] = err
					left = append(left, c)
				}
			}
			if len(left) == 0 || len(left) == len(l) {
				return left
			}
			l = left
		}
	}
	left := round(todo, func(c container) error {
		spec, err := createSpec(raws[c.ID], names, images[c.Image+" "+c.Config.Image])
		if err != nil {
			return err
		}
		return e.docker.create(ctx, c.name(), spec)
	})
	var run []container
	for _, c := range todo {
		if c.State.Running && !slices.ContainsFunc(left, func(x container) bool { return x.ID == c.ID }) {
			run = append(run, c)
		}
	}
	left = append(left, round(run, func(c container) error { return e.docker.start(ctx, c.name()) })...)
	for _, c := range left {
		failed = append(failed, fmt.Sprintf("%s (%v)", c.name(), reason[c.ID]))
	}
	if len(failed) > 0 {
		return fmt.Errorf("These containers did not start: %s", strings.Join(failed, ", "))
	}
	return nil
}

// restoreSettings puts the fetched settings into place and applies them like any other change: checked first, and rolled
// back if the router is not healthy afterwards. There is no confirmation: the restored settings have worked before, and
// whoever restores a replaced router needs time to reach it at its old address again.
func (e *Engine) restoreSettings(a *apply.Applier, stage string, next *config.Config) error {
	ctx := context.Background()
	// They keep their data in memory and would write it over the restored files
	units := []string{"vr-webui.service", "vr-home.service", "vr-apd.service"}
	var on []string
	for _, u := range units {
		if active(u) {
			on = append(on, u)
			systemctl("stop", u)
		}
	}
	defer func() {
		for _, u := range on {
			if err := systemctl("start", u); err != nil {
				e.logf("%v", err)
			}
		}
	}()
	copyTo := func(src, dst string, args ...string) error {
		if !exists(filepath.Join(stage, src)) {
			return nil
		}
		_, err := e.rsync(ctx, nil, append(args, "--", filepath.Join(stage, src)+"/", dst+"/")...)
		return err
	}
	// A key made since the backup stays, see mergeBackup
	if err := errors.Join(
		copyTo("config/secrets", configRoot+"/secrets", "--exclude=/backup-*"),
		copyTo("config/secrets", configRoot+"/secrets", "--ignore-existing"),
	); err != nil {
		return err
	}
	if _, err := a.Apply(next, apply.DirSecrets{Dir: configRoot + "/secrets"}, apply.Options{}); err != nil {
		return err
	}
	err := errors.Join(
		copyTo("state", stateRoot, excludes(notSettings)...),
		copyTo("config/tls", configRoot+"/tls"),
		copyTo("ssh", "/etc/ssh", "--include=/ssh_host_*", "--exclude=*", "--omit-dir-times"),
	)
	if active("ssh.service") {
		systemctl("try-restart", "ssh.service")
	}
	// The schedule continues from here, not with a backup of the moment after the restore
	for _, s := range backupServers(next) {
		e.Store.Update(s.ID, func(st *State) {
			if st.Since.IsZero() {
				st.Since = time.Now()
			}
		})
	}
	return err
}

func backupServers(c *config.Config) []config.BackupServer {
	if c.Backup == nil {
		return nil
	}
	return c.Backup.Servers
}
