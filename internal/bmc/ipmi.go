// SPDX-License-Identifier: AGPL-3.0-or-later

package bmc

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"net"
	"time"
)

// IPMI 2.0 over the network (RMCP+), as far as switching on and off needs it. Only with integrity and encryption: cipher
// suite 17 (SHA-256) or 3 (SHA-1), never the suites without a password check.

const (
	ptIPMI    = 0x00
	ptOpen    = 0x10
	ptOpenRes = 0x11
	ptRAKP1   = 0x12
	ptRAKP2   = 0x13
	ptRAKP3   = 0x14
	ptRAKP4   = 0x15
	roleAdmin = 0x14 // administrator, found by name only
)

type suite struct {
	auth, integrity byte
	h               func() hash.Hash
	short           int // length of the shortened checks
}

var suites = []suite{{3, 4, sha256.New, 16}, {1, 1, sha1.New, 12}}

var errSuite = errors.New("cipher suite refused")

type ipmi struct {
	conn     net.Conn
	s        suite
	sid      uint32 // the controller's number for this session
	own      uint32
	k1, k2   []byte
	seq      uint32
	rq       byte
	Wait     time.Duration
	inactive bool
}

func ipmiAddr(a string) string {
	if _, _, err := net.SplitHostPort(a); err == nil {
		return a
	}
	return net.JoinHostPort(a, "623")
}

func mac(h func() hash.Hash, key []byte, parts ...[]byte) []byte {
	m := hmac.New(h, key)
	for _, p := range parts {
		m.Write(p)
	}
	return m.Sum(nil)
}

func le32(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }

func openIPMI(ctx context.Context, a Access) (Controller, error) {
	if len(a.User) > 16 || len(a.Password) > 20 {
		return nil, errors.New("IPMI allows at most 16 characters for the user name and 20 for the password")
	}
	var last error
	for _, s := range suites {
		conn, err := net.Dial("udp", ipmiAddr(a.Address))
		if err != nil {
			return nil, err
		}
		c := &ipmi{conn: conn, s: s, Wait: 1500 * time.Millisecond, inactive: true}
		if last = c.login(ctx, a.User, []byte(a.Password)); last == nil {
			return c, nil
		}
		conn.Close()
		if errors.Is(last, ErrLogin) || ctx.Err() != nil { // anything else may be a flaw of this suite on this controller
			return nil, last
		}
	}
	return nil, last
}

// packet builds an RMCP+ packet. Within a session it is encrypted and signed.
func (c *ipmi) packet(pt byte, payload []byte) []byte {
	b := []byte{0x06, 0x00, 0xff, 0x07, 0x06, pt}
	if c.inactive {
		b = append(b, make([]byte, 8)...)
		b = binary.LittleEndian.AppendUint16(b, uint16(len(payload)))
		return append(b, payload...)
	}
	b[5] |= 0xc0
	c.seq++
	b = append(append(b, le32(c.sid)...), le32(c.seq)...)
	pad := (16 - (len(payload)+1)%16) % 16
	for i := 1; i <= pad; i++ {
		payload = append(payload, byte(i))
	}
	payload = append(payload, byte(pad))
	iv := make([]byte, 16)
	rand.Read(iv)
	blk, _ := aes.NewCipher(c.k2[:16])
	cipher.NewCBCEncrypter(blk, iv).CryptBlocks(payload, payload)
	b = binary.LittleEndian.AppendUint16(b, uint16(16+len(payload)))
	b = append(append(b, iv...), payload...)
	n := 0
	for ; (len(b)-4+2)%4 != 0; n++ {
		b = append(b, 0xff)
	}
	b = append(b, byte(n), 0x07)
	return append(b, mac(c.s.h, c.k1, b[4:])[:c.s.short]...)
}

// parse is the way back. Anything that does not fit is ignored, UDP can carry packets from anybody.
func (c *ipmi) parse(b []byte, want byte) ([]byte, bool) {
	if len(b) < 16 || b[0] != 0x06 || b[3] != 0x07 || b[4] != 0x06 || b[5]&0x3f != want {
		return nil, false
	}
	n := int(binary.LittleEndian.Uint16(b[14:]))
	if len(b) < 16+n {
		return nil, false
	}
	p := bytes.Clone(b[16 : 16+n])
	if c.inactive {
		return p, true
	}
	if b[5]&0xc0 != 0xc0 || binary.LittleEndian.Uint32(b[6:]) != c.own || len(b) < 16+n+2+c.s.short {
		return nil, false
	}
	end := len(b) - c.s.short
	if !hmac.Equal(b[end:], mac(c.s.h, c.k1, b[4:end])[:c.s.short]) || n < 32 || n%16 != 0 {
		return nil, false
	}
	blk, _ := aes.NewCipher(c.k2[:16])
	d := p[16:]
	cipher.NewCBCDecrypter(blk, p[:16]).CryptBlocks(d, d)
	pad := int(d[len(d)-1])
	if pad+1 > len(d) {
		return nil, false
	}
	return d[:len(d)-1-pad], true
}

// ask sends until an answer fits, because UDP loses packets.
func (c *ipmi) ask(ctx context.Context, pt, want byte, payload []byte, fits func([]byte) bool) ([]byte, error) {
	buf := make([]byte, 2048)
	for range 4 {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if _, err := c.conn.Write(c.packet(pt, bytes.Clone(payload))); err != nil {
			return nil, err
		}
		c.conn.SetReadDeadline(time.Now().Add(c.Wait))
		for {
			n, err := c.conn.Read(buf)
			if err != nil {
				break
			}
			if p, ok := c.parse(buf[:n], want); ok && fits(p) {
				return p, nil
			}
		}
	}
	return nil, errors.New("the remote management does not answer over IPMI")
}

func (c *ipmi) login(ctx context.Context, user string, pw []byte) error {
	var r [4]byte
	rand.Read(r[:])
	c.own = binary.LittleEndian.Uint32(r[:]) | 1
	own := le32(c.own)
	tag := func(t byte, min int) func([]byte) bool {
		return func(p []byte) bool { return len(p) >= 2 && p[0] == t && (p[1] != 0 || len(p) >= min) }
	}
	p, err := c.ask(ctx, ptOpen, ptOpenRes, append(append([]byte{1, 4, 0, 0}, own...),
		0, 0, 0, 8, c.s.auth, 0, 0, 0, 1, 0, 0, 8, c.s.integrity, 0, 0, 0, 2, 0, 0, 8, 1, 0, 0, 0), tag(1, 12))
	if err != nil {
		return err
	}
	if p[1] != 0 {
		return fmt.Errorf("%w (%#x)", errSuite, p[1])
	}
	if !bytes.Equal(p[4:8], own) {
		return errors.New("the answer belongs to another session")
	}
	sid := bytes.Clone(p[8:12])
	rm := make([]byte, 16)
	rand.Read(rm)
	name := append([]byte{roleAdmin, byte(len(user))}, user...)
	h := c.s.h().Size()
	m := append(append([]byte{2, 0, 0, 0}, sid...), rm...)
	p, err = c.ask(ctx, ptRAKP1, ptRAKP2, append(append(m, roleAdmin, 0, 0, byte(len(user))), user...), tag(2, 40+h))
	if err != nil {
		return err
	}
	switch p[1] {
	case 0:
	case 0x09, 0x0a, 0x0c, 0x0d: // role or name not allowed
		return ErrLogin
	default:
		return fmt.Errorf("the remote management refused the login over IPMI (%#x)", p[1])
	}
	rc, guid := bytes.Clone(p[8:24]), bytes.Clone(p[24:40])
	if !hmac.Equal(p[40:40+h], mac(c.s.h, pw, own, sid, rm, rc, guid, name)) {
		return ErrLogin
	}
	sik := mac(c.s.h, pw, rm, rc, name)
	proof := mac(c.s.h, pw, rc, own, name)
	p, err = c.ask(ctx, ptRAKP3, ptRAKP4, append(append([]byte{3, 0, 0, 0}, sid...), proof...), tag(3, 8+c.s.short))
	if err != nil {
		return err
	}
	if p[1] != 0 || !hmac.Equal(p[8:8+c.s.short], mac(c.s.h, sik, rm, sid, guid)[:c.s.short]) {
		return ErrLogin
	}
	c.k1 = mac(c.s.h, sik, bytes.Repeat([]byte{1}, 20))
	c.k2 = mac(c.s.h, sik, bytes.Repeat([]byte{2}, 20))
	c.sid, c.inactive = binary.LittleEndian.Uint32(sid), false
	_, err = c.cmd(ctx, 0x06, 0x3b, 4) // a session starts with few rights
	return err
}

func checksum(b ...byte) byte {
	var s byte
	for _, x := range b {
		s += x
	}
	return -s
}

// cmd runs one IPMI command and returns the data after the completion code.
func (c *ipmi) cmd(ctx context.Context, netfn, code byte, data ...byte) ([]byte, error) {
	c.rq = (c.rq + 1) & 0x3f
	rq := c.rq << 2
	m := []byte{0x20, netfn << 2}
	m = append(m, checksum(m...))
	tail := append([]byte{0x81, rq, code}, data...)
	m = append(append(m, tail...), checksum(tail...))
	p, err := c.ask(ctx, ptIPMI, ptIPMI, m, func(p []byte) bool {
		return len(p) >= 8 && p[1]>>2 == netfn|1 && p[4]&0xfc == rq && p[5] == code
	})
	if err != nil {
		return nil, err
	}
	switch cc := p[6]; cc {
	case 0:
		return p[7 : len(p)-1], nil
	case 0xd4:
		return nil, errors.New("this user has too few rights in the remote management")
	default:
		return nil, fmt.Errorf("the remote management refused the command (%#x)", cc)
	}
}

func (c *ipmi) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c.cmd(ctx, 0x06, 0x3c, le32(c.sid)...)
	c.conn.Close()
}

var ipmiVendors = map[uint32]string{11: "HP", 47196: "HPE", 674: "Dell", 10876: "Supermicro", 19046: "Lenovo", 2: "IBM", 10368: "Fujitsu", 343: "Intel"}

func (c *ipmi) Status(ctx context.Context) (Status, error) {
	b, err := c.cmd(ctx, 0x00, 0x01)
	if err != nil {
		return Status{}, err
	}
	if len(b) < 3 {
		return Status{}, errors.New("unexpected answer")
	}
	st := Status{On: b[0]&1 != 0}
	if id, err := c.cmd(ctx, 0x06, 0x01); err == nil && len(id) >= 9 {
		st.Vendor = ipmiVendors[uint32(id[6])|uint32(id[7])<<8|uint32(id[8]&0x0f)<<16]
	}
	return st, nil
}

func (c *ipmi) Power(ctx context.Context, action string) error {
	code, ok := map[string]byte{On: 1, Shutdown: 5, Off: 0, Restart: 3}[action]
	if !ok {
		return fmt.Errorf("unknown action %q", action)
	}
	_, err := c.cmd(ctx, 0x00, 0x02, code)
	return err
}

func (c *ipmi) Insert(context.Context, string) error { return ErrUnsupported }
func (c *ipmi) Eject(context.Context) error          { return ErrUnsupported }
func (c *ipmi) BootMedia(context.Context) error      { return ErrUnsupported }

func (c *ipmi) MACs(context.Context) ([]string, error) { return nil, nil }

// BootNetwork sets the boot flags (parameter 5) for one start, the same bytes as ipmitool sends.
func (c *ipmi) BootNetwork(ctx context.Context) error {
	_, err := c.cmd(ctx, 0x00, 0x08, 5, 0x80, 0x04, 0, 0, 0)
	return err
}

// probeIPMI asks for the ways to log in, which every controller answers to anybody.
func probeIPMI(ctx context.Context, address string) error {
	conn, err := net.Dial("udp", ipmiAddr(address))
	if err != nil {
		return err
	}
	defer conn.Close()
	m := []byte{0x20, 0x18, 0xc8, 0x81, 0x00, 0x38, 0x8e, 0x04, 0xb5}
	b := append([]byte{0x06, 0x00, 0xff, 0x07, 0, 0, 0, 0, 0, 0, 0, 0, 0, byte(len(m))}, m...)
	buf := make([]byte, 512)
	for range 2 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		conn.Write(b)
		conn.SetReadDeadline(time.Now().Add(800 * time.Millisecond))
		if n, err := conn.Read(buf); err == nil && n > 22 && buf[3] == 0x07 && buf[19] == 0x38 && buf[20] == 0 {
			if buf[22]&0x80 == 0 {
				return errors.New("only IPMI 1.5")
			}
			return nil
		}
	}
	return errors.New("no answer over IPMI")
}
