// SPDX-License-Identifier: AGPL-3.0-or-later

package backup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
)

// docker talks to the Docker Engine directly. The command line would lose settings that it has no flag for; what the
// engine reports about a container can be given back to it almost unchanged.
type docker struct{ http *http.Client }

const dockerSocket = "/run/docker.sock"

func newDocker(sock string) *docker {
	return &docker{&http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}}}}
}

type dockerError struct {
	Status int
	Msg    string
}

func (e *dockerError) Error() string { return "Docker: " + e.Msg }

func notFound(err error) bool {
	var e *dockerError
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

func (d *docker) do(ctx context.Context, method, p string, body io.Reader, ctype string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+p, body)
	if err != nil {
		return nil, err
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	res, err := d.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Docker is not responding: %w", err)
	}
	if res.StatusCode >= 400 {
		defer res.Body.Close()
		var m struct {
			Message string `json:"message"`
		}
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		if json.Unmarshal(b, &m) != nil || m.Message == "" {
			m.Message = res.Status
		}
		return nil, &dockerError{res.StatusCode, m.Message}
	}
	return res, nil
}

func (d *docker) call(ctx context.Context, method, p string, in, out any) error {
	var body io.Reader
	ctype := ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, ctype = bytes.NewReader(b), "application/json"
	}
	res, err := d.do(ctx, method, p, body, ctype)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if out == nil {
		_, err = io.Copy(io.Discard, res.Body)
		return err
	}
	return json.NewDecoder(res.Body).Decode(out)
}

// container is the part of an inspect result that this package looks at. The whole result stays in Raw.
type container struct {
	ID    string `json:"Id"`
	Name  string `json:"Name"`
	Image string `json:"Image"`
	State struct {
		Running bool `json:"Running"`
	} `json:"State"`
	Config struct {
		Image  string            `json:"Image"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	HostConfig struct {
		NetworkMode string `json:"NetworkMode"`
		AutoRemove  bool   `json:"AutoRemove"`
	} `json:"HostConfig"`
	Mounts []mountPoint `json:"Mounts"`
}

type mountPoint struct {
	Type        string `json:"Type"`
	Name        string `json:"Name"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
	RW          bool   `json:"RW"`
}

func (c container) name() string { return strings.TrimPrefix(c.Name, "/") }

func parseContainer(raw json.RawMessage) (c container, err error) {
	err = json.Unmarshal(raw, &c)
	return c, err
}

// containers returns the inspect results of all containers.
func (d *docker) containers(ctx context.Context) ([]json.RawMessage, error) {
	var l []struct {
		ID string `json:"Id"`
	}
	if err := d.call(ctx, "GET", "/containers/json?all=1", nil, &l); err != nil {
		return nil, err
	}
	out := []json.RawMessage{}
	for _, c := range l {
		var raw json.RawMessage
		if err := d.call(ctx, "GET", "/containers/"+c.ID+"/json", nil, &raw); err != nil {
			if notFound(err) {
				continue // removed in the meantime
			}
			return nil, err
		}
		out = append(out, raw)
	}
	return out, nil
}

type network struct {
	Name       string            `json:"Name"`
	Driver     string            `json:"Driver"`
	Scope      string            `json:"Scope,omitempty"`
	Internal   bool              `json:"Internal"`
	Attachable bool              `json:"Attachable"`
	EnableIPv4 *bool             `json:"EnableIPv4,omitempty"`
	EnableIPv6 bool              `json:"EnableIPv6"`
	IPAM       json.RawMessage   `json:"IPAM,omitempty"`
	Options    map[string]string `json:"Options,omitempty"`
	Labels     map[string]string `json:"Labels,omitempty"`
}

func (d *docker) networks(ctx context.Context) ([]network, error) {
	var all, out []network
	if err := d.call(ctx, "GET", "/networks", nil, &all); err != nil {
		return nil, err
	}
	for _, n := range all {
		if n.Name != "bridge" && n.Name != "host" && n.Name != "none" && n.Scope != "swarm" {
			out = append(out, n)
		}
	}
	return out, nil
}

type volume struct {
	Name       string            `json:"Name"`
	Driver     string            `json:"Driver"`
	Mountpoint string            `json:"Mountpoint,omitempty"`
	Options    map[string]string `json:"Options,omitempty"`
	Labels     map[string]string `json:"Labels,omitempty"`
}

// local says whether the data is on this router (and not, for example, an NFS share).
func (v volume) local() bool { return v.Driver == "local" && len(v.Options) == 0 && v.Mountpoint != "" }

func (d *docker) volumes(ctx context.Context) ([]volume, error) {
	var l struct{ Volumes []volume }
	err := d.call(ctx, "GET", "/volumes", nil, &l)
	return l.Volumes, err
}

func (d *docker) ensureVolume(ctx context.Context, v volume) (volume, error) {
	var out volume
	if err := d.call(ctx, "GET", "/volumes/"+url.PathEscape(v.Name), nil, &out); err == nil || !notFound(err) {
		return out, err
	}
	err := d.call(ctx, "POST", "/volumes/create", map[string]any{"Name": v.Name, "Driver": v.Driver, "DriverOpts": v.Options, "Labels": v.Labels}, &out)
	return out, err
}

func (d *docker) ensureNetwork(ctx context.Context, n network) error {
	if err := d.call(ctx, "GET", "/networks/"+url.PathEscape(n.Name), nil, nil); err == nil || !notFound(err) {
		return err
	}
	n.Scope = ""
	return d.call(ctx, "POST", "/networks/create", n, nil)
}

// imageID returns "" if there is no such image.
func (d *docker) imageID(ctx context.Context, ref string) (string, error) {
	var i struct {
		ID string `json:"Id"`
	}
	err := d.call(ctx, "GET", "/images/"+(&url.URL{Path: ref}).EscapedPath()+"/json", nil, &i)
	if notFound(err) {
		return "", nil
	}
	return i.ID, err
}

// save streams an image as a tar archive.
func (d *docker) save(ctx context.Context, ref string) (io.ReadCloser, error) {
	res, err := d.do(ctx, "GET", "/images/get?names="+url.QueryEscape(ref), nil, "")
	if err != nil {
		return nil, err
	}
	return res.Body, nil
}

// load reads an archive and returns what Docker calls the image: a name, or an ID if it has none.
func (d *docker) load(ctx context.Context, r io.Reader) (string, error) {
	res, err := d.do(ctx, "POST", "/images/load?quiet=1", r, "application/x-tar")
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	name := ""
	dec := json.NewDecoder(res.Body)
	for {
		var m struct {
			Stream string `json:"stream"`
			Error  string `json:"error"`
		}
		if err := dec.Decode(&m); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return "", err
		}
		if m.Error != "" {
			return "", &dockerError{500, m.Error}
		}
		sc := bufio.NewScanner(strings.NewReader(m.Stream))
		for sc.Scan() {
			for _, p := range []string{"Loaded image ID: ", "Loaded image: "} {
				if v, ok := strings.CutPrefix(sc.Text(), p); ok {
					name = strings.TrimSpace(v)
				}
			}
		}
	}
	if name == "" {
		return "", errors.New("Docker loaded no image")
	}
	return name, nil
}

func (d *docker) tag(ctx context.Context, img, ref string) error {
	repo, tag := ref, "latest"
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		repo, tag = ref[:i], ref[i+1:]
	}
	return d.call(ctx, "POST", "/images/"+(&url.URL{Path: img}).EscapedPath()+"/tag?repo="+url.QueryEscape(repo)+"&tag="+url.QueryEscape(tag), nil, nil)
}

func (d *docker) stop(ctx context.Context, name string) error {
	return d.call(ctx, "POST", "/containers/"+url.PathEscape(name)+"/stop?t=30", nil, nil)
}

func (d *docker) start(ctx context.Context, name string) error {
	return d.call(ctx, "POST", "/containers/"+url.PathEscape(name)+"/start", nil, nil)
}

func (d *docker) remove(ctx context.Context, name string) error {
	err := d.call(ctx, "DELETE", "/containers/"+url.PathEscape(name)+"?force=1", nil, nil)
	if notFound(err) {
		return nil
	}
	return err
}

func (d *docker) create(ctx context.Context, name string, spec map[string]any) error {
	return d.call(ctx, "POST", "/containers/create?name="+url.QueryEscape(name), spec, nil)
}

// createSpec turns an inspect result back into the request that creates the container. names maps the IDs of the
// containers in the same backup to their names, image replaces the reference if the image has no name.
func createSpec(raw json.RawMessage, names map[string]string, image string) (map[string]any, error) {
	c, err := parseContainer(raw)
	if err != nil {
		return nil, err
	}
	var full struct {
		Config          map[string]any
		HostConfig      map[string]any
		NetworkSettings struct {
			Networks map[string]map[string]any
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // sizes are larger than a float can hold exactly
	if err := dec.Decode(&full); err != nil {
		return nil, err
	}
	spec, host := full.Config, full.HostConfig
	if spec == nil || host == nil {
		return nil, fmt.Errorf("the description of %s is incomplete", c.name())
	}
	short := c.ID[:min(12, len(c.ID))]
	if spec["Hostname"] == short { // Docker's default, the new container gets its own
		delete(spec, "Hostname")
	}
	if image != "" {
		spec["Image"] = image
	}
	mode := c.HostConfig.NetworkMode
	if id, ok := strings.CutPrefix(mode, "container:"); ok {
		if n := names[id]; n != "" {
			host["NetworkMode"] = "container:" + n
		}
		// The other container owns the network, and with it these settings
		for _, k := range []string{"Hostname", "Domainname", "ExposedPorts"} {
			delete(spec, k)
		}
	}
	// Volumes without a name only show up under Mounts. Without this the container would start with empty ones.
	binds, _ := host["Binds"].([]any)
	has := func(dst string) bool {
		for _, b := range binds {
			if f := strings.Split(fmt.Sprint(b), ":"); len(f) > 1 && path.Clean(f[1]) == path.Clean(dst) {
				return true
			}
		}
		ms, _ := host["Mounts"].([]any)
		return slices.ContainsFunc(ms, func(m any) bool {
			mm, _ := m.(map[string]any)
			src, _ := mm["Source"].(string)
			dstv, _ := mm["Target"].(string)
			return src != "" && path.Clean(dstv) == path.Clean(dst)
		})
	}
	for _, m := range c.Mounts {
		if m.Type == "volume" && m.Name != "" && !has(m.Destination) {
			// An unnamed volume from HostConfig.Mounts would otherwise be there twice
			if ms, ok := host["Mounts"].([]any); ok {
				host["Mounts"] = slices.DeleteFunc(ms, func(x any) bool {
					mm, _ := x.(map[string]any)
					return fmt.Sprint(mm["Target"]) == m.Destination
				})
			}
			b := m.Name + ":" + m.Destination
			if !m.RW {
				b += ":ro"
			}
			binds = append(binds, b)
		}
	}
	if len(binds) > 0 {
		host["Binds"] = binds
	}
	spec["HostConfig"] = host

	ends := map[string]any{}
	if mode != "host" && mode != "none" && !strings.HasPrefix(mode, "container:") {
		for n, e := range full.NetworkSettings.Networks {
			ep := map[string]any{}
			for _, k := range []string{"IPAMConfig", "Links", "DriverOpts", "GwPriority"} {
				if e[k] != nil {
					ep[k] = e[k]
				}
			}
			if mac, _ := e["MacAddress"].(string); mac != "" {
				ep["MacAddress"] = mac // the home network knows the container by it
			}
			if as, ok := e["Aliases"].([]any); ok {
				ep["Aliases"] = slices.DeleteFunc(as, func(a any) bool { return a == short })
			}
			ends[n] = ep
		}
	}
	if len(ends) > 0 {
		spec["NetworkingConfig"] = map[string]any{"EndpointsConfig": ends}
	}
	return spec, nil
}
