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
	"errors"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/mclock"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/p2p/enr"
)

// TestSearchBucketDistanceClamp verifies that nodes closer to the topic than
// the table depth are clamped into the last (closest) bucket instead of being
// dropped.
func TestSearchBucketDistanceClamp(t *testing.T) {
	config := testConfig(t)
	s := NewSearch(topic1, config)

	var (
		close5  = nodesAtDistanceFrom(enode.ID(topic1), 5, 1, 20)
		close20 = nodesAtDistanceFrom(enode.ID(topic1), 20, 1, 30)
	)
	s.AddNodes(nil, close5)
	s.AddNodes(nil, close20)

	last := len(s.buckets) - 1
	if !sbContainsAll(s.buckets[last], close5) {
		t.Fatalf("close5 nodes missing in bucket[%d]", last)
	}
	if !sbContainsAll(s.buckets[last], close20) {
		t.Fatalf("close20 nodes missing in bucket[%d]", last)
	}
}

func sbContainsAll(b searchBucket, nodes []*enode.Node) bool {
	for _, n := range nodes {
		if !b.contains(n.ID()) {
			return false
		}
	}
	return true
}

// TestSearchIsDone walks IsDone through the search lifecycle: done on a
// fresh empty search (the caller should roll over to a new search rather
// than spin), not done while unasked nodes remain, not done while buffered
// results await consumption, and done again once both are exhausted.
func TestSearchIsDone(t *testing.T) {
	config := testConfig(t)
	s := NewSearch(topic1, config)

	// A freshly created Search with no candidates is immediately done.
	if !s.IsDone() {
		t.Fatal("IsDone should return true on an empty Search (no unasked nodes, no buffered results)")
	}

	// Unasked nodes keep the search running.
	s.AddNodes(nil, nodesAtDistanceFrom(enode.ID(topic1), 255, 2, 1))
	if s.IsDone() {
		t.Fatal("IsDone should return false while unasked nodes remain")
	}

	// Ask every node. The responses carry results, which keep the search
	// alive even though no unasked node is left.
	results := nodesAtDistanceFrom(enode.ID(topic1), 200, 2, 100)
	for n := s.QueryTarget(); n != nil; n = s.QueryTarget() {
		s.AddQueryResults(n, results)
	}
	if s.IsDone() {
		t.Fatal("IsDone should return false while results are buffered")
	}

	// Consuming the buffered results finishes the search.
	for s.PeekResult() != nil {
		s.PopResult()
	}
	if !s.IsDone() {
		t.Fatal("IsDone should return true once all nodes are asked and all results consumed")
	}
}

// TestSearchQueryTarget checks that QueryTarget picks from the populated
// bucket nearest the active one, asks every node once, and returns nil once
// every node has been asked.
func TestSearchQueryTarget(t *testing.T) {
	config := testConfig(t)
	s := NewSearch(topic1, config)

	// An empty table has no target.
	if n := s.QueryTarget(); n != nil {
		t.Fatalf("QueryTarget on empty table returned %v, want nil", n.ID())
	}

	// Populate buckets 3 (logdist 253) and 7 (logdist 249) with two nodes
	// each. The active bucket 0 is empty, so the first pick comes from the
	// nearest populated bucket, 3.
	s.AddNodes(nil, nodesAtDistanceFrom(enode.ID(topic1), 253, 2, 1))
	s.AddNodes(nil, nodesAtDistanceFrom(enode.ID(topic1), 249, 2, 10))
	if n := s.QueryTarget(); n == nil || s.bucketIndex(n.ID()) != 3 {
		t.Fatalf("first pick %v, want a bucket[3] node", n)
	}

	// Drain the table, responding to every query. Every node must be picked
	// exactly once, and QueryTarget must return nil only at exhaustion.
	asked := make(map[enode.ID]bool)
	for {
		n := s.QueryTarget()
		if n == nil {
			break
		}
		if asked[n.ID()] {
			t.Fatalf("node %v picked twice", n.ID())
		}
		asked[n.ID()] = true
		s.AddQueryResults(n, nil)
	}
	if len(asked) != 4 {
		t.Fatalf("%d nodes asked at exhaustion, want all 4", len(asked))
	}
	if !s.IsDone() {
		t.Fatal("IsDone should report true once every node has been asked")
	}
}

// TestSearchAddNodesOnePerBucketRule verifies that within a single AddNodes
// call from a non-nil src, at most one node is admitted to any given search
// bucket.
func TestSearchAddNodesOnePerBucketRule(t *testing.T) {
	config := testConfig(t)
	s := NewSearch(topic1, config)

	src := enode.SignNull(new(enr.Record), enode.ID{})
	// Two nodes from the same source at the same distance from the topic
	// hash to the same search bucket. With the rule enforced, only one is
	// kept.
	sameBucket := nodesAtDistanceFrom(enode.ID(topic1), 250, 2, 1)
	s.AddNodes(src, sameBucket)

	bi := s.bucketIndex(sameBucket[0].ID())
	if got := s.buckets[bi].count(); got != 1 {
		t.Fatalf("expected 1 node in bucket[%d] under one-per-bucket-rule, got %d", bi, got)
	}
}

// TestSearchBucketIPLimit checks that a bucket admits at most
// searchBucketIPLimit nodes from one /24.
func TestSearchBucketIPLimit(t *testing.T) {
	s := NewSearch(topic1, testConfig(t))
	var same []*enode.Node
	for i := 0; i <= searchBucketIPLimit; i++ {
		same = append(same, nodeAtDistance(enode.ID(topic1), 256, net.IP{1, 0, 2, byte(i + 1)}))
	}
	s.AddNodes(nil, same)
	if got := s.buckets[0].count(); got != searchBucketIPLimit {
		t.Fatalf("bucket[0] holds %d nodes from one /24, want %d", got, searchBucketIPLimit)
	}
	other := nodeAtDistance(enode.ID(topic1), 256, intIP(9))
	s.AddNodes(nil, []*enode.Node{other})
	if !s.buckets[0].contains(other.ID()) {
		t.Fatal("a node from another subnet was refused")
	}
}

// TestSearchBucketIPLimitMapped checks that IPv4-mapped addresses are grouped
// by the /24 of the IPv4 address they contain.
func TestSearchBucketIPLimitMapped(t *testing.T) {
	s := NewSearch(topic1, testConfig(t))
	var distinct []*enode.Node
	for i := 0; i <= searchBucketIPLimit; i++ {
		distinct = append(distinct, nodeWithIP6At(enode.ID(topic1), 256, intIP(i+1)))
	}
	s.AddNodes(nil, distinct)
	if got := s.buckets[0].count(); got != len(distinct) {
		t.Fatalf("bucket[0] holds %d mapped nodes from distinct /24s, want %d", got, len(distinct))
	}

	s = NewSearch(topic1, testConfig(t))
	var same []*enode.Node
	for i := 0; i < searchBucketIPLimit; i++ {
		same = append(same, nodeAtDistance(enode.ID(topic1), 256, net.IP{1, 0, 2, byte(i + 1)}))
	}
	same = append(same, nodeWithIP6At(enode.ID(topic1), 256, net.IP{1, 0, 2, 99}))
	s.AddNodes(nil, same)
	if got := s.buckets[0].count(); got != searchBucketIPLimit {
		t.Fatalf("bucket[0] holds %d nodes from one /24, want %d", got, searchBucketIPLimit)
	}
}

func nodeWithIP6At(base enode.ID, ld int, ip net.IP) *enode.Node {
	var r enr.Record
	r.Set(enr.IPv6(ip))
	return enode.SignNull(&r, randomID(base, ld))
}

// TestSearchOnePerBucketAfterIPLimit checks that a node refused by the IP
// limit does not use up its bucket's one-per-bucket slot for the reply.
func TestSearchOnePerBucketAfterIPLimit(t *testing.T) {
	s := NewSearch(topic1, testConfig(t))
	var full []*enode.Node
	for i := 0; i < searchBucketIPLimit; i++ {
		full = append(full, nodeAtDistance(enode.ID(topic1), 256, net.IP{1, 0, 2, byte(i + 1)}))
	}
	s.AddNodes(nil, full)

	src := enode.SignNull(new(enr.Record), enode.ID{})
	a := nodeAtDistance(enode.ID(topic1), 256, net.IP{1, 0, 2, 100})
	b := nodeAtDistance(enode.ID(topic1), 256, intIP(9))
	s.AddNodes(src, []*enode.Node{a, b})
	if s.buckets[0].contains(a.ID()) {
		t.Fatal("node from a full /24 was added")
	}
	if !s.buckets[0].contains(b.ID()) {
		t.Fatal("node after an IP-limited one was refused by the one-per-bucket rule")
	}
}

// TestSearchHandleErrorResponse checks that a failed topic query drops the
// queried node from the table and frees its bucket slot and IP-limit entry.
func TestSearchHandleErrorResponse(t *testing.T) {
	config := testConfig(t)
	s := NewSearch(topic1, config)

	// Two nodes in bucket 0 (logdist 256) from one /24, one in bucket 5
	// (logdist 251).
	far := []*enode.Node{
		nodeAtDistance(enode.ID(topic1), 256, net.IP{1, 0, 2, 1}),
		nodeAtDistance(enode.ID(topic1), 256, net.IP{1, 0, 2, 2}),
	}
	mid := nodesAtDistanceFrom(enode.ID(topic1), 251, 1, 10)
	s.AddNodes(nil, far)
	s.AddNodes(nil, mid)

	// The query to far[0] fails: the node must leave the table entirely.
	s.HandleErrorResponse(far[0], errors.New("timeout"))
	if s.buckets[0].contains(far[0].ID()) {
		t.Fatal("failed node still present in its bucket")
	}
	if got := s.buckets[0].count(); got != 1 {
		t.Fatalf("bucket[0] count is %d after eviction, want 1", got)
	}

	// The IP-limit slot is freed: a replacement in the same /24 is accepted.
	replacement := nodeAtDistance(enode.ID(topic1), 256, far[0].IP())
	s.AddNodes(nil, []*enode.Node{replacement})
	if !s.buckets[0].contains(replacement.ID()) {
		t.Fatal("replacement with the failed node's IP was not admitted")
	}

	// The failure did not move the search: it keeps picking from the active
	// bucket 0 while that has candidates.
	if n := s.QueryTarget(); n == nil || !s.buckets[0].contains(n.ID()) {
		t.Fatalf("QueryTarget should keep picking from bucket[0], got %v", n)
	}

	// Failing all of bucket 0 empties it, so QueryTarget moves on to the
	// nearest populated bucket, 5.
	s.HandleErrorResponse(far[1], errors.New("timeout"))
	s.HandleErrorResponse(replacement, errors.New("timeout"))
	target := s.QueryTarget()
	if target == nil {
		t.Fatal("QueryTarget returned nil after bucket[0] failed out; want bucket[5] node")
	}
	if !s.buckets[5].contains(target.ID()) {
		t.Fatalf("QueryTarget returned %v, want the bucket[5] node", target.ID())
	}

	// When every node has failed, the search is done and rolls over.
	s.HandleErrorResponse(mid[0], errors.New("timeout"))
	if !s.IsDone() {
		t.Fatal("IsDone should report true once every node has failed out")
	}
}

// This checks (de)queueing of topic search results: results come out of the
// buffer in the order they were received.
func TestSearchResultsTracking(t *testing.T) {
	config := testConfig(t)
	s := NewSearch(topic1, config)

	var (
		src   = enode.SignNull(new(enr.Record), enode.ID{})
		nodes = nodesAtDistance(src.ID(), 256, 10)
	)
	s.AddQueryResults(src, nodes)

	for i, n := range nodes {
		result := s.PeekResult()
		if result.ID() != n.ID() {
			t.Fatalf("wrong result %d: got %v, want %v", i, result.ID(), n.ID())
		}
		s.PopResult()
	}
}

// TestSearchBucketsWithFreeSpace checks that a query asks to refill only the
// buckets within searchAuxRadius of the active one.
func TestSearchBucketsWithFreeSpace(t *testing.T) {
	s := adaptiveSearch(t)
	s.SetActiveBucket(3)
	if dists, want := s.BucketsWithFreeSpace(nil), []uint{254, 253, 252}; !slices.Equal(dists, want) {
		t.Fatalf("active bucket 3 lists %v, want %v", dists, want)
	}
	s.SetActiveBucket(0)
	if dists, want := s.BucketsWithFreeSpace(nil), []uint{256, 255}; !slices.Equal(dists, want) {
		t.Fatalf("active bucket 0 lists %v, want %v", dists, want)
	}
}

// IsDone never moves the active bucket, however often it is asked; a pass
// that ran dry starts the next one a bucket in, through NextPassBucket.
func TestSearchAdaptiveIsDoneOnce(t *testing.T) {
	config := testConfig(t)
	s := NewSearch(topic1, config)
	s.SetActiveBucket(3)
	for i := 0; i < 3; i++ {
		if !s.IsDone() {
			t.Fatal("empty search not done")
		}
		if got := s.ActiveBucket(); got != 3 {
			t.Fatalf("IsDone moved the active bucket to %d", got)
		}
	}
	if got := s.NextPassBucket(); got != 4 {
		t.Fatalf("next pass at %d, want 4: a pass that ran dry starts one bucket in", got)
	}
}

// The density sample of a reply is the number of ads it carried, not the
// number of results taken from it: a full reply moves the search farther out
// even when the registrar limit took only part of it.
func TestSearchAdaptiveReplySize(t *testing.T) {
	s := adaptiveSearch(t)
	s.SetActiveBucket(3)
	for i := 0; i < 2; i++ {
		n := s.QueryTarget()
		if n == nil || s.bucketIndex(n.ID()) != 3 {
			t.Fatalf("query %d did not go to bucket 3", i)
		}
		s.AddReply(n, nodesAtDistanceFrom(enode.ID(topic1), 100, 6, 300+10*i), TopicNodesLimit, TopicNodesLimit)
	}
	if got := s.ActiveBucket(); got != 2 {
		t.Fatalf("active bucket %d after two full replies, want 2", got)
	}
}

func adaptiveSearch(t *testing.T) *Search {
	config := testConfig(t)
	s := NewSearch(topic1, config)
	// Two candidates in every bucket the tests move through.
	for bi := 0; bi <= 12; bi++ {
		s.AddNodes(nil, nodesAtDistanceFrom(enode.ID(topic1), 256-bi, 2, 1+10*bi))
	}
	return s
}

// reply answers a query from bucket bi with n ads and returns the node asked.
func reply(t *testing.T, s *Search, bi int, n int) *enode.Node {
	t.Helper()
	target := s.QueryTarget()
	if target == nil {
		t.Fatalf("no target while bucket[%d] is expected", bi)
	}
	if got := s.bucketIndex(target.ID()); got != bi {
		t.Fatalf("query to bucket[%d], want bucket[%d]", got, bi)
	}
	s.AddQueryResults(target, nodesAtDistanceFrom(enode.ID(topic1), 100, n, 200))
	return target
}

// TestSearchAdaptiveAdvance checks that an adaptive search moves toward the
// topic by the number of density doublings needed to meet the floor: one ad
// per reply at floor 8 is three buckets, and empty replies are the maximum jump.
func TestSearchAdaptiveAdvance(t *testing.T) {
	s := adaptiveSearch(t)
	if s.ActiveBucket() != 0 {
		t.Fatalf("active bucket %d at start, want 0", s.ActiveBucket())
	}
	reply(t, s, 0, 1)
	if s.ActiveBucket() != 0 {
		t.Fatal("moved on a single sample")
	}
	reply(t, s, 0, 1)
	if s.ActiveBucket() != 3 {
		t.Fatalf("active bucket %d after two replies of 1 ad, want 3", s.ActiveBucket())
	}
	reply(t, s, 3, 0)
	reply(t, s, 3, 0)
	if s.ActiveBucket() != 3+searchMaxJump {
		t.Fatalf("active bucket %d after empty replies, want %d", s.ActiveBucket(), 3+searchMaxJump)
	}
}

// TestSearchAdaptiveRetreat checks that full replies move the search one
// bucket farther from the topic, that replies at the floor keep it in place,
// and that a single full reply among short ones does not move it back.
func TestSearchAdaptiveRetreat(t *testing.T) {
	s := adaptiveSearch(t)
	s.SetActiveBucket(6)
	reply(t, s, 6, TopicNodesLimit)
	reply(t, s, 6, TopicNodesLimit)
	if s.ActiveBucket() != 5 {
		t.Fatalf("active bucket %d after full replies, want 5", s.ActiveBucket())
	}
	reply(t, s, 5, 8)
	reply(t, s, 5, 9)
	if s.ActiveBucket() != 5 {
		t.Fatalf("active bucket %d after replies at the floor, want 5", s.ActiveBucket())
	}
	s.SetActiveBucket(8)
	reply(t, s, 8, TopicNodesLimit)
	reply(t, s, 8, 2)
	if s.ActiveBucket() != 8 {
		t.Fatalf("active bucket %d after one full and one short reply, want 8", s.ActiveBucket())
	}
}

// TestSearchAdaptiveLiar checks that one reply cannot steer the search on its
// own: a full reply among short ones delays the move by one sample but does
// not hold the search, and an empty reply among replies at the floor does
// not advance it.
func TestSearchAdaptiveLiar(t *testing.T) {
	s := adaptiveSearch(t)
	s.SetActiveBucket(4)
	s.AddNodes(nil, nodesAtDistanceFrom(enode.ID(topic1), 252, 2, 100))
	reply(t, s, 4, TopicNodesLimit)
	reply(t, s, 4, 1)
	if s.ActiveBucket() != 4 {
		t.Fatalf("active bucket %d after (full, 1), want 4", s.ActiveBucket())
	}
	reply(t, s, 4, 1)
	if s.ActiveBucket() != 7 {
		t.Fatalf("active bucket %d after (full, 1, 1), want 7", s.ActiveBucket())
	}

	s.SetActiveBucket(2)
	s.AddNodes(nil, nodesAtDistanceFrom(enode.ID(topic1), 254, 2, 100))
	for _, n := range []int{0, 8, 8, 8} {
		reply(t, s, 2, n)
		if s.ActiveBucket() != 2 {
			t.Fatalf("active bucket %d, want 2: one empty reply must not advance the search", s.ActiveBucket())
		}
	}
}

// TestSearchAdaptiveHelper checks that a search whose active bucket has no
// candidates asks the nearest populated bucket, farther side first, and
// requests aux nodes only around the active distance.
func TestSearchAdaptiveHelper(t *testing.T) {
	config := testConfig(t)
	s := NewSearch(topic1, config)
	s.AddNodes(nil, nodesAtDistanceFrom(enode.ID(topic1), 254, 1, 1)) // bucket 2
	s.AddNodes(nil, nodesAtDistanceFrom(enode.ID(topic1), 249, 1, 2)) // bucket 7
	s.SetActiveBucket(5)

	// Aux nodes are requested around the active bucket only.
	dists := s.BucketsWithFreeSpace(nil)
	if want := []uint{252, 251, 250}; !slices.Equal(dists, want) {
		t.Fatalf("aux distances %v, want %v", dists, want)
	}
	n := s.QueryTarget()
	if n == nil || s.bucketIndex(n.ID()) != 7 {
		t.Fatalf("helper query went to %v, want the nearest populated bucket (7)", n)
	}
	s.AddQueryResults(n, nil)
	n = s.QueryTarget()
	if n == nil || s.bucketIndex(n.ID()) != 2 {
		t.Fatalf("second helper query went to %v, want bucket 2", n)
	}
}

// TestSearchAdaptiveIsDone checks that an adaptive pass ends once the bucket
// the search settled in is exhausted, even though other buckets still hold
// unasked nodes, and not while results are buffered. No query goes out once
// the bucket is exhausted.
func TestSearchAdaptiveIsDone(t *testing.T) {
	s := adaptiveSearch(t)
	s.SetActiveBucket(3)
	if s.IsDone() {
		t.Fatal("done before the active bucket was asked")
	}
	reply(t, s, 3, 8)
	reply(t, s, 3, 8)
	if s.IsDone() {
		t.Fatal("done while results are buffered")
	}
	if n := s.QueryTarget(); n != nil {
		t.Fatalf("query to %v after the active bucket was exhausted; the pass would end with it in flight", n.ID())
	}
	for s.PeekResult() != nil {
		s.PopResult()
	}
	if !s.IsDone() {
		t.Fatal("not done with the active bucket exhausted and no results buffered")
	}
	if s.ActiveBucket() != 3 {
		t.Fatalf("active bucket %d, want 3 for the next pass", s.ActiveBucket())
	}

	// A bucket with a single candidate cannot decide on its own: the pass
	// goes on through the nearest populated bucket instead of ending.
	s = NewSearch(topic1, adaptiveSearch(t).cfg)
	s.AddNodes(nil, nodesAtDistanceFrom(enode.ID(s.topic), 251, 1, 1))  // bucket 5
	s.AddNodes(nil, nodesAtDistanceFrom(enode.ID(s.topic), 249, 2, 10)) // bucket 7
	s.SetActiveBucket(5)
	reply(t, s, 5, 0)
	if s.IsDone() {
		t.Fatal("done after one reply from a single-node bucket")
	}
	if n := s.QueryTarget(); n == nil || s.bucketIndex(n.ID()) != 7 {
		t.Fatalf("query went to %v, want the nearest populated bucket (7)", n)
	}
}

// TestSearchAdaptiveExplores checks that an adaptive search walks its bucket:
// an asked node leaves the table so its slot can take an aux node at that
// distance, and it is not re-admitted, in this pass or the next one sharing
// the asked filter.
func TestSearchAdaptiveExplores(t *testing.T) {
	config := testConfig(t)
	config.SearchBucketSize = 2
	s := NewSearch(topic1, config)
	nodes := nodesAtDistanceFrom(enode.ID(topic1), 256, 2, 1)
	s.AddNodes(nil, nodes)
	if dists := s.BucketsWithFreeSpace(nil); len(dists) > 0 && dists[0] == 256 {
		t.Fatal("full active bucket listed as having free space")
	}
	asked := reply(t, s, 0, 1)
	other := nodes[0]
	if asked.ID() == other.ID() {
		other = nodes[1]
	}
	if s.buckets[0].contains(asked.ID()) {
		t.Fatal("asked node still in the table")
	}
	if dists := s.BucketsWithFreeSpace(nil); len(dists) == 0 || dists[0] != 256 {
		t.Fatalf("aux distances %v, want the active distance first", dists)
	}
	s.AddNodes(other, []*enode.Node{asked})
	if s.buckets[0].contains(asked.ID()) {
		t.Fatal("asked node re-admitted within the pass")
	}
	fresh := nodesAtDistanceFrom(enode.ID(topic1), 256, 1, 50)
	s.AddNodes(other, fresh)
	if !s.buckets[0].contains(fresh[0].ID()) {
		t.Fatal("aux node not admitted into the freed slot")
	}

	next := NewSearch(topic1, config)
	next.SetAnswered(s.answered)
	next.AddNodes(nil, nodes)
	if next.buckets[0].contains(asked.ID()) {
		t.Fatal("asked node re-admitted by the next pass")
	}
	if !next.buckets[0].contains(other.ID()) {
		t.Fatal("unasked node not admitted by the next pass")
	}
}

// TestSearchAdaptiveWalkedDry checks that a search with nothing left to ask
// moves one bucket closer for its next pass, and stops at the closest one.
func TestSearchAdaptiveWalkedDry(t *testing.T) {
	config := testConfig(t)
	s := NewSearch(topic1, config)
	s.AddNodes(nil, nodesAtDistanceFrom(enode.ID(topic1), 256, 1, 1))
	reply(t, s, 0, 0)
	if !s.IsDone() {
		t.Fatal("not done with the only candidate asked")
	}
	if s.NextPassBucket() != 1 {
		t.Fatalf("next pass at %d after walking bucket 0 dry, want 1", s.NextPassBucket())
	}
	// Walking dry onto the closest bucket lands there: the next pass asks it.
	s.SetActiveBucket(len(s.buckets) - 2)
	if !s.IsDone() || s.NextPassBucket() != len(s.buckets)-1 {
		t.Fatalf("next pass at %d, want to land at the closest bucket", s.NextPassBucket())
	}
}

// TestSearchAdaptiveSpare checks that a pass with every known node already
// asked re-asks one of them, once, to fetch aux nodes, and walks on from any
// unasked node those bring.
func TestSearchAdaptiveSpare(t *testing.T) {
	config := testConfig(t)
	s := NewSearch(topic1, config)
	seeds := nodesAtDistanceFrom(enode.ID(topic1), 256, 2, 1)
	s.AddNodes(nil, seeds)
	reply(t, s, 0, 0)
	reply(t, s, 0, 0)

	next := NewSearch(topic1, config)
	next.SetAnswered(s.answered)
	next.AddNodes(nil, seeds)
	if next.IsDone() {
		t.Fatal("done with spare nodes still to ask")
	}
	helper := next.QueryTarget()
	if helper == nil {
		t.Fatal("no spare node offered")
	}
	if n := next.QueryTarget(); n != nil {
		t.Fatalf("second spare %v offered in the same pass", n.ID())
	}
	fresh := nodesAtDistanceFrom(enode.ID(topic1), 256, 1, 50)
	next.AddNodes(helper, fresh)
	next.AddQueryResults(helper, nil)
	if n := next.QueryTarget(); n == nil || n.ID() != fresh[0].ID() {
		t.Fatalf("walk did not resume from the aux node, got %v", n)
	}
}

// TestSearchResultNewerRecord checks that a node already returned in this
// pass is not returned again, with a newer record or an older one: a bumped
// record must not keep a node at the front of the results.
func TestSearchResultNewerRecord(t *testing.T) {
	s := NewSearch(topic1, testConfig(t))
	regs := nodesAtDistanceFrom(enode.ID(topic1), 256, 2, 1)
	regA, regB := regs[0], regs[1]
	id := enode.SignNull(new(enr.Record), enode.ID{7}).ID()
	old, updated := nodeWithSeq(id, intIP(1), 1), nodeWithSeq(id, intIP(1), 2)
	s.AddNodes(nil, regs)

	s.AddQueryResults(regA, []*enode.Node{old})
	s.PopResult()
	s.AddQueryResults(regB, []*enode.Node{updated})
	if s.PeekResult() != nil {
		t.Fatal("newer record of a returned node returned again in the same pass")
	}
	s.AddResults([]*enode.Node{old})
	if s.PeekResult() != nil {
		t.Fatal("older record returned again")
	}
}

// AddQueryResults adds a response whose ads are all taken as results.
func (s *Search) AddQueryResults(from *enode.Node, results []*enode.Node) {
	s.AddReply(from, results, len(results), len(results))
}

// TestSearchAdaptiveHelperKeepsBucket checks that replies from helpers outside
// the active neighbourhood do not move the search: a rare topic settled close
// to the hash is not dragged back out by empty replies from far seeds.
func TestSearchAdaptiveHelperKeepsBucket(t *testing.T) {
	s := NewSearch(topic1, testConfig(t))
	s.AddNodes(nil, nodesAtDistanceFrom(enode.ID(topic1), 255, 2, 1)) // bucket 1
	s.SetActiveBucket(8)
	reply(t, s, 1, 0)
	reply(t, s, 1, 0)
	if s.ActiveBucket() != 8 {
		t.Fatalf("active bucket %d after two helper replies, want 8", s.ActiveBucket())
	}
	s.AddNodes(nil, nodesAtDistanceFrom(enode.ID(topic1), 249, 2, 10)) // bucket 7
	reply(t, s, 7, 16)
	reply(t, s, 7, 16)
	if s.ActiveBucket() != 6 {
		t.Fatalf("active bucket %d after full replies from a neighbour, want 6", s.ActiveBucket())
	}
}

// TestSearchAdaptivePassBudget checks that a pass ends after searchPassQueries
// queries whatever their outcome, while every query refills the active bucket.
func TestSearchAdaptivePassBudget(t *testing.T) {
	outcomes := map[string]func(s *Search, n *enode.Node){
		"full":    func(s *Search, n *enode.Node) { s.AddReply(n, nil, TopicNodesLimit, TopicNodesLimit) },
		"partial": func(s *Search, n *enode.Node) { s.AddPartialReply(n, nil, 0, searchYieldFloor-1) },
		"failed":  func(s *Search, n *enode.Node) { s.HandleErrorResponse(n, errors.New("timeout")) },
	}
	for name, outcome := range outcomes {
		t.Run(name, func(t *testing.T) {
			s := NewSearch(topic1, testConfig(t))
			s.SetActiveBucket(3)
			// Distinct /24s, so the IP limit admits every node of the pool.
			fresh := func(i int) *enode.Node {
				ip := net.IP{byte(1 + i/256), byte(i % 256), 3, 4}
				return nodeAtDistance(enode.ID(topic1), s.buckets[s.ActiveBucket()].dist, ip)
			}
			s.AddNodes(nil, []*enode.Node{fresh(0), fresh(1)})
			for i := 0; i < searchPassQueries; i++ {
				n := s.QueryTarget()
				if n == nil {
					t.Fatalf("no target at query %d", i)
				}
				outcome(s, n)
				s.AddNodes(n, []*enode.Node{fresh(2 + i)})
			}
			if n := s.QueryTarget(); n != nil {
				t.Fatalf("query %v offered after the pass budget", n.ID())
			}
			if !s.IsDone() {
				t.Fatal("pass not done after its query budget")
			}
			if got := s.NextPassBucket(); got != s.ActiveBucket() {
				t.Fatalf("next pass at %d, want the active bucket %d", got, s.ActiveBucket())
			}
		})
	}
}

// TestSearchFailedExcluded checks that a node whose query failed is kept out
// of the table for an ad lifetime, in the same pass and in the passes that
// share the failed set, without stalling them.
func TestSearchFailedExcluded(t *testing.T) {
	clock := new(mclock.Simulated)
	config := testConfig(t)
	config.Clock = clock
	config.AdLifetime = time.Minute
	s := NewSearch(topic1, config)
	nodes := nodesAtDistanceFrom(enode.ID(topic1), 256, 1, 1)
	s.AddNodes(nil, nodes)
	n := s.QueryTarget()
	s.HandleErrorResponse(n, errors.New("timeout"))
	s.AddNodes(nil, nodes)
	if s.buckets[0].contains(n.ID()) || len(s.spare) != 0 {
		t.Fatal("failed node re-admitted in the same pass")
	}

	next := NewSearch(topic1, config)
	next.SetAnswered(s.answered)
	next.SetFailed(s.failed)
	next.AddNodes(nil, nodes)
	if next.buckets[0].contains(n.ID()) || next.spare[n.ID()] != nil {
		t.Fatal("failed node re-admitted by the next pass")
	}
	if q := next.QueryTarget(); q != nil {
		t.Fatalf("query target %v in a pass with only a failed node", q.ID())
	}
	if !next.IsDone() {
		t.Fatal("pass with only a failed node not done")
	}

	clock.Run(config.AdLifetime)
	last := NewSearch(topic1, config)
	last.SetAnswered(s.answered)
	last.SetFailed(s.failed)
	last.AddNodes(nil, nodes)
	if !last.buckets[0].contains(n.ID()) {
		t.Fatal("failed node not re-admitted after an ad lifetime")
	}
}

// TestSearchFailedSpare checks that a spare whose re-ask failed is not
// offered as a spare again.
func TestSearchFailedSpare(t *testing.T) {
	config := testConfig(t)
	s := NewSearch(topic1, config)
	seeds := nodesAtDistanceFrom(enode.ID(topic1), 256, 2, 1)
	s.AddNodes(nil, seeds)
	reply(t, s, 0, 0)
	reply(t, s, 0, 0)

	second := NewSearch(topic1, config)
	second.SetAnswered(s.answered)
	second.SetFailed(s.failed)
	second.AddNodes(nil, seeds)
	failed := second.QueryTarget()
	if failed == nil {
		t.Fatal("no spare node offered")
	}
	second.HandleErrorResponse(failed, errors.New("timeout"))

	third := NewSearch(topic1, config)
	third.SetAnswered(s.answered)
	third.SetFailed(s.failed)
	third.AddNodes(nil, seeds)
	if third.spare[failed.ID()] != nil {
		t.Fatal("failed spare offered again")
	}
	if n := third.QueryTarget(); n == nil || n.ID() == failed.ID() {
		t.Fatalf("spare %v picked, want the other seed", n)
	}
}

// TestSearchAdaptiveFarHelperPullsOut checks that a search that walked past
// the populated region comes back: full replies from a farther bucket pull it
// out to the bucket before them, and a farther bucket at the floor pulls it out
// to that bucket, while sparse replies from a farther bucket are ignored.
func TestSearchAdaptiveFarHelperPullsOut(t *testing.T) {
	far := func() *Search {
		s := NewSearch(topic1, testConfig(t))
		s.AddNodes(nil, nodesAtDistanceFrom(enode.ID(topic1), 247, 2, 1)) // bucket 9
		s.SetActiveBucket(12)
		return s
	}
	s := far()
	reply(t, s, 9, 2)
	reply(t, s, 9, 2)
	if s.ActiveBucket() != 12 {
		t.Fatalf("active bucket %d after sparse replies from a far helper, want 12", s.ActiveBucket())
	}
	s = far()
	reply(t, s, 9, 16)
	reply(t, s, 9, 16)
	if s.ActiveBucket() != 8 {
		t.Fatalf("active bucket %d after full replies from bucket 9, want 8", s.ActiveBucket())
	}
	s = far()
	reply(t, s, 9, 8)
	reply(t, s, 9, 9)
	if s.ActiveBucket() != 9 {
		t.Fatalf("active bucket %d after replies at the floor from bucket 9, want 9", s.ActiveBucket())
	}
}

// TestSearchAdaptiveAskedByID checks that an asked node with a newer record
// is still not asked again within the ad lifetime.
func TestSearchAdaptiveAskedByID(t *testing.T) {
	config := testConfig(t)
	s := NewSearch(topic1, config)
	n := nodesAtDistanceFrom(enode.ID(topic1), 256, 1, 1)[0]
	s.AddNodes(nil, []*enode.Node{n})
	s.AddQueryResults(s.QueryTarget(), nil)

	next := NewSearch(topic1, config)
	next.SetAnswered(s.answered)
	bumped := nodeWithSeq(n.ID(), n.IP(), n.Seq()+1)
	next.AddNodes(nil, []*enode.Node{bumped})
	if next.buckets[0].contains(n.ID()) {
		t.Fatal("asked node re-admitted with a newer record")
	}
}

// A reply cut short by an error is a lower bound: its ads count toward the
// ads the pass saw, and it is a density sample only when it reaches the
// floor on its own, so a lost packet neither pulls the search in nor hides
// a full reply.
func TestSearchAdaptivePartialReply(t *testing.T) {
	s := adaptiveSearch(t)
	s.SetActiveBucket(3)
	reply(t, s, 3, 0) // one empty sample: a second would jump the search in
	regs := nodesAtDistanceFrom(enode.ID(s.topic), s.buckets[3].dist, 2, 50)
	s.AddNodes(nil, regs)
	s.AddPartialReply(regs[0], nil, 0, 0)
	if s.ActiveBucket() != 3 {
		t.Fatalf("active bucket moved to %d on an empty partial reply", s.ActiveBucket())
	}
	// Enough ads before the cut make a sample: with the empty one they read
	// "at least the floor", and the bucket stays; a second full one moves out.
	s.AddPartialReply(regs[1], nil, TopicNodesLimit, TopicNodesLimit)
	if s.ActiveBucket() != 3 {
		t.Fatalf("active bucket %d after a full partial reply and an empty one, want 3", s.ActiveBucket())
	}
	if s.AdsSeen() != TopicNodesLimit {
		t.Fatalf("ads seen %d, want %d: a partial reply's ads count", s.AdsSeen(), TopicNodesLimit)
	}
	more := nodesAtDistanceFrom(enode.ID(s.topic), s.buckets[3].dist, 1, 60)
	s.AddNodes(nil, more)
	s.AddPartialReply(more[0], nil, TopicNodesLimit, TopicNodesLimit)
	if s.ActiveBucket() != 2 {
		t.Fatalf("active bucket %d after two full partial replies, want 2: full samples move the search out", s.ActiveBucket())
	}
}

// A density sample that moved the active bucket places the next pass: a pass
// that then runs dry must not undo the move by stepping in again.
func TestSearchAdaptiveMoveSurvivesPassEnd(t *testing.T) {
	s := adaptiveSearch(t)
	s.SetActiveBucket(5)
	reply(t, s, 5, TopicNodesLimit)
	reply(t, s, 5, TopicNodesLimit)
	if s.ActiveBucket() != 4 {
		t.Fatalf("active bucket %d after two full replies, want 4", s.ActiveBucket())
	}
	for s.PeekResult() != nil {
		s.PopResult()
	}
	// The rest of the pass fails without a sample and runs dry.
	for n := s.QueryTarget(); n != nil; n = s.QueryTarget() {
		s.HandleErrorResponse(n, errors.New("timeout"))
	}
	if !s.IsDone() {
		t.Fatal("pass not done with nothing left to ask")
	}
	if got := s.NextPassBucket(); got != 4 {
		t.Fatalf("next pass at %d, want 4: the move out must survive the pass end", got)
	}
}

// A node that answered in this pass is not re-asked as a spare when it comes
// back as an aux node.
func TestSearchAdaptiveNoReaskInPass(t *testing.T) {
	config := testConfig(t)
	s := NewSearch(topic1, config)
	seeds := nodesAtDistanceFrom(enode.ID(topic1), 256, 1, 1)
	s.AddNodes(nil, seeds)
	n := reply(t, s, 0, 0)
	s.AddNodes(n, []*enode.Node{n}) // its own record among the aux nodes
	if len(s.spare) != 0 {
		t.Fatal("a node that answered in this pass was queued as a spare")
	}
	if got := s.QueryTarget(); got != nil {
		t.Fatalf("node %v re-asked in the pass it answered", got.ID())
	}
}

// A pass with no ads that started at the closest bucket starts the next one
// at the far end, so a topic that gets its first advertisers later is found.
func TestSearchAdaptiveEmptyTopicRestartsWide(t *testing.T) {
	s := adaptiveSearch(t)
	last := len(s.buckets) - 1
	s.SetActiveBucket(last - 1)
	// Landing at the closest bucket is not enough: a pass has to be spent there.
	if got := s.NextPassBucket(); got != last {
		t.Fatalf("next pass at %d after landing at the closest bucket, want %d", got, last)
	}
	s.SetActiveBucket(last)
	s.AddNodes(nil, nodesAtDistanceFrom(enode.ID(s.topic), s.buckets[last].dist, 1, 70))
	reply(t, s, last, 0)
	if got := s.NextPassBucket(); got != 0 {
		t.Fatalf("next pass at %d after an empty reply at the closest bucket, want 0", got)
	}
	s.SetActiveBucket(3)
	if got := s.NextPassBucket(); got != 4 {
		t.Fatalf("next pass at %d after an empty pass at bucket 3, want 4", got)
	}
}

// A pass started at an empty closest bucket that saw no ads starts wide again:
// the closest bucket rarely holds a node to ask.
func TestSearchAdaptiveEmptyClosestRestartsWide(t *testing.T) {
	s := adaptiveSearch(t)
	s.SetActiveBucket(len(s.buckets) - 1)
	for n := s.QueryTarget(); n != nil; n = s.QueryTarget() {
		s.AddReply(n, nil, 0, 0)
	}
	if !s.IsDone() {
		t.Fatal("pass not done with every node asked")
	}
	if got := s.NextPassBucket(); got != 0 {
		t.Fatalf("next pass at %d after an empty pass at the closest bucket, want 0", got)
	}
}

// A sample that confirms the active bucket places it as much as one that
// moves it: the next pass starts there, not one bucket in.
func TestSearchAdaptiveConfirmedBucketHolds(t *testing.T) {
	s := adaptiveSearch(t)
	s.SetActiveBucket(5)
	reply(t, s, 5, searchYieldFloor)
	reply(t, s, 5, searchYieldFloor)
	for s.PeekResult() != nil {
		s.PopResult()
	}
	if s.ActiveBucket() != 5 {
		t.Fatalf("active bucket %d after two replies at the floor, want 5", s.ActiveBucket())
	}
	for n := s.QueryTarget(); n != nil; n = s.QueryTarget() {
		s.HandleErrorResponse(n, errors.New("timeout"))
	}
	if got := s.NextPassBucket(); got != 5 {
		t.Fatalf("next pass at %d, want 5: the samples placed the bucket", got)
	}
}

// The spare of a pass is the node asked longest ago, so the passes rotate
// through the asked nodes instead of re-asking the same one.
func TestSearchAdaptiveSpareRotation(t *testing.T) {
	clock := new(mclock.Simulated)
	config := testConfig(t)
	config.Clock = clock
	s := NewSearch(topic1, config)
	seeds := nodesAtDistanceFrom(enode.ID(topic1), 256, 3, 1)
	s.AddNodes(nil, seeds)
	for range seeds {
		reply(t, s, 0, 0)
		clock.Run(time.Second)
	}
	asked := map[enode.ID]int{}
	for pass := 0; pass < len(seeds); pass++ {
		next := NewSearch(topic1, config)
		next.SetAnswered(s.answered)
		next.AddNodes(nil, seeds)
		for n := next.QueryTarget(); n != nil; n = next.QueryTarget() {
			asked[n.ID()]++
			next.AddQueryResults(n, nil)
			clock.Run(time.Second)
		}
	}
	for _, n := range seeds {
		if asked[n.ID()] != 1 {
			t.Fatalf("node asked %d times over three passes, want once each", asked[n.ID()])
		}
	}
}

// A spare whose asked entry expired after it answered in this pass is not
// asked again in the pass, and neither is one asked from the table after
// its own entry expired.
func TestSearchAdaptiveSpareNoReaskAfterExpiry(t *testing.T) {
	clock := new(mclock.Simulated)
	config := testConfig(t)
	config.Clock = clock
	config.AdLifetime = time.Minute
	s := NewSearch(topic1, config)
	seeds := nodesAtDistanceFrom(enode.ID(topic1), 256, 2, 1)
	s.AddNodes(nil, seeds)
	reply(t, s, 0, 0)
	reply(t, s, 0, 0)

	next := NewSearch(topic1, config)
	next.SetAnswered(s.answered)
	next.SetActiveBucket(s.NextPassBucket())
	next.AddNodes(nil, seeds) // both are spares
	asked := map[enode.ID]int{}
	spare := next.QueryTarget()
	asked[spare.ID()]++
	next.AddQueryResults(spare, nil)
	clock.Run(2 * time.Minute) // every asked entry expires mid-pass
	next.AddNodes(nil, seeds)  // the table offers both again
	for n := next.QueryTarget(); n != nil; n = next.QueryTarget() {
		asked[n.ID()]++
		next.AddQueryResults(n, nil)
	}
	for _, n := range seeds {
		if asked[n.ID()] > 1 {
			t.Fatalf("node %v asked %d times in one pass", n.ID(), asked[n.ID()])
		}
	}
}

// A spare asked from the table in this pass leaves the spares, whether it
// answers or fails: the pass must not wait on a spare it will never ask.
func TestSearchAdaptiveSpareAskedFromTable(t *testing.T) {
	for name, settle := range map[string]func(*Search, *enode.Node){
		"reply": func(s *Search, n *enode.Node) { s.AddQueryResults(n, nil) },
		"error": func(s *Search, n *enode.Node) { s.HandleErrorResponse(n, errors.New("timeout")) },
	} {
		t.Run(name, func(t *testing.T) {
			clock := new(mclock.Simulated)
			config := testConfig(t)
			config.Clock = clock
			config.AdLifetime = time.Minute
			s := NewSearch(topic1, config)
			seeds := nodesAtDistanceFrom(enode.ID(topic1), 256, 2, 1)
			s.AddNodes(nil, seeds)
			reply(t, s, 0, 0)
			reply(t, s, 0, 0)

			next := NewSearch(topic1, config)
			next.SetAnswered(s.answered)
			next.SetActiveBucket(s.NextPassBucket())
			next.AddNodes(nil, seeds) // both are spares
			next.AddQueryResults(next.QueryTarget(), nil)
			clock.Run(2 * time.Minute)
			next.AddNodes(nil, seeds) // the other one is now a spare and in the table
			n := next.QueryTarget()
			if n == nil || !next.buckets[0].contains(n.ID()) || next.spare[n.ID()] == nil {
				t.Fatal("the remaining seed is not asked from the table while a spare")
			}
			settle(next, n)
			done := next.IsDone()
			target := next.QueryTarget()
			if !done && target == nil {
				t.Fatal("pass not done with nothing left to ask")
			}
			if target != nil {
				t.Fatalf("node %v asked again in the pass it was asked", target.ID())
			}
		})
	}
}

// A node that answered keeps its subnet counted against the bucket's IP
// limit for the pass: its slot is free, but not for a node from its own /24.
func TestSearchAdaptiveRepliedNodeKeepsSubnet(t *testing.T) {
	s := NewSearch(topic1, testConfig(t))
	var first []*enode.Node
	for i := 0; i < searchBucketIPLimit; i++ {
		first = append(first, nodeAtDistance(enode.ID(topic1), 256, net.IP{1, 0, 2, byte(i + 1)}))
	}
	s.AddNodes(nil, first)
	var n *enode.Node
	for range first {
		n = reply(t, s, 0, 0)
	}
	same := nodeWithSeq(nodesAtDistanceFrom(enode.ID(topic1), 256, 1, 2)[0].ID(), n.IP(), 1)
	s.AddNodes(n, []*enode.Node{same})
	if s.buckets[0].contains(same.ID()) {
		t.Fatal("a node from the replied node's subnet took its slot")
	}
	other := nodeWithSeq(nodesAtDistanceFrom(enode.ID(topic1), 256, 1, 3)[0].ID(), intIP(9), 1)
	s.AddNodes(n, []*enode.Node{other})
	if !s.buckets[0].contains(other.ID()) {
		t.Fatal("a node from another subnet was refused")
	}
}

// An active bucket whose nodes all failed gave no sample: the pass goes on
// through its neighbours, and the next pass stays on that bucket.
func TestSearchAdaptiveFailuresKeepBucket(t *testing.T) {
	s := adaptiveSearch(t)
	s.SetActiveBucket(3)
	for i := 0; i < 2; i++ {
		n := s.QueryTarget()
		if n == nil || s.bucketIndex(n.ID()) != 3 {
			t.Fatalf("query %d went to %v, want bucket 3", i, n)
		}
		s.HandleErrorResponse(n, errors.New("timeout"))
	}
	for n := s.QueryTarget(); n != nil; n = s.QueryTarget() {
		s.HandleErrorResponse(n, errors.New("timeout"))
	}
	if !s.IsDone() {
		t.Fatal("pass not done with every query failed")
	}
	if got := s.NextPassBucket(); got != 3 {
		t.Fatalf("next pass at %d, want 3: a bucket that was asked but gave no sample is kept", got)
	}
}

// subnetNodesAt creates one node per distance, all in 203.0.113.0/24 from
// host address start on.
func subnetNodesAt(start int, dists ...int) []*enode.Node {
	nodes := make([]*enode.Node, len(dists))
	for i, d := range dists {
		nodes[i] = nodeAtDistance(enode.ID(topic1), d, net.IP{203, 0, 113, byte(start + i)})
	}
	return nodes
}

func subnetTestConfig(t *testing.T) (Config, *mclock.Simulated) {
	clock := new(mclock.Simulated)
	config := testConfig(t)
	config.Clock = clock
	config.AdLifetime = time.Minute
	return config, clock
}

// Table nodes of a /24 that sit in far buckets and are never queried do not
// take the subnet's slots from a near node of the same /24.
func TestSearchSubnetLimitUnqueriedSeeds(t *testing.T) {
	config, clock := subnetTestConfig(t)
	answered, failed, subnetLimit := NewRecentRegistrars(config), NewRecentRegistrars(config), NewSubnetQueryLimit(config)
	seeds := subnetNodesAt(1, 256, 256, 255, 255, 254, 254, 253, 253, 252, 252)
	helper := nodeAtDistance(enode.ID(topic1), 243, intIP(9))
	const active = 14
	for pass := 0; clock.Now() <= mclock.AbsTime(2*config.AdLifetime); pass++ {
		s := NewSearch(topic1, config)
		s.SetActiveBucket(active)
		s.SetAnswered(answered)
		s.SetFailed(failed)
		s.SetSubnetLimit(subnetLimit)
		s.AddNodes(nil, seeds)
		near := subnetNodesAt(100+pass, 256-active)[0]
		s.AddNodes(helper, []*enode.Node{near})
		if n := s.QueryTarget(); n == nil || n.ID() != near.ID() {
			t.Fatalf("pass %d: near node of a seeded /24 not queried first, got %v", pass, n)
		}
		s.AddQueryResults(near, nil)
		clock.Run(config.AdLifetime / 3)
	}
}

// A node whose /24 reaches the limit while it waits in the table is dropped
// instead of queried, and frees its bucket slot and IP-limit entry.
func TestSearchSubnetLimitDropsHeldNode(t *testing.T) {
	config, _ := subnetTestConfig(t)
	config.SearchBucketSize = 1
	subnetLimit := NewSubnetQueryLimit(config)
	s := NewSearch(topic1, config)
	s.SetSubnetLimit(subnetLimit)
	held := subnetNodesAt(1, 253)[0]
	s.AddNodes(nil, []*enode.Node{held})
	b := s.bucket(held.ID())
	other := nodeAtDistance(enode.ID(topic1), 253, intIP(9))
	s.AddNodes(nil, []*enode.Node{other})
	if b.contains(other.ID()) {
		t.Fatal("full bucket took another node")
	}

	for _, n := range subnetNodesAt(10, slices.Repeat([]int{200}, searchSubnetLimit)...) {
		subnetLimit.Add(n)
	}
	s.SetActiveBucket(s.bucketIndex(held.ID()))
	if n := s.QueryTarget(); n != nil {
		t.Fatalf("QueryTarget returned %v, want nil", n.ID())
	}
	if b.count() != 0 || b.ips.Contains(held.IP()) {
		t.Fatalf("held node kept: %d nodes, ips %v", b.count(), b.ips)
	}
	s.AddNodes(nil, []*enode.Node{other})
	if !b.contains(other.ID()) {
		t.Fatal("freed slot refused a node from another subnet")
	}
}

// QueryTarget returns at most searchSubnetLimit distinct nodes of a /24 across
// the passes of a search, until the first of them expire.
func TestSearchSubnetLimitAcrossPasses(t *testing.T) {
	config, clock := subnetTestConfig(t)
	answered, subnetLimit := NewRecentRegistrars(config), NewSubnetQueryLimit(config)
	pass := func(nodes []*enode.Node) (s *Search, got []*enode.Node) {
		s = NewSearch(topic1, config)
		s.SetAnswered(answered)
		s.SetSubnetLimit(subnetLimit)
		s.AddNodes(nil, nodes)
		for n := s.QueryTarget(); n != nil; n = s.QueryTarget() {
			got = append(got, n)
			s.AddReply(n, nil, 0, searchYieldFloor)
		}
		return s, got
	}

	queried := make(map[enode.ID]bool)
	nodes := subnetNodesAt(1, slices.Repeat([]int{256}, searchSubnetLimit+2)...)
	for i := 0; i < len(nodes); i += 2 {
		s, got := pass(nodes[i : i+2])
		for _, n := range got {
			queried[n.ID()] = true
		}
		if i >= searchSubnetLimit {
			if s.bucket(nodes[i].ID()).count() != 0 || len(s.spare) != 0 {
				t.Fatal("nodes over the subnet limit held")
			}
		}
		clock.Run(time.Second)
	}
	if len(queried) != searchSubnetLimit {
		t.Fatalf("%d nodes of one /24 queried, want %d", len(queried), searchSubnetLimit)
	}

	clock.Run(config.AdLifetime - time.Duration(clock.Now()))
	if _, got := pass(nodes[searchSubnetLimit:]); len(got) != 2 {
		t.Fatalf("%d nodes queried after the first slots expired, want 2", len(got))
	}

	s := NewSearch(topic1, config)
	s.AddNodes(nil, subnetNodesAt(50, 256, 256, 255, 255, 254, 254))
	if got := s.admittedCount(); got != 6 {
		t.Fatalf("search without a ledger holds %d nodes, want 6", got)
	}
}

func (s *Search) admittedCount() (n int) {
	for _, b := range s.buckets {
		n += b.count()
	}
	return n
}

// A spare is counted against its subnet when it is re-asked, and dropped if
// its subnet reached the limit meanwhile.
func TestSearchSubnetLimitSpares(t *testing.T) {
	config, clock := subnetTestConfig(t)
	answered := NewRecentRegistrars(config)
	spares := subnetNodesAt(1, 256, 255)
	for _, n := range spares {
		answered.Add(n.ID())
		clock.Run(time.Second)
	}
	others := subnetNodesAt(10, slices.Repeat([]int{200}, searchSubnetLimit)...)
	search := func() (*Search, *SubnetQueryLimit) {
		subnetLimit := NewSubnetQueryLimit(config)
		for _, n := range others[:searchSubnetLimit-1] {
			subnetLimit.Add(n)
		}
		s := NewSearch(topic1, config)
		s.SetAnswered(answered)
		s.SetSubnetLimit(subnetLimit)
		s.AddNodes(nil, spares)
		if len(s.spare) != len(spares) {
			t.Fatalf("%d spares, want %d", len(s.spare), len(spares))
		}
		return s, subnetLimit
	}

	s, subnetLimit := search()
	if n := s.QueryTarget(); n == nil || n.ID() != spares[0].ID() {
		t.Fatalf("QueryTarget returned %v, want the longest unasked spare", n)
	}
	if subnetLimit.Allows(others[searchSubnetLimit-1]) {
		t.Fatal("re-asked spare not counted")
	}

	s, subnetLimit = search()
	subnetLimit.Add(others[searchSubnetLimit-1])
	if n := s.QueryTarget(); n != nil {
		t.Fatalf("QueryTarget returned spare %v over the subnet limit", n.ID())
	}
	if len(s.spare) != 0 {
		t.Fatal("spares over the subnet limit kept")
	}
}

// Dropping the last candidate of an active bucket that already has its
// density samples ends the pass instead of querying a helper.
func TestSearchSubnetLimitDropEndsPass(t *testing.T) {
	config, _ := subnetTestConfig(t)
	subnetLimit := NewSubnetQueryLimit(config)
	s := NewSearch(topic1, config)
	s.SetSubnetLimit(subnetLimit)
	s.SetActiveBucket(3)
	regs := nodesAtDistanceFrom(enode.ID(topic1), 253, 2, 1)
	helper := nodeAtDistance(enode.ID(topic1), 252, intIP(9))
	s.AddNodes(nil, append(slices.Clone(regs), helper))
	for range regs {
		reply := s.QueryTarget()
		if s.bucketIndex(reply.ID()) != 3 {
			t.Fatalf("query to bucket[%d], want bucket[3]", s.bucketIndex(reply.ID()))
		}
		s.AddReply(reply, nil, 0, searchYieldFloor)
	}

	counted := subnetNodesAt(10, slices.Repeat([]int{200}, searchSubnetLimit)...)
	for _, n := range counted[:searchSubnetLimit-1] {
		subnetLimit.Add(n)
	}
	held := subnetNodesAt(1, 253)[0]
	s.AddNodes(regs[0], []*enode.Node{held})
	if !s.buckets[3].contains(held.ID()) {
		t.Fatal("held node not added")
	}
	subnetLimit.Add(counted[searchSubnetLimit-1])
	if n := s.QueryTarget(); n != nil {
		t.Fatalf("QueryTarget returned %v after the active bucket was done", n.ID())
	}
	if !s.IsDone() {
		t.Fatal("pass not done")
	}
}
