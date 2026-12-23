// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package quic

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dunglas/httpsfv"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"
)

const (
	// timeout for the client to send its CONNECT request after the QUIC connection is established.
	wtConnectTimeout = 2 * time.Second

	// the HTTP path browsers use to open a WebTransport session to a devp2p node.
	wtPath = "/devp2p"
)

// ServeWebTransport wraps an accepted QUIC connection for WebTransport.
func ServeWebTransport(ctx context.Context, qconn *quic.Conn) *Conn {
	c := newConn(qconn)
	go serveWebtransport(ctx, c)
	return c
}

// serveWebtransport runs HTTP/3 on the connection until it is closed.
// In WebTransport, CONNECT message is the only HTTP/3 request that client sends.
func serveWebtransport(ctx context.Context, c *Conn) {
	// close the quic connection if the listener is stopped
	stop := context.AfterFunc(ctx, func() { c.qconn.CloseWithError(0, "") })
	defer stop()

	h3 := &http3.Server{}
	webtransport.ConfigureHTTP3Server(h3)
	h := &wtHandler{
		conn: c,
		wt: &webtransport.Server{
			H3:          h3,
			CheckOrigin: func(*http.Request) bool { return true },
		},
		timer: time.AfterFunc(wtConnectTimeout, func() {
			c.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeGeneralProtocolError), "CONNECT timeout")
		}),
	}
	defer h.timer.Stop()
	h3.Handler = http.HandlerFunc(h.handleSession)
	h.wt.ServeQUICConn(c.qconn)
}

// wtHandler handles a single QUIC connection's CONNECT request.
type wtHandler struct {
	conn  *Conn
	wt    *webtransport.Server
	timer *time.Timer
}

// handleSession upgrades an HTTP/3 request to a WebTransport session and opens
// a message stream.
func (h *wtHandler) handleSession(w http.ResponseWriter, r *http.Request) {
	if !h.timer.Stop() {
		h.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeGeneralProtocolError), "multiple CONNECT requests")
		return
	}
	if r.URL.Path != wtPath {
		h.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeGeneralProtocolError), "invalid CONNECT request")
		return
	}
	caps, err := readConnect(r)
	if err != nil {
		h.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeGeneralProtocolError), "invalid CONNECT request")
		return
	}
	sess, err := h.wt.Upgrade(w, r)
	if err != nil {
		h.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeGeneralProtocolError), "upgrade failed")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), handshakeTimeout)
	defer cancel()
	str, err := sess.OpenStreamSync(ctx)
	if err != nil {
		h.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeGeneralProtocolError), "cannot open stream")
		return
	}
	h.conn.setSession(sess, str, caps)
}

// readConnect parses the WT-Available-Protocols header of the CONNECT request.
// A browser lists its advertised capabilities.
func readConnect(r *http.Request) (caps []string, err error) {
	hdr := r.Header.Values("WT-Available-Protocols")
	if len(hdr) == 0 {
		return nil, errors.New("quic: missing WT-Available-Protocols")
	}
	list, err := httpsfv.UnmarshalList(hdr)
	if err != nil {
		return nil, errors.New("quic: invalid WT-Available-Protocols")
	}
	for _, member := range list {
		item, ok := member.(httpsfv.Item)
		if !ok {
			return nil, errors.New("quic: invalid WT-Available-Protocols")
		}
		s, ok := item.Value.(string)
		if !ok {
			return nil, errors.New("quic: invalid WT-Available-Protocols")
		}
		caps = append(caps, s)
	}
	return caps, nil
}

// DialWebTransport creates a peer connection using the WebTransport method.
func DialWebTransport(ctx context.Context, addr string, caps []string) (*Conn, error) {
	tlsconfig := &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true,
		NextProtos:         []string{ALPN},
	}
	quicconfig := BaseConfig()
	var qc *quic.Conn
	wd := &webtransport.Transport{
		TLSClientConfig: tlsconfig,
		QUICConfig:      &quicconfig,
		DialAddr: func(ctx context.Context, addr string, tlsConf *tls.Config, conf *quic.Config) (*quic.Conn, error) {
			var err error
			qc, err = quic.DialAddrEarly(ctx, addr, tlsConf, conf)
			return qc, err
		},
	}
	var protos []string
	for _, c := range caps {
		protos = append(protos, strconv.Quote(c))
	}
	hdr := http.Header{}
	hdr.Set("WT-Available-Protocols", strings.Join(protos, ", "))
	_, sess, err := wd.Dial(ctx, "https://"+addr+wtPath, hdr)
	if err != nil {
		return nil, err
	}
	str, err := sess.AcceptStream(ctx)
	if err != nil {
		sess.CloseWithError(0, "")
		return nil, err
	}
	conn := newConn(qc)
	conn.setSession(sess, str, caps)
	return conn, nil
}
