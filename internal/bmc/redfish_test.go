// SPDX-License-Identifier: AGPL-3.0-or-later

package bmc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fake plays a controller: resources by path, and a log of all changes.
type fake struct {
	res  map[string]string
	log  []string
	fail map[string]string // path → error body, status 400
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if u, p, _ := r.BasicAuth(); r.URL.Path != "/redfish/v1/" && (u != "admin" || p != "secret") {
		w.WriteHeader(401)
		return
	}
	if r.Method == "GET" {
		b, ok := f.res[r.URL.Path]
		if !ok {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("ETag", `"7"`)
		io.WriteString(w, b)
		return
	}
	b, _ := io.ReadAll(r.Body)
	f.log = append(f.log, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+r.Header.Get("If-Match")+" "+string(b)))
	if e := f.fail[r.URL.Path]; e != "" {
		w.WriteHeader(400)
		io.WriteString(w, e)
		return
	}
	io.WriteString(w, `{}`)
}

const root = `{"RedfishVersion":"1.0.0","Systems":{"@odata.id":"/redfish/v1/Systems/"},"Oem":{"Hp":{}}}`

// Modelled on iLO 4 with firmware 2.82: the virtual drive only has HP's own actions.
func ilo4() *fake {
	return &fake{res: map[string]string{
		"/redfish/v1/":                           root,
		"/redfish/v1/Systems/":                   `{"Members":[{"@odata.id":"/redfish/v1/Systems/1/"}]}`,
		"/redfish/v1/Systems/1/":                 `{"Manufacturer":"HP","Model":"ProLiant DL380p Gen8","PowerState":"Off","Status":{"Health":"Warning"},"HostCorrelation":{"HostMACAddress":["02:00:00:00:00:51","02:00:00:00:00:52"]},"Links":{"ManagedBy":[{"@odata.id":"/redfish/v1/Managers/1/"}]},"Boot":{"BootSourceOverrideTarget@Redfish.AllowableValues":["None","Cd","Hdd","Usb"]},"Actions":{"#ComputerSystem.Reset":{"ResetType@Redfish.AllowableValues":["On","ForceOff","ForceRestart","Nmi","PushPowerButton"],"target":"/redfish/v1/Systems/1/Actions/ComputerSystem.Reset/"}}}`,
		"/redfish/v1/Managers/1/":                `{"VirtualMedia":{"@odata.id":"/redfish/v1/Managers/1/VirtualMedia/"}}`,
		"/redfish/v1/Managers/1/VirtualMedia/":   `{"Members":[{"@odata.id":"/redfish/v1/Managers/1/VirtualMedia/1/"},{"@odata.id":"/redfish/v1/Managers/1/VirtualMedia/2/"}]}`,
		"/redfish/v1/Managers/1/VirtualMedia/1/": `{"MediaTypes":["Floppy","USBStick"],"Inserted":false}`,
		"/redfish/v1/Managers/1/VirtualMedia/2/": `{"MediaTypes":["CD","DVD"],"Inserted":false,"Image":"","Oem":{"Hp":{"Actions":{"#HpiLOVirtualMedia.EjectVirtualMedia":{"target":"/eject"},"#HpiLOVirtualMedia.InsertVirtualMedia":{"target":"/insert"}}}}}`,
	}}
}

// Modelled on the standard as iDRAC 9 has it: the drive hangs on the system, PATCH wants an ETag.
func idrac() *fake {
	return &fake{res: map[string]string{
		"/redfish/v1/":                                 `{"RedfishVersion":"1.17.0","Vendor":"Dell","Systems":{"@odata.id":"/redfish/v1/Systems"}}`,
		"/redfish/v1/Systems":                          `{"Members":[{"@odata.id":"/redfish/v1/Systems/S.1"}]}`,
		"/redfish/v1/Systems/S.1":                      `{"Manufacturer":"Dell Inc.","Model":"PowerEdge R650","PowerState":"On","Status":{"HealthRollup":"OK"},"EthernetInterfaces":{"@odata.id":"/redfish/v1/Systems/S.1/EthernetInterfaces"},"VirtualMedia":{"@odata.id":"/redfish/v1/Systems/S.1/VirtualMedia"},"Boot":{"BootSourceOverrideTarget@Redfish.AllowableValues":["None","Pxe","Cd"]},"Actions":{"#ComputerSystem.Reset":{"ResetType@Redfish.AllowableValues":["On","ForceOff","ForceRestart","GracefulShutdown","PushPowerButton"],"target":"/reset"}}}`,
		"/redfish/v1/Systems/S.1/VirtualMedia":         `{"Members":[{"@odata.id":"/redfish/v1/Systems/S.1/VirtualMedia/1"}]}`,
		"/redfish/v1/Systems/S.1/EthernetInterfaces":   `{"Members":[{"@odata.id":"/redfish/v1/Systems/S.1/EthernetInterfaces/1"}]}`,
		"/redfish/v1/Systems/S.1/EthernetInterfaces/1": `{"PermanentMACAddress":"02:00:00:00:00:61","MACAddress":"02:00:00:00:00:62"}`,
		"/redfish/v1/Systems/S.1/VirtualMedia/1":       `{"MediaTypes":["CD","DVD","USBStick"],"Inserted":true,"Image":"http://192.0.2.9/old.iso","Actions":{"#VirtualMedia.EjectMedia":{"target":"/eject"},"#VirtualMedia.InsertMedia":{"target":"/insert"}}}`,
	}}
}

func start(t *testing.T, f *fake) (Access, Controller) {
	t.Helper()
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	p, err := Probe(context.Background(), strings.TrimPrefix(srv.URL, "https://"))
	if err != nil || p.Protocol != Redfish || p.CertSHA256 == "" {
		t.Fatal(p, err)
	}
	a := Access{Address: p.Address, Protocol: p.Protocol, User: "admin", Password: "secret", CertSHA256: p.CertSHA256}
	c, err := Open(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return a, c
}

func check(t *testing.T, f *fake, want ...string) {
	t.Helper()
	got, _ := json.Marshal(f.log)
	exp, _ := json.Marshal(want)
	if string(got) != string(exp) {
		t.Errorf("got  %s\nwant %s", got, exp)
	}
	f.log = nil
}

func TestILO4(t *testing.T) {
	f, ctx := ilo4(), context.Background()
	_, c := start(t, f)
	st, err := c.Status(ctx)
	if err != nil || st.On || !st.Media || st.Model != "ProLiant DL380p Gen8" || st.Health != "Warning" {
		t.Fatalf("%+v %v", st, err)
	}
	for _, err := range []error{c.Insert(ctx, "http://192.0.2.1/x.iso"), c.BootMedia(ctx), c.Power(ctx, On)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	check(t, f, `POST /insert  {"Image":"http://192.0.2.1/x.iso"}`,
		`PATCH /redfish/v1/Systems/1/ "7" {"Boot":{"BootSourceOverrideEnabled":"Once","BootSourceOverrideTarget":"Cd"}}`,
		`POST /redfish/v1/Systems/1/Actions/ComputerSystem.Reset/  {"ResetType":"On"}`)
	// This one does not offer the network
	if m, err := c.MACs(ctx); err != nil || len(m) != 2 || m[0] != "02:00:00:00:00:51" || !errors.Is(c.BootNetwork(ctx), ErrUnsupported) {
		t.Error(m, err)
	}
	check(t, f)
	// Off is off: the power button would switch it on
	if err := c.Power(ctx, Shutdown); err != nil {
		t.Fatal(err)
	}
	check(t, f)
	f.res["/redfish/v1/Systems/1/"] = strings.Replace(f.res["/redfish/v1/Systems/1/"], `"PowerState":"Off"`, `"PowerState":"On"`, 1)
	if err := errors.Join(c.Power(ctx, On), c.Power(ctx, Shutdown)); err != nil {
		t.Fatal(err)
	}
	check(t, f, `POST /redfish/v1/Systems/1/Actions/ComputerSystem.Reset/  {"ResetType":"PushPowerButton"}`)
	// Without the license the owner has to learn why
	f.fail = map[string]string{"/insert": `{"Messages":[{"MessageID":"iLO.0.10.LicenseKeyRequired"}]}`}
	if err := c.Insert(ctx, "http://192.0.2.1/x.iso"); !errors.Is(err, ErrLicense) {
		t.Error(err)
	}
}

func TestStandard(t *testing.T) {
	f, ctx := idrac(), context.Background()
	a, c := start(t, f)
	st, err := c.Status(ctx)
	if err != nil || !st.On || st.Image == "" || st.Health != "OK" {
		t.Fatalf("%+v %v", st, err)
	}
	if err := errors.Join(c.Insert(ctx, "http://192.0.2.1/x.iso"), c.Power(ctx, Shutdown), c.Power(ctx, Restart)); err != nil {
		t.Fatal(err)
	}
	check(t, f, "POST /eject  {}", `POST /insert  {"Image":"http://192.0.2.1/x.iso"}`, `POST /reset  {"ResetType":"GracefulShutdown"}`, `POST /reset  {"ResetType":"ForceRestart"}`)

	if m, err := c.MACs(ctx); err != nil || strings.Join(m, " ") != "02:00:00:00:00:61 02:00:00:00:00:62" {
		t.Error(m, err)
	}
	if err := c.BootNetwork(ctx); err != nil {
		t.Fatal(err)
	}
	check(t, f, `PATCH /redfish/v1/Systems/S.1 "7" {"Boot":{"BootSourceOverrideEnabled":"Once","BootSourceOverrideTarget":"Pxe"}}`)

	a.Password = "wrong"
	w, _ := Open(ctx, a)
	if _, err := w.Status(ctx); !errors.Is(err, ErrLogin) {
		t.Error(err)
	}
	// Another certificate: the password must not be sent
	a.CertSHA256 = strings.Repeat("0", 64)
	w, _ = Open(ctx, a)
	if _, err := w.Status(ctx); !errors.Is(err, errCert) {
		t.Error(err)
	}
}

// Small controllers drop a connection that was already used, without saying so before. A change must still arrive.
func TestDroppedConnection(t *testing.T) {
	f, ctx := ilo4(), context.Background()
	used := map[string]bool{}
	var mu sync.Mutex
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if used[r.RemoteAddr] && r.Method != "GET" {
			c, _, _ := w.(http.Hijacker).Hijack()
			c.Close()
			return
		}
		used[r.RemoteAddr] = true
		f.ServeHTTP(w, r)
	}))
	defer srv.Close()
	p, err := Probe(ctx, strings.TrimPrefix(srv.URL, "https://"))
	if err != nil {
		t.Fatal(err)
	}
	c, _ := Open(ctx, Access{Address: p.Address, Protocol: p.Protocol, User: "admin", Password: "secret", CertSHA256: p.CertSHA256})
	defer c.Close()
	if err := errors.Join(c.Insert(ctx, "http://192.0.2.1/x.iso"), c.BootMedia(ctx), c.Power(ctx, On)); err != nil {
		t.Fatal(err)
	}
	if len(f.log) != 3 {
		t.Error(f.log)
	}
}

// A controller that was taken over must not get the password sent elsewhere.
func TestForeignLinks(t *testing.T) {
	f := idrac()
	f.res["/redfish/v1/"] = `{"RedfishVersion":"1.0.0","Systems":{"@odata.id":"https://192.0.2.66/redfish/v1/Systems"}}`
	_, c := start(t, f)
	if _, err := c.Status(context.Background()); err == nil || !strings.Contains(err.Error(), "unexpected address") {
		t.Error(err)
	}
}
