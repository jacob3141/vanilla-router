// SPDX-License-Identifier: AGPL-3.0-or-later

package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Manifest is everything about a version that a restore needs besides the files.
type Manifest struct {
	Version
	// Accounts of this system. A new installation may give them other numbers.
	Users  map[string]int `json:"users"`
	Groups map[string]int `json:"groups"`

	Docker *DockerManifest `json:"docker,omitempty"`
}

type DockerManifest struct {
	Containers []json.RawMessage `json:"containers"`
	Networks   []network         `json:"networks"`
	Volumes    []volume          `json:"volumes"`
	Data       []string          `json:"data"` // volumes whose content is in the backup
	Binds      []bind            `json:"binds"`
	Images     []image           `json:"images"`
}

type bind struct {
	Path string `json:"path"` // on the router
	Dir  string `json:"dir"`  // under containers/binds
	File bool   `json:"file"` // a single file, not a folder
}

type image struct {
	ID   string `json:"id"`
	Ref  string `json:"ref"`
	File string `json:"file"` // under containers/images
}

const (
	stateRoot   = "/var/lib/vanilla-router"
	configRoot  = "/etc/vanilla-router"
	sharesRoot  = "/media/shares"
	sambaDir    = "/var/lib/samba/private"
	dockerLogin = "/root/.docker"
)

var (
	accounts = []string{"vr-webui", "vr-home", "vr-apd", "smbuser", "dnsmasq"}
	// containerState belongs to the containers, not to the settings
	containerState = []string{"stacks", "stack-templates", "docker-webhooks.json"}
	// notSettings is only true for this installation and this moment
	notSettings = append([]string{"generations", "backup", "pending.json", "dnsmasq.leases", "online-complete"}, containerState...)
)

// item is one folder to copy.
type item struct {
	src, dst string // dst relative to the version
	args     []string
}

func onlyFiles(patterns ...string) []string {
	var a []string
	for _, p := range patterns {
		a = append(a, "--include=/"+p)
	}
	return append(a, "--exclude=*")
}

func excludes(names []string) []string {
	var a []string
	for _, n := range names {
		a = append(a, "--exclude=/"+n)
	}
	return a
}

func (e *Engine) backup(ctx context.Context, r *Remote) error {
	srv := r.Srv
	chk, err := r.Check(ctx)
	if err != nil {
		return err
	}
	if !chk.Rsync {
		return errors.New("rsync is missing on the server. Please run the setup command there.")
	}
	if !chk.Folder {
		return errors.New("The folder for the backups does not exist or cannot be written to. Please run the setup command on the server.")
	}
	all, err := r.Versions(ctx)
	if err != nil {
		return err
	}
	router := e.cfg.Backup.RouterID
	root := path.Join(srv.Path, router)
	work := path.Join(root, incomplete)
	var mine []Version
	prev := ""
	for _, v := range all {
		if v.RouterID == router {
			mine = append(mine, v)
			if prev == "" {
				prev = path.Join(root, v.ID)
			}
		}
	}
	if err := r.Sh(ctx, "umask 077; mkdir -p "+quote(work)+"; rm -f "+quote(work)+"/meta.json", nil, nil); err != nil {
		return err
	}

	now := time.Now().UTC().Truncate(time.Second)
	m := Manifest{Users: map[string]int{}, Groups: map[string]int{}, Version: Version{Format: format, RouterID: router,
		RouterName: e.cfg.System.Hostname + "." + e.cfg.DNS.Domain, LAN: e.cfg.LAN.IPv4, Software: e.Version,
		ID: now.Format(idLayout), Created: now, Settings: srv.Settings, Files: srv.Files}}
	for _, v := range mine {
		if v.ID >= m.ID {
			return errors.New("The server already has a newer backup than now. Please check the router's clock.")
		}
	}
	for _, a := range accounts {
		if u, err := user.Lookup(a); err == nil {
			m.Users[a], _ = strconv.Atoi(u.Uid)
		}
		if g, err := user.LookupGroup(a); err == nil {
			m.Groups[a], _ = strconv.Atoi(g.Gid)
		}
	}

	deleteSnapshots(snapPrefix) // left over from an interrupted job
	e.DropBefore()
	snaps := e.newSnapshots()
	defer deleteSnapshots(snapPrefix)

	copyItems := func(items []item) error {
		for _, it := range items {
			args := append([]string{"--delete", "--delete-excluded"}, it.args...)
			if prev != "" {
				args = append(args, "--link-dest="+path.Join(prev, it.dst))
			}
			src := snaps.path(ctx, it.src)
			fi, err := os.Stat(src)
			if errors.Is(err, os.ErrNotExist) {
				continue // not every router has everything, and a container may be younger than the snapshot
			} else if err != nil {
				return err
			}
			if fi.IsDir() {
				src += "/"
			}
			st, err := e.rsync(ctx, r, append(args, "--", src, r.target(true)+":"+path.Join(work, it.dst)+"/")...)
			if err != nil {
				return err
			}
			m.Size += st.size
			m.New += st.sent
		}
		return nil
	}

	// The containers first: the list of what to copy has to match the moment of the snapshot.
	var dk []item
	if srv.Containers {
		e.phase("Reading the containers")
		if m.Docker, dk, err = e.describeDocker(ctx, snaps, srv.Files); err != nil {
			return err
		}
		m.Containers = []string{}
		for _, raw := range m.Docker.Containers {
			if c, err := parseContainer(raw); err == nil {
				m.Containers = append(m.Containers, c.name())
			}
		}
	}
	if srv.Settings {
		e.phase("Backing up the settings")
		if err := copyItems([]item{
			{src: configRoot, dst: "settings/config"},
			{src: stateRoot, dst: "settings/state", args: excludes(notSettings)},
			{src: "/etc/ssh", dst: "settings/ssh", args: onlyFiles("ssh_host_*")},
		}); err != nil {
			return err
		}
	}
	if srv.Containers {
		e.phase("Backing up the containers' data")
		if err := copyItems(dk); err != nil {
			return err
		}
		e.phase("Backing up the container images")
		if err := e.saveImages(ctx, r, m.Docker, prev, work); err != nil {
			return err
		}
	}
	if srv.Files {
		e.phase("Backing up the file share")
		items := []item{{src: sharesRoot, dst: "files/shares"}}
		for _, p := range snaps.below(sharesRoot) {
			items = append(items, item{src: p, dst: "files/shares" + strings.TrimPrefix(p, sharesRoot)})
		}
		items = append(items, item{src: sambaDir, dst: "files/samba", args: onlyFiles("passdb.tdb", "secrets.tdb")})
		if err := copyItems(items); err != nil {
			return err
		}
	}

	e.phase("Finishing the backup")
	m.Warnings = e.job.Warnings
	if err := r.Sh(ctx, cleanScript(work, &m), nil, nil); err != nil {
		return err
	}
	full, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := r.Sh(ctx, "umask 077; cat >"+quote(work+"/manifest.json"), bytes.NewReader(full), nil); err != nil {
		return err
	}
	// The sum of an image archive is not known to rsync, so ask the server for them
	if m.Docker != nil && len(m.Docker.Images) > 0 {
		if out, err := r.Output(ctx, "cat "+quote(work+"/containers/images")+"/*.tar | wc -c"); err == nil {
			n, _ := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
			m.Size += n
		}
	}
	meta, err := json.Marshal(m.Version)
	if err != nil {
		return err
	}
	// The version only counts once its folder has its final name, and it only gets that after everything is on the disk
	dst := path.Join(root, m.ID)
	if err := r.Sh(ctx, "umask 077; set -e; cat >"+quote(work+"/meta.json")+"; sync; mv "+quote(work)+" "+quote(dst)+"; sync", bytes.NewReader(meta), nil); err != nil {
		return err
	}

	loc, err := time.LoadLocation(e.cfg.System.Timezone)
	if err != nil {
		loc = time.UTC
	}
	if old := Expired(srv, append(mine, m.Version), loc); len(old) > 0 {
		e.phase("Deleting old versions")
		var b strings.Builder
		b.WriteString("set -e; cd " + quote(root))
		for _, id := range old { // IDs were checked by Version.Valid
			// First remove what makes it a version, so that an interruption leaves no damaged one in the list
			fmt.Fprintf(&b, "; rm -f %[1]s/meta.json; rm -rf ./%[1]s", id)
		}
		if err := r.Sh(ctx, b.String(), nil, nil); err != nil {
			e.warn("Old versions could not be deleted: %v", err)
		}
	}
	return e.refresh(ctx, r)
}

// cleanScript removes what an interrupted earlier attempt left and what no longer belongs to this backup.
func cleanScript(work string, m *Manifest) string {
	var b strings.Builder
	b.WriteString("set -e; cd " + quote(work))
	if !m.Settings {
		b.WriteString("; rm -rf settings")
	}
	if !m.Files {
		b.WriteString("; rm -rf files")
	}
	if m.Docker == nil {
		b.WriteString("; rm -rf containers")
		return b.String()
	}
	keep := func(dir string, names []string) {
		pat := "''"
		for _, n := range names {
			pat += "|" + quote(n)
		}
		fmt.Fprintf(&b, "\nfor f in containers/%s/*; do case \"${f##*/}\" in %s) ;; *) rm -rf \"$f\" ;; esac; done", dir, pat)
	}
	var binds, images []string
	for _, x := range m.Docker.Binds {
		binds = append(binds, x.Dir)
	}
	for _, x := range m.Docker.Images {
		images = append(images, x.File)
	}
	keep("volumes", m.Docker.Data)
	keep("binds", binds)
	keep("images", images)
	return b.String()
}

// wantBind says whether a folder that a container uses is data. Parts of the system are not, and would do harm on
// another installation. note = the owner should know that it is missing.
func wantBind(src string, share bool) (want, note bool) {
	src = path.Clean(src)
	if within(src, sharesRoot) && share { // already part of the file share
		return false, false
	}
	for _, p := range []string{"/proc", "/sys", "/dev", "/run", "/var/run", "/tmp", "/usr", "/lib", "/bin", "/sbin", "/boot", "/var/log",
		"/var/lib/docker", "/var/lib/containerd", "/etc/ssl", stateRoot, configRoot, snapDir} {
		if within(src, p) {
			return false, false
		}
	}
	switch src {
	case "/", "/etc", "/var", "/var/lib", "/root", "/home", "/media", "/mnt", "/opt", "/srv":
		return false, true // much more than this container's data
	}
	if path.Dir(src) == "/etc" { // /etc/localtime, /etc/passwd …
		fi, err := os.Stat(src)
		return err == nil && fi.IsDir(), false
	}
	return true, false
}

// describeDocker reads all containers and lists the folders with their data.
func (e *Engine) describeDocker(ctx context.Context, snaps *snapshots, share bool) (*DockerManifest, []item, error) {
	d := &DockerManifest{Containers: []json.RawMessage{}}
	if _, err := os.Stat(dockerSocket); err != nil {
		e.warn("Docker is not running, the backup has no containers.")
		return d, nil, nil
	}
	// Freeze first: whatever is described below then exists in the snapshot too
	snaps.path(ctx, "/var/lib/docker/volumes")
	raws, err := e.docker.containers(ctx)
	if err != nil {
		return nil, nil, err
	}
	if d.Networks, err = e.docker.networks(ctx); err != nil {
		return nil, nil, err
	}
	if d.Volumes, err = e.docker.volumes(ctx); err != nil {
		return nil, nil, err
	}
	var items []item
	var keep []string
	for _, n := range containerState {
		keep = append(keep, "--include=/"+n, "--include=/"+n+"/**")
	}
	items = append(items, item{src: stateRoot, dst: "containers/state", args: append(keep, "--exclude=*")},
		item{src: dockerLogin, dst: "containers/login", args: onlyFiles("config.json")})
	for _, v := range d.Volumes {
		if v.local() {
			d.Data = append(d.Data, v.Name)
			items = append(items, item{src: v.Mountpoint, dst: "containers/volumes/" + v.Name})
		} else {
			e.warn("The content of the volume %s is not on this router and is not backed up.", v.Name)
		}
	}
	binds := map[string]bool{}
	images := map[string]bool{}
	for _, raw := range raws {
		c, err := parseContainer(raw)
		if err != nil {
			return nil, nil, err
		}
		if c.HostConfig.AutoRemove || c.Config.Labels["com.docker.swarm.service.id"] != "" {
			continue // one-off containers, they delete themselves
		}
		d.Containers = append(d.Containers, raw)
		if k := c.Image + " " + c.Config.Image; !images[k] {
			images[k] = true
			d.Images = append(d.Images, image{ID: c.Image, Ref: c.Config.Image})
		}
		for _, m := range c.Mounts {
			if m.Type != "bind" || binds[m.Source] {
				continue
			}
			binds[m.Source] = true
			want, note := wantBind(m.Source, share)
			if note {
				e.warn("The folder %s of the container %s is not backed up, because it contains much more than the container's data.", m.Source, c.name())
			}
			if !want {
				continue
			}
			fi, err := os.Stat(m.Source)
			if err != nil || !fi.IsDir() && !fi.Mode().IsRegular() {
				continue // sockets and devices
			}
			sum := sha256.Sum256([]byte(m.Source))
			b := bind{Path: m.Source, Dir: hex.EncodeToString(sum[:8]), File: !fi.IsDir()}
			d.Binds = append(d.Binds, b)
			items = append(items, item{src: b.Path, dst: "containers/binds/" + b.Dir})
			if !b.File {
				for _, p := range snaps.below(b.Path) {
					items = append(items, item{src: p, dst: "containers/binds/" + b.Dir + strings.TrimPrefix(p, b.Path)})
				}
			}
		}
	}
	return d, items, nil
}

// saveImages stores every image that a container uses. Images from a registry may disappear there, and those built on
// the router exist nowhere else. An image never changes, so the archive of the previous version is linked.
func (e *Engine) saveImages(ctx context.Context, r *Remote, d *DockerManifest, prev, work string) error {
	dir := path.Join(work, "containers/images")
	done := map[string]bool{}
	for i := range d.Images {
		img := &d.Images[i]
		// By its name if that still means this image, then the archive contains the name too
		from := img.ID
		if id, err := e.docker.imageID(ctx, img.Ref); err == nil && id == img.ID {
			from = img.Ref
		}
		sum := sha256.Sum256([]byte(img.ID + " " + from))
		img.File = hex.EncodeToString(sum[:16]) + ".tar"
		if done[img.File] {
			continue
		}
		done[img.File] = true
		have, err := r.Output(ctx, fmt.Sprintf(`umask 077; mkdir -p %[1]s; cd %[1]s; f=%[2]s; p=%[3]s
if [ -f "$f" ]; then echo yes; elif [ -n "$p" ] && [ -f "$p/$f" ] && ln "$p/$f" "$f"; then echo yes; fi`,
			quote(dir), quote(img.File), quote(prevImages(prev))))
		if err != nil {
			return err
		}
		if strings.TrimSpace(have) == "yes" {
			continue
		}
		body, err := e.docker.save(ctx, from)
		if err != nil {
			e.warn("The image %s could not be saved: %v", img.Ref, err)
			img.File = ""
			continue
		}
		cr := &countReader{r: body, f: func(n int64) { e.progress(-1, n, "") }}
		tmp := quote(path.Join(dir, img.File+".part"))
		// Without a proper end of the stream the connection breaks off and the archive never gets its name
		err = r.Sh(ctx, "umask 077; cat >"+tmp+" && tar -tf "+tmp+" >/dev/null && mv "+tmp+" "+quote(path.Join(dir, img.File)), cr, nil)
		body.Close()
		if err == nil {
			err = cr.err
		}
		if err != nil {
			return err
		}
	}
	d.Images = slices.DeleteFunc(d.Images, func(i image) bool { return i.File == "" })
	return nil
}

func prevImages(prev string) string {
	if prev == "" {
		return ""
	}
	return path.Join(prev, "containers/images")
}

type countReader struct {
	r   io.Reader
	n   int64
	err error
	f   func(int64)
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if err != nil && !errors.Is(err, io.EOF) {
		c.err = err
	}
	c.f(c.n)
	return n, err
}
