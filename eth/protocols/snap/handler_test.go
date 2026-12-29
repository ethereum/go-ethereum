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

package snap

import (
	"bytes"
	"encoding/binary"
	"math/big"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
)

func makeTestBAL(minSize int) *bal.BlockAccessList {
	n := minSize/33 + 1 // 33 bytes per storage read slot in RLP
	access := bal.AccountAccess{
		Address:      common.HexToAddress("0x01"),
		StorageReads: make([]*uint256.Int, n),
	}
	// Use a full-width 32-byte value (top byte 0xff) so each slot still
	// encodes to 33 RLP bytes regardless of the index.
	for i := range access.StorageReads {
		var b [32]byte
		b[0] = 0xff
		binary.BigEndian.PutUint64(b[24:], uint64(i))
		access.StorageReads[i] = new(uint256.Int).SetBytes(b[:])
	}
	return &bal.BlockAccessList{access}
}

// getChainWithBALs creates a minimal test chain with BALs stored for each block.
// It returns the chain, block hashes, and the stored BAL data.
func getChainWithBALs(nBlocks int, balSize int) (*core.BlockChain, []common.Hash, []rlp.RawValue) {
	gspec := &core.Genesis{
		Config: params.MergedTestChainConfig,
		// The config is merged up to the latest fork, so the system contracts it
		// calls into have to be deployed for the generated blocks to be valid.
		Alloc: core.SystemContractAllocs(),
	}
	db := rawdb.NewMemoryDatabase()
	engine := beacon.New(ethash.NewFaker())
	_, blocks, _ := core.GenerateChainWithGenesis(gspec, engine, nBlocks, func(i int, gen *core.BlockGen) {})
	options := &core.BlockChainConfig{
		StateScheme:   rawdb.PathScheme,
		TrieTimeLimit: 5 * time.Minute,
		NoPrefetch:    true,
	}
	bc, err := core.NewBlockChain(db, gspec, engine, options)
	if err != nil {
		panic(err)
	}
	if _, err := bc.InsertChain(blocks); err != nil {
		panic(err)
	}

	// Store BALs for each block
	var (
		hashes []common.Hash
		bals   []rlp.RawValue
	)
	for _, block := range blocks {
		hash := block.Hash()
		number := block.NumberU64()

		// Fill with data based on block number
		bytes, err := rlp.EncodeToBytes(makeTestBAL(balSize))
		if err != nil {
			panic(err)
		}
		rawdb.WriteAccessListRLP(db, hash, number, bytes)
		hashes = append(hashes, hash)
		bals = append(bals, bytes)
	}
	return bc, hashes, bals
}

// TestServiceGetAccessListsQuery verifies that known block hashes return the
// correct BALs with positional correspondence.
func TestServiceGetAccessListsQuery(t *testing.T) {
	t.Parallel()
	bc, hashes, bals := getChainWithBALs(5, 100)
	defer bc.Stop()
	req := &GetAccessListsPacket{
		ID:     1,
		Hashes: hashes,
		Bytes:  softResponseLimit,
	}
	result := ServiceGetAccessListsQuery(bc, req)

	// Verify the results
	if result.Len() != len(hashes) {
		t.Fatalf("expected %d results, got %d", len(hashes), result.Len())
	}
	var (
		index int
		it    = result.ContentIterator()
	)
	for it.Next() {
		if !bytes.Equal(it.Value(), bals[index]) {
			t.Errorf("BAL %d mismatch: got %x, want %x", index, it.Value(), bals[index])
		}
		index++
	}
}

// TestServiceGetAccessListsQueryEmpty verifies that unknown block hashes return
// nil placeholders and that mixed known/unknown hashes preserve alignment.
func TestServiceGetAccessListsQueryEmpty(t *testing.T) {
	t.Parallel()
	bc, hashes, bals := getChainWithBALs(3, 100)
	defer bc.Stop()
	unknown := common.HexToHash("0xdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
	mixed := []common.Hash{hashes[0], unknown, hashes[1], unknown, hashes[2]}
	req := &GetAccessListsPacket{
		ID:     2,
		Hashes: mixed,
		Bytes:  softResponseLimit,
	}
	result := ServiceGetAccessListsQuery(bc, req)

	// Verify length
	if result.Len() != len(mixed) {
		t.Fatalf("expected %d results, got %d", len(mixed), result.Len())
	}

	// Check positional correspondence
	var expectVal = []rlp.RawValue{
		bals[0], rlp.EmptyString, bals[1], rlp.EmptyString, bals[2],
	}
	var (
		index int
		it    = result.ContentIterator()
	)
	for it.Next() {
		if !bytes.Equal(it.Value(), expectVal[index]) {
			t.Errorf("BAL %d mismatch: got %x, want %x", index, it.Value(), expectVal[index])
		}
		index++
	}
}

// TestServiceGetAccessListsQueryCap verifies that requests exceeding
// maxAccessListLookups are capped.
func TestServiceGetAccessListsQueryCap(t *testing.T) {
	t.Parallel()

	bc, _, _ := getChainWithBALs(2, 100)
	defer bc.Stop()

	// Create a request with more hashes than the cap
	hashes := make([]common.Hash, maxAccessListLookups+100)
	for i := range hashes {
		hashes[i] = common.BytesToHash([]byte{byte(i), byte(i >> 8)})
	}
	req := &GetAccessListsPacket{
		ID:     3,
		Hashes: hashes,
		Bytes:  softResponseLimit,
	}
	result := ServiceGetAccessListsQuery(bc, req)

	// Can't get more than maxAccessListLookups results
	if result.Len() > maxAccessListLookups {
		t.Fatalf("expected at most %d results, got %d", maxAccessListLookups, result.Len())
	}
}

// TestServiceGetAccessListsQueryByteLimit verifies that the response stops
// once the byte limit is exceeded. The handler appends the entry that crosses
// the limit before breaking, so the total size will exceed the limit by at
// most one BAL.
func TestServiceGetAccessListsQueryByteLimit(t *testing.T) {
	t.Parallel()

	// The handler will return 3/5 entries (3MB total) then break.
	balSize := 1024 * 1024
	nBlocks := 5
	bc, hashes, _ := getChainWithBALs(nBlocks, balSize)
	defer bc.Stop()
	req := &GetAccessListsPacket{
		ID:     0,
		Hashes: hashes,
		Bytes:  softResponseLimit,
	}
	result := ServiceGetAccessListsQuery(bc, req)

	// Should have stopped before returning all blocks
	if result.Len() >= nBlocks {
		t.Fatalf("expected fewer than %d results due to byte limit, got %d", nBlocks, result.Len())
	}

	// Should have returned at least one
	if result.Len() == 0 {
		t.Fatal("expected at least one result")
	}

	// The total size should exceed the limit (the entry that crosses it is included)
	if result.Size() <= softResponseLimit {
		t.Errorf("total response size %d should exceed soft limit %d (includes one entry past limit)", result.Size(), softResponseLimit)
	}
}

// TestGetAccessListResponseDecoding verifies that an AccessListsPacket
// round-trips through RLP encode/decode, preserving positional
// correspondence and correctly representing absent BALs as empty strings.
func TestGetAccessListResponseDecoding(t *testing.T) {
	t.Parallel()

	// Build two real BALs of different sizes.
	bal1 := makeTestBAL(100)
	bal2 := makeTestBAL(200)
	bytes1, _ := rlp.EncodeToBytes(bal1)
	bytes2, _ := rlp.EncodeToBytes(bal2)

	tests := []struct {
		name   string
		items  []rlp.RawValue // nil entry = unavailable BAL
		counts int            // expected decoded length
	}{
		{
			name:   "all present",
			items:  []rlp.RawValue{bytes1, bytes2},
			counts: 2,
		},
		{
			name:   "all absent",
			items:  []rlp.RawValue{rlp.EmptyString, rlp.EmptyString, rlp.EmptyString},
			counts: 3,
		},
		{
			name:   "mixed present and absent",
			items:  []rlp.RawValue{bytes1, rlp.EmptyString, bytes2, rlp.EmptyString},
			counts: 4,
		},
		{
			name:   "empty response",
			items:  []rlp.RawValue{},
			counts: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Build the packet using Append.
			var orig AccessListsPacket
			orig.ID = 42
			for _, item := range tt.items {
				if err := orig.AccessLists.AppendRaw(item); err != nil {
					t.Fatalf("AppendRaw failed: %v", err)
				}
			}

			// Encode -> Decode round-trip.
			enc, err := rlp.EncodeToBytes(&orig)
			if err != nil {
				t.Fatalf("encode failed: %v", err)
			}
			var dec AccessListsPacket
			if err := rlp.DecodeBytes(enc, &dec); err != nil {
				t.Fatalf("decode failed: %v", err)
			}

			// Verify ID preserved.
			if dec.ID != orig.ID {
				t.Fatalf("ID mismatch: got %d, want %d", dec.ID, orig.ID)
			}

			// Verify element count.
			if dec.AccessLists.Len() != tt.counts {
				t.Fatalf("length mismatch: got %d, want %d", dec.AccessLists.Len(), tt.counts)
			}

			// Verify each element positionally.
			it := dec.AccessLists.ContentIterator()
			for i, want := range tt.items {
				if !it.Next() {
					t.Fatalf("iterator exhausted at index %d", i)
				}
				got := it.Value()
				if !bytes.Equal(got, want) {
					t.Errorf("element %d: got %x, want %x", i, got, want)
				}
				if !bytes.Equal(got, rlp.EmptyString) {
					obj := new(bal.BlockAccessList)
					if err := rlp.DecodeBytes(got, obj); err != nil {
						t.Fatalf("decode failed: %v", err)
					}
					if bytes.Equal(got, bytes1) && !reflect.DeepEqual(obj, bal1) {
						t.Fatalf("decode failed: got %x, want %x", obj, bal1)
					}
					if bytes.Equal(got, bytes2) && !reflect.DeepEqual(obj, bal2) {
						t.Fatalf("decode failed: got %x, want %x", obj, bal2)
					}
				}
			}
			if it.Next() {
				t.Error("iterator has extra elements after expected end")
			}
		})
	}
}

type storageCountingDB struct {
	ethdb.Database
	storageIterCalls atomic.Int64
}

func (db *storageCountingDB) NewIterator(prefix []byte, start []byte) ethdb.Iterator {
	if bytes.HasPrefix(prefix, rawdb.SnapshotStoragePrefix) {
		db.storageIterCalls.Add(1)
	}
	return db.Database.NewIterator(prefix, start)
}

type captureMsgRW struct {
	code     uint64
	data     []byte
	sentCode uint64
	sentData []byte
	writes   int
}

func (rw *captureMsgRW) ReadMsg() (p2p.Msg, error) {
	return p2p.Msg{
		Code:       rw.code,
		Size:       uint32(len(rw.data)),
		Payload:    bytes.NewReader(rw.data),
		ReceivedAt: time.Now(),
	}, nil
}

func (rw *captureMsgRW) WriteMsg(msg p2p.Msg) error {
	rw.sentCode = msg.Code
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(msg.Payload); err != nil {
		return err
	}
	rw.sentData = buf.Bytes()
	rw.writes++
	return nil
}

func getChainWithStorage(t *testing.T, baseDB ethdb.Database, nBlocks int) (*core.BlockChain, *storageCountingDB, []common.Hash) {
	t.Helper()
	cdb := &storageCountingDB{Database: baseDB}

	alloc := core.SystemContractAllocs()
	var contractHashes []common.Hash
	for i := 1; i <= 16; i++ {
		var addrBytes [20]byte
		addrBytes[0] = 0xaa
		binary.BigEndian.PutUint64(addrBytes[12:], uint64(i))
		addr := common.BytesToAddress(addrBytes[:])
		storage := make(map[common.Hash]common.Hash)
		for s := 1; s <= 2; s++ {
			var k, v [32]byte
			binary.BigEndian.PutUint64(k[24:], uint64(s))
			binary.BigEndian.PutUint64(v[24:], uint64(i*100+s))
			storage[common.BytesToHash(k[:])] = common.BytesToHash(v[:])
		}
		alloc[addr] = types.Account{
			Balance: big.NewInt(1),
			Storage: storage,
		}
		contractHashes = append(contractHashes, crypto.Keccak256Hash(addr[:]))
	}
	gspec := &core.Genesis{
		Config: params.MergedTestChainConfig,
		Alloc:  alloc,
	}
	engine := beacon.New(ethash.NewFaker())
	_, blocks, _ := core.GenerateChainWithGenesis(gspec, engine, nBlocks, func(i int, gen *core.BlockGen) {})

	options := &core.BlockChainConfig{
		StateScheme:   rawdb.PathScheme,
		TrieTimeLimit: 5 * time.Minute,
		NoPrefetch:    true,
	}
	bc, err := core.NewBlockChain(cdb, gspec, engine, options)
	if err != nil {
		t.Fatalf("NewBlockChain failed: %v", err)
	}
	if _, err := bc.InsertChain(blocks); err != nil {
		bc.Stop()
		t.Fatalf("InsertChain failed: %v", err)
	}
	return bc, cdb, contractHashes
}

// TestServiceGetStorageRangesQueryCap verifies that a snap/1 GetStorageRanges
// request stuffed with empty/unknown accounts caps the number of storage
// iterator lookups instead of iterating through all accounts in the packet.
func TestServiceGetStorageRangesQueryCap(t *testing.T) {
	t.Parallel()

	bc, cdb, contractHashes := getChainWithStorage(t, rawdb.NewMemoryDatabase(), 4)
	defer bc.Stop()

	const expectedCap = 1024
	const totalAccounts = expectedCap + 4096

	accounts := make([]common.Hash, totalAccounts)
	for i := range accounts {
		var b [32]byte
		binary.BigEndian.PutUint64(b[24:], uint64(i+1))
		accounts[i] = crypto.Keccak256Hash(b[:])
	}
	// Place one real contract inside the cap and one beyond the cap.
	accounts[expectedCap-1] = contractHashes[0]
	accounts[expectedCap] = contractHashes[1]

	req := &GetStorageRangesPacket{
		ID:       7,
		Root:     bc.CurrentBlock().Root,
		Accounts: accounts,
		Bytes:    softResponseLimit,
	}
	encoded, err := rlp.EncodeToBytes(req)
	if err != nil {
		t.Fatalf("rlp encode failed: %v", err)
	}
	if len(encoded) > maxMessageSize {
		t.Fatalf("encoded packet exceeds maxMessageSize: %d > %d", len(encoded), maxMessageSize)
	}

	rw := &captureMsgRW{code: GetStorageRangesMsg, data: encoded}
	peer := NewFakePeer(SNAP1, "cap-peer", rw)

	cdb.storageIterCalls.Store(0)
	if err := HandleMessage(&dummyBackend{bc}, peer); err != nil {
		t.Fatalf("HandleMessage returned error: %v", err)
	}
	if rw.writes != 1 || rw.sentCode != StorageRangesMsg {
		t.Fatalf("unexpected response write count=%d code=%d", rw.writes, rw.sentCode)
	}
	var resp StorageRangesPacket
	if err := rlp.DecodeBytes(rw.sentData, &resp); err != nil {
		t.Fatalf("decode response failed: %v", err)
	}
	if got := cdb.storageIterCalls.Load(); got > expectedCap {
		t.Fatalf("GetStorageRanges executed %d storage iterator lookups for %d accounts (cap=%d, served=%d)", got, totalAccounts, expectedCap, len(resp.Slots))
	}
	if len(resp.Slots) != 1 {
		t.Fatalf("expected exactly 1 contract served within cap, got %d", len(resp.Slots))
	}
}

// TestServiceGetStorageRangesQueryHonest verifies legitimate snap/1
// GetStorageRanges queries (multi-account batch up to cap and large-contract
// origin/limit range query with Merkle proof) continue to work normally.
func TestServiceGetStorageRangesQueryHonest(t *testing.T) {
	t.Parallel()

	bc, cdb, contractHashes := getChainWithStorage(t, rawdb.NewMemoryDatabase(), 4)
	defer bc.Stop()

	// 1. Multi-account request matching Geth's own snap syncer (512 accounts).
	accounts := make([]common.Hash, 512)
	for i := range accounts {
		var b [32]byte
		binary.BigEndian.PutUint64(b[24:], uint64(i+10000))
		accounts[i] = crypto.Keccak256Hash(b[:])
	}
	copy(accounts[:len(contractHashes)], contractHashes)

	req := &GetStorageRangesPacket{
		ID:       9,
		Root:     bc.CurrentBlock().Root,
		Accounts: accounts,
		Bytes:    softResponseLimit,
	}
	encoded, err := rlp.EncodeToBytes(req)
	if err != nil {
		t.Fatalf("rlp encode failed: %v", err)
	}
	rw := &captureMsgRW{code: GetStorageRangesMsg, data: encoded}
	peer := NewFakePeer(SNAP1, "honest-peer", rw)

	cdb.storageIterCalls.Store(0)
	if err := HandleMessage(&dummyBackend{bc}, peer); err != nil {
		t.Fatalf("HandleMessage returned error: %v", err)
	}
	var resp StorageRangesPacket
	if err := rlp.DecodeBytes(rw.sentData, &resp); err != nil {
		t.Fatalf("decode response failed: %v", err)
	}
	if len(resp.Slots) != len(contractHashes) {
		t.Fatalf("expected %d account slot sets, got %d", len(contractHashes), len(resp.Slots))
	}
	for i, slots := range resp.Slots {
		if len(slots) != 2 {
			t.Fatalf("account %d: expected 2 slots, got %d", i, len(slots))
		}
	}
	if len(resp.Proof) != 0 {
		t.Fatalf("expected empty proof for uncapped multi-account response, got %d nodes", len(resp.Proof))
	}

	// 2. Single-account large-contract range query with Origin/Limit returns proof.
	rangeReq := &GetStorageRangesPacket{
		ID:       10,
		Root:     bc.CurrentBlock().Root,
		Accounts: []common.Hash{contractHashes[0]},
		Origin:   common.BytesToHash([]byte{0x01}).Bytes(),
		Limit:    common.MaxHash.Bytes(),
		Bytes:    softResponseLimit,
	}
	rangeEnc, err := rlp.EncodeToBytes(rangeReq)
	if err != nil {
		t.Fatalf("rlp encode rangeReq failed: %v", err)
	}
	rw2 := &captureMsgRW{code: GetStorageRangesMsg, data: rangeEnc}
	peer2 := NewFakePeer(SNAP1, "honest-range-peer", rw2)
	if err := HandleMessage(&dummyBackend{bc}, peer2); err != nil {
		t.Fatalf("HandleMessage rangeReq returned error: %v", err)
	}
	var rangeResp StorageRangesPacket
	if err := rlp.DecodeBytes(rw2.sentData, &rangeResp); err != nil {
		t.Fatalf("decode rangeResp failed: %v", err)
	}
	if len(rangeResp.Proof) == 0 {
		t.Fatalf("expected Merkle proof for non-zero origin storage range query")
	}
}
