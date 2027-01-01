// SPDX-License-Identifier: AGPL-3.0-or-later

// Package bmc controls the remote management of servers: HPE iLO, Dell iDRAC, Lenovo XCC, Supermicro, Fujitsu iRMC and
// others (PLAN.md 3.13.6). They all speak the standard Redfish, older ones only IPMI 2.0. This package contains both, so
// that no vendor tool is needed.
package bmc

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Protocols.
const (
	Redfish = "redfish"
	IPMI    = "ipmi"
)

// Power actions.
const (
	On       = "on"
	Shutdown = "shutdown" // asks the operating system
	Off      = "off"      // at once
	Restart  = "restart"  // at once
)

// ErrLogin means that the controller refused user or password.
var ErrLogin = errors.New("the remote management refused the user name or password")

// ErrUnsupported means that this controller cannot do it.
var ErrUnsupported = errors.New("this remote management does not support that")

// ErrLicense means that the vendor wants a license for it.
var ErrLicense = errors.New("the manufacturer only allows this with a license for the remote management")

// Access is how to reach a controller.
type Access struct {
	Address  string // IP address, with a port only in tests
	Protocol string
	User     string
	Password string
	// CertSHA256 is the certificate that was confirmed when the controller was added (hex). Redfish only.
	CertSHA256 string
}

// Status is what a controller says about its server.
type Status struct {
	Vendor string `json:"vendor"`
	Model  string `json:"model"`
	Serial string `json:"serial,omitempty"`
	On     bool   `json:"on"`
	Health string `json:"health,omitempty"` // OK, Warning, Critical
	Media  bool   `json:"media"`            // has a virtual drive
	Image  string `json:"image,omitempty"`  // what is in it
}

// Controller is one connected remote management.
type Controller interface {
	Status(ctx context.Context) (Status, error)
	Power(ctx context.Context, action string) error
	// Insert puts an image from a web server into the virtual drive, replacing what is there.
	Insert(ctx context.Context, url string) error
	Eject(ctx context.Context) error
	// BootMedia makes the next start, and only that one, use the virtual drive.
	BootMedia(ctx context.Context) error
	// BootNetwork makes the next start, and only that one, go over the network.
	BootNetwork(ctx context.Context) error
	// MACs are the network cards of the server, as far as the controller knows them.
	MACs(ctx context.Context) ([]string, error)
	Close()
}

// Open connects. An error can also show up only at the first call.
func Open(ctx context.Context, a Access) (Controller, error) {
	switch a.Protocol {
	case Redfish:
		return openRedfish(a)
	case IPMI:
		return openIPMI(ctx, a)
	}
	return nil, fmt.Errorf("unknown protocol %q", a.Protocol)
}

// Found is a remote management that answered without a login.
type Found struct {
	Address    string `json:"address"`
	Protocol   string `json:"protocol"`
	Vendor     string `json:"vendor"`
	CertSHA256 string `json:"cert_sha256,omitempty"`
}

// Probe looks whether there is a remote management at an address. It sends no credentials.
func Probe(ctx context.Context, address string) (Found, error) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	f, err := probeRedfish(ctx, address)
	if err == nil {
		return f, nil
	}
	if probeIPMI(ctx, address) == nil {
		return Found{Address: address, Protocol: IPMI}, nil
	}
	return Found{}, err
}
