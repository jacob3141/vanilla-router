// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"strings"
	"testing"
)

func TestValidateBMCs(t *testing.T) {
	good := BMC{ID: "abcdefgh23", Name: "iLO", Address: "192.168.42.9", Protocol: "redfish", User: "router", CertSHA256: strings.Repeat("a", 64)}
	for name, x := range map[string]struct {
		change func(*BMC)
		field  string
	}{
		"good":            {func(*BMC) {}, ""},
		"ipmi":            {func(b *BMC) { b.Protocol, b.CertSHA256 = "ipmi", "" }, ""},
		"bad ID":          {func(b *BMC) { b.ID = "../x" }, "id"},
		"no name":         {func(b *BMC) { b.Name = " " }, "name"},
		"internet":        {func(b *BMC) { b.Address = "198.51.100.7" }, "address"},
		"router itself":   {func(b *BMC) { b.Address = "192.168.42.1" }, "address"},
		"name as address": {func(b *BMC) { b.Address = "ilo.example.org" }, "address"},
		"no certificate":  {func(b *BMC) { b.CertSHA256 = "" }, "cert_sha256"},
		"protocol":        {func(b *BMC) { b.Protocol = "telnet" }, "protocol"},
		"colon in user":   {func(b *BMC) { b.User = "a:b" }, "user"},
		"unknown server":  {func(b *BMC) { b.Server = "nosuchserver" }, "server"},
	} {
		c := &Config{}
		c.LAN.IPv4 = "192.168.42.1/24"
		b := good
		x.change(&b)
		c.Management = []BMC{b}
		v := &validator{}
		c.validateBMCs(v)
		if x.field == "" && len(v.errs) > 0 || x.field != "" && (len(v.errs) != 1 || !strings.Contains(v.errs.Error(), "management[0]."+x.field)) {
			t.Errorf("%s: %v", name, v.errs)
		}
	}
	c := &Config{}
	c.LAN.IPv4 = "192.168.42.1/24"
	c.Management = []BMC{good, good}
	v := &validator{}
	if c.validateBMCs(v); len(v.errs) != 2 {
		t.Errorf("duplicate: %v", v.errs)
	}
	if c.BMCByServer("") != nil || c.BMCByID(good.ID) == nil {
		t.Error("lookup")
	}
}
