// Copyright 2015 The go-ethereum Authors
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
	"context"
	"crypto/ecdsa"
	"fmt"
	"math/rand"
	"net"
	"reflect"
	"slices"
	"testing"
	"testing/quick"
	"time"

	"github.com/ethereum/go-ethereum/common/mclock"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/internal/testlog"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/p2p/enr"
	"github.com/ethereum/go-ethereum/p2p/netutil"
)

func TestTable_pingReplace(t *testing.T) {
	run := func(newNodeResponding, lastInBucketResponding bool) {
		name := fmt.Sprintf("newNodeResponding=%t/lastInBucketResponding=%t", newNodeResponding, lastInBucketResponding)
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testPingReplace(t, newNodeResponding, lastInBucketResponding)
		})
	}

	run(true, true)
	run(false, true)
	run(true, false)
	run(false, false)
}

func testPingReplace(t *testing.T, newNodeIsResponding, lastInBucketIsResponding bool) {
	simclock := new(mclock.Simulated)
	transport := newPingRecorder()
	tab, db := newTestTable(transport, Config{
		Clock: simclock,
		Log:   testlog.Logger(t, log.LevelTrace),
	})
	defer db.Close()
	defer tab.close()

	<-tab.initDone

	// Fill up the sender's bucket.
	replacementNodeKey, _ := crypto.HexToECDSA("45a915e4d060149eb4365960e6a7a45f334393093061116b197e3240065ff2d8")
	replacementNode := enode.NewV4(&replacementNodeKey.PublicKey, net.IP{127, 0, 0, 1}, 99, 99)
	last := fillBucket(tab, replacementNode.ID())
	tab.mutex.Lock()
	nodeEvents := newNodeEventRecorder(128)
	tab.nodeAddedHook = nodeEvents.nodeAdded
	tab.nodeRemovedHook = nodeEvents.nodeRemoved
	tab.mutex.Unlock()

	// The revalidation process should replace
	// this node in the bucket if it is unresponsive.
	transport.dead[last.ID()] = !lastInBucketIsResponding
	transport.dead[replacementNode.ID()] = !newNodeIsResponding

	// Add replacement node to table.
	tab.addFoundNode(replacementNode, false)

	t.Log("last:", last.ID())
	t.Log("replacement:", replacementNode.ID())

	// Wait until the last node was pinged.
	waitForRevalidationPing(t, transport, tab, last.ID())

	if !lastInBucketIsResponding {
		if !nodeEvents.waitNodeAbsent(last.ID(), 2*time.Second) {
			t.Error("last node was not removed")
		}
		if !nodeEvents.waitNodePresent(replacementNode.ID(), 2*time.Second) {
			t.Error("replacement node was not added")
		}

		// If a replacement is expected, we also need to wait until the replacement node
		// was pinged and added/removed.
		waitForRevalidationPing(t, transport, tab, replacementNode.ID())
		if !newNodeIsResponding {
			if !nodeEvents.waitNodeAbsent(replacementNode.ID(), 2*time.Second) {
				t.Error("replacement node was not removed")
			}
		}
	}

	// Check bucket content.
	tab.mutex.Lock()
	defer tab.mutex.Unlock()
	wantSize := bucketSize
	if !lastInBucketIsResponding && !newNodeIsResponding {
		wantSize--
	}
	bucket := tab.bucket(replacementNode.ID())
	if l := len(bucket.entries); l != wantSize {
		t.Errorf("wrong bucket size after revalidation: got %d, want %d", l, wantSize)
	}
	if ok := containsID(bucket.entries, last.ID()); ok != lastInBucketIsResponding {
		t.Errorf("revalidated node found: %t, want: %t", ok, lastInBucketIsResponding)
	}
	wantNewEntry := newNodeIsResponding && !lastInBucketIsResponding
	if ok := containsID(bucket.entries, replacementNode.ID()); ok != wantNewEntry {
		t.Errorf("replacement node found: %t, want: %t", ok, wantNewEntry)
	}
}

// waitForRevalidationPing waits until a PING message is sent to a node with the given id.
func waitForRevalidationPing(t *testing.T, transport *pingRecorder, tab *Table, id enode.ID) *enode.Node {
	t.Helper()

	simclock := tab.cfg.Clock.(*mclock.Simulated)
	maxAttempts := tab.len() * 8
	for i := 0; i < maxAttempts; i++ {
		simclock.Run(tab.cfg.PingInterval * slowRevalidationFactor)
		p := transport.waitPing(2 * time.Second)
		if p == nil {
			continue
		}
		if id == (enode.ID{}) || p.ID() == id {
			return p
		}
	}
	t.Fatalf("Table did not ping node %v (%d attempts)", id, maxAttempts)
	return nil
}

// This checks that the table-wide IP limit is applied correctly.
func TestTable_IPLimit(t *testing.T) {
	transport := newPingRecorder()
	tab, db := newTestTable(transport, Config{})
	defer db.Close()
	defer tab.close()

	for i := 0; i < tableIPLimit+1; i++ {
		n := nodeAtDistance(tab.self().ID(), i, net.IP{172, 0, 1, byte(i)})
		tab.addFoundNode(n, false)
	}
	if tab.len() > tableIPLimit {
		t.Errorf("too many nodes in table")
	}
	checkIPLimitInvariant(t, tab)
}

// This checks that the per-bucket IP limit is applied correctly.
func TestTable_BucketIPLimit(t *testing.T) {
	transport := newPingRecorder()
	tab, db := newTestTable(transport, Config{})
	defer db.Close()
	defer tab.close()

	d := 3
	for i := 0; i < bucketIPLimit+1; i++ {
		n := nodeAtDistance(tab.self().ID(), d, net.IP{172, 0, 1, byte(i)})
		tab.addFoundNode(n, false)
	}
	if tab.len() > bucketIPLimit {
		t.Errorf("too many nodes in table")
	}
	checkIPLimitInvariant(t, tab)
}

// checkIPLimitInvariant checks that ip limit sets contain an entry for every
// node in the table and no extra entries.
func checkIPLimitInvariant(t *testing.T, tab *Table) {
	t.Helper()

	tabset := netutil.DistinctNetSet{Subnet: tableSubnet, Limit: tableIPLimit}
	for _, b := range tab.buckets {
		for _, n := range b.entries {
			tabset.AddAddr(n.IPAddr())
		}
	}
	if tabset.String() != tab.ips.String() {
		t.Errorf("table IP set is incorrect:\nhave: %v\nwant: %v", tab.ips, tabset)
	}
}

func TestTable_findnodeByID(t *testing.T) {
	t.Parallel()

	test := func(test *closeTest) bool {
		// for any node table, Target and N
		transport := newPingRecorder()
		tab, db := newTestTable(transport, Config{})
		defer db.Close()
		defer tab.close()
		fillTable(tab, test.All, true)

		// check that closest(Target, N) returns nodes
		result := tab.findnodeByID(test.Target, test.N, false).entries
		if hasDuplicates(result) {
			t.Errorf("result contains duplicates")
			return false
		}
		if !sortedByDistanceTo(test.Target, result) {
			t.Errorf("result is not sorted by distance to target")
			return false
		}

		// check that the number of results is min(N, tablen)
		wantN := test.N
		if tlen := tab.len(); tlen < test.N {
			wantN = tlen
		}
		if len(result) != wantN {
			t.Errorf("wrong number of nodes: got %d, want %d", len(result), wantN)
			return false
		} else if len(result) == 0 {
			return true // no need to check distance
		}

		// check that the result nodes have minimum distance to target.
		for _, b := range tab.buckets {
			for _, n := range b.entries {
				if containsID(result, n.ID()) {
					continue // don't run the check below for nodes in result
				}
				farthestResult := result[len(result)-1].ID()
				if enode.DistCmp(test.Target, n.ID(), farthestResult) < 0 {
					t.Errorf("table contains node that is closer to target but it's not in result")
					t.Logf("  Target:          %v", test.Target)
					t.Logf("  Farthest Result: %v", farthestResult)
					t.Logf("  ID:              %v", n.ID())
					return false
				}
			}
		}
		return true
	}
	if err := quick.Check(test, quickcfg()); err != nil {
		t.Error(err)
	}
}

type closeTest struct {
	Self   enode.ID
	Target enode.ID
	All    []*enode.Node
	N      int
}

func (*closeTest) Generate(rand *rand.Rand, size int) reflect.Value {
	t := &closeTest{
		Self:   gen(enode.ID{}, rand).(enode.ID),
		Target: gen(enode.ID{}, rand).(enode.ID),
		N:      rand.Intn(bucketSize),
	}
	for _, id := range gen([]enode.ID{}, rand).([]enode.ID) {
		r := new(enr.Record)
		r.Set(enr.IPv4Addr(netutil.RandomAddr(rand, true)))
		n := enode.SignNull(r, id)
		t.All = append(t.All, n)
	}
	return reflect.ValueOf(t)
}

func TestTable_addInboundNode(t *testing.T) {
	tab, db := newTestTable(newPingRecorder(), Config{})
	<-tab.initDone
	defer db.Close()
	defer tab.close()

	// Insert two nodes.
	n1 := nodeAtDistance(tab.self().ID(), 256, net.IP{88, 77, 66, 1})
	n2 := nodeAtDistance(tab.self().ID(), 256, net.IP{88, 77, 66, 2})
	tab.addFoundNode(n1, false)
	tab.addFoundNode(n2, false)
	checkBucketContent(t, tab, []*enode.Node{n1, n2})

	// Add a changed version of n2. The bucket should be updated.
	newrec := n2.Record()
	newrec.Set(enr.IP{99, 99, 99, 99})
	n2v2 := enode.SignNull(newrec, n2.ID())
	tab.addInboundNode(n2v2)
	checkBucketContent(t, tab, []*enode.Node{n1, n2v2})

	// Try updating n2 without sequence number change. The update is accepted
	// because it's inbound.
	newrec = n2.Record()
	newrec.Set(enr.IP{100, 100, 100, 100})
	newrec.SetSeq(n2.Seq())
	n2v3 := enode.SignNull(newrec, n2.ID())
	tab.addInboundNode(n2v3)
	checkBucketContent(t, tab, []*enode.Node{n1, n2v3})
}

func TestTable_addFoundNode(t *testing.T) {
	tab, db := newTestTable(newPingRecorder(), Config{})
	<-tab.initDone
	defer db.Close()
	defer tab.close()

	// Insert two nodes.
	n1 := nodeAtDistance(tab.self().ID(), 256, net.IP{88, 77, 66, 1})
	n2 := nodeAtDistance(tab.self().ID(), 256, net.IP{88, 77, 66, 2})
	tab.addFoundNode(n1, false)
	tab.addFoundNode(n2, false)
	checkBucketContent(t, tab, []*enode.Node{n1, n2})

	// Add a changed version of n2. The bucket should be updated.
	newrec := n2.Record()
	newrec.Set(enr.IP{99, 99, 99, 99})
	n2v2 := enode.SignNull(newrec, n2.ID())
	tab.addFoundNode(n2v2, false)
	checkBucketContent(t, tab, []*enode.Node{n1, n2v2})

	// Try updating n2 without a sequence number change.
	// The update should not be accepted.
	newrec = n2.Record()
	newrec.Set(enr.IP{100, 100, 100, 100})
	newrec.SetSeq(n2.Seq())
	n2v3 := enode.SignNull(newrec, n2.ID())
	tab.addFoundNode(n2v3, false)
	checkBucketContent(t, tab, []*enode.Node{n1, n2v2})
}

// This test checks that discv4 nodes can update their own endpoint via PING.
func TestTable_addInboundNodeUpdateV4Accept(t *testing.T) {
	tab, db := newTestTable(newPingRecorder(), Config{})
	<-tab.initDone
	defer db.Close()
	defer tab.close()

	// Add a v4 node.
	key, _ := crypto.HexToECDSA("dd3757a8075e88d0f2b1431e7d3c5b1562e1c0aab9643707e8cbfcc8dae5cfe3")
	n1 := enode.NewV4(&key.PublicKey, net.IP{88, 77, 66, 1}, 9000, 9000)
	tab.addInboundNode(n1)
	checkBucketContent(t, tab, []*enode.Node{n1})

	// Add an updated version with changed IP.
	// The update will be accepted because it is inbound.
	n1v2 := enode.NewV4(&key.PublicKey, net.IP{99, 99, 99, 99}, 9000, 9000)
	tab.addInboundNode(n1v2)
	checkBucketContent(t, tab, []*enode.Node{n1v2})
}

// This test checks that discv4 node entries will NOT be updated when a
// changed record is found.
func TestTable_addFoundNodeV4UpdateReject(t *testing.T) {
	tab, db := newTestTable(newPingRecorder(), Config{})
	<-tab.initDone
	defer db.Close()
	defer tab.close()

	// Add a v4 node.
	key, _ := crypto.HexToECDSA("dd3757a8075e88d0f2b1431e7d3c5b1562e1c0aab9643707e8cbfcc8dae5cfe3")
	n1 := enode.NewV4(&key.PublicKey, net.IP{88, 77, 66, 1}, 9000, 9000)
	tab.addFoundNode(n1, false)
	checkBucketContent(t, tab, []*enode.Node{n1})

	// Add an updated version with changed IP.
	// The update won't be accepted because it isn't inbound.
	n1v2 := enode.NewV4(&key.PublicKey, net.IP{99, 99, 99, 99}, 9000, 9000)
	tab.addFoundNode(n1v2, false)
	checkBucketContent(t, tab, []*enode.Node{n1})
}

func checkBucketContent(t *testing.T, tab *Table, nodes []*enode.Node) {
	t.Helper()

	b := tab.bucket(nodes[0].ID())
	if reflect.DeepEqual(unwrapNodes(b.entries), nodes) {
		return
	}
	t.Log("wrong bucket content. have nodes:")
	for _, n := range b.entries {
		t.Logf("  %v (seq=%v, ip=%v)", n.ID(), n.Seq(), n.IPAddr())
	}
	t.Log("want nodes:")
	for _, n := range nodes {
		t.Logf("  %v (seq=%v, ip=%v)", n.ID(), n.Seq(), n.IPAddr())
	}
	t.FailNow()

	// Also check IP limits.
	checkIPLimitInvariant(t, tab)
}

// This test checks that ENR updates happen during revalidation. If a node in the table
// announces a new sequence number, the new record should be pulled.
func TestTable_revalidateSyncRecord(t *testing.T) {
	transport := newPingRecorder()
	tab, db := newTestTable(transport, Config{
		Clock: new(mclock.Simulated),
		Log:   testlog.Logger(t, log.LevelTrace),
	})
	<-tab.initDone
	defer db.Close()
	defer tab.close()

	// Insert a node.
	var r enr.Record
	r.Set(enr.IP(net.IP{127, 0, 0, 1}))
	id := enode.ID{1}
	n1 := enode.SignNull(&r, id)
	tab.addFoundNode(n1, false)

	// Update the node record.
	r.Set(enr.WithEntry("foo", "bar"))
	n2 := enode.SignNull(&r, id)
	transport.updateRecord(n2)

	// Wait for revalidation. We wait for the node to be revalidated two times
	// in order to synchronize with the update in the table.
	waitForRevalidationPing(t, transport, tab, n2.ID())
	waitForRevalidationPing(t, transport, tab, n2.ID())

	intable := tab.getNode(id)
	if !reflect.DeepEqual(intable, n2) {
		t.Fatalf("table contains old record with seq %d, want seq %d", intable.Seq(), n2.Seq())
	}
}

func TestNodesPush(t *testing.T) {
	var target enode.ID
	n1 := nodeAtDistance(target, 255, intIP(1))
	n2 := nodeAtDistance(target, 254, intIP(2))
	n3 := nodeAtDistance(target, 253, intIP(3))
	perm := [][]*enode.Node{
		{n3, n2, n1},
		{n3, n1, n2},
		{n2, n3, n1},
		{n2, n1, n3},
		{n1, n3, n2},
		{n1, n2, n3},
	}

	// Insert all permutations into lists with size limit 3.
	for _, nodes := range perm {
		list := nodesByDistance{target: target}
		for _, n := range nodes {
			list.push(n, 3)
		}
		if !slices.EqualFunc(list.entries, perm[0], nodeIDEqual) {
			t.Fatal("not equal")
		}
	}

	// Insert all permutations into lists with size limit 2.
	for _, nodes := range perm {
		list := nodesByDistance{target: target}
		for _, n := range nodes {
			list.push(n, 2)
		}
		if !slices.EqualFunc(list.entries, perm[0][:2], nodeIDEqual) {
			t.Fatal("not equal")
		}
	}
}

func nodeIDEqual[N nodeType](n1, n2 N) bool {
	return n1.ID() == n2.ID()
}

// gen wraps quick.Value so it's easier to use.
// it generates a random value of the given value's type.
func gen(typ interface{}, rand *rand.Rand) interface{} {
	v, ok := quick.Value(reflect.TypeOf(typ), rand)
	if !ok {
		panic(fmt.Sprintf("couldn't generate random value of type %T", typ))
	}
	return v.Interface()
}

func quickcfg() *quick.Config {
	return &quick.Config{
		MaxCount: 5000,
		Rand:     rand.New(rand.NewSource(time.Now().Unix())),
	}
}

func TestSetFallbackNodes_DNSHostname(t *testing.T) {
	// Create a node with a DNS hostname but no IP, simulating an enode URL
	// like enode://<key>@localhost:30303.
	key := newkey()
	node := enode.NewV4(&key.PublicKey, nil, 30303, 30303).WithHostname("localhost")

	// Verify the node has a hostname but no valid IP.
	if node.Hostname() != "localhost" {
		t.Fatal("expected hostname to be set")
	}
	if node.IPAddr().IsValid() {
		t.Fatal("expected no IP address")
	}

	// Create a table and set the hostname node as a bootnode.
	// This should resolve the hostname to an IP address.
	db, _ := enode.OpenDB(t.TempDir() + "/node.db")
	defer db.Close()

	cfg := Config{Log: testlog.Logger(t, log.LvlTrace)}
	cfg = cfg.withDefaults()
	tab := &Table{
		cfg:             cfg,
		log:             cfg.Log,
		refreshReq:      make(chan chan struct{}),
		revalResponseCh: make(chan revalidationResponse),
		addNodeCh:       make(chan addNodeOp),
		addNodeHandled:  make(chan bool),
		trackRequestCh:  make(chan trackRequestOp),
		initDone:        make(chan struct{}),
		closeReq:        make(chan struct{}),
		closed:          make(chan struct{}),
		ips:             netutil.DistinctNetSet{Subnet: tableSubnet, Limit: tableIPLimit},
	}
	for i := range tab.buckets {
		tab.buckets[i] = &bucket{
			index: i,
			ips:   netutil.DistinctNetSet{Subnet: bucketSubnet, Limit: bucketIPLimit},
		}
	}

	err := tab.setFallbackNodes([]*enode.Node{node})
	if err != nil {
		t.Fatalf("setFallbackNodes failed: %v", err)
	}
	if len(tab.nursery) != 1 {
		t.Fatalf("expected 1 nursery node, got %d", len(tab.nursery))
	}

	// The resolved node should have a valid IP and retain the hostname.
	resolved := tab.nursery[0]
	if !resolved.IPAddr().IsValid() {
		t.Fatal("expected resolved node to have a valid IP")
	}
	if resolved.Hostname() != "localhost" {
		t.Errorf("expected hostname to be preserved, got %q", resolved.Hostname())
	}
	t.Logf("resolved localhost to %v", resolved.IPAddr())
}

// This test checks that waitForNodes does not block addFoundNode.
// See https://github.com/ethereum/go-ethereum/issues/34881.
func TestTable_waitForNodesLocking(t *testing.T) {
	transport := newPingRecorder()
	tab, db := newTestTable(transport, Config{})
	defer db.Close()
	defer tab.close()
	<-tab.initDone

	// waitForNodes will never reach this count, so it stays subscribed
	// to nodeFeed and looping for the duration of the test.
	waitCtx, cancelWait := context.WithCancel(context.Background())
	defer cancelWait()
	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		tab.waitForNodes(waitCtx, 1<<20)
	}()

	// Call addFoundNode in loop to send to the feed.
	addDone := make(chan struct{})
	go func() {
		defer close(addDone)
		for i := range 10000 {
			d := 240 + (i % 17)
			n := nodeAtDistance(tab.self().ID(), d, intIP(i))
			tab.addFoundNode(n, true)
		}
	}()

	select {
	case <-addDone:
		cancelWait()
		<-waitDone
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock detected: add loop did not finish within 10s")
	}
}

// This test checks that canceling waitForNodes while it waits for Table.mutex does
// not leave a subscription that blocks nodeFeed senders holding the mutex.
// See https://github.com/ethereum/go-ethereum/issues/35976.
func TestTable_waitForNodesCancelWhileLocked(t *testing.T) {
	tab, db := newTestTable(newPingRecorder(), Config{})
	defer db.Close()
	defer tab.close()
	<-tab.initDone

	waitCtx, cancelWait := context.WithCancel(context.Background())
	defer cancelWait()
	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		tab.waitForNodes(waitCtx, 1<<20)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for tab.nodeFeed.Send(nil) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("waitForNodes did not subscribe to nodeFeed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)

	// Wake the waiter while holding the mutex so it blocks on it, then cancel.
	tab.mutex.Lock()
	tab.nodeFeed.Send(nil)
	time.Sleep(100 * time.Millisecond)
	cancelWait()
	time.Sleep(100 * time.Millisecond)

	sent := make(chan struct{})
	go func() {
		tab.nodeFeed.Send(nil)
		tab.nodeFeed.Send(nil)
		close(sent)
	}()
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Error("deadlock detected: nodeFeed.Send blocked while holding Table.mutex")
	}
	tab.mutex.Unlock()
	<-waitDone
}

// TestTable_collectOnePerDist checks that collectOnePerDist returns nodes at the
// requested log-distances from the given target, not from the local node.
// Regression test for #55: previously the target parameter was ignored and
// bucket selection keyed off tab.self().ID().
func TestTable_collectOnePerDist(t *testing.T) {
	transport := newPingRecorder()
	tab, db := newTestTable(transport, Config{})
	defer db.Close()
	defer tab.close()

	self := tab.self().ID()

	// Pick a target at maximal distance from self (top bit flipped), then insert
	// nodes that are closer to the target (log-distance < 256 from target). Such
	// nodes share the top bit with target, so they all sit in self-bucket 256 and
	// none land in self-buckets 248..251. The old, buggy code indexed buckets by
	// distance-from-self, so it would find nothing at those distances; the fixed
	// code buckets by distance-from-target and finds them.
	target := idAtDistance(self, 256)
	if target == self {
		t.Fatal("target must differ from self")
	}

	// Insert nodes at known distances from target. Give each a distinct /24 so
	// they aren't rejected by the table's per-subnet IP limits.
	wantDists := []uint{248, 249, 250, 251}
	byDist := make(map[uint]map[enode.ID]bool)
	ipa, ipb := byte(1), byte(1)
	nextIP := func() net.IP {
		ip := net.IP{10, ipa, ipb, 1}
		if ipb++; ipb == 0 {
			ipa++
		}
		return ip
	}
	for _, d := range wantDists {
		byDist[d] = make(map[enode.ID]bool)
		for i := 0; i < 3; i++ {
			n := nodeAtDistance(target, int(d), nextIP())
			if uint(enode.LogDist(target, n.ID())) != d {
				t.Fatalf("constructed node at wrong distance from target")
			}
			if tab.addFoundNode(n, true) {
				byDist[d][n.ID()] = true
			}
		}
		if len(byDist[d]) == 0 {
			t.Fatalf("no node inserted at distance %d", d)
		}
	}

	check := func(*enode.Node) bool { return true }

	// Request all distances: expect exactly one node per requested distance,
	// and each must be at that distance from target.
	got := tab.collectOnePerDist(target, wantDists, check)
	if len(got) != len(wantDists) {
		t.Fatalf("got %d nodes, want %d", len(got), len(wantDists))
	}
	seen := make(map[uint]bool)
	for _, n := range got {
		d := uint(enode.LogDist(target, n.ID()))
		if !containsUint(wantDists, d) {
			t.Errorf("returned node at distance %d from target, not requested", d)
		}
		if seen[d] {
			t.Errorf("more than one node returned for distance %d", d)
		}
		seen[d] = true
		if !byDist[d][n.ID()] {
			t.Errorf("returned node %v is not one at target-distance %d", n.ID(), d)
		}
	}

	// At most one node is returned per requested distance, so callers bound the
	// response by bounding the distance slice.
	const limit = 2
	capped := tab.collectOnePerDist(target, wantDists[:limit], check)
	if len(capped) > limit {
		t.Errorf("got %d nodes, want <= %d", len(capped), limit)
	}

	// A distance whose nodes all fail the check yields nothing and does not
	// affect the other requested distances.
	const rejectDist = 250
	rejectDistOnly := func(n *enode.Node) bool {
		return uint(enode.LogDist(target, n.ID())) != rejectDist
	}
	got = tab.collectOnePerDist(target, wantDists, rejectDistOnly)
	if len(got) != len(wantDists)-1 {
		t.Errorf("got %d nodes, want %d (all distances but the rejected one)", len(got), len(wantDists)-1)
	}
	for _, n := range got {
		if uint(enode.LogDist(target, n.ID())) == rejectDist {
			t.Errorf("returned node at distance %d, which the check rejects", rejectDist)
		}
	}

	// A rejected node does not consume its distance's single slot: another
	// passing node at the same distance is used instead.
	var multiDist uint
	var rejectID enode.ID
	for _, d := range wantDists {
		if len(byDist[d]) >= 2 {
			multiDist = d
			for id := range byDist[d] {
				rejectID = id
				break
			}
			break
		}
	}
	if multiDist == 0 {
		t.Fatal("no distance has >= 2 nodes; cannot test slot reuse")
	}
	rejectOneNode := func(n *enode.Node) bool { return n.ID() != rejectID }
	got = tab.collectOnePerDist(target, []uint{multiDist}, rejectOneNode)
	if len(got) != 1 {
		t.Fatalf("got %d nodes at distance %d, want 1", len(got), multiDist)
	}
	if got[0].ID() == rejectID {
		t.Errorf("returned the rejected node at distance %d", multiDist)
	}

	// Distance 0 (the target itself) and out-of-range distances are skipped:
	// they are not held in the table and must return nothing (in particular
	// distance 0 must not return self).
	for _, bad := range [][]uint{{0}, {257}, {512}} {
		if r := tab.collectOnePerDist(target, bad, check); len(r) != 0 {
			t.Errorf("collectOnePerDist(%v) returned %d nodes, want 0", bad, len(r))
		}
	}
}

func containsUint(s []uint, v uint) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func newkey() *ecdsa.PrivateKey {
	key, err := crypto.GenerateKey()
	if err != nil {
		panic("couldn't generate key: " + err.Error())
	}
	return key
}

// BenchmarkTable_findnodeByID exercises findnodeByID across table sizes, result
// counts, and liveness ratios. The _PreferLive_NoLive cases cover the fallback
// path where preferLive is requested but no validated-live nodes exist.
func BenchmarkTable_findnodeByID(b *testing.B) {
	benchmarks := []struct {
		name       string
		tableSize  int
		nresults   int
		preferLive bool
		liveRatio  float64 // fraction of nodes marked validated-live
	}{
		{"SmallTable_5Results_NoPreferLive", 50, 5, false, 0.0},
		{"SmallTable_16Results_NoPreferLive", 50, 16, false, 0.0},
		{"SmallTable_5Results_PreferLive_AllLive", 50, 5, true, 1.0},
		{"SmallTable_16Results_PreferLive_AllLive", 50, 16, true, 1.0},
		{"SmallTable_5Results_PreferLive_HalfLive", 50, 5, true, 0.5},
		{"SmallTable_16Results_PreferLive_HalfLive", 50, 16, true, 0.5},
		{"SmallTable_5Results_PreferLive_NoLive", 50, 5, true, 0.0},
		{"SmallTable_16Results_PreferLive_NoLive", 50, 16, true, 0.0},

		{"MediumTable_5Results_NoPreferLive", 200, 5, false, 0.0},
		{"MediumTable_16Results_NoPreferLive", 200, 16, false, 0.0},
		{"MediumTable_5Results_PreferLive_AllLive", 200, 5, true, 1.0},
		{"MediumTable_16Results_PreferLive_AllLive", 200, 16, true, 1.0},
		{"MediumTable_5Results_PreferLive_HalfLive", 200, 5, true, 0.5},
		{"MediumTable_16Results_PreferLive_HalfLive", 200, 16, true, 0.5},
		{"MediumTable_5Results_PreferLive_NoLive", 200, 5, true, 0.0},
		{"MediumTable_16Results_PreferLive_NoLive", 200, 16, true, 0.0},

		{"FullTable_5Results_NoPreferLive", nBuckets * bucketSize, 5, false, 0.0},
		{"FullTable_16Results_NoPreferLive", nBuckets * bucketSize, 16, false, 0.0},
		{"FullTable_5Results_PreferLive_AllLive", nBuckets * bucketSize, 5, true, 1.0},
		{"FullTable_16Results_PreferLive_AllLive", nBuckets * bucketSize, 16, true, 1.0},
		{"FullTable_5Results_PreferLive_HalfLive", nBuckets * bucketSize, 5, true, 0.5},
		{"FullTable_16Results_PreferLive_HalfLive", nBuckets * bucketSize, 16, true, 0.5},
		{"FullTable_5Results_PreferLive_NoLive", nBuckets * bucketSize, 5, true, 0.0},
		{"FullTable_16Results_PreferLive_NoLive", nBuckets * bucketSize, 16, true, 0.0},
	}

	for _, bm := range benchmarks {
		b.Run(bm.name, func(b *testing.B) {
			tab, db := newTestTable(newPingRecorder(), Config{})
			defer db.Close()
			defer tab.close()
			<-tab.initDone

			self := tab.self().ID()
			nodes := make([]*enode.Node, bm.tableSize)
			for i := range nodes {
				// Spread across buckets by varying log-distance in the valid range.
				d := bucketMinDistance + 1 + i%nBuckets
				nodes[i] = nodeAtDistance(self, d, intIP(i))
			}

			liveCount := int(float64(len(nodes)) * bm.liveRatio)
			if liveCount > 0 {
				fillTable(tab, nodes[:liveCount], true)
			}
			if liveCount < len(nodes) {
				fillTable(tab, nodes[liveCount:], false)
			}

			var target enode.ID
			rand.Read(target[:])

			b.ResetTimer()
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = tab.findnodeByID(target, bm.nresults, bm.preferLive)
			}
		})
	}
}

// collectOnePerDist keeps looking past candidates the check rejects: a
// distance whose first nodes lack the capability still yields the one that
// has it.
func TestTable_collectOnePerDistRejects(t *testing.T) {
	transport := newPingRecorder()
	tab, db := newTestTable(transport, Config{})
	defer db.Close()
	defer tab.close()

	target := idAtDistance(tab.self().ID(), 256)
	var last *enode.Node
	for i := 0; i < 20; i++ {
		n := nodeAtDistance(target, 250, net.IP{10, 9, byte(i), 1})
		if tab.addFoundNode(n, true) {
			last = n
		}
	}
	if last == nil {
		t.Fatal("no node inserted")
	}
	only := func(n *enode.Node) bool { return n.ID() == last.ID() }
	for i := 0; i < 20; i++ {
		got := tab.collectOnePerDist(target, []uint{250}, only)
		if len(got) != 1 || got[0].ID() != last.ID() {
			t.Fatalf("got %v, want the one node the check accepts", got)
		}
	}
}
