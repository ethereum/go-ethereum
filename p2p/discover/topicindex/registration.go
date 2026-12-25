// Copyright 2022 The go-ethereum Authors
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

package topicindex

import (
	"container/heap"
	"fmt"
	"net"
	"time"

	"github.com/ethereum/go-ethereum/common/mclock"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/p2p/netutil"
)

const (
	// IP subnet limit.
	regBucketSubnet, regBucketIPLimit = 24, 1

	// regTableDepth is the number of buckets kept in the registration table.
	//
	// The table only keeps nodes at logdist(topic, n) > (256 - regTableDepth).
	// Should there be any nodes which are closer than this, they just go into the last
	// (closest) bucket.
	regTableDepth = 18
)

// Registration is the state associated with registering in a single topic.
type Registration struct {
	topic TopicID
	cfg   Config
	log   log.Logger

	// Note: registration buckets are ordered far -> close.
	buckets [regTableDepth]regBucket
	heap    regHeap
	failed  *RecentRegistrars // nodes whose registration failed within the last ad lifetime
	// registrars that quoted more than the attempt budget within the last ad lifetime
	overloaded *RecentRegistrars

	// rrBucket is the bucket of the last started attempt. Update scans from the
	// next one.
	rrBucket int
}

//go:generate go run golang.org/x/tools/cmd/stringer -type RegAttemptState

// RegAttemptState is the state of a registration attempt on a node.
type RegAttemptState int

type regBucket struct {
	dist  int
	att   map[enode.ID]*RegAttempt
	count [nRegStates]int

	ips netutil.DistinctNetSet
}

// updateIP moves the bucket's per-/24 IP accounting from old to new and reports
// whether new is acceptable. untracked ips (nil / LAN) are always accepted and not counted
func (b *regBucket) updateIP(oldIP, newIP net.IP) bool {
	oldTracked := oldIP != nil && !netutil.IsLAN(oldIP)
	newTracked := newIP != nil && !netutil.IsLAN(newIP)
	if oldTracked && newTracked && netutil.SameNet(regBucketSubnet, oldIP, newIP) {
		return true
	}
	if newTracked && !b.ips.Add(newIP) {
		return false
	}
	if oldTracked {
		b.ips.Remove(oldIP)
	}
	return true
}

const (
	Standby RegAttemptState = iota
	Waiting
	Registered
	nRegStates int = iota
)

// RegAttempt contains the state of the registration process against
// a single registrar node.
type RegAttempt struct {
	State RegAttemptState

	// NextTime is when the next action related to this attempt must occur.
	//
	// In state 'Waiting'
	//     it is the time of the next registration attempt.
	// In state 'Registered'
	//     it is the time when the ad expires.
	NextTime mclock.AbsTime

	// Node is the registrar node.
	Node *enode.Node

	// Ticket contains the ticket data returned by the last registration call.
	Ticket []byte

	// totalWaitTime is the time spent waiting so far.
	totalWaitTime time.Duration

	// reqCount tracks the number of registration requests sent.
	reqCount int

	// filledBuckets records the bucket indexes that this registrar has already contributed
	// an entry to. It enforces the 'one-per-source-per-bucket' rule across
	// multiple responses. Because it lives on the attempt, it is freed when the
	// registrar is evicted.
	filledBuckets map[int]struct{}

	index  int // index in regHeap
	bucket *regBucket
}

func NewRegistration(topic TopicID, cfg Config) *Registration {
	cfg = cfg.withDefaults()
	r := &Registration{
		topic:      topic,
		cfg:        cfg,
		log:        cfg.Log.New("topic", topic),
		failed:     NewRecentRegistrars(cfg),
		overloaded: NewRecentRegistrars(cfg),

		rrBucket: regTableDepth - 1,
	}
	dist := 256
	for i := range r.buckets {
		r.buckets[i] = regBucket{
			att:  make(map[enode.ID]*RegAttempt),
			dist: dist - i,
			ips:  netutil.DistinctNetSet{Subnet: regBucketSubnet, Limit: regBucketIPLimit},
		}
	}
	return r
}

// Topic returns the topic being registered for.
func (r *Registration) Topic() TopicID {
	return r.topic
}

// NodeCount returns the number of unique nodes across all buckets.
func (r *Registration) NodeCount() int {
	sum := 0
	for _, b := range r.buckets {
		for _, c := range b.count {
			sum += c
		}
	}
	return sum
}

// BucketsWithFreeSpace appends distances (to the topic) at which
// the table has space available.
func (r *Registration) BucketsWithFreeSpace(dists []uint) []uint {
	for _, b := range r.buckets {
		if b.count[Standby] < r.cfg.RegBucketStandbyLimit {
			dists = append(dists, uint(b.dist))
		}
	}
	return dists
}

// AddNodes notifies the registration process about found nodes.
//
// 'src' is the registrar that returned these nodes, or nil when they come from
// our own routing table (bootstrap / the node feed).
func (r *Registration) AddNodes(src *enode.Node, nodes []*enode.Node) {
	// When the nodes come from a remote registrar, find that registrar's attempt.
	var srcAtt *RegAttempt
	if src != nil {
		srcAtt = r.buckets[r.bucketIndex(src.ID())].att[src.ID()]
	}

	for _, n := range nodes {
		id := n.ID()
		if id == r.cfg.Self {
			continue
		}
		if r.failed.Has(id) || r.overloaded.Has(id) {
			continue
		}

		bi := r.bucketIndex(id)
		b := &r.buckets[bi]
		attempt, ok := b.att[id]
		if ok {
			// An in-flight attempt is left for its pending response, as in RemoveNode.
			if attempt.index == -2 {
				continue
			}
			// Already scheduled: update the record if newer.
			if attempt.Node.Seq() >= n.Seq() {
				continue
			}
			// Keep the bucket's IP tracker consistent if its ip changes. Drop the attempt if its going over bucket thresholds.
			if !b.updateIP(attempt.Node.IP(), n.IP()) {
				r.log.Debug("Dropping registration node", "id", id, "reason", "iplimit-on-record-update")
				r.removeAttempt(attempt, "iplimit-on-record-update")
				r.refillAttempts(b)
				continue
			}
			attempt.Node = n
			continue
		}

		// One-per-source-per-bucket rule: a registrar may contribute at most one
		// entry to a given bucket, within a single response and across responses.
		// This prevents a single registrar from dominating a bucket.
		if srcAtt != nil {
			if _, ok := srcAtt.filledBuckets[bi]; ok {
				r.log.Debug("Ignoring registration node", "id", n.ID(), "reason", "source-already-in-bucket")
				continue
			}
		}

		if b.count[Standby] >= r.cfg.RegBucketStandbyLimit {
			// There are enough replacements already.
			continue
		}

		if !b.updateIP(nil, n.IP()) {
			// IP doesn't fit in bucket limit.
			r.log.Debug("Ignoring registration node", "id", n.ID(), "reason", "iplimit")
			continue
		}

		// Create a new attempt.
		att := &RegAttempt{Node: n, bucket: b, index: -1, filledBuckets: make(map[int]struct{})}
		b.att[id] = att
		b.count[att.State]++
		// Record that the source has now filled this bucket, so a later
		// response from the same registrar can't add another entry here.
		if srcAtt != nil {
			srcAtt.filledBuckets[bi] = struct{}{}
		}
		r.refillAttempts(att.bucket)
	}
}

// RemoveNode drops registration attempts of a node evicted as dead
func (r *Registration) RemoveNode(id enode.ID) {
	b := &r.buckets[r.bucketIndex(id)]
	att, ok := b.att[id]
	if !ok {
		return
	}
	//An in-flight attempt (index == -2) is left for its pending response to remove.
	if att.index == -2 {
		return
	}
	r.removeAttempt(att, "evicted")
	r.refillAttempts(b)
}

func (r *Registration) setAttemptState(att *RegAttempt, state RegAttemptState) {
	att.bucket.count[att.State]--
	att.bucket.count[state]++
	r.log.Trace("Registration attempt state changed", "id", att.Node.ID(), "state", state, "prev", att.State)
	att.State = state
}

// refillAttempts promotes a registrar node from Standby to Waiting.
// This must be called after every potential attempt state change in the bucket.
func (r *Registration) refillAttempts(b *regBucket) {
	count := b.count[Waiting] + b.count[Registered]
	if count >= r.cfg.RegBucketSize {
		return
	}

	for _, att := range b.att {
		if att.State == Standby {
			r.setAttemptState(att, Waiting)
			att.NextTime = r.cfg.Clock.Now()
			heap.Push(&r.heap, att)
			return
		}
	}
}

// NextUpdateTime returns the next time Update should be called.
func (r *Registration) NextUpdateTime() mclock.AbsTime {
	if len(r.heap) > 0 {
		att := r.heap[0]
		switch att.State {
		case Standby:
			panic("standby attempt in Registration.heap")
		case Registered, Waiting:
			return att.NextTime
		}
	}
	return Never
}

// Update processes the attempt queue and returns the next due attempt in state
// 'Waiting'. Due attempts are served bucket by bucket, so that one bucket's
// backlog cannot delay another's retries. Within a bucket, attempts holding a
// ticket go first.
func (r *Registration) Update() *RegAttempt {
	now := r.cfg.Clock.Now()
	for len(r.heap) > 0 && r.heap[0].NextTime <= now && r.heap[0].State != Waiting {
		att := r.heap[0]
		switch att.State {
		case Standby:
			panic("standby attempt in Registration.heap")
		case Registered:
			r.removeAttempt(att, "expired")
			r.refillAttempts(att.bucket)
		}
	}
	var best [regTableDepth]*RegAttempt
	for _, att := range r.heap {
		if att.State != Waiting || att.NextTime > now {
			continue
		}
		bi := r.bucketIndex(att.Node.ID())
		if best[bi] == nil || betterAttempt(att, best[bi]) {
			best[bi] = att
		}
	}
	for i := 1; i <= regTableDepth; i++ {
		if att := best[(r.rrBucket+i)%regTableDepth]; att != nil {
			return att
		}
	}
	return nil
}

// betterAttempt reports whether a goes before b: ticket holders first, then the
// earlier NextTime.
func betterAttempt(a, b *RegAttempt) bool {
	if hasA, hasB := len(a.Ticket) > 0, len(b.Ticket) > 0; hasA != hasB {
		return hasA
	}
	return a.NextTime < b.NextTime
}

// StartRequest should be called when a registration request is sent for the attempt.
func (r *Registration) StartRequest(att *RegAttempt) {
	if att.index < 0 {
		panic(fmt.Errorf("bad attempt index %d in StartRequest", att.index))
	}
	if att.State != Waiting {
		panic(fmt.Errorf("StartRequest for attempt with state=%v", att.State))
	}
	heap.Remove(&r.heap, att.index)
	att.index = -2
	att.reqCount++
	r.rrBucket = r.bucketIndex(att.Node.ID())
}

func (r *Registration) validate(att *RegAttempt) {
	if att.index != -2 {
		id := att.Node.ID().Bytes()
		panic(fmt.Errorf("attempt (node %x state %s) has bad index %d", id[:8], att.State, att.index))
	}
}

// HandleTicketResponse should be called when a node responds to a registration
// request with a ticket and waiting time. A wait below the floor is raised to
// the floor; clamped reports whether that happened.
func (r *Registration) HandleTicketResponse(att *RegAttempt, ticket []byte, waitTime time.Duration) (clamped bool) {
	r.validate(att)

	// Registrars quote below the floor near an ad expiry or for an early ticket,
	// so such a quote is honoured but never retried sooner than the floor.
	if waitTime < topicTableWaitTimeFloor {
		waitTime = topicTableWaitTimeFloor
		clamped = true
	}

	// Drop the attempt when a single quote already exceeds the registrant's total allowed waiting time for the registration.
	if waitTime > r.cfg.RegAttemptTimeout {
		r.overloaded.Add(att.Node.ID())
		r.removeAttempt(att, "wtime-above-budget")
		r.refillAttempts(att.bucket)
		return clamped
	}

	att.totalWaitTime += waitTime

	// Drop the attempt when cumulative waiting exceeds RegAttemptTimeout.
	if att.totalWaitTime > r.cfg.RegAttemptTimeout {
		r.overloaded.Add(att.Node.ID())
		r.removeAttempt(att, "wtime-too-high")
		r.refillAttempts(att.bucket)
		return clamped
	}

	att.Ticket = ticket
	att.NextTime = r.cfg.Clock.Now().Add(waitTime)
	heap.Push(&r.heap, att)
	return clamped
}

// HandleRegistered should be called when a node confirms topic registration.
func (r *Registration) HandleRegistered(att *RegAttempt, ttl time.Duration) {
	r.validate(att)

	// Prevent registrar from announcing an out-of-bounds ad lifetime.
	if ttl > r.cfg.AdLifetime {
		ttl = r.cfg.AdLifetime
	}

	r.log.Trace("Topic registration successful", "id", att.Node.ID(), "adlifetime", ttl)
	r.setAttemptState(att, Registered)
	att.NextTime = r.cfg.Clock.Now().Add(ttl)
	heap.Push(&r.heap, att)
	r.refillAttempts(att.bucket)
}

// HandleErrorResponse should be called when a registration attempt fails. The
// node is kept out of the table for an ad lifetime.
func (r *Registration) HandleErrorResponse(att *RegAttempt, err error) {
	r.validate(att)

	r.log.Debug("Topic registration failed", "id", att.Node.ID(), "err", err)
	r.failed.Add(att.Node.ID())
	r.removeAttempt(att, "error")
	r.refillAttempts(att.bucket)
}

func (r *Registration) removeAttempt(att *RegAttempt, reason string) {
	nid := att.Node.ID()
	if att.bucket.att[nid] != att {
		panic("trying to delete non-existent attempt")
	}
	r.log.Trace("Removing registration attempt", "id", att.Node.ID(), "state", att.State, "reason", reason)
	if att.index >= 0 {
		heap.Remove(&r.heap, att.index)
	}
	delete(att.bucket.att, nid)
	att.bucket.count[att.State]--
	// Remove the node's IP from the bucket's IP limit tracker.
	ip := att.Node.IP()
	if ip != nil {
		att.bucket.ips.Remove(ip)
	}
}

func (r *Registration) bucketIndex(id enode.ID) int {
	dist := 256 - enode.LogDist(enode.ID(r.topic), id)
	if dist > len(r.buckets)-1 {
		dist = len(r.buckets) - 1
	}
	return dist
}

// regHeap is a priority queue of registration attempts. This should not be accessed
// directly. Use heap.Push and heap.Pop to add and remove items.
type regHeap []*RegAttempt

func (rh regHeap) Len() int {
	return len(rh)
}

func (rh regHeap) Less(i, j int) bool {
	return rh[i].NextTime < rh[j].NextTime
}

func (rh regHeap) Swap(i, j int) {
	rh[i], rh[j] = rh[j], rh[i]
	rh[i].index = i
	rh[j].index = j
}

func (rh *regHeap) Push(x interface{}) {
	n := len(*rh)
	item := x.(*RegAttempt)
	item.index = n
	*rh = append(*rh, item)
}

func (rh *regHeap) Pop() interface{} {
	old := *rh
	n := len(old)
	item := old[n-1]

	old[n-1] = nil  // avoid memory leak
	item.index = -1 // for safety
	*rh = old[0 : n-1]

	return item
}
