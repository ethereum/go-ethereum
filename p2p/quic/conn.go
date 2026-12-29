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
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"time"

	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/golang/snappy"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/webtransport-go"
)

const handshakeTimeout = 5 * time.Second

const quicMaxMsgSize = (1 << 24) - 1

var errQUICMsgTooLarge = errors.New("quic: message too large")

// BaseConfig returns a QUIC configuration with the required options set.
func BaseConfig() quic.Config {
	return quic.Config{
		EnableDatagrams:                  true,
		EnableStreamResetPartialDelivery: true,
	}
}

// Conn is a devp2p connection carried by a single bidirectional WebTransport
// stream of an accepted QUIC connection.
type Conn struct {
	*webtransport.Stream // this field will be nil until the WaitSession is called
	qconn                *quic.Conn
	session              *webtransport.Session
	pending              chan pendingSession

	caps   []string // capabilities announced in CONNECT, replaced by the chosen ones in the handshake
	nodeID enode.ID // random peer identity assigned by the handshake

	// These are the buffers for snappy compression.
	// Compression is enabled if they are non-nil.
	snappyReadBuffer  []byte
	snappyWriteBuffer []byte
}

type pendingSession struct {
	session *webtransport.Session
	str     *webtransport.Stream
	caps    []string
}

var _ net.Conn = (*Conn)(nil)

// Close gracefully closes the webtransport session if it is set by WaitSession
// and the quic connection.
func (c *Conn) Close() error {
	if c.session != nil {
		c.Stream.Close()
		select {
		case <-c.session.Context().Done(): // wait for browser to close the session
		case <-time.After(2 * time.Second):
		}
		c.session.CloseWithError(0, "")
	}
	return c.qconn.CloseWithError(0, "")
}

// CloseWithError closes the underlying QUIC connection immediately.
// It will end the wt sessions that run on it.
func (c *Conn) CloseWithError(code quic.ApplicationErrorCode, reason string) error {
	return c.qconn.CloseWithError(code, reason)
}

func (c *Conn) LocalAddr() net.Addr  { return c.qconn.LocalAddr() }
func (c *Conn) RemoteAddr() net.Addr { return c.qconn.RemoteAddr() }

func newConn(qconn *quic.Conn) *Conn {
	return &Conn{qconn: qconn, pending: make(chan pendingSession, 1)}
}

// setSession hands the WebTransport session, its message stream and the
// capabilities announced in the CONNECT request to WaitSession. It must be
// called at most once.
func (c *Conn) setSession(session *webtransport.Session, str *webtransport.Stream, caps []string) {
	c.pending <- pendingSession{session, str, caps}
}

// WaitSession blocks until the transport session is established or the QUIC connection is closed.
func (c *Conn) WaitSession() error {
	select {
	case s := <-c.pending:
		c.session, c.Stream, c.caps = s.session, s.str, s.caps
		return nil
	case <-c.qconn.Context().Done():
		return context.Cause(c.qconn.Context())
	}
}

// Caps returns the negotiated capabilities.
func (c *Conn) Caps() []string { return c.caps }

// PeerID returns the random peer identity assigned by the handshake.
func (c *Conn) NodeID() enode.ID { return c.nodeID }

// Handshake establishes connection over the QUIC stream. This must be called
// before any data is written or read from the connection. caps are the
// capabilities chosen by the server.
func (c *Conn) Handshake(caps []string) error {
	enc, err := rlp.EncodeToBytes(caps)
	if err != nil {
		return err
	}
	if _, err := c.Stream.Write(enc); err != nil {
		return err
	}
	c.caps = caps
	// assign random node id
	rand.Read(c.nodeID[:])
	return nil
}

// ReadFrame reads one framed devp2p message from the stream.
func (c *Conn) ReadFrame() (uint64, []byte, int, error) {
	var head [4]byte
	if _, err := io.ReadFull(c.Stream, head[:]); err != nil {
		return 0, nil, 0, err
	}

	code := uint64(head[0])
	size := readUint24(head[1:])

	data := make([]byte, size)
	if _, err := io.ReadFull(c.Stream, data); err != nil {
		return 0, nil, 0, err
	}
	wireSize := len(data)

	if c.snappyReadBuffer != nil {
		actualSize, err := snappy.DecodedLen(data)
		if err != nil {
			return 0, nil, 0, err
		}
		if actualSize > quicMaxMsgSize {
			return 0, nil, 0, errQUICMsgTooLarge
		}
		c.snappyReadBuffer = growslice(c.snappyReadBuffer, actualSize)
		if data, err = snappy.Decode(c.snappyReadBuffer, data); err != nil {
			return 0, nil, 0, err
		}
	}
	return code, data, wireSize, nil
}

// WriteFrame writes one framed devp2p message to the stream.
func (c *Conn) WriteFrame(code uint64, data []byte) (uint32, error) {
	if code > math.MaxUint8 {
		return 0, fmt.Errorf("quic: invalid code size")
	}
	if len(data) > quicMaxMsgSize {
		return 0, errQUICMsgTooLarge
	}
	if c.snappyWriteBuffer != nil {
		// Ensure the buffer has sufficient size.
		// Package snappy will allocate its own buffer if the provided
		// one is smaller than MaxEncodedLen.
		c.snappyWriteBuffer = growslice(c.snappyWriteBuffer, snappy.MaxEncodedLen(len(data)))
		data = snappy.Encode(c.snappyWriteBuffer, data)
		// Compression can expand incompressible data past the limit.
		if len(data) > quicMaxMsgSize {
			return 0, errQUICMsgTooLarge
		}
	}
	var head [4]byte
	head[0] = byte(code)
	putUint24(uint32(len(data)), head[1:])
	if _, err := c.Stream.Write(head[:]); err != nil {
		return 0, err
	}
	if _, err := c.Stream.Write(data); err != nil {
		return 0, err
	}
	return uint32(len(data)), nil
}

// SnappyEnabled reports whether snappy compression is active.
func (c *Conn) SnappyEnabled() bool { return c.snappyReadBuffer != nil }

func (c *Conn) SetSnappy(snappy bool) {
	if snappy {
		c.snappyReadBuffer = []byte{}
		c.snappyWriteBuffer = []byte{}
	} else {
		c.snappyReadBuffer = nil
		c.snappyWriteBuffer = nil
	}
}

// todo below code is copied from buffer.go
func readUint24(b []byte) uint32 {
	return uint32(b[2]) | uint32(b[1])<<8 | uint32(b[0])<<16
}

func putUint24(v uint32, b []byte) {
	b[0] = byte(v >> 16)
	b[1] = byte(v >> 8)
	b[2] = byte(v)
}

// growslice ensures b has the wanted length by either expanding it to its capacity
// or allocating a new slice if b has insufficient capacity.
func growslice(b []byte, wantLength int) []byte {
	if len(b) >= wantLength {
		return b
	}
	if cap(b) >= wantLength {
		return b[:cap(b)]
	}
	return make([]byte, wantLength)
}
