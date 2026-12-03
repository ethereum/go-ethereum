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

package eth

import (
	"bytes"
	"crypto/sha256"
	"math"
	"math/big"
	"math/rand"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/davecgh/go-spew/spew"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/blobpool"
	"github.com/ethereum/go-ethereum/core/txpool/legacypool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"
)

var (
	// testKey is a private key to use for funding a tester account.
	testKey, _ = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")

	// testAddr is the Ethereum address of the tester account.
	testAddr = crypto.PubkeyToAddress(testKey.PublicKey)
)

func u64(val uint64) *uint64 { return &val }

// testBackend is a mock implementation of the live Ethereum message handler. Its
// purpose is to allow testing the request/reply workflows and wire serialization
// in the `eth` protocol without actually doing any data processing.
type testBackend struct {
	db       ethdb.Database
	chain    *core.BlockChain
	txpool   *txpool.TxPool
	blobpool *blobpool.BlobPool
}

// newTestBackend creates an empty chain and wraps it into a mock backend.
func newTestBackend(blocks int) *testBackend {
	return newTestBackendWithGenerator(blocks, false, false, nil)
}

// newTestBackendWithGenerator creates a chain with a number of explicitly defined blocks and
// wraps it into a mock backend.
func newTestBackendWithGenerator(blocks int, shanghai bool, cancun bool, generator func(int, *core.BlockGen)) *testBackend {
	var (
		// Create a database pre-initialize with a genesis block
		db     = rawdb.NewMemoryDatabase()
		config = params.TestChainConfig
		engine = beacon.New(ethash.NewFaker())
	)
	if shanghai {
		config = &params.ChainConfig{
			ChainID:                 big.NewInt(1),
			HomesteadBlock:          big.NewInt(0),
			DAOForkBlock:            nil,
			DAOForkSupport:          true,
			EIP150Block:             big.NewInt(0),
			EIP155Block:             big.NewInt(0),
			EIP158Block:             big.NewInt(0),
			ByzantiumBlock:          big.NewInt(0),
			ConstantinopleBlock:     big.NewInt(0),
			PetersburgBlock:         big.NewInt(0),
			IstanbulBlock:           big.NewInt(0),
			MuirGlacierBlock:        big.NewInt(0),
			BerlinBlock:             big.NewInt(0),
			LondonBlock:             big.NewInt(0),
			ArrowGlacierBlock:       big.NewInt(0),
			GrayGlacierBlock:        big.NewInt(0),
			MergeNetsplitBlock:      big.NewInt(0),
			ShanghaiTime:            u64(0),
			TerminalTotalDifficulty: big.NewInt(0),
			Ethash:                  new(params.EthashConfig),
		}
	}

	if cancun {
		config.CancunTime = u64(0)
		config.BlobScheduleConfig = &params.BlobScheduleConfig{
			Cancun: &params.BlobConfig{
				Target:         3,
				Max:            6,
				UpdateFraction: params.DefaultCancunBlobConfig.UpdateFraction,
			},
		}
	}

	gspec := &core.Genesis{
		Config:     config,
		Alloc:      types.GenesisAlloc{testAddr: {Balance: big.NewInt(100_000_000_000_000_000)}},
		Difficulty: common.Big0,
	}
	chain, _ := core.NewBlockChain(db, gspec, engine, nil)

	_, bs, _ := core.GenerateChainWithGenesis(gspec, engine, blocks, generator)
	if _, err := chain.InsertChain(bs); err != nil {
		panic(err)
	}
	for _, block := range bs {
		chain.TrieDB().Commit(block.Root(), false)
	}
	txconfig := legacypool.DefaultConfig
	txconfig.Journal = "" // Don't litter the disk with test journals

	storage, _ := os.MkdirTemp("", "blobpool-")
	defer os.RemoveAll(storage)

	blobPool := blobpool.New(blobpool.Config{Datadir: storage}, chain, nil)
	legacyPool := legacypool.New(txconfig, chain)
	txpool, _ := txpool.New(txconfig.PriceLimit, chain, []txpool.SubPool{legacyPool, blobPool})

	return &testBackend{
		db:       db,
		chain:    chain,
		txpool:   txpool,
		blobpool: blobPool,
	}
}

// close tears down the transaction pool and chain behind the mock backend.
func (b *testBackend) close() {
	b.txpool.Close()
	b.chain.Stop()
}

func (b *testBackend) Chain() *core.BlockChain { return b.chain }
func (b *testBackend) TxPool() TxPool          { return b.txpool }
func (b *testBackend) BlobPool() BlobPool      { return b.blobpool }

func (b *testBackend) RunPeer(peer *Peer, handler Handler) error {
	// Normally the backend would do peer maintenance and handshakes. All that
	// is omitted and we will just give control back to the handler.
	return handler(peer)
}
func (b *testBackend) PeerInfo(enode.ID) interface{} { panic("not implemented") }

func (b *testBackend) AcceptTxs() bool {
	return true
	//panic("data processing tests should be done in the handler package")
}
func (b *testBackend) Handle(*Peer, Packet) error {
	return nil
	//panic("data processing tests should be done in the handler package")
}

// Tests that block headers can be retrieved from a remote chain based on user queries.
func TestGetBlockHeaders69(t *testing.T) { testGetBlockHeaders(t, ETH69) }

func testGetBlockHeaders(t *testing.T, protocol uint) {
	t.Parallel()

	backend := newTestBackend(maxHeadersServe + 15)
	defer backend.close()

	peer, _ := newTestPeer("peer", protocol, backend)
	defer peer.close()

	// Create a "random" unknown hash for testing
	var unknown common.Hash
	for i := range unknown {
		unknown[i] = byte(i)
	}
	getHashes := func(from, limit uint64) (hashes []common.Hash) {
		for i := uint64(0); i < limit; i++ {
			hashes = append(hashes, backend.chain.GetCanonicalHash(from-1-i))
		}
		return hashes
	}
	// Create a batch of tests for various scenarios
	limit := uint64(maxHeadersServe)
	tests := []struct {
		query  *GetBlockHeadersRequest // The query to execute for header retrieval
		expect []common.Hash           // The hashes of the block whose headers are expected
	}{
		// A single random block should be retrievable by hash
		{
			&GetBlockHeadersRequest{Origin: HashOrNumber{Hash: backend.chain.GetBlockByNumber(limit / 2).Hash()}, Amount: 1},
			[]common.Hash{backend.chain.GetBlockByNumber(limit / 2).Hash()},
		},
		// A single random block should be retrievable by number
		{
			&GetBlockHeadersRequest{Origin: HashOrNumber{Number: limit / 2}, Amount: 1},
			[]common.Hash{backend.chain.GetBlockByNumber(limit / 2).Hash()},
		},
		// Multiple headers should be retrievable in both directions
		{
			&GetBlockHeadersRequest{Origin: HashOrNumber{Number: limit / 2}, Amount: 3},
			[]common.Hash{
				backend.chain.GetBlockByNumber(limit / 2).Hash(),
				backend.chain.GetBlockByNumber(limit/2 + 1).Hash(),
				backend.chain.GetBlockByNumber(limit/2 + 2).Hash(),
			},
		}, {
			&GetBlockHeadersRequest{Origin: HashOrNumber{Number: limit / 2}, Amount: 3, Reverse: true},
			[]common.Hash{
				backend.chain.GetBlockByNumber(limit / 2).Hash(),
				backend.chain.GetBlockByNumber(limit/2 - 1).Hash(),
				backend.chain.GetBlockByNumber(limit/2 - 2).Hash(),
			},
		},
		// Multiple headers with skip lists should be retrievable
		{
			&GetBlockHeadersRequest{Origin: HashOrNumber{Number: limit / 2}, Skip: 3, Amount: 3},
			[]common.Hash{
				backend.chain.GetBlockByNumber(limit / 2).Hash(),
				backend.chain.GetBlockByNumber(limit/2 + 4).Hash(),
				backend.chain.GetBlockByNumber(limit/2 + 8).Hash(),
			},
		}, {
			&GetBlockHeadersRequest{Origin: HashOrNumber{Number: limit / 2}, Skip: 3, Amount: 3, Reverse: true},
			[]common.Hash{
				backend.chain.GetBlockByNumber(limit / 2).Hash(),
				backend.chain.GetBlockByNumber(limit/2 - 4).Hash(),
				backend.chain.GetBlockByNumber(limit/2 - 8).Hash(),
			},
		},
		// The chain endpoints should be retrievable
		{
			&GetBlockHeadersRequest{Origin: HashOrNumber{Number: 0}, Amount: 1},
			[]common.Hash{backend.chain.GetBlockByNumber(0).Hash()},
		},
		{
			&GetBlockHeadersRequest{Origin: HashOrNumber{Number: backend.chain.CurrentBlock().Number.Uint64()}, Amount: 1},
			[]common.Hash{backend.chain.CurrentBlock().Hash()},
		},
		{ // If the peer requests a bit into the future, we deliver what we have
			&GetBlockHeadersRequest{Origin: HashOrNumber{Number: backend.chain.CurrentBlock().Number.Uint64()}, Amount: 10},
			[]common.Hash{backend.chain.CurrentBlock().Hash()},
		},
		// Ensure protocol limits are honored
		{
			&GetBlockHeadersRequest{Origin: HashOrNumber{Number: backend.chain.CurrentBlock().Number.Uint64() - 1}, Amount: limit + 10, Reverse: true},
			getHashes(backend.chain.CurrentBlock().Number.Uint64(), limit),
		},
		// Check that requesting more than available is handled gracefully
		{
			&GetBlockHeadersRequest{Origin: HashOrNumber{Number: backend.chain.CurrentBlock().Number.Uint64() - 4}, Skip: 3, Amount: 3},
			[]common.Hash{
				backend.chain.GetBlockByNumber(backend.chain.CurrentBlock().Number.Uint64() - 4).Hash(),
				backend.chain.GetBlockByNumber(backend.chain.CurrentBlock().Number.Uint64()).Hash(),
			},
		}, {
			&GetBlockHeadersRequest{Origin: HashOrNumber{Number: 4}, Skip: 3, Amount: 3, Reverse: true},
			[]common.Hash{
				backend.chain.GetBlockByNumber(4).Hash(),
				backend.chain.GetBlockByNumber(0).Hash(),
			},
		},
		// Check that requesting more than available is handled gracefully, even if mid skip
		{
			&GetBlockHeadersRequest{Origin: HashOrNumber{Number: backend.chain.CurrentBlock().Number.Uint64() - 4}, Skip: 2, Amount: 3},
			[]common.Hash{
				backend.chain.GetBlockByNumber(backend.chain.CurrentBlock().Number.Uint64() - 4).Hash(),
				backend.chain.GetBlockByNumber(backend.chain.CurrentBlock().Number.Uint64() - 1).Hash(),
			},
		}, {
			&GetBlockHeadersRequest{Origin: HashOrNumber{Number: 4}, Skip: 2, Amount: 3, Reverse: true},
			[]common.Hash{
				backend.chain.GetBlockByNumber(4).Hash(),
				backend.chain.GetBlockByNumber(1).Hash(),
			},
		},
		// Check a corner case where requesting more can iterate past the endpoints
		{
			&GetBlockHeadersRequest{Origin: HashOrNumber{Number: 2}, Amount: 5, Reverse: true},
			[]common.Hash{
				backend.chain.GetBlockByNumber(2).Hash(),
				backend.chain.GetBlockByNumber(1).Hash(),
				backend.chain.GetBlockByNumber(0).Hash(),
			},
		},
		// Check a corner case where skipping causes overflow with reverse=false
		{
			&GetBlockHeadersRequest{Origin: HashOrNumber{Number: 1}, Amount: 2, Reverse: false, Skip: math.MaxUint64 - 1},
			[]common.Hash{
				backend.chain.GetBlockByNumber(1).Hash(),
			},
		},
		// Check a corner case where skipping causes overflow with reverse=true
		{
			&GetBlockHeadersRequest{Origin: HashOrNumber{Number: 1}, Amount: 2, Reverse: true, Skip: math.MaxUint64 - 1},
			[]common.Hash{
				backend.chain.GetBlockByNumber(1).Hash(),
			},
		},
		// Check another corner case where skipping causes overflow with reverse=false
		{
			&GetBlockHeadersRequest{Origin: HashOrNumber{Number: 1}, Amount: 2, Reverse: false, Skip: math.MaxUint64},
			[]common.Hash{
				backend.chain.GetBlockByNumber(1).Hash(),
			},
		},
		// Check another corner case where skipping causes overflow with reverse=true
		{
			&GetBlockHeadersRequest{Origin: HashOrNumber{Number: 1}, Amount: 2, Reverse: true, Skip: math.MaxUint64},
			[]common.Hash{
				backend.chain.GetBlockByNumber(1).Hash(),
			},
		},
		// Check a corner case where skipping overflow loops back into the chain start
		{
			&GetBlockHeadersRequest{Origin: HashOrNumber{Hash: backend.chain.GetBlockByNumber(3).Hash()}, Amount: 2, Reverse: false, Skip: math.MaxUint64 - 1},
			[]common.Hash{
				backend.chain.GetBlockByNumber(3).Hash(),
			},
		},
		// Check a corner case where skipping overflow loops back to the same header
		{
			&GetBlockHeadersRequest{Origin: HashOrNumber{Hash: backend.chain.GetBlockByNumber(1).Hash()}, Amount: 2, Reverse: false, Skip: math.MaxUint64},
			[]common.Hash{
				backend.chain.GetBlockByNumber(1).Hash(),
			},
		},
		// Check that non existing headers aren't returned
		{
			&GetBlockHeadersRequest{Origin: HashOrNumber{Hash: unknown}, Amount: 1},
			[]common.Hash{},
		}, {
			&GetBlockHeadersRequest{Origin: HashOrNumber{Number: backend.chain.CurrentBlock().Number.Uint64() + 1}, Amount: 1},
			[]common.Hash{},
		},
	}
	// Run each of the tests and verify the results against the chain
	for i, tt := range tests {
		// Collect the headers to expect in the response
		var headers []*types.Header
		for _, hash := range tt.expect {
			headers = append(headers, backend.chain.GetBlockByHash(hash).Header())
		}
		// Send the hash request and verify the response
		p2p.Send(peer.app, GetBlockHeadersMsg, &GetBlockHeadersPacket{
			RequestId:              123,
			GetBlockHeadersRequest: tt.query,
		})
		if err := p2p.ExpectMsg(peer.app, BlockHeadersMsg, &BlockHeadersPacket{
			RequestId: 123,
			List:      encodeRL(headers),
		}); err != nil {
			t.Errorf("test %d: headers mismatch: %v", i, err)
		}
		// If the test used number origins, repeat with hashes as the too
		if tt.query.Origin.Hash == (common.Hash{}) {
			if origin := backend.chain.GetBlockByNumber(tt.query.Origin.Number); origin != nil {
				tt.query.Origin.Hash, tt.query.Origin.Number = origin.Hash(), 0

				p2p.Send(peer.app, GetBlockHeadersMsg, &GetBlockHeadersPacket{
					RequestId:              456,
					GetBlockHeadersRequest: tt.query,
				})
				expected := &BlockHeadersPacket{RequestId: 456, List: encodeRL(headers)}
				if err := p2p.ExpectMsg(peer.app, BlockHeadersMsg, expected); err != nil {
					t.Errorf("test %d by hash: headers mismatch: %v", i, err)
				}
			}
		}
	}
}

// Tests that block contents can be retrieved from a remote chain based on their hashes.
func TestGetBlockBodies69(t *testing.T) { testGetBlockBodies(t, ETH69) }

func testGetBlockBodies(t *testing.T, protocol uint) {
	t.Parallel()

	gen := func(n int, g *core.BlockGen) {
		if n%2 == 0 {
			w := &types.Withdrawal{
				Address: common.Address{0xaa},
				Amount:  42,
			}
			g.AddWithdrawal(w)
		}
	}

	backend := newTestBackendWithGenerator(maxBodiesServe+15, true, false, gen)
	defer backend.close()

	peer, _ := newTestPeer("peer", protocol, backend)
	defer peer.close()

	// Create a batch of tests for various scenarios
	limit := maxBodiesServe
	tests := []struct {
		random    int           // Number of blocks to fetch randomly from the chain
		explicit  []common.Hash // Explicitly requested blocks
		available []bool        // Availability of explicitly requested blocks
		expected  int           // Total number of existing blocks to expect
	}{
		{1, nil, nil, 1},             // A single random block should be retrievable
		{10, nil, nil, 10},           // Multiple random blocks should be retrievable
		{limit, nil, nil, limit},     // The maximum possible blocks should be retrievable
		{limit + 1, nil, nil, limit}, // No more than the possible block count should be returned
		{0, []common.Hash{backend.chain.Genesis().Hash()}, []bool{true}, 1},      // The genesis block should be retrievable
		{0, []common.Hash{backend.chain.CurrentBlock().Hash()}, []bool{true}, 1}, // The chains head block should be retrievable
		{0, []common.Hash{{}}, []bool{false}, 0},                                 // A non existent block should not be returned

		// Existing blocks followed by a non-existing one should stop at the gap
		{0, []common.Hash{
			backend.chain.GetBlockByNumber(1).Hash(),
			backend.chain.GetBlockByNumber(10).Hash(),
			backend.chain.GetBlockByNumber(100).Hash(),
			{},
		}, []bool{true, true, true, false}, 3},

		// A non-existing block at the start should return nothing
		{0, []common.Hash{
			{},
			backend.chain.GetBlockByNumber(1).Hash(),
			backend.chain.GetBlockByNumber(10).Hash(),
		}, []bool{false, true, true}, 0},
	}
	// Run each of the tests and verify the results against the chain
	for i, tt := range tests {
		// Collect the hashes to request, and the response to expect
		var (
			hashes []common.Hash
			bodies []BlockBody
			seen   = make(map[int64]bool)
		)
		for j := 0; j < tt.random; j++ {
			for {
				num := rand.Int63n(int64(backend.chain.CurrentBlock().Number.Uint64()))
				if !seen[num] {
					seen[num] = true

					block := backend.chain.GetBlockByNumber(uint64(num))
					hashes = append(hashes, block.Hash())
					if len(bodies) < tt.expected {
						bodies = append(bodies, encodeBody(block))
					}
					break
				}
			}
		}
		for j, hash := range tt.explicit {
			hashes = append(hashes, hash)
			if tt.available[j] && len(bodies) < tt.expected {
				block := backend.chain.GetBlockByHash(hash)
				bodies = append(bodies, encodeBody(block))
			}
		}

		// Send the hash request and verify the response
		p2p.Send(peer.app, GetBlockBodiesMsg, &GetBlockBodiesPacket{
			RequestId:             123,
			GetBlockBodiesRequest: hashes,
		})
		if err := p2p.ExpectMsg(peer.app, BlockBodiesMsg, &BlockBodiesPacket{
			RequestId: 123,
			List:      encodeRL(bodies),
		}); err != nil {
			t.Fatalf("test %d: bodies mismatch: %v", i, err)
		}
	}
}

func encodeBody(b *types.Block) BlockBody {
	body := BlockBody{
		Transactions: encodeRL([]*types.Transaction(b.Transactions())),
		Uncles:       encodeRL(b.Uncles()),
	}
	if b.Withdrawals() != nil {
		wd := encodeRL([]*types.Withdrawal(b.Withdrawals()))
		body.Withdrawals = &wd
	}
	return body
}

func TestHashBody(t *testing.T) {
	key, _ := crypto.HexToECDSA("8a1f9a8f95be41cd7ccb6168179afb4504aefe388d1e14474d32c45c72ce7b7a")
	signer := types.NewCancunSigner(big.NewInt(1))

	// create block 1
	header := &types.Header{Number: big.NewInt(11)}
	txs := []*types.Transaction{
		types.MustSignNewTx(key, signer, &types.DynamicFeeTx{
			ChainID: big.NewInt(1),
			Nonce:   1,
			Data:    []byte("testing"),
		}),
		types.MustSignNewTx(key, signer, &types.LegacyTx{
			Nonce: 2,
			Data:  []byte("testing"),
		}),
	}
	uncles := []*types.Header{{Number: big.NewInt(10)}}
	body1 := &types.Body{Transactions: txs, Uncles: uncles}
	block1 := types.NewBlock(header, body1, nil, trie.NewStackTrie(nil))

	// create block 2 (has withdrawals)
	header2 := &types.Header{Number: big.NewInt(12)}
	body2 := &types.Body{
		Withdrawals: []*types.Withdrawal{{Index: 10}, {Index: 11}},
	}
	block2 := types.NewBlock(header2, body2, nil, trie.NewStackTrie(nil))

	expectedHashes := BlockBodyHashes{
		TransactionRoots: []common.Hash{block1.TxHash(), block2.TxHash()},
		WithdrawalRoots:  []common.Hash{common.Hash{}, *block2.Header().WithdrawalsHash},
		UncleHashes:      []common.Hash{block1.UncleHash(), block2.UncleHash()},
	}

	// compute hash like protocol handler does
	protocolBodies := []BlockBody{encodeBody(block1), encodeBody(block2)}
	hashes, err := hashBodyParts(protocolBodies)
	if err != nil {
		t.Fatalf("failed to hash body parts: %v", err)
	}
	if !reflect.DeepEqual(hashes, expectedHashes) {
		t.Errorf("wrong hashes: %s", spew.Sdump(hashes))
		t.Logf("expected: %s", spew.Sdump(expectedHashes))
	}
}

func TestBlockBodiesRejectsWrappedLegacyTransaction(t *testing.T) {
	backend := newTestBackend(0)
	defer backend.close()

	peer, handlerErr := newTestPeer("peer", ETH69, backend)
	defer peer.close()

	// Consume the outgoing body request so the dispatcher can finish sending it.
	readErr := make(chan error, 1)
	go func() {
		msg, err := peer.app.ReadMsg()
		if err == nil {
			err = msg.Discard()
		}
		readErr <- err
	}()
	sink := make(chan *Response)
	req, err := peer.RequestBodies([]common.Hash{{1}}, sink)
	if err != nil {
		t.Fatal(err)
	}
	defer req.Close()
	if err := <-readErr; err != nil {
		t.Fatal(err)
	}

	// Stripping the string wrapper leaves the trie value unchanged. The
	// enclosed legacy list starts with a prefix outside the typed range.
	legacy, err := types.NewTx(&types.LegacyTx{}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := rlp.EncodeToBytes(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var body BlockBody
	if err := body.Transactions.AppendRaw(wrapped); err != nil {
		t.Fatal(err)
	}
	if err := p2p.Send(peer.app, BlockBodiesMsg, &BlockBodiesPacket{
		RequestId: req.id,
		List:      encodeRL([]BlockBody{body}),
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-handlerErr:
		if err == nil || !strings.Contains(err.Error(), "invalid typed transaction prefix") {
			t.Fatalf("expected invalid typed transaction error, got %v", err)
		}
	case res := <-sink:
		res.Done <- nil
		t.Fatal("delivered block body with a string-wrapped legacy transaction")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the block body response to be rejected")
	}
}

func TestCheckBodyItemCounts(t *testing.T) {
	// The smallest possible encodings must be accepted.
	txs := []*types.Transaction{
		types.NewTx(&types.LegacyTx{}),
		types.NewTx(&types.AccessListTx{}),
		types.NewTx(&types.DynamicFeeTx{}),
	}
	wds := []*types.Withdrawal{{}, {}}
	for _, tx := range txs {
		enc, _ := tx.MarshalBinary()
		if tx.Type() == types.LegacyTxType && len(enc) != minTxEncodedSize {
			t.Fatalf("minimal legacy tx has size %d, want %d", len(enc), minTxEncodedSize)
		}
	}
	if enc, _ := rlp.EncodeToBytes(wds[0]); len(enc) != minWithdrawalEncodedSize {
		t.Fatalf("minimal withdrawal has size %d, want %d", len(enc), minWithdrawalEncodedSize)
	}
	wdList := encodeRL(wds)
	body := BlockBody{Transactions: encodeRL(txs), Withdrawals: &wdList}
	if err := checkBodyItemCounts(&body); err != nil {
		t.Fatalf("valid body rejected: %v", err)
	}

	// Lists of elements too small to be valid must be rejected.
	var tinyTxs rlp.RawList[*types.Transaction]
	var tinyWds rlp.RawList[*types.Withdrawal]
	for range 1000 {
		tinyTxs.AppendRaw([]byte{0x01})
		tinyWds.AppendRaw([]byte{0x01})
	}
	if err := checkBodyItemCounts(&BlockBody{Transactions: tinyTxs}); err == nil {
		t.Fatal("body with tiny transactions accepted")
	}
	if err := checkBodyItemCounts(&BlockBody{Withdrawals: &tinyWds}); err == nil {
		t.Fatal("body with tiny withdrawals accepted")
	}
}

func TestCheckReceiptItemCounts(t *testing.T) {
	// The smallest possible encodings must be accepted.
	receipts := []*types.Receipt{
		{Type: types.LegacyTxType, Status: types.ReceiptStatusFailed},
		{Type: types.DynamicFeeTxType, Status: types.ReceiptStatusSuccessful},
	}
	for _, tr := range receipts {
		r := newReceipt(tr)
		enc, _ := rlp.EncodeToBytes(&r)
		if len(enc) != minReceiptEncodedSize {
			t.Fatalf("minimal receipt has size %d, want %d", len(enc), minReceiptEncodedSize)
		}
		var dec Receipt
		if err := dec.decode(enc); err != nil {
			t.Fatalf("minimal receipt is not decodable: %v", err)
		}
	}
	if err := checkReceiptItemCounts([]*ReceiptList{NewReceiptList(receipts)}); err != nil {
		t.Fatalf("valid receipts rejected: %v", err)
	}

	// Lists of elements too small to be valid must be rejected. The two-byte
	// element is a list holding a single empty string, which passes the
	// structural checks in EncodeForStorage.
	for _, elem := range [][]byte{{0x01}, {0xc1, 0x80}} {
		var tiny ReceiptList
		for range 1000 {
			tiny.items.AppendRaw(elem)
		}
		if err := checkReceiptItemCounts([]*ReceiptList{&tiny}); err == nil {
			t.Fatalf("receipt list of %d-byte elements accepted", len(elem))
		}
	}
}

// Tests that the transaction receipts can be retrieved based on hashes.
func TestGetBlockReceipts69(t *testing.T) { testGetBlockReceipts(t, ETH69) }

func testGetBlockReceipts(t *testing.T, protocol uint) {
	t.Parallel()

	// Define three accounts to simulate transactions with
	acc1Key, _ := crypto.HexToECDSA("8a1f9a8f95be41cd7ccb6168179afb4504aefe388d1e14474d32c45c72ce7b7a")
	acc2Key, _ := crypto.HexToECDSA("49a7b37aa6f6645917e7b807e9d1c00d4fa71f18343b0d4122a4d2df64dd6fee")
	acc1Addr := crypto.PubkeyToAddress(acc1Key.PublicKey)
	acc2Addr := crypto.PubkeyToAddress(acc2Key.PublicKey)

	signer := types.HomesteadSigner{}
	// Create a chain generator with some simple transactions (blatantly stolen from @fjl/chain_markets_test)
	generator := func(i int, block *core.BlockGen) {
		switch i {
		case 0:
			// In block 1, the test bank sends account #1 some ether.
			tx, _ := types.SignTx(types.NewTransaction(block.TxNonce(testAddr), acc1Addr, big.NewInt(10_000_000_000_000_000), params.TxGas, block.BaseFee(), nil), signer, testKey)
			block.AddTx(tx)
		case 1:
			// In block 2, the test bank sends some more ether to account #1.
			// acc1Addr passes it on to account #2.
			tx1, _ := types.SignTx(types.NewTransaction(block.TxNonce(testAddr), acc1Addr, big.NewInt(1_000_000_000_000_000), params.TxGas, block.BaseFee(), nil), signer, testKey)
			tx2, _ := types.SignTx(types.NewTransaction(block.TxNonce(acc1Addr), acc2Addr, big.NewInt(1_000_000_000_000_000), params.TxGas, block.BaseFee(), nil), signer, acc1Key)
			block.AddTx(tx1)
			block.AddTx(tx2)
		case 2:
			// Block 3 is empty but was mined by account #2.
			block.SetCoinbase(acc2Addr)
			block.SetExtra([]byte("yeehaw"))
		case 3:
			// Block 4 includes blocks 2 and 3 as uncle headers (with modified extra data).
			b2 := block.PrevBlock(1).Header()
			b2.Extra = []byte("foo")
			block.AddUncle(b2)
			b3 := block.PrevBlock(2).Header()
			b3.Extra = []byte("foo")
			block.AddUncle(b3)
		}
	}
	// Assemble the test environment
	backend := newTestBackendWithGenerator(4, false, false, generator)
	defer backend.close()

	peer, _ := newTestPeer("peer", protocol, backend)
	defer peer.close()

	// Collect the hashes to request, and the response to expect
	var (
		hashes   []common.Hash
		receipts rlp.RawList[*ReceiptList]
	)
	for i := uint64(0); i <= backend.chain.CurrentBlock().Number.Uint64(); i++ {
		block := backend.chain.GetBlockByNumber(i)
		hashes = append(hashes, block.Hash())
		br := backend.chain.GetReceiptsByHash(block.Hash())
		receipts.Append(NewReceiptList(br))
	}

	// Send the hash request and verify the response
	p2p.Send(peer.app, GetReceiptsMsg, &GetReceiptsPacket69{
		RequestId:          123,
		GetReceiptsRequest: hashes,
	})
	if err := p2p.ExpectMsg(peer.app, ReceiptsMsg, &ReceiptsPacket69{
		RequestId: 123,
		List:      receipts,
	}); err != nil {
		t.Errorf("receipts mismatch: %v", err)
	}
}

func TestGetBlockPartialReceipts(t *testing.T) { testGetBlockPartialReceipts(t, ETH70) }

func testGetBlockPartialReceipts(t *testing.T, protocol int) {
	// First, generate the chain and overwrite the receipts.
	generator := func(_ int, block *core.BlockGen) {
		for j := 0; j < 5; j++ {
			tx, err := types.SignTx(
				types.NewTransaction(block.TxNonce(testAddr), testAddr, big.NewInt(1000), params.TxGas, block.BaseFee(), nil),
				types.LatestSignerForChainID(params.TestChainConfig.ChainID),
				testKey,
			)
			if err != nil {
				t.Fatalf("failed to sign tx: %v", err)
			}
			block.AddTx(tx)
		}
	}
	backend := newTestBackendWithGenerator(4, true, false, generator)
	defer backend.close()

	blockCutoff := 2
	receiptCutoff := 4

	// Replace the receipts in the database with larger receipts.
	targetBlock := backend.chain.GetBlockByNumber(uint64(blockCutoff))
	receipts := backend.chain.GetReceiptsByHash(targetBlock.Hash())
	receiptSize := params.MaxTxGas / params.LogDataGas // ~2MiB per receipt
	for i := range receipts {
		payload := make([]byte, receiptSize)
		for j := range payload {
			payload[j] = byte(i + j)
		}
		receipts[i].Logs = []*types.Log{
			{
				Address: common.BytesToAddress([]byte{byte(i + 1)}),
				Data:    payload,
			},
		}
	}

	rawdb.WriteReceipts(backend.db, targetBlock.Hash(), targetBlock.NumberU64(), receipts)

	peer, _ := newTestPeer("peer", uint(protocol), backend)
	defer peer.close()

	var (
		hashes         []common.Hash
		partialReceipt []*ReceiptList
	)
	for i := uint64(0); i <= backend.chain.CurrentBlock().Number.Uint64(); i++ {
		block := backend.chain.GetBlockByNumber(i)
		hashes = append(hashes, block.Hash())
	}
	for i := 0; i <= blockCutoff; i++ {
		block := backend.chain.GetBlockByNumber(uint64(i))
		trs := backend.chain.GetReceiptsByHash(block.Hash())
		limit := len(trs)
		if i == blockCutoff {
			limit = receiptCutoff
		}
		partialReceipt = append(partialReceipt, NewReceiptList(trs[:limit]))
	}

	rawPartialReceipt, _ := rlp.EncodeToRawList(partialReceipt)

	p2p.Send(peer.app, GetReceiptsMsg, &GetReceiptsPacket70{
		RequestId:              123,
		FirstBlockReceiptIndex: 0,
		GetReceiptsRequest:     hashes,
	})
	if err := p2p.ExpectMsg(peer.app, ReceiptsMsg, &ReceiptsPacket70{
		RequestId:           123,
		LastBlockIncomplete: true,
		List:                rawPartialReceipt,
	}); err != nil {
		t.Errorf("receipts mismatch: %v", err)
	}

	// Simulate the continued request
	partialReceipt = []*ReceiptList{NewReceiptList(receipts[receiptCutoff:])}
	rawPartialReceipt, _ = rlp.EncodeToRawList(partialReceipt)

	p2p.Send(peer.app, GetReceiptsMsg, &GetReceiptsPacket70{
		RequestId:              123,
		FirstBlockReceiptIndex: uint64(receiptCutoff),
		GetReceiptsRequest:     []common.Hash{hashes[blockCutoff]},
	})

	if err := p2p.ExpectMsg(peer.app, ReceiptsMsg, &ReceiptsPacket70{
		RequestId:           123,
		LastBlockIncomplete: false,
		List:                rawPartialReceipt,
	}); err != nil {
		t.Errorf("receipts mismatch: %v", err)
	}
}

// makeTestBAL creates a BAL with a given address access and balance change,
// and returns its RLP encoding. This is used for injection into the chain DB via
// rawdb.WriteAccessListRLP.
// TODO: Should be deleted when bal is integrated with chain maker.
func makeTestBAL(t *testing.T, addr common.Address) rlp.RawValue {
	cb := bal.NewConstructionBlockAccessList()
	cb.AccountRead(addr)
	cb.BalanceChange(0, addr, uint256.NewInt(1))
	var buf bytes.Buffer
	if err := cb.EncodeRLP(&buf); err != nil {
		t.Fatalf("failed to encode BAL: %v", err)
	}
	return buf.Bytes()
}

// TestGetBlockAccessLists checks serving part of bal exchange
func TestGetBlockAccessLists(t *testing.T) { testGetBlockAccessLists(t, ETH71) }

func testGetBlockAccessLists(t *testing.T, protocol uint) {
	t.Parallel()

	backend := newTestBackend(5)
	defer backend.close()

	peer, _ := newTestPeer("peer", protocol, backend)
	defer peer.close()

	bal1 := makeTestBAL(t, common.Address{0x11})
	bal2 := makeTestBAL(t, common.Address{0x22})

	var (
		hashes []common.Hash
		expect rlp.RawList[rlp.RawValue]
	)
	for i := uint64(0); i <= backend.chain.CurrentBlock().Number.Uint64(); i++ {
		block := backend.chain.GetBlockByNumber(i)
		hashes = append(hashes, block.Hash())
		switch i {
		case 1:
			rawdb.WriteAccessListRLP(backend.db, block.Hash(), i, bal1)
			expect.AppendRaw(bal1)
		case 3:
			rawdb.WriteAccessListRLP(backend.db, block.Hash(), i, bal2)
			expect.AppendRaw(bal2)
		default:
			expect.AppendRaw(rlp.EmptyString)
		}
	}

	p2p.Send(peer.app, GetBlockAccessListsMsg, &GetBlockAccessListsPacket{
		RequestId:                  123,
		GetBlockAccessListsRequest: hashes,
	})
	if err := p2p.ExpectMsg(peer.app, BlockAccessListsMsg, &BlockAccessListPacket{
		RequestId: 123,
		List:      expect,
	}); err != nil {
		t.Errorf("BAL response mismatch: %v", err)
	}
}

// TestBlockAccessListsUnavailableDecode checks that a BlockAccessLists response
// containing the EIP-8159 unavailability marker (RLP empty string).
func TestBlockAccessListsUnavailableDecode(t *testing.T) {
	t.Parallel()

	balRaw := makeTestBAL(t, common.Address{0x11})

	// Assemble a response the way the serving side does, with the middle
	// entry signaled as unavailable.
	var list rlp.RawList[rlp.RawValue]
	list.AppendRaw(balRaw)
	list.AppendRaw(rlp.EmptyString)
	list.AppendRaw(balRaw)

	enc, err := rlp.EncodeToBytes(&BlockAccessListPacket{RequestId: 42, List: list})
	if err != nil {
		t.Fatalf("failed to encode packet: %v", err)
	}
	var packet BlockAccessListPacket
	if err := rlp.DecodeBytes(enc, &packet); err != nil {
		t.Fatalf("failed to decode packet: %v", err)
	}
	bals, err := packet.List.Items()
	if err != nil {
		t.Fatalf("failed to decode BAL entries: %v", err)
	}
	if len(bals) != 3 {
		t.Fatalf("wrong entry count: got %d, want 3", len(bals))
	}
	for i, want := range [][]byte{balRaw, rlp.EmptyString, balRaw} {
		if !bytes.Equal(bals[i], want) {
			t.Errorf("entry %d mismatch: got %x, want %x", i, bals[i], want)
		}
	}
}

type decoder struct {
	msg []byte
}

func (d decoder) Decode(val interface{}) error {
	buffer := bytes.NewBuffer(d.msg)
	s := rlp.NewStream(buffer, uint64(len(d.msg)))
	return s.Decode(val)
}

func (d decoder) Time() time.Time {
	return time.Now()
}

func setup() (*testBackend, *testPeer) {
	// Generate some transactions etc.
	acc1Key, _ := crypto.HexToECDSA("8a1f9a8f95be41cd7ccb6168179afb4504aefe388d1e14474d32c45c72ce7b7a")
	acc2Key, _ := crypto.HexToECDSA("49a7b37aa6f6645917e7b807e9d1c00d4fa71f18343b0d4122a4d2df64dd6fee")
	acc1Addr := crypto.PubkeyToAddress(acc1Key.PublicKey)
	acc2Addr := crypto.PubkeyToAddress(acc2Key.PublicKey)
	signer := types.HomesteadSigner{}
	gen := func(n int, block *core.BlockGen) {
		if n%2 == 0 {
			w := &types.Withdrawal{
				Address: common.Address{0xaa},
				Amount:  42,
			}
			block.AddWithdrawal(w)
		}
		switch n {
		case 0:
			// In block 1, the test bank sends account #1 some ether.
			tx, _ := types.SignTx(types.NewTransaction(block.TxNonce(testAddr), acc1Addr, big.NewInt(10_000_000_000_000_000), params.TxGas, block.BaseFee(), nil), signer, testKey)
			block.AddTx(tx)
		case 1:
			// In block 2, the test bank sends some more ether to account #1.
			// acc1Addr passes it on to account #2.
			tx1, _ := types.SignTx(types.NewTransaction(block.TxNonce(testAddr), acc1Addr, big.NewInt(1_000_000_000_000_000), params.TxGas, block.BaseFee(), nil), signer, testKey)
			tx2, _ := types.SignTx(types.NewTransaction(block.TxNonce(acc1Addr), acc2Addr, big.NewInt(1_000_000_000_000_000), params.TxGas, block.BaseFee(), nil), signer, acc1Key)
			block.AddTx(tx1)
			block.AddTx(tx2)
		case 2:
			// Block 3 is empty but was mined by account #2.
			block.SetCoinbase(acc2Addr)
			block.SetExtra([]byte("yeehaw"))
		}
	}
	backend := newTestBackendWithGenerator(maxBodiesServe+15, true, false, gen)
	peer, _ := newTestPeer("peer", ETH69, backend)
	// Discard all messages
	go func() {
		for {
			msg, err := peer.app.ReadMsg()
			if err == nil {
				msg.Discard()
			}
		}
	}()
	return backend, peer
}

func FuzzEthProtocolHandlers(f *testing.F) {
	handlers := eth70
	backend, peer := setup()
	f.Fuzz(func(t *testing.T, code byte, msg []byte) {
		handler := handlers[uint64(code)%protocolLengths[ETH70]]
		if handler == nil {
			return
		}
		handler(backend, decoder{msg: msg}, peer.Peer)
	})
}

func TestGetPooledTransaction(t *testing.T) {
	t.Run("blobTx", func(t *testing.T) {
		testGetPooledTransaction(t, true)
	})
	t.Run("legacyTx", func(t *testing.T) {
		testGetPooledTransaction(t, false)
	})
}

func testGetPooledTransaction(t *testing.T, blobTx bool) {
	var (
		emptyBlob          = kzg4844.Blob{}
		emptyBlobs         = []kzg4844.Blob{emptyBlob}
		emptyBlobCommit, _ = kzg4844.BlobToCommitment(&emptyBlob)
		emptyCellProof, _  = kzg4844.ComputeCellProofs(&emptyBlob)
		emptyBlobHash      = kzg4844.CalcBlobHashV1(sha256.New(), &emptyBlobCommit)
	)
	backend := newTestBackendWithGenerator(0, true, true, nil)
	defer backend.close()

	peer, _ := newTestPeer("peer", ETH69, backend)
	defer peer.close()

	var (
		tx     *types.Transaction
		err    error
		signer = types.NewCancunSigner(params.TestChainConfig.ChainID)
	)
	if blobTx {
		tx, err = types.SignNewTx(testKey, signer, &types.BlobTx{
			ChainID:    uint256.MustFromBig(params.TestChainConfig.ChainID),
			Nonce:      0,
			GasTipCap:  uint256.NewInt(20_000_000_000),
			GasFeeCap:  uint256.NewInt(21_000_000_000),
			Gas:        21000,
			To:         testAddr,
			BlobHashes: []common.Hash{emptyBlobHash},
			BlobFeeCap: uint256.MustFromBig(common.Big1),
			Sidecar:    types.NewBlobTxSidecar(types.BlobSidecarVersion1, emptyBlobs, []kzg4844.Commitment{emptyBlobCommit}, emptyCellProof),
		})
		if err != nil {
			t.Fatal(err)
		}
	} else {
		tx, err = types.SignTx(
			types.NewTransaction(0, testAddr, big.NewInt(10_000), params.TxGas, big.NewInt(1_000_000_000), nil),
			signer,
			testKey,
		)
		if err != nil {
			t.Fatal(err)
		}
	}
	errs := backend.txpool.Add([]*types.Transaction{tx}, true)
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	// Send the hash request and verify the response
	p2p.Send(peer.app, GetPooledTransactionsMsg, GetPooledTransactionsPacket{
		RequestId:                    123,
		GetPooledTransactionsRequest: []common.Hash{tx.Hash()},
	})
	if err := p2p.ExpectMsg(peer.app, PooledTransactionsMsg, &PooledTransactionsPacket{
		RequestId: 123,
		List:      encodeRL([]*types.Transaction{tx}),
	}); err != nil {
		t.Errorf("pooled transaction mismatch: %v", err)
	}
}

// Tests that pooled transaction retrievals stop after maxPooledTxServe lookups,
// even if the requested hashes are unknown and the response stays empty.
func TestGetPooledTransactionsLookupCap(t *testing.T) {
	backend := newTestBackendWithGenerator(0, true, false, nil)
	defer backend.close()

	signer := types.NewCancunSigner(params.TestChainConfig.ChainID)
	tx, err := types.SignTx(
		types.NewTransaction(0, testAddr, big.NewInt(10_000), params.TxGas, big.NewInt(1_000_000_000), nil),
		signer,
		testKey,
	)
	if err != nil {
		t.Fatal(err)
	}
	if errs := backend.txpool.Add([]*types.Transaction{tx}, true); errs[0] != nil {
		t.Fatal(errs[0])
	}
	// Pad the request with unknown hashes so the known one lands at the given index
	request := func(index int) GetPooledTransactionsRequest {
		query := make(GetPooledTransactionsRequest, index+1)
		for i := range index {
			query[i] = common.BigToHash(big.NewInt(int64(i + 1)))
		}
		query[index] = tx.Hash()
		return query
	}
	if hashes, _ := answerGetPooledTransactions(backend, request(maxPooledTxServe-1), ETH69); len(hashes) != 1 {
		t.Errorf("transaction within lookup cap not served: have %d, want 1", len(hashes))
	}
	if hashes, _ := answerGetPooledTransactions(backend, request(maxPooledTxServe), ETH69); len(hashes) != 0 {
		t.Errorf("transaction beyond lookup cap served: have %d, want 0", len(hashes))
	}
}

func encodeRL[T any](slice []T) rlp.RawList[T] {
	rl, err := rlp.EncodeToRawList(slice)
	if err != nil {
		panic(err)
	}
	return rl
}
