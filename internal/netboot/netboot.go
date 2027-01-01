// SPDX-License-Identifier: AGPL-3.0-or-later

// Package netboot starts the boot medium for servers over the network (PLAN.md 3.13.5). It holds what both sides share: the
// router, which hands the files to one server, and vr-provision, which runs on that server and reports to the router.
package netboot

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
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ReportPath is where the server reports to on the router.
const ReportPath = "/api/netboot/report"

// Steps of an installation as the server reports them.
const (
	StepDisks   = "disks"   // waits for the owner's choice
	StepInstall = "install" // N of Total
	StepPair    = "pair"    // connects with the router, Code is compared there
	StepDone    = "done"
	StepError   = "error"
)

// Disk is a disk the owner can choose.
type Disk struct {
	Name    string `json:"name"`
	Label   string `json:"label"`
	Serial  string `json:"serial,omitempty"`
	Content string `json:"content"` // what is on it now, empty = nothing found
	Size    int64  `json:"size"`
}

// Report is what the server says. The token proves that it was started by this router.
type Report struct {
	Token    string `json:"token"`
	Step     string `json:"step"`
	MAC      string `json:"mac"`
	Address  string `json:"address,omitempty"`
	Disks    []Disk `json:"disks,omitempty"`
	N        int    `json:"n,omitempty"`
	Total    int    `json:"total,omitempty"`
	Text     string `json:"text,omitempty"`
	Code     string `json:"code,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
	Error    string `json:"error,omitempty"`
	Peer     string `json:"peer,omitempty"` // filled in by the router: the address the message came from
}

// Choice is what the owner decided on the page "Servers".
type Choice struct {
	Disks    []string `json:"disks"`    // one, or two that mirror each other
	RootGiB  int      `json:"root_gib"` // size of the system partition, 0 = the whole disk
	Hostname string   `json:"hostname,omitempty"`
}

// Answer is what the router says to a report.
type Answer struct {
	Install *Choice `json:"install,omitempty"`
	Retry   bool    `json:"retry,omitempty"`
	Cancel  bool    `json:"cancel,omitempty"`
}

// --- On the server ---

// Params is what the kernel's command line says about the router.
type Params struct {
	Router string // https://192.0.2.1
	Pin    string // SHA-256 of the router's certificate
	Token  string
	MACs   []string // the network cards that the router listens to
}

// FromCmdline returns nil if the medium was not started over the network.
func FromCmdline(s string) *Params {
	var p Params
	for _, f := range strings.Fields(s) {
		if k, v, _ := strings.Cut(f, "="); k == "vr.router" {
			p.Router = v
		} else if k == "vr.pin" {
			p.Pin = v
		} else if k == "vr.token" {
			p.Token = v
		} else if k == "vr.macs" {
			p.MACs = strings.Split(v, ",")
		}
	}
	if !strings.HasPrefix(p.Router, "https://") || len(p.Pin) != 64 || p.Token == "" {
		return nil
	}
	return &p
}

// Client sends reports. The certificate must be the one named on the command line, it is self-signed.
func (p *Params) Client() *http.Client {
	return &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		InsecureSkipVerify: true, // VerifyConnection compares the certificate itself
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || Pin(cs.PeerCertificates[0].Raw) != p.Pin {
				return errors.New("this is not the router that started the installation")
			}
			return nil
		},
	}}}
}

// Pin names a certificate.
func Pin(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// Send reports once.
func (p *Params) Send(ctx context.Context, c *http.Client, r Report) (Answer, error) {
	r.Token = p.Token
	b, err := json.Marshal(r)
	if err != nil {
		return Answer{}, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", p.Router+ReportPath, bytes.NewReader(b))
	if err != nil {
		return Answer{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.Do(req)
	if err != nil {
		return Answer{}, err
	}
	defer res.Body.Close()
	var a Answer
	if res.StatusCode != http.StatusOK {
		return a, fmt.Errorf("the router answered %s", res.Status)
	}
	return a, json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&a)
}

// --- On the router ---

// Files that are handed out, and where they are on the medium.
var files = []struct{ iso, name string }{
	{"netboot/bios.0", "bios.0"},
	{"netboot/shimx64.efi", "shimx64.efi"},
	{"netboot/grubx64.efi", "grubx64.efi"}, // shim looks for it next to itself
	{"boot/vmlinuz", "vmlinuz"},
	{"boot/initrd", "initrd"},
}

// Unpack takes the files for the network out of the medium.
func Unpack(iso, dir string) error {
	f, err := os.Open(iso)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := os.MkdirAll(filepath.Join(dir, "grub"), 0o755); err != nil {
		return err
	}
	for _, x := range files {
		r, err := isoFile(f, x.iso)
		if err != nil {
			return fmt.Errorf("boot medium: %s: %w", x.iso, err)
		}
		if err := write(filepath.Join(dir, x.name), r); err != nil {
			return err
		}
	}
	return nil
}

func write(name string, r io.Reader) error {
	f, err := os.CreateTemp(filepath.Dir(name), ".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err := io.Copy(f, r); err != nil {
		return err
	}
	if err := f.Chmod(0o644); err != nil { // dnsmasq reads them without root
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), name)
}

// ConfigFile is read by GRUB, both the one for BIOS and the signed one for UEFI.
const ConfigFile = "grub/grub.cfg"

// WriteConfig lets the next start install.
func WriteConfig(dir string, p Params) error {
	return write(filepath.Join(dir, ConfigFile), strings.NewReader(fmt.Sprintf(`set timeout=2
set default=0
menuentry "Set up this server with vanilla-router" {
	echo "Loading the installation from the router, this takes about a minute ..."
	linux /vmlinuz console=ttyS0,115200 console=tty0 quiet vr.router=%s vr.pin=%s vr.token=%s vr.macs=%s
	initrd /initrd
}
`, p.Router, p.Pin, p.Token, strings.Join(p.MACs, ","))))
}

// DNSmasqArgs are the additional arguments for dnsmasq. Only the named network cards get an answer, every other computer that
// tries to start over the network is left alone. There must be no spaces in them (vr-dnsmasq.service).
func DNSmasqArgs(iface, dir string, macs []string) []string {
	a := []string{"--enable-tftp=" + iface, "--tftp-root=" + dir, "--tftp-no-fail"}
	for _, m := range macs {
		a = append(a, "--dhcp-mac=set:vrinstall,"+m)
	}
	for _, arch := range []string{"7", "9"} { // UEFI with 64 bits, some firmware says 9
		a = append(a, "--dhcp-match=set:vrefi,option:client-arch,"+arch)
	}
	return append(a, "--dhcp-boot=tag:vrinstall,tag:!vrefi,bios.0", "--dhcp-boot=tag:vrinstall,tag:vrefi,shimx64.efi")
}
