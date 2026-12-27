// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"fmt"
	"net/netip"
	"regexp"
	"strings"
)

// BMC is the remote management of a server: iLO, iDRAC, XCC and others (PLAN.md 3.13.6). The password is under
// secrets/bmc-<ID> (0600), everything here is safe to export.
type BMC struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Address  string `json:"address"`  // IPv4 in the home network
	Protocol string `json:"protocol"` // redfish or ipmi
	User     string `json:"user"`
	// CertSHA256 pins the certificate that answered when it was added. Redfish only, IPMI has none.
	CertSHA256 string `json:"cert_sha256,omitempty"`
	Server     string `json:"server,omitempty"` // ID of the server it belongs to, if that runs vanilla-server
}

// SecretRef is the name of the password under secrets/.
func (b BMC) SecretRef() string { return "bmc-" + b.ID }

var certRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// BMCByID returns a remote management or nil.
func (c *Config) BMCByID(id string) *BMC {
	for i := range c.Management {
		if c.Management[i].ID == id {
			return &c.Management[i]
		}
	}
	return nil
}

// BMCByServer returns the remote management of a server or nil.
func (c *Config) BMCByServer(id string) *BMC {
	for i := range c.Management {
		if id != "" && c.Management[i].Server == id {
			return &c.Management[i]
		}
	}
	return nil
}

func (c *Config) validateBMCs(v *validator) {
	if len(c.Management) > MaxServers {
		v.add("management", "at most %d servers are possible", MaxServers)
	}
	lan, router, lanErr := c.LANPrefix()
	ids, addrs, servers := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i, b := range c.Management {
		f := func(name string) string { return fmt.Sprintf("management[%d].%s", i, name) }
		if !idRe.MatchString(b.ID) || ids[b.ID] {
			v.add(f("id"), "invalid or duplicate ID")
		}
		if strings.TrimSpace(b.Name) == "" {
			v.add(f("name"), "please enter a name")
		}
		v.comment(f("name"), b.Name)
		// The password goes there: only into the home network
		if a, err := netip.ParseAddr(b.Address); err != nil || !a.Is4() || lanErr == nil && (!lan.Contains(a) || a == router) {
			v.add(f("address"), "please enter an IPv4 address in the home network")
		} else if addrs[b.Address] {
			v.add(f("address"), "this remote management exists already")
		}
		switch b.Protocol {
		case "redfish":
			if !certRe.MatchString(b.CertSHA256) {
				v.add(f("cert_sha256"), "the certificate is missing")
			}
		case "ipmi":
		default:
			v.add(f("protocol"), "unknown value %q", b.Protocol)
		}
		if b.User == "" || len(b.User) > 64 || strings.ContainsAny(b.User, ":\r\n") {
			v.add(f("user"), "please enter a user name")
		}
		if b.Server != "" && (c.ServerByID(b.Server) == nil || servers[b.Server]) {
			v.add(f("server"), "unknown or duplicate server")
		}
		ids[b.ID], addrs[b.Address], servers[b.Server] = true, true, true
	}
}
