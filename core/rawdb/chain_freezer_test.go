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

package rawdb

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
)

// newTestFreezerChain creates an in-memory chain freezer along with a key-value
// store filled with a canonical chain of the given length.
func newTestFreezerChain(t *testing.T, n int) (*chainFreezer, *nofreezedb, []common.Hash) {
	t.Helper()

	f, err := newChainFreezer("", "", "", false)
	if err != nil {
		t.Fatalf("Failed to create chain freezer: %v", err)
	}
	t.Cleanup(func() { f.Close() })

	var (
		db     = &nofreezedb{KeyValueStore: memorydb.New()}
		hashes []common.Hash
		parent common.Hash
	)
	for i := 0; i < n; i++ {
		block := types.NewBlockWithHeader(&types.Header{
			Number:     big.NewInt(int64(i)),
			ParentHash: parent,
			Extra:      []byte("canonical"),
		})
		WriteBlock(db, block)
		WriteReceipts(db, block.Hash(), block.NumberU64(), nil)
		WriteCanonicalHash(db, block.Hash(), block.NumberU64())

		hashes = append(hashes, block.Hash())
		parent = block.Hash()
	}
	WriteHeadBlockHash(db, parent)
	return f, db, hashes
}

// Tests that the missing canonical hash mappings of a chain segment, with the
// block data still retained, can be restored and the segment frozen afterwards.
func TestChainFreezerRepairCanonicalHashes(t *testing.T) {
	f, db, hashes := newTestFreezerChain(t, 10)

	if _, err := f.freezeRange(db, 0, 2); err != nil {
		t.Fatalf("Failed to freeze blocks: %v", err)
	}
	// Drop the canonical mappings of blocks [4, 6] and inject a side block
	// at height 5 which must not be selected.
	for number := uint64(4); number <= 6; number++ {
		DeleteCanonicalHash(db, number)
	}
	side := types.NewBlockWithHeader(&types.Header{
		Number:     big.NewInt(5),
		ParentHash: hashes[4],
		Extra:      []byte("side"),
	})
	WriteBlock(db, side)

	if _, err := f.freezeRange(db, 3, 8); !errors.Is(err, errCanonicalHashMissing) {
		t.Fatalf("Unexpected freeze error, want %v, got %v", errCanonicalHashMissing, err)
	}
	repaired, err := f.repairCanonicalHashes(db, 3, 8)
	if err != nil {
		t.Fatalf("Failed to repair canonical hashes: %v", err)
	}
	if repaired != 3 {
		t.Fatalf("Unexpected repaired mappings, want %d, got %d", 3, repaired)
	}
	for number := uint64(3); number <= 8; number++ {
		if hash := ReadCanonicalHash(db, number); hash != hashes[number] {
			t.Fatalf("Canonical hash mismatch at %d, want %x, got %x", number, hashes[number], hash)
		}
	}
	if _, err := f.freezeRange(db, 3, 8); err != nil {
		t.Fatalf("Failed to freeze blocks after repair: %v", err)
	}
	// Nothing to repair in a complete range
	if repaired, err := f.repairCanonicalHashes(db, 9, 9); err != nil || repaired != 0 {
		t.Fatalf("Unexpected repair result, repaired: %d, err: %v", repaired, err)
	}
}

// Tests that the canonical hash mappings are left untouched if the gap can't
// be bridged with the local block headers.
func TestChainFreezerRepairCanonicalHashesUnlinked(t *testing.T) {
	// Gap right above the frozen chain, with a header missing in the middle
	f, db, hashes := newTestFreezerChain(t, 10)
	if _, err := f.freezeRange(db, 0, 2); err != nil {
		t.Fatalf("Failed to freeze blocks: %v", err)
	}
	for number := uint64(3); number <= 5; number++ {
		DeleteCanonicalHash(db, number)
	}
	DeleteHeader(db, hashes[4], 4)

	if _, err := f.repairCanonicalHashes(db, 3, 8); err == nil {
		t.Fatal("Expected repair failure with missing header")
	}
	for number := uint64(3); number <= 5; number++ {
		if hash := ReadCanonicalHash(db, number); hash != (common.Hash{}) {
			t.Fatalf("Unexpected canonical hash at %d: %x", number, hash)
		}
	}
	// Gap without any canonical block above it below the chain head
	f, db, _ = newTestFreezerChain(t, 10)
	for number := uint64(7); number <= 9; number++ {
		DeleteCanonicalHash(db, number)
	}
	if _, err := f.repairCanonicalHashes(db, 0, 8); err == nil {
		t.Fatal("Expected repair failure without canonical anchor")
	}
}
