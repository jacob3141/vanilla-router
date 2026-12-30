// SPDX-License-Identifier: AGPL-3.0-or-later

package apd

import (
	"context"
	"net/http"
	"time"
)

// The console of a server: the server opens a connection and turns it into a plain stream in both directions. vr-apd only
// passes the bytes on, the session itself is in the helper.

// ConsoleProtocol is the name in the header Upgrade.
const ConsoleProtocol = "vr-console"

type (
	// ConsoleData is the parameter of srv.console.….
	ConsoleData struct {
		Server string `json:"server"` // the one that proved its key
		ID     string `json:"id"`
		Data   []byte `json:"data,omitempty"`
	}
	// ConsoleReply is what was typed. Not alive: the console is to end.
	ConsoleReply struct {
		Data  []byte `json:"data,omitempty"`
		Alive bool   `json:"alive"`
	}
)

func (s *Server) serverConsole(w http.ResponseWriter, r *http.Request, id string) {
	p := ConsoleData{Server: id, ID: r.URL.Query().Get("id")}
	if r.Header.Get("Upgrade") != ConsoleProtocol {
		fail(w, http.StatusUpgradeRequired, "not a console")
		return
	}
	if err := s.Backend.Call(r.Context(), "srv.console.attach", p, nil); err != nil {
		fail(w, http.StatusGone, "this console has ended")
		return
	}
	ctx, cancel := context.WithCancel(context.Background()) // the request's own context does not follow a taken connection
	defer cancel()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s.Backend.Call(ctx, "srv.console.end", p, nil)
	}()
	c, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		s.Log.Error("console", "err", err)
		fail(w, http.StatusInternalServerError, "not possible")
		return
	}
	defer c.Close()
	c.SetDeadline(time.Time{})
	if _, err := c.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + ConsoleProtocol + "\r\n\r\n")); err != nil {
		return
	}
	go func() { // typed → server
		defer c.Close() // ends the loop below as well
		for ctx.Err() == nil {
			var in ConsoleReply
			if err := s.Backend.Call(ctx, "srv.console.in", p, &in); err != nil {
				return
			}
			if len(in.Data) > 0 {
				c.SetWriteDeadline(time.Now().Add(30 * time.Second))
				if _, err := c.Write(in.Data); err != nil {
					return
				}
			}
			if !in.Alive {
				return
			}
		}
	}()
	b := make([]byte, 32<<10)
	for {
		n, err := rw.Read(b)
		if n > 0 {
			var out ConsoleReply
			q := p
			q.Data = b[:n]
			if cerr := s.Backend.Call(ctx, "srv.console.out", q, &out); cerr != nil || !out.Alive {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
