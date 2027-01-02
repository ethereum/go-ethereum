// Copyright 2020 The go-ethereum Authors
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

package discover

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	crand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common/mclock"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/p2p/discover/topicindex"
	"github.com/ethereum/go-ethereum/p2p/discover/v5wire"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/p2p/enr"
	"github.com/ethereum/go-ethereum/p2p/netutil"
)

const (
	lookupRequestLimit      = 3  // max requests against a single node during lookup
	findnodeResultLimit     = 16 // applies in FINDNODE handler
	totalNodesResponseLimit = 5  // applies in waitForNodes
	regtopicNodesLimit      = 8
	topicNodesResultLimit   = topicindex.TopicNodesLimit // applies in TOPICQUERY handler
	auxENRLimit             = 8                          // auxiliary ENRs kept per TOPICQUERY
	topicQueryRespLimit     = topicNodesResultLimit + auxENRLimit
)

// codecV5 is implemented by v5wire.Codec (and testCodec).
//
// The UDPv5 transport is split into two objects: the codec object deals with
// encoding/decoding and with the handshake; the UDPv5 object handles higher-level concerns.
type codecV5 interface {
	// Encode encodes a packet.
	//
	// If the underlying type of 'p' is *v5wire.Whoareyou, a Whoareyou challenge packet is
	// encoded. If the 'challenge' parameter is non-nil, the packet is encoded as a
	// handshake message packet. Otherwise, the packet will be encoded as an ordinary
	// message packet.
	Encode(id enode.ID, addr string, p v5wire.Packet, challenge *v5wire.Whoareyou) ([]byte, v5wire.Nonce, error)

	// Decode decodes a packet. It returns a *v5wire.Unknown packet if decryption fails.
	// The *enode.Node return value is non-nil when the input contains a handshake response.
	Decode(b []byte, addr string) (enode.ID, *enode.Node, v5wire.Packet, error)

	// CurrentChallenge returns the most recent WHOAREYOU challenge that was encoded to given node.
	// This will return a non-nil value if there is an active handshake attempt with the node, and nil otherwise.
	CurrentChallenge(id enode.ID, addr string) *v5wire.Whoareyou

	// SessionNode returns a node that has completed the handshake.
	SessionNode(id enode.ID, addr string) *enode.Node
}

// UDPv5 is the implementation of protocol version 5.
type UDPv5 struct {
	// static fields
	conn         UDPConn
	tab          *Table
	netrestrict  *netutil.Netlist
	priv         *ecdsa.PrivateKey
	localNode    *enode.LocalNode
	db           *enode.DB
	log          log.Logger
	clock        mclock.Clock
	validSchemes enr.IdentityScheme
	respTimeout  time.Duration

	// misc buffers used during message handling
	logcontext []interface{}

	// talkreq handler registry
	talk *talkSystem

	// topic stuff
	topicTable   *topicindex.TopicTable
	ticketSealer *topicindex.TicketSealer
	usedTickets  *topicindex.UsedTickets
	topicSys     *topicSystem

	// channels into dispatch
	onDispatchCh  chan func()
	packetInCh    chan ReadPacket
	readNextCh    chan struct{}
	callCh        chan *callV5
	callDoneCh    chan *callV5
	respTimeoutCh chan *callTimeout
	sendCh        chan sendRequest
	unhandled     chan<- ReadPacket

	// state of dispatch
	codec            codecV5
	activeCallByNode map[enode.ID]*callV5
	activeCallByAuth map[v5wire.Nonce]*callV5
	callQueue        map[enode.ID][]*callV5

	// shutdown stuff
	closeOnce      sync.Once
	closeCtx       context.Context
	cancelCloseCtx context.CancelFunc
	wg             sync.WaitGroup
}

type sendRequest struct {
	destID   enode.ID
	destAddr netip.AddrPort
	msg      v5wire.Packet
}

// callV5 represents a remote procedure call against another node.
type callV5 struct {
	id   enode.ID
	addr netip.AddrPort
	node *enode.Node // This is required to perform handshakes.

	packet       v5wire.Packet
	responseType byte // expected packet type of response
	reqid        []byte
	ch           chan v5wire.Packet // responses sent here
	err          chan error         // errors sent here

	// Valid for active calls only:
	nonce          v5wire.Nonce      // nonce of request packet
	handshakeCount int               // # times we attempted handshake for this call
	challenge      *v5wire.Whoareyou // last sent handshake challenge
	timeout        mclock.Timer
}

// callTimeout is the response timeout event of a call.
type callTimeout struct {
	c     *callV5
	timer mclock.Timer
}

// ListenV5 listens on the given connection.
func ListenV5(conn UDPConn, ln *enode.LocalNode, cfg Config) (*UDPv5, error) {
	t, err := newUDPv5(conn, ln, cfg)
	if err != nil {
		return nil, err
	}
	go t.tab.loop()
	t.wg.Add(2)
	go t.readLoop()
	go t.dispatch()
	return t, nil
}

// newUDPv5 creates a UDPv5 transport, but doesn't start any goroutines.
func newUDPv5(conn UDPConn, ln *enode.LocalNode, cfg Config) (*UDPv5, error) {
	closeCtx, cancelCloseCtx := context.WithCancel(context.Background())
	cfg = cfg.withDefaults()

	topicConfig := cfg.Topic
	topicConfig.Self = ln.ID()
	topicConfig.Log = cfg.Log
	topicConfig.Clock = cfg.Clock

	t := &UDPv5{
		// static fields
		conn:         newMeteredConn(conn),
		localNode:    ln,
		db:           ln.Database(),
		netrestrict:  cfg.NetRestrict,
		priv:         cfg.PrivateKey,
		log:          cfg.Log,
		validSchemes: cfg.ValidSchemes,
		clock:        cfg.Clock,
		respTimeout:  cfg.V5RespTimeout,
		// topic stuff
		topicTable:   topicindex.NewTopicTable(topicConfig),
		ticketSealer: topicindex.NewTicketSealer(cfg.Clock),
		usedTickets:  topicindex.NewUsedTickets(cfg.Clock),
		// channels into dispatch
		packetInCh:    make(chan ReadPacket, 1),
		readNextCh:    make(chan struct{}, 1),
		callCh:        make(chan *callV5),
		callDoneCh:    make(chan *callV5),
		sendCh:        make(chan sendRequest),
		respTimeoutCh: make(chan *callTimeout),
		onDispatchCh:  make(chan func()),
		unhandled:     cfg.Unhandled,
		// state of dispatch
		codec:            v5wire.NewCodec(ln, cfg.PrivateKey, cfg.Clock, cfg.V5ProtocolID),
		activeCallByNode: make(map[enode.ID]*callV5),
		activeCallByAuth: make(map[v5wire.Nonce]*callV5),
		callQueue:        make(map[enode.ID][]*callV5),
		// shutdown
		closeCtx:       closeCtx,
		cancelCloseCtx: cancelCloseCtx,
	}
	t.talk = newTalkSystem(t)
	tab, err := newTable(t, t.db, cfg)
	if err != nil {
		return nil, err
	}
	t.tab = tab
	t.topicSys = newTopicSystem(t, topicConfig)
	// Advertise the topic-discovery capability in the local node's ENR.
	ln.Set(topicindex.TopicDiscoveryVersion)
	return t, nil
}

// Self returns the local node record.
func (t *UDPv5) Self() *enode.Node {
	return t.localNode.Node()
}

// Close shuts down packet processing.
func (t *UDPv5) Close() {
	t.closeOnce.Do(func() {
		t.cancelCloseCtx()
		t.topicSys.stop()
		t.conn.Close()
		t.talk.wait()
		t.wg.Wait()
		t.tab.close()
	})
}

// Resolve searches for a specific node with the given ID and tries to get the most recent
// version of the node record for it. It returns n if the node could not be resolved.
func (t *UDPv5) Resolve(n *enode.Node) *enode.Node {
	if intable := t.tab.getNode(n.ID()); intable != nil && intable.Seq() > n.Seq() {
		n = intable
	}
	// Try asking directly. This works if the node is still responding on the endpoint we have.
	if resp, err := t.RequestENR(n); err == nil {
		return resp
	}
	// Otherwise do a network lookup.
	result := t.Lookup(n.ID())
	for _, rn := range result {
		if rn.ID() == n.ID() && rn.Seq() > n.Seq() {
			return rn
		}
	}
	return n
}

// ResolveNodeId searches for a specific Node with the given ID.
// It returns nil if the nodeId could not be resolved.
func (t *UDPv5) ResolveNodeId(id enode.ID) *enode.Node {
	if id == t.Self().ID() {
		return t.Self()
	}

	n := t.tab.getNode(id)
	if n != nil {
		// Try asking directly. This works if the Node is still responding on the endpoint we have.
		if resp, err := t.RequestENR(n); err == nil {
			return resp
		}
	}

	// Otherwise do a network lookup.
	result := t.Lookup(id)
	for _, rn := range result {
		if rn.ID() == id {
			if n != nil && rn.Seq() <= n.Seq() {
				return n
			} else {
				return rn
			}
		}
	}

	return n
}

// AllNodes returns all the nodes stored in the local table.
func (t *UDPv5) AllNodes() []*enode.Node {
	t.tab.mutex.Lock()
	defer t.tab.mutex.Unlock()
	nodes := make([]*enode.Node, 0)

	for _, b := range &t.tab.buckets {
		for _, n := range b.entries {
			nodes = append(nodes, n.Node)
		}
	}
	return nodes
}

// RegisterTopic adds a topic for registration.
func (t *UDPv5) RegisterTopic(topic topicindex.TopicID, opid uint64) {
	t.topicSys.register(topic, opid)
}

// StopRegisterTopic removes a topic from registration.
func (t *UDPv5) StopRegisterTopic(topic topicindex.TopicID) {
	t.topicSys.stopRegister(topic)
}

// localTopicTimeout bounds how long a local topic-table accessor waits for the
// dispatch goroutine, which can be arbitrarily busy under load or during shutdown.
const localTopicTimeout = 250 * time.Millisecond

// LocalTopicNodes returns all locally-registered nodes for a topic. It returns
// nil if the dispatch goroutine does not serve the request within
// localTopicTimeout.
func (t *UDPv5) LocalTopicNodes(topic topicindex.TopicID) []*enode.Node {
	done := make(chan []*enode.Node, 1)
	fn := func() { done <- t.topicTable.Nodes(topic) }
	timeout := time.NewTimer(localTopicTimeout)
	defer timeout.Stop()
	select {
	case t.onDispatchCh <- fn:
	case <-t.closeCtx.Done():
		return nil
	case <-timeout.C:
		return nil
	}
	select {
	case nodes := <-done:
		return nodes
	case <-t.closeCtx.Done():
		return nil
	case <-timeout.C:
		return nil
	}
}

// TopicSearch returns an iterator over random nodes found in a topic.
func (t *UDPv5) TopicSearch(topic topicindex.TopicID, opid uint64) enode.Iterator {
	return t.topicSys.newSearchIterator(topic, opid)
}

// AddKnownNode adds a node to the routing table.
// The function should be used for testing only.
func (t *UDPv5) AddKnownNode(n *enode.Node) bool {
	return t.tab.addFoundNode(n, true)
}

// DeleteNode removes a node from the routing table. Used for Portal discv5 DeleteEnr API.
func (t *UDPv5) DeleteNode(n *enode.Node) {
	t.tab.deleteNode(n)
}

// LocalNode returns the current local Node running the
// protocol.
func (t *UDPv5) LocalNode() *enode.LocalNode {
	return t.localNode
}

// RegisterTalkHandler adds a handler for 'talk requests'. The handler function is called
// whenever a request for the given protocol is received and should return the response
// data or nil.
func (t *UDPv5) RegisterTalkHandler(protocol string, handler TalkRequestHandler) {
	t.talk.register(protocol, handler)
}

// TalkRequest sends a talk request to a node and waits for a response.
func (t *UDPv5) TalkRequest(n *enode.Node, protocol string, request []byte) ([]byte, error) {
	req := &v5wire.TalkRequest{Protocol: protocol, Message: request}
	resp := t.callToNode(n, v5wire.TalkResponseMsg, req)
	defer t.callDone(resp)
	select {
	case respMsg := <-resp.ch:
		return respMsg.(*v5wire.TalkResponse).Message, nil
	case err := <-resp.err:
		return nil, err
	}
}

// TalkRequestToID sends a talk request to a node and waits for a response.
func (t *UDPv5) TalkRequestToID(id enode.ID, addr netip.AddrPort, protocol string, request []byte) ([]byte, error) {
	req := &v5wire.TalkRequest{Protocol: protocol, Message: request}
	resp := t.callToID(id, addr, v5wire.TalkResponseMsg, req)
	defer t.callDone(resp)
	select {
	case respMsg := <-resp.ch:
		return respMsg.(*v5wire.TalkResponse).Message, nil
	case err := <-resp.err:
		return nil, err
	}
}

// RandomNodes returns an iterator that finds random nodes in the DHT.
func (t *UDPv5) RandomNodes() enode.Iterator {
	return newLookupIterator(t.closeCtx, t.newRandomLookup)
}

// Lookup performs a recursive lookup for the given target.
// It returns the closest nodes to target.
func (t *UDPv5) Lookup(target enode.ID) []*enode.Node {
	return t.newLookup(t.closeCtx, target).run()
}

// lookupRandom looks up a random target.
// This is needed to satisfy the transport interface.
func (t *UDPv5) lookupRandom() []*enode.Node {
	return t.newRandomLookup(t.closeCtx).run()
}

// lookupSelf looks up our own node ID.
// This is needed to satisfy the transport interface.
func (t *UDPv5) lookupSelf() []*enode.Node {
	return t.newLookup(t.closeCtx, t.Self().ID()).run()
}

func (t *UDPv5) newRandomLookup(ctx context.Context) *lookup {
	var target enode.ID
	crand.Read(target[:])
	return t.newLookup(ctx, target)
}

func (t *UDPv5) newLookup(ctx context.Context, target enode.ID) *lookup {
	return newLookup(ctx, t.tab, target, func(n *enode.Node) ([]*enode.Node, error) {
		return t.lookupWorker(n, target)
	})
}

// lookupWorker performs FINDNODE calls against a single node during lookup.
func (t *UDPv5) lookupWorker(destNode *enode.Node, target enode.ID) ([]*enode.Node, error) {
	var (
		dists = lookupDistances(target, destNode.ID())
		nodes = nodesByDistance{target: target}
		err   error
	)
	var r []*enode.Node
	r, err = t.Findnode(destNode, dists)
	if errors.Is(err, errClosed) {
		return nil, err
	}
	for _, n := range r {
		if n.ID() != t.Self().ID() {
			nodes.push(n, findnodeResultLimit)
		}
	}
	return nodes.entries, err
}

// lookupDistances computes the distance parameter for FINDNODE calls to dest.
// It chooses distances adjacent to logdist(target, dest), e.g. for a target
// with logdist(target, dest) = 255 the result is [255, 256, 254].
func lookupDistances(target, dest enode.ID) (dists []uint) {
	td := enode.LogDist(target, dest)
	dists = append(dists, uint(td))
	for i := 1; len(dists) < lookupRequestLimit; i++ {
		if td+i <= 256 {
			dists = append(dists, uint(td+i))
		}
		if td-i > 0 {
			dists = append(dists, uint(td-i))
		}
	}
	return dists
}

// ping calls PING on a node and waits for a PONG response.
func (t *UDPv5) ping(n *enode.Node) (uint64, error) {
	pong, err := t.Ping(n)
	if err != nil {
		return 0, err
	}

	return pong.ENRSeq, nil
}

// Ping calls PING on a node and waits for a PONG response.
func (t *UDPv5) Ping(n *enode.Node) (*v5wire.Pong, error) {
	req := &v5wire.Ping{ENRSeq: t.localNode.Node().Seq()}
	resp := t.callToNode(n, v5wire.PongMsg, req)
	defer t.callDone(resp)

	select {
	case pong := <-resp.ch:
		return pong.(*v5wire.Pong), nil
	case err := <-resp.err:
		return nil, err
	}
}

// RequestENR requests n's record.
func (t *UDPv5) RequestENR(n *enode.Node) (*enode.Node, error) {
	nodes, err := t.Findnode(n, []uint{0})
	if err != nil {
		return nil, err
	}
	if len(nodes) != 1 {
		return nil, fmt.Errorf("%d nodes in response for distance zero", len(nodes))
	}
	return nodes[0], nil
}

// Findnode calls FINDNODE on a node and waits for responses.
func (t *UDPv5) Findnode(n *enode.Node, distances []uint) ([]*enode.Node, error) {
	resp := t.callToNode(n, v5wire.NodesMsg, &v5wire.Findnode{Distances: distances})
	return t.waitForNodes(resp, distances)
}

// waitForNodes waits for NODES responses to the given call.
func (t *UDPv5) waitForNodes(c *callV5, distances []uint) ([]*enode.Node, error) {
	defer t.callDone(c)

	var (
		nodes           []*enode.Node
		seen            = make(map[enode.ID]struct{})
		received, total = 0, -1
	)
	for {
		select {
		case responseP := <-c.ch:
			response := responseP.(*v5wire.Nodes)
			for _, record := range response.Nodes {
				node, err := t.verifyResponseNode(c, record, distances, seen)
				if err != nil {
					t.log.Debug("Invalid record in "+response.Name(), "id", c.node.ID(), "err", err)
					continue
				}
				nodes = append(nodes, node)
			}
			if total == -1 {
				total = min(int(response.RespCount), totalNodesResponseLimit)
			}
			if received++; received >= total {
				return nodes, nil
			}
		case err := <-c.err:
			return nodes, err
		}
	}
}

// verifyResponseNode checks validity of a record in a NODES response.
func (t *UDPv5) verifyResponseNode(c *callV5, r *enr.Record, distances []uint, seen map[enode.ID]struct{}) (*enode.Node, error) {
	node, err := enode.New(t.validSchemes, r)
	if err != nil {
		return nil, err
	}
	if err := t.checkNodeAddr(c.addr.Addr(), node); err != nil {
		return nil, err
	}
	if distances != nil {
		nd := enode.LogDist(c.id, node.ID())
		if !slices.Contains(distances, uint(nd)) {
			return nil, errors.New("does not match any requested distance")
		}
	}
	if _, ok := seen[node.ID()]; ok {
		return nil, errors.New("duplicate record")
	}
	seen[node.ID()] = struct{}{}
	return node, nil
}

// checkNodeAddr checks that the endpoint of a node record received from sender is
// acceptable for use in the table.
func (t *UDPv5) checkNodeAddr(sender netip.Addr, node *enode.Node) error {
	if err := netutil.CheckRelayAddr(sender, node.IPAddr()); err != nil {
		return err
	}
	if t.netrestrict != nil && !t.netrestrict.ContainsAddr(node.IPAddr()) {
		return errors.New("not contained in netrestrict list")
	}
	if node.UDP() <= 1024 {
		return errLowPort
	}
	return nil
}

// regtopic sends REGTOPIC to node n and waits for responses.
// regtopic sends REGTOPIC and waits for responses. The call returns early
// with errClosed if quit is closed before all responses arrive.
func (t *UDPv5) regtopic(quit <-chan struct{}, n *enode.Node, topic topicindex.TopicID, ticket []byte, buckets []uint, opid uint64) topicRegResult {
	req := &v5wire.Regtopic{
		Topic:   topic,
		Ticket:  ticket,
		ENR:     t.Self().Record(),
		Buckets: buckets,
		OpID:    opid,
	}
	c := t.callToNode(n, 0, req) // responseType=0 accepts any response type
	defer t.callDone(c)

	var (
		nodes     []*enode.Node
		seen      = make(map[enode.ID]struct{})
		confirmed bool
		result    topicRegResult
		received  int
		packets   int // all packets delivered, of any type
		total     = -1
	)
	for result.err == nil && (!confirmed || (total >= 0 && received < total)) {
		if packets >= regtopicNodesLimit {
			if !confirmed {
				result.err = errTooManyResponses
			}
			break
		}
		select {
		case <-quit:
			result.err = errClosed
			return result
		case responseMsg := <-c.ch:
			packets++
			switch resp := responseMsg.(type) {
			case *v5wire.Regconfirmation:
				if total == -1 {
					total = min(int(resp.RespCount), regtopicNodesLimit)
				}
				received++
				result.msg = resp
				confirmed = true
			case *v5wire.Nodes:
				if total == -1 {
					total = min(int(resp.RespCount), regtopicNodesLimit)
				}
				received++
				for _, record := range resp.Nodes {
					if len(nodes) >= regtopicNodesLimit {
						break
					}
					node, err := t.verifyResponseNode(c, record, nil, seen)
					if err != nil {
						t.log.Debug("Invalid record in "+resp.Name(), "id", c.node.ID(), "err", err)
						continue
					}
					nodes = append(nodes, node)
				}
			}
		case err := <-c.err:
			if err == errTimeout && confirmed {
				// Only NODES packets are missing, the confirmation still holds.
				result.nodes = nodes
				return result
			}
			result.err = err
		}
	}
	result.nodes = nodes
	return result
}

// topicQuery sends TOPICQUERY and waits for responses. The call returns early
// with errClosed if quit is closed before all responses arrive.
func (t *UDPv5) topicQuery(quit <-chan struct{}, n *enode.Node, topic topicindex.TopicID, buckets []uint, opid uint64) topicQueryResult {
	req := &v5wire.TopicQuery{Topic: topic, Buckets: buckets, OpID: opid}
	c := t.callToNode(n, 0, req) // responseType=0 accepts any response type
	defer t.callDone(c)

	var (
		auxNodes   []*enode.Node
		topicNodes []*enode.Node
		auxSeen    = make(map[enode.ID]struct{})
		topicSeen  = make(map[enode.ID]struct{})
		result     topicQueryResult
		received   int
		packets    int // all packets delivered, of any type
		total      = -1
	)
	// The reply is complete only if the whole announced total arrives. Reaching
	// topicQueryRespLimit first ends it early with errTooManyResponses.
	for result.err == nil && (total < 0 || received < total) {
		if packets >= topicQueryRespLimit {
			result.err = errTooManyResponses
			break
		}
		select {
		case <-quit:
			result.err = errClosed
			return result
		case responseMsg := <-c.ch:
			packets++
			switch resp := responseMsg.(type) {
			case *v5wire.Nodes:
				if total == -1 {
					total = int(resp.RespCount)
				}
				received++
				for _, record := range resp.Nodes {
					if len(auxNodes) >= auxENRLimit {
						break
					}
					node, err := t.verifyResponseNode(c, record, nil, auxSeen)
					if err != nil {
						t.log.Debug("Invalid record in "+resp.Name(), "id", c.node.ID(), "err", err)
						continue
					}
					auxNodes = append(auxNodes, node)
				}
			case *v5wire.TopicNodes:
				if total == -1 {
					total = int(resp.RespCount)
				}
				received++
				for _, record := range resp.Nodes {
					if len(topicNodes) >= topicNodesResultLimit {
						break
					}
					node, err := t.verifyResponseNode(c, record, nil, topicSeen)
					if err != nil {
						t.log.Debug("Invalid record in "+resp.Name(), "id", c.node.ID(), "err", err)
						continue
					}
					topicNodes = append(topicNodes, node)
				}
			}
		case err := <-c.err:
			result.err = err
		}
	}
	result.topicNodes = topicNodes
	result.auxNodes = auxNodes
	return result
}

// callToNode sends the given call and sets up a handler for response packets (of message
// type responseType). Responses are dispatched to the call's response channel.
func (t *UDPv5) callToNode(n *enode.Node, responseType byte, req v5wire.Packet) *callV5 {
	addr, _ := n.UDPEndpoint()
	c := &callV5{id: n.ID(), addr: addr, node: n}
	t.initCall(c, responseType, req)
	return c
}

// callToID is like callToNode, but for cases where the node record is not available.
func (t *UDPv5) callToID(id enode.ID, addr netip.AddrPort, responseType byte, req v5wire.Packet) *callV5 {
	c := &callV5{id: id, addr: addr}
	t.initCall(c, responseType, req)
	return c
}

func (t *UDPv5) initCall(c *callV5, responseType byte, packet v5wire.Packet) {
	c.packet = packet
	c.responseType = responseType
	c.reqid = make([]byte, 8)
	c.ch = make(chan v5wire.Packet, 1)
	c.err = make(chan error, 1)
	// Assign request ID.
	crand.Read(c.reqid)
	packet.SetRequestID(c.reqid)
	// Send call to dispatch.
	select {
	case t.callCh <- c:
	case <-t.closeCtx.Done():
		c.err <- errClosed
	}
}

// callDone tells dispatch that the active call is done.
func (t *UDPv5) callDone(c *callV5) {
	// This needs a loop because further responses may be incoming until the
	// send to callDoneCh has completed. Such responses need to be discarded
	// in order to avoid blocking the dispatch loop.
	for {
		select {
		case <-c.ch:
			// late response, discard.
		case <-c.err:
			// late error, discard.
		case t.callDoneCh <- c:
			return
		case <-t.closeCtx.Done():
			return
		}
	}
}

// dispatch runs in its own goroutine, handles incoming packets and deals with calls.
//
// For any destination node there is at most one 'active call', stored in the t.activeCall*
// maps. A call is made active when it is sent. The active call can be answered by a
// matching response, in which case c.ch receives the response; or by timing out, in which case
// c.err receives the error. When the function that created the call signals the active
// call is done through callDone, the next call from the call queue is started.
//
// Calls may also be answered by a WHOAREYOU packet referencing the call packet's authTag.
// When that happens the call is simply re-sent to complete the handshake. We allow one
// handshake attempt per call.
func (t *UDPv5) dispatch() {
	defer t.wg.Done()

	var topicExp = mclock.NewAlarm(t.clock)

	// Arm first read.
	t.readNextCh <- struct{}{}

	for {
		nextExp := t.topicTable.NextExpiryTime()
		if nextExp != topicindex.Never {
			topicExp.Schedule(nextExp)
		}

		select {
		case <-topicExp.C():
			t.topicTable.Expire()

		case fn := <-t.onDispatchCh:
			fn()

		case c := <-t.callCh:
			t.callQueue[c.id] = append(t.callQueue[c.id], c)
			t.sendNextCall(c.id)

		case ct := <-t.respTimeoutCh:
			active := t.activeCallByNode[ct.c.id]
			if ct.c == active && ct.timer == active.timeout {
				ct.c.err <- errTimeout
			}

		case c := <-t.callDoneCh:
			// A call reported done must be in exactly one of two states: the
			// active call for its node, or still parked in callQueue.
			// remove call or panic if not found.
			isActive := t.activeCallByNode[c.id] == c
			qi := slices.Index(t.callQueue[c.id], c)
			inQueue := qi >= 0
			if isActive == inQueue {
				panic(fmt.Sprintf("BUG: callDone: call must be either active or queued (active=%v queued=%v)", isActive, inQueue))
			}
			if inQueue {
				// Queued call cancelled before being sent: drop just this call.
				t.callQueue[c.id] = slices.Delete(t.callQueue[c.id], qi, qi+1)
				if len(t.callQueue[c.id]) == 0 {
					delete(t.callQueue, c.id)
				}
			} else {
				// Active call finished: tear it down and start the next queued call.
				c.timeout.Stop()
				delete(t.activeCallByAuth, c.nonce)
				delete(t.activeCallByNode, c.id)
				t.sendNextCall(c.id)
			}

		case r := <-t.sendCh:
			t.send(r.destID, r.destAddr, r.msg, nil)

		case p := <-t.packetInCh:
			t.handlePacket(p.Data, p.Addr)
			// Arm next read.
			t.readNextCh <- struct{}{}

		case <-t.closeCtx.Done():
			close(t.readNextCh)
			for id, queue := range t.callQueue {
				for _, c := range queue {
					c.err <- errClosed
				}
				delete(t.callQueue, id)
			}
			for id, c := range t.activeCallByNode {
				c.err <- errClosed
				delete(t.activeCallByNode, id)
				delete(t.activeCallByAuth, c.nonce)
			}
			return
		}
	}
}

// startResponseTimeout sets the response timer for a call.
func (t *UDPv5) startResponseTimeout(c *callV5) {
	if c.timeout != nil {
		c.timeout.Stop()
	}
	var (
		timer mclock.Timer
		done  = make(chan struct{})
	)
	timer = t.clock.AfterFunc(t.respTimeout, func() {
		<-done
		select {
		case t.respTimeoutCh <- &callTimeout{c, timer}:
		case <-t.closeCtx.Done():
		}
	})
	c.timeout = timer
	close(done)
}

// sendNextCall sends the next call in the call queue if there is no active call.
func (t *UDPv5) sendNextCall(id enode.ID) {
	queue := t.callQueue[id]
	if len(queue) == 0 || t.activeCallByNode[id] != nil {
		return
	}
	t.activeCallByNode[id] = queue[0]
	t.sendCall(t.activeCallByNode[id])
	if len(queue) == 1 {
		delete(t.callQueue, id)
	} else {
		copy(queue, queue[1:])
		t.callQueue[id] = queue[:len(queue)-1]
	}
}

// sendCall encodes and sends a request packet to the call's recipient node.
// This performs a handshake if needed.
func (t *UDPv5) sendCall(c *callV5) {
	// The call might have a nonce from a previous handshake attempt. Remove the entry for
	// the old nonce because we're about to generate a new nonce for this call.
	if c.nonce != (v5wire.Nonce{}) {
		delete(t.activeCallByAuth, c.nonce)
	}

	newNonce, _ := t.send(c.id, c.addr, c.packet, c.challenge)
	c.nonce = newNonce
	t.activeCallByAuth[newNonce] = c
	t.startResponseTimeout(c)
}

// sendResponse sends a response packet to the given node.
// This doesn't trigger a handshake even if no keys are available.
func (t *UDPv5) sendResponse(toID enode.ID, toAddr netip.AddrPort, packet v5wire.Packet) error {
	_, err := t.send(toID, toAddr, packet, nil)
	return err
}

func (t *UDPv5) sendFromAnotherThread(toID enode.ID, toAddr netip.AddrPort, packet v5wire.Packet) {
	select {
	case t.sendCh <- sendRequest{toID, toAddr, packet}:
	case <-t.closeCtx.Done():
	}
}

// send sends a packet to the given node.
func (t *UDPv5) send(toID enode.ID, toAddr netip.AddrPort, packet v5wire.Packet, c *v5wire.Whoareyou) (v5wire.Nonce, error) {
	addr := toAddr.String()
	t.logcontext = append(t.logcontext[:0], "id", toID, "addr", addr)
	t.logcontext = packet.AppendLogInfo(t.logcontext)

	enc, nonce, err := t.codec.Encode(toID, addr, packet, c)
	if err != nil {
		t.logcontext = append(t.logcontext, "err", err)
		t.log.Warn(">> "+packet.Name(), t.logcontext...)
		return nonce, err
	}

	_, err = t.conn.WriteToUDPAddrPort(enc, toAddr)
	t.log.Trace(">> "+packet.Name(), t.logcontext...)
	return nonce, err
}

// readLoop runs in its own goroutine and reads packets from the network.
func (t *UDPv5) readLoop() {
	defer t.wg.Done()

	buf := make([]byte, maxPacketSize)
	for range t.readNextCh {
		nbytes, from, err := t.conn.ReadFromUDPAddrPort(buf)
		if netutil.IsTemporaryError(err) {
			// Ignore temporary read errors.
			t.log.Debug("Temporary UDP read error", "err", err)
			continue
		} else if err != nil {
			// Shut down the loop for permanent errors.
			if !errors.Is(err, io.EOF) {
				t.log.Debug("UDP read error", "err", err)
			}
			return
		}
		t.dispatchReadPacket(from, buf[:nbytes])
	}
}

// dispatchReadPacket sends a packet into the dispatch loop.
func (t *UDPv5) dispatchReadPacket(from netip.AddrPort, content []byte) bool {
	// Unwrap IPv4-in-6 source address.
	if from.Addr().Is4In6() {
		from = netip.AddrPortFrom(netip.AddrFrom4(from.Addr().As4()), from.Port())
	}
	select {
	case t.packetInCh <- ReadPacket{content, from}:
		return true
	case <-t.closeCtx.Done():
		return false
	}
}

// handlePacket decodes and processes an incoming packet from the network.
func (t *UDPv5) handlePacket(rawpacket []byte, fromAddr netip.AddrPort) error {
	addr := fromAddr.String()
	fromID, fromNode, packet, err := t.codec.Decode(rawpacket, addr)
	if err != nil {
		if t.unhandled != nil && v5wire.IsInvalidHeader(err) {
			// The packet seems unrelated to discv5, send it to the next protocol.
			// t.log.Trace("Unhandled discv5 packet", "id", fromID, "addr", addr, "err", err)
			up := ReadPacket{Data: make([]byte, len(rawpacket)), Addr: fromAddr}
			copy(up.Data, rawpacket)
			t.unhandled <- up
			return nil
		}
		v5BadPacketMeter.Mark(1)
		t.log.Debug("Bad discv5 packet", "id", fromID, "addr", addr, "err", err)
		return err
	}
	markInbound(packet.Name())
	if fromNode != nil {
		// Handshake succeeded, add to table if the record's endpoint is acceptable.
		if err := t.checkNodeAddr(fromAddr.Addr(), fromNode); err != nil {
			t.log.Debug("Ignoring handshake record", "id", fromID, "addr", addr, "err", err)
		} else {
			t.tab.addInboundNode(fromNode)
		}
	}
	if packet.Kind() != v5wire.WhoareyouPacket {
		// WHOAREYOU logged separately to report errors.
		t.logcontext = append(t.logcontext[:0], "id", fromID, "addr", addr)
		t.logcontext = packet.AppendLogInfo(t.logcontext)
		t.log.Trace("<< "+packet.Name(), t.logcontext...)
	}
	t.handle(packet, fromID, fromAddr)
	return nil
}

// handleCallResponse dispatches a response packet to the call waiting for it.
func (t *UDPv5) handleCallResponse(fromID enode.ID, fromAddr netip.AddrPort, p v5wire.Packet) bool {
	ac := t.activeCallByNode[fromID]
	if ac == nil || !bytes.Equal(p.RequestID(), ac.reqid) {
		t.log.Debug(fmt.Sprintf("Unsolicited/late %s response", p.Name()), "id", fromID, "addr", fromAddr)
		return false
	}
	if fromAddr != ac.addr {
		t.log.Debug(fmt.Sprintf("%s from wrong endpoint", p.Name()), "id", fromID, "addr", fromAddr)
		return false
	}
	if ac.responseType != 0 && p.Kind() != ac.responseType {
		t.log.Debug(fmt.Sprintf("Wrong discv5 response type %s", p.Name()), "id", fromID, "addr", fromAddr)
		return false
	}
	t.startResponseTimeout(ac)
	ac.ch <- p
	return true
}

// evictTopicTableNode removes all ads advertised by id from the local topic
// table. It runs the removal on the dispatch goroutine, which owns the table.
func (t *UDPv5) evictTopicTableNode(id enode.ID) {
	select {
	case t.onDispatchCh <- func() { t.topicTable.RemoveNode(id) }:
	case <-t.closeCtx.Done():
	}
}

// trackTopicRequest feeds the outcome of a topic RPC (REGTOPIC/TOPICQUERY) into
// the routing table's consecutive failure counter, the same one FINDNODE uses to
// drop unresponsive nodes.
func (t *UDPv5) trackTopicRequest(n *enode.Node, success bool) {
	t.tab.trackRequest(n, success, nil)
}

// GetNode looks for a node record in table and database.
func (t *UDPv5) GetNode(id enode.ID) *enode.Node {
	if n := t.tab.getNode(id); n != nil {
		return n
	}
	if n := t.localNode.Database().Node(id); n != nil {
		return n
	}
	return nil
}

// Nodes returns the nodes in the routing table.
func (t *UDPv5) Nodes() [][]BucketNode {
	return t.tab.Nodes()
}

// handle processes incoming packets according to their message type.
func (t *UDPv5) handle(p v5wire.Packet, fromID enode.ID, fromAddr netip.AddrPort) {
	switch p := p.(type) {
	case *v5wire.Unknown:
		t.handleUnknown(p, fromID, fromAddr)
	case *v5wire.Whoareyou:
		t.handleWhoareyou(p, fromID, fromAddr)
	case *v5wire.Ping:
		t.handlePing(p, fromID, fromAddr)
	case *v5wire.Pong:
		if t.handleCallResponse(fromID, fromAddr, p) {
			toAddr := netip.AddrPortFrom(netutil.IPToAddr(p.ToIP), p.ToPort)
			t.localNode.UDPEndpointStatement(fromAddr, toAddr)
		}
	case *v5wire.Findnode:
		t.handleFindnode(p, fromID, fromAddr)
	case *v5wire.Nodes:
		t.handleCallResponse(fromID, fromAddr, p)
	case *v5wire.TalkRequest:
		t.talk.handleRequest(fromID, fromAddr, p)
	case *v5wire.TalkResponse:
		t.handleCallResponse(fromID, fromAddr, p)
	case *v5wire.Regtopic:
		t.handleRegtopic(fromID, fromAddr, p)
	case *v5wire.TopicQuery:
		t.handleTopicQuery(fromID, fromAddr, p)
	case *v5wire.Regconfirmation:
		t.handleCallResponse(fromID, fromAddr, p)
	case *v5wire.TopicNodes:
		t.handleCallResponse(fromID, fromAddr, p)
	}
}

// handleUnknown initiates a handshake by responding with WHOAREYOU.
func (t *UDPv5) handleUnknown(p *v5wire.Unknown, fromID enode.ID, fromAddr netip.AddrPort) {
	currentChallenge := t.codec.CurrentChallenge(fromID, fromAddr.String())
	if currentChallenge != nil {
		// This case happens when the sender issues multiple concurrent requests.
		// Since we only support one in-progress handshake at a time, we need to tell
		// them which handshake attempt they need to complete. We tell them to use the
		// existing handshake attempt since the response to that one might still be in
		// transit.
		t.log.Debug("Repeating discv5 handshake challenge", "id", fromID, "addr", fromAddr)
		t.sendResponse(fromID, fromAddr, currentChallenge)
		return
	}

	// Send a fresh challenge.
	challenge := &v5wire.Whoareyou{Nonce: p.Nonce}
	crand.Read(challenge.IDNonce[:])
	if n := t.GetNode(fromID); n != nil {
		challenge.Node = n
		challenge.RecordSeq = n.Seq()
	}
	t.sendResponse(fromID, fromAddr, challenge)
}

var (
	errChallengeNoCall  = errors.New("no matching call")
	errChallengeTwice   = errors.New("second handshake")
	errTooManyResponses = errors.New("too many responses")
)

// handleWhoareyou resends the active call as a handshake packet.
func (t *UDPv5) handleWhoareyou(p *v5wire.Whoareyou, fromID enode.ID, fromAddr netip.AddrPort) {
	c, err := t.matchWithCall(fromID, p.Nonce)
	if err != nil {
		t.log.Debug("Invalid "+p.Name(), "addr", fromAddr, "err", err)
		return
	}

	if c.node == nil {
		// Can't perform handshake because we don't have the ENR.
		t.log.Debug("Can't handle "+p.Name(), "addr", fromAddr, "err", "call has no ENR")
		c.err <- errors.New("remote wants handshake, but call has no ENR")
		return
	}
	// Resend the call that was answered by WHOAREYOU.
	t.log.Trace("<< "+p.Name(), "id", c.node.ID(), "addr", fromAddr)
	c.handshakeCount++
	c.challenge = p
	p.Node = c.node
	t.sendCall(c)
}

// matchWithCall checks whether a handshake attempt matches the active call.
func (t *UDPv5) matchWithCall(fromID enode.ID, nonce v5wire.Nonce) (*callV5, error) {
	c := t.activeCallByAuth[nonce]
	if c == nil {
		return nil, errChallengeNoCall
	}
	if c.handshakeCount > 0 {
		return nil, errChallengeTwice
	}
	return c, nil
}

// handlePing sends a PONG response.
func (t *UDPv5) handlePing(p *v5wire.Ping, fromID enode.ID, fromAddr netip.AddrPort) {
	var remoteIP net.IP
	// Handle IPv4 mapped IPv6 addresses in the event the local node is binded
	// to an ipv6 interface.
	if fromAddr.Addr().Is4() || fromAddr.Addr().Is4In6() {
		ip4 := fromAddr.Addr().As4()
		remoteIP = ip4[:]
	} else {
		remoteIP = fromAddr.Addr().AsSlice()
	}
	t.sendResponse(fromID, fromAddr, &v5wire.Pong{
		ReqID:  p.ReqID,
		ToIP:   remoteIP,
		ToPort: fromAddr.Port(),
		ENRSeq: t.localNode.Node().Seq(),
	})
}

// handleFindnode returns nodes to the requester.
func (t *UDPv5) handleFindnode(p *v5wire.Findnode, fromID enode.ID, fromAddr netip.AddrPort) {
	nodes := t.collectTableNodes(fromAddr.Addr(), p.Distances, findnodeResultLimit)
	for _, resp := range packNodes(p.ReqID, nodes) {
		t.sendResponse(fromID, fromAddr, resp)
	}
}

// collectTableNodes creates a FINDNODE result set for the given distances.
func (t *UDPv5) collectTableNodes(rip netip.Addr, distances []uint, limit int) []*enode.Node {
	var bn []*enode.Node
	var nodes []*enode.Node
	var processed = make(map[uint]struct{})
	for _, dist := range distances {
		// Reject duplicate / invalid distances.
		_, seen := processed[dist]
		if seen || dist > 256 {
			continue
		}
		processed[dist] = struct{}{}

		checkLive := !t.tab.cfg.NoFindnodeLivenessCheck
		for _, n := range t.tab.appendBucketNodes(dist, bn[:0], checkLive) {
			// Apply some pre-checks to avoid sending invalid nodes.
			// Note liveness is checked by appendLiveNodes.
			if netutil.CheckRelayAddr(rip, n.IPAddr()) != nil {
				continue
			}
			nodes = append(nodes, n)
			if len(nodes) >= limit {
				return nodes
			}
		}
	}
	return nodes
}

// packNodes creates NODES response packets for the given node list.
func packNodes(reqid []byte, nodes []*enode.Node) []*v5wire.Nodes {
	if len(nodes) == 0 {
		return []*v5wire.Nodes{{ReqID: reqid, RespCount: 1}}
	}

	// This limit represents the available space for nodes in output packets. Maximum
	// packet size is 1280, and out of this ~80 bytes will be taken up by the packet
	// frame. So limiting to 1000 bytes here leaves 200 bytes for other fields of the
	// NODES message, which is a lot.
	const sizeLimit = 1000

	var resp []*v5wire.Nodes
	for len(nodes) > 0 {
		p := &v5wire.Nodes{ReqID: reqid}
		size := uint64(0)
		for len(nodes) > 0 {
			r := nodes[0].Record()
			if size += r.Size(); size > sizeLimit {
				break
			}
			p.Nodes = append(p.Nodes, r)
			nodes = nodes[1:]
		}
		resp = append(resp, p)
	}
	for _, msg := range resp {
		msg.RespCount = uint8(len(resp))
	}
	return resp
}

// packNodeRecords converts nodes to ENR records grouped into slices of at most
// nodesResponseItemLimit each.
func packNodeRecords(nodes []*enode.Node) [][]*enr.Record {
	const nodesResponseItemLimit = 3
	if len(nodes) == 0 {
		return nil
	}
	var result [][]*enr.Record
	for i := 0; i < len(nodes); i += nodesResponseItemLimit {
		end := i + nodesResponseItemLimit
		if end > len(nodes) {
			end = len(nodes)
		}
		group := make([]*enr.Record, 0, end-i)
		for _, n := range nodes[i:end] {
			group = append(group, n.Record())
		}
		result = append(result, group)
	}
	return result
}

// checkRegtopicRecordIP validates a REGTOPIC record against the packet source:
// searchers dial the stored record, not the source.
func checkRegtopicRecordIP(n *enode.Node, src netip.Addr) error {
	src = src.Unmap()
	claimed, ok := recordIP(n, src.Is4())
	if !ok {
		return errors.New("no address for the source address family")
	}
	if claimed.Unmap() != src {
		return errors.New("address does not match packet source")
	}
	if other, ok := recordIP(n, !src.Is4()); ok && !addrIsRoutable(other) {
		return errors.New("unverifiable address is not publicly routable")
	}
	return nil
}

func recordIP(n *enode.Node, v4 bool) (netip.Addr, bool) {
	if v4 {
		var e enr.IPv4Addr
		if n.Load(&e) != nil {
			return netip.Addr{}, false
		}
		return netip.Addr(e), true
	}
	var e enr.IPv6Addr
	if n.Load(&e) != nil {
		return netip.Addr{}, false
	}
	return netip.Addr(e), true
}

func addrIsRoutable(addr netip.Addr) bool {
	return addr.IsValid() && !addr.Unmap().IsUnspecified() &&
		!netutil.AddrIsSpecialNetwork(addr) && !netutil.AddrIsLAN(addr)
}

// handleRegtopic serves REGTOPIC messages. Every request is answered: a request
// that cannot be registered gets a REGCONFIRMATION without ticket and with zero
// wait time. A ticket used early is echoed with the remaining wait. One used on
// time or late within the grace is credited, once: presented again, like an
// invalid or expired ticket or one issued to another node, it starts a new
// attempt.
func (t *UDPv5) handleRegtopic(fromID enode.ID, fromAddr netip.AddrPort, p *v5wire.Regtopic) {
	// One instant for the whole request: the ticket credit, the required wait
	// and the admission must not see the handler's processing time.
	now := t.clock.Now()
	reject := func() {
		t.sendResponse(fromID, fromAddr, &v5wire.Regconfirmation{ReqID: p.ReqID, RespCount: 1})
	}
	n, err := enode.New(t.validSchemes, p.ENR)
	if err != nil {
		t.log.Debug("Node record in REGTOPIC/v5 is invalid", "id", fromID, "addr", fromAddr, "err", err)
		reject()
		return
	}
	if n.ID() != fromID {
		t.log.Debug("Node record in REGTOPIC/v5 does not match id", "id", fromID, "addr", fromAddr)
		reject()
		return
	}
	if err := checkRegtopicRecordIP(n, fromAddr.Addr()); err != nil {
		t.log.Debug("Bad address in REGTOPIC/v5 record", "id", fromID, "addr", fromAddr, "err", err)
		reject()
		return
	}

	// Compute total wait time. A ticket that fails to unpack or was issued to
	// another node is ignored, and the request is treated as a new attempt.
	waitTime, firstIssued := time.Duration(0), now
	if len(p.Ticket) > 0 {
		ticket, err := t.ticketSealer.Unpack(p.Topic, p.Ticket)
		switch {
		case err != nil:
			t.log.Debug("Invalid ticket in REGTOPIC/v5", "id", fromID, "addr", fromAddr, "err", err)
		case ticket.Node != fromID:
			t.log.Debug("Ticket in REGTOPIC/v5 was issued to another node", "id", fromID, "addr", fromAddr, "owner", ticket.Node)
		default:
			timing := ticket.TimingAt(now)
			if timing == topicindex.TicketEarly {
				t.requoteEarlyTicket(fromID, fromAddr, p, ticket, now)
				return
			}
			credited := timing != topicindex.TicketExpired && !t.usedTickets.Use(p.Ticket)
			switch {
			case timing == topicindex.TicketExpired:
				t.log.Debug("Expired ticket in REGTOPIC/v5", "id", fromID, "addr", fromAddr)
			case !credited:
				t.log.Debug("Replayed ticket in REGTOPIC/v5", "id", fromID, "addr", fromAddr)
			}
			if credited {
				waitTime, firstIssued = regtopicCredit(ticket, timing, now)
			}
		}
	}

	// Collect closest nodes to topic hash.
	auxNodes := t.collectTopicAuxNodes(p.Topic, p.Buckets, fromAddr.Addr())
	nodesResponses := packNodeRecords(auxNodes)
	responseCount := uint8(1 + len(nodesResponses))

	// Attempt to register.
	newTime := t.topicTable.RegisterAt(n, p.Topic, waitTime, now)

	// Build confirmation.
	confirmation := &v5wire.Regconfirmation{ReqID: p.ReqID, RespCount: responseCount}
	if newTime > 0 {
		confirmation.WaitTime = waitTimeToMs(newTime)
		confirmation.Ticket = t.ticketSealer.Pack(&topicindex.Ticket{
			Topic:          p.Topic,
			Node:           fromID,
			WaitTimeIssued: newTime,
			LastUsed:       now,
			FirstIssued:    firstIssued,
		})
	} else {
		confirmation.WaitTime = waitTimeToMs(t.topicTable.AdLifetime())
		totalWaitTimeMs := waitTimeToMs(waitTime)
		confirmation.CumulativeWaitTime = &totalWaitTimeMs
	}

	// Send responses.
	t.sendResponse(fromID, fromAddr, confirmation)
	for _, records := range nodesResponses {
		msg := &v5wire.Nodes{ReqID: p.ReqID, RespCount: responseCount, Nodes: records}
		t.sendResponse(fromID, fromAddr, msg)
	}
}

// requoteEarlyTicket answers a ticket used before its window with the remaining
// wait, so that an early retry can neither move the window nor learn the current
// wait time. The ticket is echoed, not re-sealed: the holder keeps one MAC for
// the window, which the used-ticket memory sees.
func (t *UDPv5) requoteEarlyTicket(fromID enode.ID, fromAddr netip.AddrPort, p *v5wire.Regtopic, ticket *topicindex.Ticket, now mclock.AbsTime) {
	t.sendResponse(fromID, fromAddr, &v5wire.Regconfirmation{
		ReqID:     p.ReqID,
		RespCount: 1,
		WaitTime:  waitTimeToMs(ticket.WindowStart().Sub(now)),
		Ticket:    p.Ticket,
	})
}

// regtopicCredit returns the waiting time credited to a ticket used at now and
// the FirstIssued time of a ticket issued in reply. A late ticket is credited
// with the wait it was scheduled to have, and FirstIssued is moved forward so
// that the time past its window is not credited on the next retry either. A
// ticket past the grace proves nothing and starts a new attempt.
func regtopicCredit(ticket *topicindex.Ticket, timing topicindex.TicketTiming, now mclock.AbsTime) (waited time.Duration, firstIssued mclock.AbsTime) {
	switch timing {
	case topicindex.TicketLate:
		waited = ticket.WindowStart().Sub(ticket.FirstIssued)
		return waited, now.Add(-waited)
	case topicindex.TicketExpired:
		return 0, now
	}
	return now.Sub(ticket.FirstIssued), ticket.FirstIssued
}

// handleTopicQuery serves TOPICQUERY messages.
func (t *UDPv5) handleTopicQuery(fromID enode.ID, fromAddr netip.AddrPort, p *v5wire.TopicQuery) {
	// Collect closest nodes to topic hash.
	auxNodes := t.collectTopicAuxNodes(p.Topic, p.Buckets, fromAddr.Addr())
	auxResponses := packNodeRecords(auxNodes)

	// Get matching nodes from the topic table.
	topicNodes := t.topicTable.RandomNodes(p.Topic, topicNodesResultLimit, func(n *enode.Node) bool {
		return netutil.CheckRelayAddr(fromAddr.Addr(), n.IPAddr()) == nil
	})
	topicResponses := packNodeRecords(topicNodes)

	responseCount := uint8(len(auxResponses) + len(topicResponses))

	// Send NODES responses (aux nodes).
	for _, records := range auxResponses {
		t.sendResponse(fromID, fromAddr, &v5wire.Nodes{
			ReqID:     p.ReqID,
			RespCount: responseCount,
			Nodes:     records,
		})
	}
	// Send TOPICNODES responses (topic results).
	for _, records := range topicResponses {
		t.sendResponse(fromID, fromAddr, &v5wire.TopicNodes{
			ReqID:     p.ReqID,
			RespCount: responseCount,
			Nodes:     records,
		})
	}
	// Ensure at least one response is sent.
	if len(auxResponses) == 0 && len(topicResponses) == 0 {
		t.sendResponse(fromID, fromAddr, &v5wire.TopicNodes{
			ReqID:     p.ReqID,
			RespCount: 1,
		})
	}
}

func (t *UDPv5) collectTopicAuxNodes(topic topicindex.TopicID, reqDist []uint, remoteIP netip.Addr) []*enode.Node {
	check := func(n *enode.Node) bool {
		return topicindex.SupportsTopicDiscovery(n) && netutil.CheckRelayAddr(remoteIP, n.IPAddr()) == nil
	}
	// One node is returned per distance, so cap the requested distances to keep
	// the response within regtopicNodesLimit.
	if len(reqDist) > regtopicNodesLimit {
		reqDist = reqDist[:regtopicNodesLimit]
	}
	return t.tab.collectOnePerDist(enode.ID(topic), reqDist, check)
}

func waitTimeToMs(d time.Duration) uint {
	return uint(math.Ceil(d.Seconds() * 1000))
}

// waitTimeFromMs converts a wire wait time, saturating instead of overflowing.
func waitTimeFromMs(ms uint) time.Duration {
	if uint64(ms) > math.MaxInt64/uint64(time.Millisecond) {
		return math.MaxInt64
	}
	return time.Duration(ms) * time.Millisecond
}
