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

package downloader

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"math/rand"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"
)

// makeChain creates a chain of n blocks starting at and including parent.
// The returned hash chain is ordered head->parent.
// If empty is false, every second block (i%2==0) contains one transaction.
// No uncles are added.
func makeChain(n int, seed byte, parent *types.Block, empty bool) ([]*types.Block, []types.Receipts) {
	blocks, receipts := core.GenerateChain(params.TestChainConfig, parent, ethash.NewFaker(), testDB, n, func(i int, block *core.BlockGen) {
		block.SetCoinbase(common.Address{seed})
		// Add one tx to every second block
		if !empty && i%2 == 0 {
			signer := types.MakeSigner(params.TestChainConfig, block.Number(), block.Timestamp())
			tx, err := types.SignTx(types.NewTransaction(block.TxNonce(testAddress), common.Address{seed}, big.NewInt(1000), params.TxGas, block.BaseFee(), nil), signer, testKey)
			if err != nil {
				panic(err)
			}
			block.AddTx(tx)
		}
	})
	return blocks, receipts
}

type chainData struct {
	blocks []*types.Block
	offset int
}

var chain *chainData
var emptyChain *chainData

func init() {
	// Create a chain of blocks to import
	targetBlocks := 128
	blocks, _ := makeChain(targetBlocks, 0, testGenesis, false)
	chain = &chainData{blocks, 0}

	blocks, _ = makeChain(targetBlocks, 0, testGenesis, true)
	emptyChain = &chainData{blocks, 0}
}

func (chain *chainData) headers() []*types.Header {
	hdrs := make([]*types.Header, len(chain.blocks))
	for i, b := range chain.blocks {
		hdrs[i] = b.Header()
	}
	return hdrs
}

func (chain *chainData) Len() int {
	return len(chain.blocks)
}

// unrangedPeer is a request-less Peer stub for exercising the queue directly;
// it announces no block range, so it is handed anything.
type unrangedPeer struct{ Peer }

func (unrangedPeer) BlockRange() *eth.BlockRangeUpdatePacket { return nil }

func dummyPeer(id string) *peerConnection {
	p := &peerConnection{
		id:         id,
		peer:       unrangedPeer{},
		lacking:    make(map[common.Hash]struct{}),
		lackingBAL: make(map[common.Hash]struct{}),
	}
	return p
}

func TestDeliverBlobBody(t *testing.T) {
	var blob kzg4844.Blob
	commitment, err := kzg4844.BlobToCommitment(&blob)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := kzg4844.ComputeBlobProof(&blob, commitment)
	if err != nil {
		t.Fatal(err)
	}
	v0 := types.NewBlobTxSidecar(types.BlobSidecarVersion0, []kzg4844.Blob{blob}, []kzg4844.Commitment{commitment}, []kzg4844.Proof{proof})
	v1 := v0.Copy()
	if err := v1.ToV1(); err != nil {
		t.Fatal(err)
	}
	tx := types.MustSignNewTx(testKey, types.NewCancunSigner(big.NewInt(1)), &types.BlobTx{
		ChainID:    uint256.NewInt(1),
		Gas:        params.TxGas,
		BlobHashes: v0.BlobHashes(),
	})
	canonical := &types.Body{
		Transactions: []*types.Transaction{tx},
		Withdrawals:  []*types.Withdrawal{},
	}
	block := types.NewBlock(&types.Header{Number: big.NewInt(1)}, canonical, nil, trie.NewStackTrie(nil))

	for _, tc := range []struct {
		name  string
		tx    *types.Transaction
		count int
		err   error
	}{
		{"no-sidecar", tx, 1, nil},
		{"v0-sidecar", tx.WithBlobTxSidecar(v0), 0, errInvalidBody},
		{"v1-sidecar", tx.WithBlobTxSidecar(v1), 0, errInvalidBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &types.Body{
				Transactions: []*types.Transaction{tc.tx},
				Withdrawals:  canonical.Withdrawals,
			}
			encoded, err := rlp.EncodeToBytes(body)
			if err != nil {
				t.Fatal(err)
			}
			local, remote := p2p.MsgPipe()
			defer local.Close()

			peer := eth.NewPeer(eth.ETH69, p2p.NewPeer(enode.ID{}, "blob-body-test", nil), local, nil, nil, params.TestChainConfig)
			defer peer.Close()

			conn := newPeerConnection(peer.ID(), peer.Version(), peer, peer.Log())
			q := newQueue(10, 10)
			q.Prepare(1, SnapSync)
			q.Schedule([]*types.Header{block.Header()}, []common.Hash{block.Hash()}, 1)
			request, _, _ := q.ReserveBodies(conn, 1)
			if request == nil {
				t.Fatal("body request was not reserved")
			}

			// Use the protocol handler to compute the commitments for the response.
			handlerErr := make(chan error, 1)
			go func() { handlerErr <- eth.Handle(nil, peer) }()
			serveErr := make(chan error, 1)
			go func() {
				message, err := remote.ReadMsg()
				if err == nil {
					var query eth.GetBlockBodiesPacket
					err = message.Decode(&query)
					message.Discard()
					if err == nil {
						err = p2p.Send(remote, eth.BlockBodiesMsg, &eth.BlockBodiesRLPPacket{
							RequestId:              query.RequestId,
							BlockBodiesRLPResponse: []rlp.RawValue{encoded},
						})
					}
				}
				if err != nil {
					serveErr <- err
				}
			}()
			sink := make(chan *eth.Response)
			queue := &bodyQueue{queue: q}
			req, err := queue.request(conn, request, sink)
			if err != nil {
				t.Fatal(err)
			}
			defer req.Close()

			select {
			case res := <-sink:
				count, err := queue.deliver(conn, res)
				res.Done <- err
				if count != tc.count || !errors.Is(err, tc.err) {
					t.Fatalf("delivered %d bodies, err %v, want %d, %v", count, err, tc.count, tc.err)
				}
			case err := <-handlerErr:
				t.Fatalf("protocol handler failed before delivery: %v", err)
			case err := <-serveErr:
				t.Fatalf("failed to serve block body: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for a body response")
			}
			if results := q.Results(false); len(results) != tc.count {
				t.Fatalf("result count %d, want %d", len(results), tc.count)
			} else if tc.count == 1 && !bytes.Equal(results[0].Body, encoded) {
				t.Fatal("canonical body was not retained as encoded")
			}
		})
	}
}

func TestBasics(t *testing.T) {
	numOfBlocks := len(emptyChain.blocks)
	numOfReceipts := len(emptyChain.blocks) / 2

	q := newQueue(10, 10)
	if !q.Idle() {
		t.Errorf("new queue should be idle")
	}
	q.Prepare(1, SnapSync)
	if res := q.Results(false); len(res) != 0 {
		t.Fatal("new queue should have 0 results")
	}

	// Schedule a batch of headers
	headers := chain.headers()
	hashes := make([]common.Hash, len(headers))
	for i, header := range headers {
		hashes[i] = header.Hash()
	}
	q.Schedule(headers, hashes, 1)
	if q.Idle() {
		t.Errorf("queue should not be idle")
	}
	if got, exp := q.PendingBodies(), chain.Len(); got != exp {
		t.Errorf("wrong pending block count, got %d, exp %d", got, exp)
	}
	// Only non-empty receipts get added to task-queue
	if got, exp := q.PendingReceipts(), 64; got != exp {
		t.Errorf("wrong pending receipt count, got %d, exp %d", got, exp)
	}
	// Items are now queued for downloading, next step is that we tell the
	// queue that a certain peer will deliver them for us
	{
		peer := dummyPeer("peer-1")
		fetchReq, _, throttle := q.ReserveBodies(peer, 50)
		if !throttle {
			// queue size is only 10, so throttling should occur
			t.Fatal("should throttle")
		}
		// But we should still get the first things to fetch
		if got, exp := len(fetchReq.Headers), 5; got != exp {
			t.Fatalf("expected %d requests, got %d", exp, got)
		}
		if got, exp := fetchReq.Headers[0].Number.Uint64(), uint64(1); got != exp {
			t.Fatalf("expected header %d, got %d", exp, got)
		}
	}
	if exp, got := q.blockTaskQueue.Size(), numOfBlocks-10; exp != got {
		t.Errorf("expected block task queue to be %d, got %d", exp, got)
	}
	if exp, got := q.receiptTaskQueue.Size(), numOfReceipts; exp != got {
		t.Errorf("expected receipt task queue to be %d, got %d", exp, got)
	}
	{
		peer := dummyPeer("peer-2")
		fetchReq, _, throttle := q.ReserveBodies(peer, 50)

		// The second peer should hit throttling
		if !throttle {
			t.Fatalf("should throttle")
		}
		// And not get any fetches at all, since it was throttled to begin with
		if fetchReq != nil {
			t.Fatalf("should have no fetches, got %d", len(fetchReq.Headers))
		}
	}
	if exp, got := q.blockTaskQueue.Size(), numOfBlocks-10; exp != got {
		t.Errorf("expected block task queue to be %d, got %d", exp, got)
	}
	if exp, got := q.receiptTaskQueue.Size(), numOfReceipts; exp != got {
		t.Errorf("expected receipt task queue to be %d, got %d", exp, got)
	}
	{
		// The receipt delivering peer should not be affected
		// by the throttling of body deliveries
		peer := dummyPeer("peer-3")
		fetchReq, _, throttle := q.ReserveReceipts(peer, 50)
		if !throttle {
			// queue size is only 10, so throttling should occur
			t.Fatal("should throttle")
		}
		// But we should still get the first things to fetch
		if got, exp := len(fetchReq.Headers), 5; got != exp {
			t.Fatalf("expected %d requests, got %d", exp, got)
		}
		if got, exp := fetchReq.Headers[0].Number.Uint64(), uint64(1); got != exp {
			t.Fatalf("expected header %d, got %d", exp, got)
		}
	}
	if exp, got := q.blockTaskQueue.Size(), numOfBlocks-10; exp != got {
		t.Errorf("expected block task queue to be %d, got %d", exp, got)
	}
	if exp, got := q.receiptTaskQueue.Size(), numOfReceipts-5; exp != got {
		t.Errorf("expected receipt task queue to be %d, got %d", exp, got)
	}
	if got, exp := q.resultCache.countCompleted(), 0; got != exp {
		t.Errorf("wrong processable count, got %d, exp %d", got, exp)
	}
}

func TestEmptyBlocks(t *testing.T) {
	numOfBlocks := len(emptyChain.blocks)

	q := newQueue(10, 10)

	q.Prepare(1, SnapSync)

	// Schedule a batch of headers
	headers := emptyChain.headers()
	hashes := make([]common.Hash, len(headers))
	for i, header := range headers {
		hashes[i] = header.Hash()
	}
	q.Schedule(headers, hashes, 1)
	if q.Idle() {
		t.Errorf("queue should not be idle")
	}
	if got, exp := q.PendingBodies(), len(emptyChain.blocks); got != exp {
		t.Errorf("wrong pending block count, got %d, exp %d", got, exp)
	}
	if got, exp := q.PendingReceipts(), 0; got != exp {
		t.Errorf("wrong pending receipt count, got %d, exp %d", got, exp)
	}
	// They won't be processable, because the fetchresults haven't been
	// created yet
	if got, exp := q.resultCache.countCompleted(), 0; got != exp {
		t.Errorf("wrong processable count, got %d, exp %d", got, exp)
	}

	// Items are now queued for downloading, next step is that we tell the
	// queue that a certain peer will deliver them for us
	// That should trigger all of them to suddenly become 'done'
	{
		// Reserve blocks
		peer := dummyPeer("peer-1")
		fetchReq, _, _ := q.ReserveBodies(peer, 50)

		// there should be nothing to fetch, blocks are empty
		if fetchReq != nil {
			t.Fatal("there should be no body fetch tasks remaining")
		}
	}
	if q.blockTaskQueue.Size() != numOfBlocks-10 {
		t.Errorf("expected block task queue to be %d, got %d", numOfBlocks-10, q.blockTaskQueue.Size())
	}
	if q.receiptTaskQueue.Size() != 0 {
		t.Errorf("expected receipt task queue to be %d, got %d", 0, q.receiptTaskQueue.Size())
	}
	{
		peer := dummyPeer("peer-3")
		fetchReq, _, _ := q.ReserveReceipts(peer, 50)

		// there should be nothing to fetch, blocks are empty
		if fetchReq != nil {
			t.Fatal("there should be no receipt fetch tasks remaining")
		}
	}
	if q.blockTaskQueue.Size() != numOfBlocks-10 {
		t.Errorf("expected block task queue to be %d, got %d", numOfBlocks-10, q.blockTaskQueue.Size())
	}
	if q.receiptTaskQueue.Size() != 0 {
		t.Errorf("expected receipt task queue to be %d, got %d", 0, q.receiptTaskQueue.Size())
	}
	if got, exp := q.resultCache.countCompleted(), 10; got != exp {
		t.Errorf("wrong processable count, got %d, exp %d", got, exp)
	}
}

// TestBlockAccessLists tests the scheduling and delivery of the best-effort
// block access list component: only blocks above the configured cutoff are
// scheduled, block delivery is never held back by outstanding access lists,
// and delivered lists are validated against the header commitment.
func TestBlockAccessLists(t *testing.T) {
	// Create an access list along with its header commitment
	list := bal.BlockAccessList{{Address: common.Address{0x01}}}
	enc, err := rlp.EncodeToBytes(&list)
	if err != nil {
		t.Fatal(err)
	}
	balHash := crypto.Keccak256Hash(enc)
	malformed := rlp.RawValue{0xc1, 0xc0} // The account entry is missing its fields.
	malformedHash := crypto.Keccak256Hash(malformed)

	// Assemble a chain of empty-body headers committing to the access list
	var (
		headers = make([]*types.Header, 10)
		hashes  = make([]common.Hash, 10)
		parent  common.Hash
	)
	for i := range headers {
		headers[i] = &types.Header{
			ParentHash:          parent,
			Number:              big.NewInt(int64(i + 1)),
			Difficulty:          big.NewInt(1),
			TxHash:              types.EmptyTxsHash,
			UncleHash:           types.EmptyUncleHash,
			ReceiptHash:         types.EmptyReceiptsHash,
			BlockAccessListHash: &balHash,
		}
		if i == 6 {
			headers[i].BlockAccessListHash = &malformedHash
		}
		hashes[i] = headers[i].Hash()
		parent = hashes[i]
	}
	q := newQueue(16, 16)
	q.Prepare(1, FullSync)

	// Only blocks 6..10 are within the retrieval window
	q.SetBALCutoff(6)
	q.Schedule(headers, hashes, 1)
	if got, exp := q.PendingBALs(), 5; got != exp {
		t.Errorf("wrong pending access list count, got %d, exp %d", got, exp)
	}
	// All the bodies are empty, so reserving them creates the fetch results,
	// which must complete without waiting for any access lists
	peer := dummyPeer("peer-1")
	if req, _, _ := q.ReserveBodies(peer, 10); req != nil {
		t.Fatal("there should be no body fetch tasks remaining")
	}
	if got, exp := q.resultCache.countCompleted(), 10; got != exp {
		t.Errorf("wrong processable count, got %d, exp %d", got, exp)
	}
	// Reserve the first two access lists and deliver one of them, with the
	// remote peer signalling that it does not possess the other
	req, _, _ := q.ReserveBALs(peer, 2)
	if got, exp := len(req.Headers), 2; got != exp {
		t.Fatalf("expected %d requests, got %d", exp, got)
	}
	if got, exp := req.Headers[0].Number.Uint64(), uint64(6); got != exp {
		t.Fatalf("expected header %d, got %d", exp, got)
	}
	accepted, err := q.DeliverBALs(peer.id, []rlp.RawValue{enc, rlp.EmptyString}, []common.Hash{balHash, {}})
	if accepted != 1 || err != nil {
		t.Fatalf("unexpected delivery result, accepted %d, err %v", accepted, err)
	}
	if got, exp := q.balSize, common.StorageSize(len(enc)); got != exp {
		t.Errorf("wrong access list size estimate, got %v, exp %v", got, exp)
	}
	// The unavailable entry should be returned to the task queue and the peer
	// marked as not possessing it
	if got, exp := q.PendingBALs(), 4; got != exp {
		t.Errorf("wrong pending access list count, got %d, exp %d", got, exp)
	}
	if !peer.LacksBAL(hashes[6]) {
		t.Errorf("undelivered access list not marked as lacking")
	}
	// An access list not matching the header commitment must be rejected and
	// the task handed back for retrieval from a different peer
	peer2 := dummyPeer("peer-2")
	if req, _, _ = q.ReserveBALs(peer2, 1); req == nil {
		t.Fatal("expected access list fetch task")
	}
	badEnc, _ := rlp.EncodeToBytes(&bal.BlockAccessList{{Address: common.Address{0x02}}})
	accepted, err = q.DeliverBALs(peer2.id, []rlp.RawValue{badEnc}, []common.Hash{crypto.Keccak256Hash(badEnc)})
	if accepted != 0 || !errors.Is(err, errInvalidBAL) {
		t.Fatalf("unexpected delivery result, accepted %d, err %v", accepted, err)
	}
	if got, exp := q.PendingBALs(), 4; got != exp {
		t.Errorf("wrong pending access list count, got %d, exp %d", got, exp)
	}
	// The peer fulfills the request by serving the exact bytes committed by
	// the header. Snap sync passes those bytes through for storage.
	peer3 := dummyPeer("peer-3")
	if req, _, _ = q.ReserveBALs(peer3, 1); req == nil || req.Headers[0] != headers[6] {
		t.Fatal("expected block 7 access list fetch task")
	}
	accepted, err = q.DeliverBALs(peer3.id, []rlp.RawValue{malformed}, []common.Hash{malformedHash})
	if accepted != 1 || err != nil {
		t.Fatalf("unexpected delivery result, accepted %d, err %v", accepted, err)
	}
	// Retrieve the completed blocks: the delivered access list must be attached
	// and all remaining tasks pruned as obsolete
	results := q.Results(false)
	if got, exp := len(results), 10; got != exp {
		t.Fatalf("wrong result count, got %d, exp %d", got, exp)
	}
	for i, result := range results {
		var want rlp.RawValue
		if i == 5 {
			want = enc
		} else if i == 6 {
			want = malformed
		}
		if got := result.BAL(); !bytes.Equal(got, want) {
			t.Errorf("block %d: got access list %x, want %x", i+1, got, want)
		}
	}
	if got := results[6].encodedBlock().AccessList; !bytes.Equal(got, malformed) {
		t.Errorf("encoded block access list: got %x, want %x", got, malformed)
	}
	if got, exp := q.PendingBALs(), 0; got != exp {
		t.Errorf("wrong pending access list count after delivery, got %d, exp %d", got, exp)
	}
}

// XTestDelivery does some more extensive testing of events that happen,
// blocks that become known and peers that make reservations and deliveries.
// disabled since it's not really a unit-test, but can be executed to test
// some more advanced scenarios
func XTestDelivery(t *testing.T) {
	// the outside network, holding blocks
	blo, rec := makeChain(128, 0, testGenesis, false)
	world := newNetwork()
	world.receipts = rec
	world.chain = blo
	world.progress(10)
	if false {
		log.SetDefault(log.NewLogger(slog.NewTextHandler(os.Stdout, nil)))
	}
	q := newQueue(10, 10)
	var wg sync.WaitGroup
	q.Prepare(1, SnapSync)
	wg.Add(1)
	go func() {
		// deliver headers
		defer wg.Done()
		c := 1
		for {
			//fmt.Printf("getting headers from %d\n", c)
			headers := world.headers(c)
			hashes := make([]common.Hash, len(headers))
			for i, header := range headers {
				hashes[i] = header.Hash()
			}
			l := len(headers)
			//fmt.Printf("scheduling %d headers, first %d last %d\n",
			//	l, headers[0].Number.Uint64(), headers[len(headers)-1].Number.Uint64())
			q.Schedule(headers, hashes, uint64(c))
			c += l
		}
	}()
	wg.Add(1)
	go func() {
		// collect results
		defer wg.Done()
		tot := 0
		for {
			res := q.Results(true)
			tot += len(res)
			fmt.Printf("got %d results, %d tot\n", len(res), tot)
			// Now we can forget about these
			world.forget(res[len(res)-1].Header.Number.Uint64())
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		// reserve body fetch
		i := 4
		for {
			peer := dummyPeer(fmt.Sprintf("peer-%d", i))
			f, _, _ := q.ReserveBodies(peer, rand.Intn(30))
			if f != nil {
				var (
					emptyList []*types.Header
					txset     [][]*types.Transaction
					uncleset  [][]*types.Header
					bodies    []eth.BlockBody
				)
				numToSkip := rand.Intn(len(f.Headers))
				for _, hdr := range f.Headers[0 : len(f.Headers)-numToSkip] {
					txs := world.getTransactions(hdr.Number.Uint64())
					txset = append(txset, txs)
					uncleset = append(uncleset, emptyList)
					txsList, _ := rlp.EncodeToRawList(txs)
					bodies = append(bodies, eth.BlockBody{Transactions: txsList})
				}
				hashes := eth.BlockBodyHashes{
					TransactionRoots: make([]common.Hash, len(txset)),
					UncleHashes:      make([]common.Hash, len(uncleset)),
					WithdrawalRoots:  make([]common.Hash, len(txset)),
				}
				hasher := trie.NewStackTrie(nil)
				for i, txs := range txset {
					hashes.TransactionRoots[i] = types.DeriveSha(types.Transactions(txs), hasher)
				}
				for i, uncles := range uncleset {
					hashes.UncleHashes[i] = types.CalcUncleHash(uncles)
				}

				time.Sleep(100 * time.Millisecond)
				if _, err := q.DeliverBodies(peer.id, hashes, bodies); err != nil {
					fmt.Printf("delivered %d bodies %v\n", len(txset), err)
				}
			} else {
				i++
				time.Sleep(200 * time.Millisecond)
			}
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		// reserve receiptfetch
		peer := dummyPeer("peer-3")
		for {
			f, _, _ := q.ReserveReceipts(peer, rand.Intn(50))
			if f != nil {
				var rcs []types.Receipts
				for _, hdr := range f.Headers {
					rcs = append(rcs, world.getReceipts(hdr.Number.Uint64()))
				}
				hasher := trie.NewStackTrie(nil)
				hashes := make([]common.Hash, len(rcs))
				for i, receipt := range rcs {
					hashes[i] = types.DeriveSha(receipt, hasher)
				}
				_, err := q.DeliverReceipts(peer.id, types.EncodeBlockReceiptLists(rcs), hashes)
				if err != nil {
					fmt.Printf("delivered %d receipts %v\n", len(rcs), err)
				}
				time.Sleep(100 * time.Millisecond)
			} else {
				time.Sleep(200 * time.Millisecond)
			}
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			time.Sleep(300 * time.Millisecond)
			//world.tick()
			//fmt.Printf("trying to progress\n")
			world.progress(rand.Intn(100))
		}
		for i := 0; i < 50; i++ {
			time.Sleep(2990 * time.Millisecond)
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			time.Sleep(990 * time.Millisecond)
			fmt.Printf("world block tip is %d\n",
				world.chain[len(world.chain)-1].Header().Number.Uint64())
			fmt.Println(q.Stats())
		}
	}()
	wg.Wait()
}

func newNetwork() *network {
	var l sync.RWMutex
	return &network{
		cond:   sync.NewCond(&l),
		offset: 1, // block 1 is at blocks[0]
	}
}

// represents the network
type network struct {
	offset   int
	chain    []*types.Block
	receipts []types.Receipts
	lock     sync.RWMutex
	cond     *sync.Cond
}

func (n *network) getTransactions(blocknum uint64) types.Transactions {
	index := blocknum - uint64(n.offset)
	return n.chain[index].Transactions()
}
func (n *network) getReceipts(blocknum uint64) types.Receipts {
	index := blocknum - uint64(n.offset)
	if got := n.chain[index].Header().Number.Uint64(); got != blocknum {
		fmt.Printf("Err, got %d exp %d\n", got, blocknum)
		panic("sd")
	}
	return n.receipts[index]
}

func (n *network) forget(blocknum uint64) {
	index := blocknum - uint64(n.offset)
	n.chain = n.chain[index:]
	n.receipts = n.receipts[index:]
	n.offset = int(blocknum)
}
func (n *network) progress(numBlocks int) {
	n.lock.Lock()
	defer n.lock.Unlock()
	//fmt.Printf("progressing...\n")
	newBlocks, newR := makeChain(numBlocks, 0, n.chain[len(n.chain)-1], false)
	n.chain = append(n.chain, newBlocks...)
	n.receipts = append(n.receipts, newR...)
	n.cond.Broadcast()
}

func (n *network) headers(from int) []*types.Header {
	numHeaders := 128
	var hdrs []*types.Header
	index := from - n.offset

	for index >= len(n.chain) {
		// wait for progress
		n.cond.L.Lock()
		//fmt.Printf("header going into wait\n")
		n.cond.Wait()
		index = from - n.offset
		n.cond.L.Unlock()
	}
	n.lock.RLock()
	defer n.lock.RUnlock()
	for i, b := range n.chain[index:] {
		hdrs = append(hdrs, b.Header())
		if i >= numHeaders {
			break
		}
	}
	return hdrs
}
