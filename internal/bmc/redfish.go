// SPDX-License-Identifier: AGPL-3.0-or-later

package bmc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

var errCert = errors.New("the certificate of the remote management has changed. If that was you, please edit it and accept the new one")

type redfish struct {
	base   string
	a      Access
	c      *http.Client
	system string // path of the system, found once
}

type obj = map[string]any

func tlsClient(check func(sum string) error) *http.Client {
	var suites []uint16
	for _, s := range tls.CipherSuites() {
		suites = append(suites, s.ID)
	}
	// Older controllers only know the RSA key exchange, which Go no longer offers by itself. No RC4, no 3DES.
	suites = append(suites, tls.TLS_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_RSA_WITH_AES_256_GCM_SHA384, tls.TLS_RSA_WITH_AES_128_CBC_SHA, tls.TLS_RSA_WITH_AES_256_CBC_SHA)
	return &http.Client{
		Timeout: 60 * time.Second,
		// A redirect could carry the password somewhere else
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12, CipherSuites: suites,
			InsecureSkipVerify: true, // these certificates are self-signed: VerifyConnection compares the confirmed one
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 {
					return errCert
				}
				sum := sha256.Sum256(cs.PeerCertificates[0].Raw)
				return check(hex.EncodeToString(sum[:]))
			},
		}},
	}
}

func openRedfish(a Access) (Controller, error) {
	if a.CertSHA256 == "" {
		return nil, errCert
	}
	return &redfish{base: "https://" + a.Address, a: a, c: tlsClient(func(sum string) error {
		if sum != a.CertSHA256 {
			return errCert
		}
		return nil
	})}, nil
}

func (r *redfish) Close() { r.c.CloseIdleConnections() }

// do sends one request with the credentials. etag is for controllers that insist on it for changes.
func (r *redfish) do(ctx context.Context, method, path string, in any, etag string) (obj, string, error) {
	u, err := url.Parse(path)
	if err != nil || u.IsAbs() || u.Host != "" || !strings.HasPrefix(path, "/") { // paths come from the controller, credentials stay here
		return nil, "", fmt.Errorf("unexpected address %q", path)
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, "", err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, r.base+path, body)
	if err != nil {
		return nil, "", err
	}
	req.SetBasicAuth(r.a.User, r.a.Password)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("OData-Version", "4.0")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if etag != "" {
		req.Header.Set("If-Match", etag)
	}
	if method != http.MethodGet {
		// Small controllers close a used connection when they like. Go repeats a GET that hits this moment, but never a
		// change, so a change always gets a fresh connection.
		r.c.CloseIdleConnections()
	}
	res, err := r.c.Do(req)
	if err != nil {
		if errors.Is(err, errCert) {
			return nil, "", errCert
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // without the address
		}
		return nil, "", fmt.Errorf("the remote management could not be reached (%w)", err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return nil, "", err
	}
	out := obj{}
	json.Unmarshal(b, &out) // many answers to changes are empty
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		return nil, "", ErrLogin
	case res.StatusCode >= 300:
		return nil, "", &httpError{res.StatusCode, message(out)}
	}
	return out, res.Header.Get("ETag"), nil
}

type httpError struct {
	code int
	msg  string
}

func (e *httpError) Error() string {
	if e.msg == "" {
		return fmt.Sprintf("the remote management answered with error %d", e.code)
	}
	return fmt.Sprintf("the remote management answered: %s (%d)", e.msg, e.code)
}

func (e *httpError) Is(target error) bool {
	return target == ErrLicense && strings.Contains(strings.ToLower(e.msg), "licen")
}

// message finds the readable part of an error. The place depends on vendor and age.
func message(o obj) string {
	var out []string
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case []any:
			for _, x := range v {
				walk(x)
			}
		case obj:
			s := ""
			for _, k := range []string{"Message", "MessageId", "MessageID"} { // the last one is iLO 4
				if s == "" {
					s, _ = v[k].(string)
				}
			}
			if s != "" && !slices.Contains(out, s) {
				out = append(out, s)
			}
			for _, k := range []string{"error", "@Message.ExtendedInfo", "Messages"} {
				walk(v[k])
			}
		}
	}
	walk(o)
	s := strings.Join(out, " ")
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

func (r *redfish) get(ctx context.Context, path string) (obj, error) {
	o, _, err := r.do(ctx, "GET", path, nil, "")
	return o, err
}

func child(o obj, keys ...string) obj {
	for _, k := range keys {
		o, _ = o[k].(obj)
	}
	return o
}

func str(o obj, k string) string {
	s, _ := o[k].(string)
	return strings.TrimSpace(s)
}

func link(o obj, k string) string { return str(child(o, k), "@odata.id") }

func members(o obj) []string {
	var out []string
	l, _ := o["Members"].([]any)
	for _, m := range l {
		if m, ok := m.(obj); ok {
			if p := str(m, "@odata.id"); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func (r *redfish) sys(ctx context.Context) (obj, error) {
	if r.system == "" {
		root, err := r.get(ctx, "/redfish/v1/")
		if err != nil {
			return nil, err
		}
		p := link(root, "Systems")
		if p == "" {
			return nil, ErrUnsupported
		}
		list, err := r.get(ctx, p)
		if err != nil {
			return nil, err
		}
		m := members(list)
		if len(m) == 0 {
			return nil, ErrUnsupported
		}
		r.system = m[0] // a chassis with several servers has one controller for each
	}
	return r.get(ctx, r.system)
}

// drive finds the virtual CD drive. It hangs on the manager, on newer controllers on the system.
func (r *redfish) drive(ctx context.Context, sys obj) (path string, o obj, err error) {
	var lists []string
	if p := link(sys, "VirtualMedia"); p != "" {
		lists = append(lists, p)
	}
	managers, _ := child(sys, "Links")["ManagedBy"].([]any)
	var paths []string
	for _, m := range managers {
		if m, ok := m.(obj); ok {
			paths = append(paths, str(m, "@odata.id"))
		}
	}
	if len(paths) == 0 {
		if l, err := r.get(ctx, "/redfish/v1/Managers/"); err == nil {
			paths = members(l)
		}
	}
	for _, p := range paths {
		m, err := r.get(ctx, p)
		if err != nil {
			return "", nil, err
		}
		if v := link(m, "VirtualMedia"); v != "" {
			lists = append(lists, v)
		}
	}
	for _, l := range lists {
		list, err := r.get(ctx, l)
		if err != nil {
			continue
		}
		for _, p := range members(list) {
			o, err := r.get(ctx, p)
			if err != nil {
				continue
			}
			types, _ := o["MediaTypes"].([]any)
			for _, t := range types {
				if t, _ := t.(string); strings.EqualFold(t, "CD") || strings.EqualFold(t, "DVD") {
					return p, o, nil
				}
			}
		}
	}
	return "", nil, ErrUnsupported
}

func (r *redfish) Status(ctx context.Context) (Status, error) {
	s, err := r.sys(ctx)
	if err != nil {
		return Status{}, err
	}
	st := Status{Vendor: str(s, "Manufacturer"), Model: str(s, "Model"), Serial: str(s, "SerialNumber"),
		Health: str(child(s, "Status"), "HealthRollup")}
	if st.Health == "" {
		st.Health = str(child(s, "Status"), "Health")
	}
	power := str(s, "PowerState")
	if power == "" {
		power = str(s, "Power") // iLO 4 before the standard
	}
	st.On = power == "On" || power == "PoweringOff"
	if _, d, err := r.drive(ctx, s); err == nil {
		st.Media = true
		if ins, _ := d["Inserted"].(bool); ins {
			st.Image = str(d, "Image")
		}
	}
	return st, nil
}

// action finds the address of an action and the values it allows.
func action(o obj, name, parameter string) (target string, allowed []string) {
	a := child(o, "Actions", name)
	l, _ := a[parameter+"@Redfish.AllowableValues"].([]any)
	for _, v := range l {
		if v, ok := v.(string); ok {
			allowed = append(allowed, v)
		}
	}
	return str(a, "target"), allowed
}

func (r *redfish) Power(ctx context.Context, what string) error {
	want := map[string][]string{
		On: {"On", "ForceOn", "PushPowerButton"}, Shutdown: {"GracefulShutdown", "PushPowerButton"},
		Off: {"ForceOff"}, Restart: {"ForceRestart", "PowerCycle"},
	}[what]
	if want == nil {
		return fmt.Errorf("unknown action %q", what)
	}
	s, err := r.sys(ctx)
	if err != nil {
		return err
	}
	// The power button means the opposite in the other state
	on := str(s, "PowerState") != "Off"
	if what == On && on && str(s, "PowerState") != "" {
		return nil
	}
	if (what == Shutdown || what == Off) && !on {
		return nil
	}
	target, allowed := action(s, "#ComputerSystem.Reset", "ResetType")
	if target == "" {
		return ErrUnsupported
	}
	if allowed == nil {
		allowed = want[:1]
	}
	for _, w := range want {
		if slices.Contains(allowed, w) {
			_, _, err := r.do(ctx, "POST", target, obj{"ResetType": w}, "")
			return err
		}
	}
	return ErrUnsupported
}

func (r *redfish) Insert(ctx context.Context, image string) error {
	s, err := r.sys(ctx)
	if err != nil {
		return err
	}
	p, d, err := r.drive(ctx, s)
	if err != nil {
		return err
	}
	if ins, _ := d["Inserted"].(bool); ins {
		if err := r.eject(ctx, p, d); err != nil {
			return err
		}
	}
	if t, _ := action(d, "#VirtualMedia.InsertMedia", ""); t != "" {
		_, _, err := r.do(ctx, "POST", t, obj{"Image": image}, "")
		var he *httpError
		if errors.As(err, &he) && he.code == http.StatusBadRequest && !errors.Is(err, ErrLicense) { // some want every detail
			_, _, err = r.do(ctx, "POST", t, obj{"Image": image, "Inserted": true, "WriteProtected": true}, "")
		}
		return err
	}
	if t := oemAction(d, "InsertVirtualMedia"); t != "" { // iLO 4
		_, _, err := r.do(ctx, "POST", t, obj{"Image": image}, "")
		return err
	}
	return r.patch(ctx, p, obj{"Image": image}) // iLO 4 with older firmware, Lenovo
}

// oemAction finds an action of HPE's iLO 4 and early iLO 5.
func oemAction(o obj, name string) string {
	for _, v := range []string{"Hp", "Hpe"} {
		for k, a := range child(o, "Oem", v, "Actions") {
			if a, ok := a.(obj); ok && strings.HasSuffix(k, "."+name) {
				return str(a, "target")
			}
		}
	}
	return ""
}

func (r *redfish) Eject(ctx context.Context) error {
	s, err := r.sys(ctx)
	if err != nil {
		return err
	}
	p, d, err := r.drive(ctx, s)
	if err != nil {
		return err
	}
	if ins, known := d["Inserted"].(bool); known && !ins {
		return nil
	}
	return r.eject(ctx, p, d)
}

func (r *redfish) eject(ctx context.Context, p string, d obj) error {
	t, _ := action(d, "#VirtualMedia.EjectMedia", "")
	if t == "" {
		t = oemAction(d, "EjectVirtualMedia")
	}
	if t != "" {
		_, _, err := r.do(ctx, "POST", t, obj{}, "")
		return err
	}
	return r.patch(ctx, p, obj{"Image": nil})
}

// patch changes a resource. Some controllers want to see the version it is based on.
func (r *redfish) patch(ctx context.Context, path string, change obj) error {
	_, etag, err := r.do(ctx, "GET", path, nil, "")
	if err != nil {
		return err
	}
	_, _, err = r.do(ctx, "PATCH", path, change, etag)
	return err
}

func (r *redfish) BootMedia(ctx context.Context) error {
	return r.bootOnce(ctx, "Cd", "UsbCd", "VirtualMedia")
}

func (r *redfish) BootNetwork(ctx context.Context) error { return r.bootOnce(ctx, "Pxe") }

// bootOnce sets where the next start comes from. Names differ between vendors, the first one that is allowed wins.
func (r *redfish) bootOnce(ctx context.Context, targets ...string) error {
	s, err := r.sys(ctx)
	if err != nil {
		return err
	}
	b := child(s, "Boot")
	var allowed []string
	for _, k := range []string{"BootSourceOverrideTarget@Redfish.AllowableValues", "BootSourceOverrideSupported"} {
		l, _ := b[k].([]any)
		for _, v := range l {
			if v, ok := v.(string); ok {
				allowed = append(allowed, v)
			}
		}
	}
	target := targets[0]
	if len(allowed) > 0 {
		i := slices.IndexFunc(targets, func(t string) bool { return slices.Contains(allowed, t) })
		if i < 0 {
			return ErrUnsupported
		}
		target = targets[i]
	}
	return r.patch(ctx, r.system, obj{"Boot": obj{"BootSourceOverrideTarget": target, "BootSourceOverrideEnabled": "Once"}})
}

func (r *redfish) MACs(ctx context.Context) ([]string, error) {
	s, err := r.sys(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	add := func(v any) {
		if m, ok := v.(string); ok && m != "" && len(out) < 32 {
			out = append(out, strings.TrimSpace(m))
		}
	}
	old, _ := child(s, "HostCorrelation")["HostMACAddress"].([]any) // iLO 4
	for _, m := range old {
		add(m)
	}
	if p := link(s, "EthernetInterfaces"); p != "" {
		if l, err := r.get(ctx, p); err == nil {
			for _, p := range members(l) {
				if o, err := r.get(ctx, p); err == nil {
					add(o["PermanentMACAddress"])
					add(o["MACAddress"])
				}
			}
		}
	}
	return out, nil
}

func probeRedfish(ctx context.Context, address string) (Found, error) {
	f := Found{Address: address, Protocol: Redfish}
	c := tlsClient(func(sum string) error { f.CertSHA256 = sum; return nil })
	defer c.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+address+"/redfish/v1/", nil)
	if err != nil {
		return f, err
	}
	res, err := c.Do(req)
	if err != nil {
		return f, err
	}
	defer res.Body.Close()
	o := obj{}
	if json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&o); str(o, "RedfishVersion") == "" && link(o, "Systems") == "" {
		return f, errors.New("no remote management with Redfish")
	}
	f.Vendor = str(o, "Vendor")
	if f.Vendor == "" {
		for k := range child(o, "Oem") {
			f.Vendor = map[string]string{"Hp": "HP", "Hpe": "HPE", "Dell": "Dell", "Supermicro": "Supermicro", "Lenovo": "Lenovo", "ts_fujitsu": "Fujitsu"}[k]
		}
	}
	return f, nil
}
