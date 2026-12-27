// SPDX-License-Identifier: AGPL-3.0-or-later

package sys

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/netip"
	"syscall"
)

func magicPacket(mac string) ([]byte, error) {
	hw, err := net.ParseMAC(mac)
	if err != nil || len(hw) != 6 {
		return nil, errors.New("invalid MAC")
	}
	return append(bytes.Repeat([]byte{0xff}, 6), bytes.Repeat(hw, 16)...), nil
}

// SendWOL sends a Wake-on-LAN packet (magic packet) as a broadcast into the home network.
func SendWOL(ctx context.Context, router netip.Addr, lan netip.Prefix, mac string) error {
	pkt, err := magicPacket(mac)
	if err != nil {
		return err
	}
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		c.Control(func(fd uintptr) { serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1) })
		return serr
	}}
	conn, err := lc.ListenPacket(ctx, "udp4", net.JoinHostPort(router.String(), "0"))
	if err != nil {
		return err
	}
	defer conn.Close()
	// Broadcast address of the home network, e.g. 192.168.42.255 for 192.168.42.0/24
	b := lan.Masked().Addr().As4()
	host := uint32(1)<<(32-lan.Bits()) - 1
	bcast := net.IPv4(b[0]|byte(host>>24), b[1]|byte(host>>16), b[2]|byte(host>>8), b[3]|byte(host))
	for _, port := range []int{9, 7} {
		if _, err := conn.WriteTo(pkt, &net.UDPAddr{IP: bcast, Port: port}); err != nil {
			return err
		}
	}
	return nil
}
