// SPDX-License-Identifier: AGPL-3.0-or-later

// Package link is the side of the connection to the router that access points and servers have in common
// (docs/sdn-concept.md 4.2, 4.3, PLAN.md 3.13.1): an identity of its own, pairing with a compared code, and afterwards
// TLS 1.3 that accepts only the router's pinned key.
package link

import (
	"bytes"
	"context"
	"crypto/ed25519"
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
	"sync"
	"time"

	"vanilla-router/internal/apd"
	"vanilla-router/internal/config"
	"vanilla-router/internal/pairing"
)

// Peer is this computer as the router knows it.
type Peer struct {
	Dir     string          // holds "key" and "router.pub"
	Routers func() []string // host:port to try, in order
	Show    func(string)    // tells the person in front of this computer what to do

	mu   sync.Mutex
	seen ed25519.PublicKey // the router's key during pairing
}

func (p *Peer) show(s string) {
	if p.Show != nil {
		p.Show(s)
	}
}

// Key returns this computer's identity and creates it on first use.
func (p *Peer) Key() (ed25519.PrivateKey, error) {
	f := filepath.Join(p.Dir, "key")
	if b, err := os.ReadFile(f); err == nil {
		seed, err := hex.DecodeString(strings.TrimSpace(string(b)))
		if err != nil || len(seed) != ed25519.SeedSize {
			return nil, fmt.Errorf("%s is damaged", f)
		}
		return ed25519.NewKeyFromSeed(seed), nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	_, priv, err := pairing.NewKey()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		return nil, err
	}
	return priv, config.WriteFileAtomic(f, []byte(hex.EncodeToString(priv.Seed())+"\n"), 0o600)
}

// RouterKey is the key confirmed while pairing, nil without a pairing.
func (p *Peer) RouterKey() ed25519.PublicKey {
	b, err := os.ReadFile(filepath.Join(p.Dir, "router.pub"))
	if err != nil {
		return nil
	}
	k, err := pairing.ParseKey(strings.TrimSpace(string(b)))
	if err != nil {
		return nil
	}
	return k
}

// Client talks TLS 1.3. With pin set only that key is accepted, without it the key is remembered for the code.
func (p *Peer) Client(priv ed25519.PrivateKey, pin ed25519.PublicKey) (*http.Client, error) {
	cert, err := apd.Certificate(priv)
	if err != nil {
		return nil, err
	}
	cfg := &tls.Config{
		Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13,
		InsecureSkipVerify: true, // no CA: VerifyConnection below compares the key itself
		VerifyConnection: func(cs tls.ConnectionState) error {
			k, err := apd.PeerKey(cs)
			if err != nil {
				return err
			}
			if pin != nil {
				if !k.Equal(pin) {
					return errors.New("the router's key has changed")
				}
				return nil
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.seen != nil && !p.seen.Equal(k) {
				return errors.New("the router's key changed during pairing")
			}
			p.seen = k
			return nil
		},
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true}, Timeout: 75 * time.Second}, nil
}

// Do sends one request. out may be nil. It returns the HTTP status.
func Do(ctx context.Context, c *http.Client, method, url string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return 0, err
	}
	res, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusOK && out != nil {
		return res.StatusCode, json.NewDecoder(io.LimitReader(res.Body, 1<<21)).Decode(out)
	}
	io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	return res.StatusCode, nil
}

// Find asks the candidates until a vanilla-router answers, and returns its host:port.
func (p *Peer) Find(ctx context.Context, c *http.Client) (string, error) {
	var last error = errors.New("no router found")
	for _, host := range p.Routers() {
		var h apd.Hello
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		st, err := Do(cctx, c, "GET", "https://"+host+"/v1/hello", nil, &h)
		cancel()
		if err != nil {
			last = err
			continue
		}
		if st == http.StatusOK && h.Role == "vanilla-router" {
			return host, nil
		}
	}
	return "", last
}

// Sleep waits, or returns early with the context's error.
func Sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// Pair makes one attempt: commit, reveal, show the code, wait for the owner's decision. base is the path of the
// pairing on the router, commit builds the first message around the commitment, ask is the sentence before the code.
func (p *Peer) Pair(ctx context.Context, base, ask string, commit func(commitment string) any) error {
	priv, err := p.Key()
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.seen = nil
	p.mu.Unlock()
	c, err := p.Client(priv, nil)
	if err != nil {
		return err
	}
	host, err := p.Find(ctx, c)
	if err != nil {
		return err
	}
	url := "https://" + host + base
	nonce, err := pairing.Nonce()
	if err != nil {
		return err
	}
	var reply apd.PairCommitReply
	st, err := Do(ctx, c, "POST", url+"/commit", commit(hex.EncodeToString(pairing.Commit(nonce))), &reply)
	if err != nil {
		return err
	}
	if st == http.StatusNotFound {
		return errors.New("the router is too old for this, please update it first")
	}
	if st != http.StatusOK {
		return fmt.Errorf("the router refused the pairing (%d)", st)
	}
	routerNonce, err := hex.DecodeString(reply.RouterNonce)
	if err != nil {
		return err
	}
	if st, err = Do(ctx, c, "POST", url+"/reveal", apd.PairReveal{APNonce: hex.EncodeToString(nonce)}, nil); err != nil {
		return err
	}
	if st != http.StatusOK {
		return fmt.Errorf("the router refused the pairing (%d)", st)
	}
	p.mu.Lock()
	router := p.seen
	p.mu.Unlock()
	code, err := pairing.Code(router, priv.Public().(ed25519.PublicKey), routerNonce, nonce)
	if err != nil {
		return err
	}
	p.show(ask + " Code: " + code)
	for {
		var s apd.PairStatus
		if st, err = Do(ctx, c, "GET", url+"/status", nil, &s); err == nil && st == http.StatusOK {
			switch s.State {
			case apd.PairPaired:
				if err := config.WriteFileAtomic(filepath.Join(p.Dir, "router.pub"), []byte(pairing.FormatKey(router)+"\n"), 0o600); err != nil {
					return err
				}
				p.show("Paired with the router.")
				return nil
			case apd.PairUnknown:
				return errors.New("the request was rejected or has expired")
			}
		}
		if err := Sleep(ctx, 3*time.Second); err != nil {
			return err
		}
	}
}
