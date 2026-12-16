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

package p2p

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dunglas/httpsfv"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"
	"golang.org/x/time/rate"

	"github.com/ethereum/go-ethereum/p2p/netutil"
	p2pquic "github.com/ethereum/go-ethereum/p2p/quic"
)

// quicWTPath is the HTTP path browsers and nodes use to open a WebTransport
// session to a devp2p node.
const quicWTPath = "/devp2p"

// quicConnectTimeout is the time a client has to send its CONNECT request after
// the QUIC connection is established.
const quicConnectTimeout = 2 * time.Second

// quicConfig is the QUIC config shared by the listener and dialer.
// Both are required by WebTransport.
var quicConfig = &quic.Config{
	EnableDatagrams:                  true,
	EnableStreamResetPartialDelivery: true,
}

// quicListener is a QUIC listener which implements net.Listener
type quicListener struct {
	conn *net.UDPConn
	tr   *quic.Transport
	ln   *quic.Listener

	ctx    context.Context
	cancel context.CancelFunc

	conns atomic.Int32 // number of connections including in handshake

	ipLock  sync.Mutex
	ipConns map[netip.Addr]int // number of connections per verified address
}

type quicListenerLimits struct {
	check             func(netip.Addr) error // IP address validation function
	maxPeers          int                    // limit number of active peers
	maxPending        int                    // limit number of peers in handshake
	maxPerIP          int                    // limit connections from a single IP
	maxUnverifiedRate int                    // limit new unverified connections per second
}

func (l quicListenerLimits) withDefaults() quicListenerLimits {
	if l.check == nil {
		l.check = func(netip.Addr) error { return nil }
	}
	if l.maxUnverifiedRate == 0 {
		l.maxUnverifiedRate = 10
	}
	return l
}

func (l quicListenerLimits) maxTotalConns() int {
	return l.maxPeers + l.maxPending
}

func newQUICListener(addr string, tlsConf *tls.Config, limit quicListenerLimits) (*quicListener, error) {
	limit = limit.withDefaults()
	udpAddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return nil, err
	}
	udp, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		return nil, err
	}
	l := &quicListener{conn: udp, ipConns: make(map[netip.Addr]int)}
	l.ctx, l.cancel = context.WithCancel(context.Background())
	unverified := rate.NewLimiter(rate.Limit(limit.maxUnverifiedRate), limit.maxUnverifiedRate)
	l.tr = &quic.Transport{
		Conn: udp,
		// Source addresses are verified when all peer slots are in use,
		// or when connection requests arrive faster than the rate limit.
		VerifySourceAddress: func(net.Addr) bool {
			return int(l.conns.Load()) >= limit.maxPeers || !unverified.Allow()
		},
		ConnContext: func(ctx context.Context, info *quic.ClientInfo) (context.Context, error) {
			// address check
			ip := netutil.AddrAddr(info.RemoteAddr)
			if limit.check != nil {
				if err := limit.check(ip); err != nil {
					return nil, err
				}
			}
			// maximum connections, including the ones which
			// are in handshake step
			if int(l.conns.Add(1)) > limit.maxTotalConns() {
				l.conns.Add(-1)
				return nil, errors.New("too many connections")
			}
			// maximum connections per address (only for verified conns)
			// Without this, a single address can reach the connection
			// limit by starting handshakes and never finishing them.
			// With this logic, one address can occupy at most `maxPeers`
			// unverified plus `maxPerIP` verified connections,
			// and the rest slots can be used for honest peers.
			perIP := info.AddrVerified && !netutil.AddrIsLAN(ip)
			if perIP && !l.addIP(ip, limit.maxPerIP) {
				l.conns.Add(-1)
				return nil, errors.New("too many connections from address")
			}
			context.AfterFunc(ctx, func() {
				l.conns.Add(-1)
				if perIP {
					l.removeIP(ip)
				}
			})
			return ctx, nil
		},
	}
	l.ln, err = l.tr.Listen(tlsConf, quicConfig)
	if err != nil {
		l.tr.Close()
		udp.Close()
		return nil, err
	}
	return l, nil
}

// addIP counts connection from an ip. Returns false if it already has
// reached the limit.
func (l *quicListener) addIP(ip netip.Addr, limit int) bool {
	l.ipLock.Lock()
	defer l.ipLock.Unlock()
	if l.ipConns[ip] >= limit {
		return false
	}
	l.ipConns[ip]++
	return true
}

func (l *quicListener) removeIP(ip netip.Addr) {
	l.ipLock.Lock()
	defer l.ipLock.Unlock()
	l.ipConns[ip] -= 1
	if l.ipConns[ip] == 0 {
		delete(l.ipConns, ip)
	}
}

// quicSessionHandler handles a single QUIC connection's CONNECT request.
type quicSessionHandler struct {
	conn  *p2pquic.Conn
	wt    *webtransport.Server
	timer *time.Timer
}

// serve runs HTTP/3 on the connection until it is closed.
// In WebTransport, CONNECT message is the only HTTP/3 request that client sends.
func (l *quicListener) serve(qc *quic.Conn, c *p2pquic.Conn) {
	// close the quic connection if the listener is stopped
	stop := context.AfterFunc(l.ctx, func() { qc.CloseWithError(0, "") })
	defer stop()

	h3 := &http3.Server{}
	webtransport.ConfigureHTTP3Server(h3)
	h := &quicSessionHandler{
		conn: c,
		wt: &webtransport.Server{
			H3:          h3,
			CheckOrigin: func(*http.Request) bool { return true },
		},
		timer: time.AfterFunc(quicConnectTimeout, func() {
			c.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeGeneralProtocolError), "CONNECT timeout")
		}),
	}
	defer h.timer.Stop()
	h3.Handler = http.HandlerFunc(h.handleSession)
	h.wt.ServeQUICConn(qc)
}

// handleSession upgrades an HTTP/3 request to a WebTransport session and opens
// a message stream.
func (h *quicSessionHandler) handleSession(w http.ResponseWriter, r *http.Request) {
	if !h.timer.Stop() {
		h.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeGeneralProtocolError), "multiple CONNECT requests")
		return
	}
	if r.URL.Path != quicWTPath {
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
	h.conn.SetSession(sess, str, caps)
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

// parseCap parses a "name/version" capability entry, e.g. "eth/70".
func parseCap(s string) (Cap, bool) {
	i := strings.LastIndexByte(s, '/')
	if i <= 0 {
		return Cap{}, false
	}
	version, err := strconv.ParseUint(s[i+1:], 10, 0)
	if err != nil {
		return Cap{}, false
	}
	return Cap{Name: s[:i], Version: uint(version)}, true
}

func (l *quicListener) Accept() (net.Conn, error) {
	qc, err := l.ln.Accept(l.ctx)
	if err != nil {
		return nil, net.ErrClosed
	}
	c := p2pquic.NewConn(qc)
	go l.serve(qc, c)
	return c, nil
}

func (l *quicListener) Addr() net.Addr {
	return l.ln.Addr()
}

func (l *quicListener) Close() error {
	l.cancel()
	l.ln.Close()
	l.tr.Close()
	return l.conn.Close()
}
