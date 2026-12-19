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

package blobpool

import (
	"context"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
)

// cellSet holds the available cells of one blob by column. A set and its
// contents are immutable once published to the cache.
type cellSet struct {
	custody types.CustodyBitmap
	cells   [kzg4844.CellsPerBlob]*kzg4844.Cell
	proofs  [kzg4844.CellsPerBlob]*kzg4844.Proof
}

// copy returns the requested columns detached from cache storage.
func (s *cellSet) copy(mask types.CustodyBitmap) *cellSet {
	out := &cellSet{
		custody: s.custody.Intersection(mask),
	}
	for _, column := range out.custody.Indices() {
		cell := *s.cells[column]
		out.cells[column] = &cell

		if p := s.proofs[column]; p != nil {
			proof := *p
			out.proofs[column] = &proof
		}
	}
	return out
}

// cellBatch has one entry per requested hash. A nil set denotes an unknown
// blob. A known blob can have no cells in common with the requested mask.
type cellBatch map[common.Hash]*cellSet

func newCellBatch(hashes []common.Hash) cellBatch {
	batch := make(cellBatch, len(hashes))
	for _, hash := range hashes {
		batch[hash] = nil
	}
	return batch
}

// fillCells looks up missing columns for one hash.
func (p *BlobPool) fillCells(ctx context.Context, batch cellBatch, hash common.Hash, mask types.CustodyBitmap) {
	var (
		set     = batch[hash]
		missing = mask
	)
	if set != nil {
		missing = mask.Difference(set.custody)
		if missing == (types.CustodyBitmap{}) {
			return
		}
	}
	p.lock.RLock()
	sources, known := p.lookup.cellSources(hash, missing)
	p.lock.RUnlock()

	if known && set == nil && len(sources) == 0 {
		batch[hash] = new(cellSet)
	}
	for _, source := range sources {
		if ctx.Err() != nil {
			return
		}
		// Each transaction read also supplies cells for the other
		// requested blobs it contains.
		if tx := p.readBlobTx(source); tx != nil {
			batch.add(tx, mask)
		}
	}
}

// add copies only newly available columns. Cells are packed in custody order,
// whereas proofs are indexed by the original column number.
func (batch cellBatch) add(tx *BlobTxForPool, mask types.CustodyBitmap) {
	var (
		sc      = tx.CellSidecar
		columns = sc.Custody.Indices()
	)
	for i, hash := range tx.Tx.BlobHashes() {
		prev, wanted := batch[hash]
		if !wanted {
			continue
		}
		if (i+1)*len(columns) > len(sc.Cells) {
			continue
		}
		var (
			next cellSet
			add  = mask.Intersection(sc.Custody)
		)
		if prev != nil {
			add = add.Difference(prev.custody)
			if add == (types.CustodyBitmap{}) {
				continue
			}
			next = *prev
		}
		for j, column := range columns {
			if !add.IsSet(column) {
				continue
			}
			cell := sc.Cells[i*len(columns)+j]
			next.cells[column] = &cell

			if pos := i*kzg4844.CellProofsPerBlob + int(column); pos < len(sc.Proofs) {
				proof := sc.Proofs[pos]
				next.proofs[column] = &proof
			}
		}
		next.custody = next.custody.Union(add)
		batch[hash] = &next
	}
}

// getCells completes a batch and restores request order, including repeated hashes.
func (p *BlobPool) getCells(batch cellBatch, hashes []common.Hash, mask types.CustodyBitmap) ([][]*kzg4844.Cell, [][]*kzg4844.Proof, error) {
	for hash := range batch {
		p.fillCells(context.Background(), batch, hash, mask)
	}
	var (
		cells   = make([][]*kzg4844.Cell, len(hashes))
		proofs  = make([][]*kzg4844.Proof, len(hashes))
		columns = mask.Indices()
		first   = make(map[common.Hash]int, len(batch))
	)
	for i, hash := range hashes {
		set := batch[hash]
		if set == nil {
			continue
		}
		if j, ok := first[hash]; ok {
			cells[i], proofs[i] = cells[j], proofs[j]
			continue
		}
		first[hash] = i

		cells[i] = make([]*kzg4844.Cell, len(columns))
		proofs[i] = make([]*kzg4844.Proof, len(columns))
		for j, column := range columns {
			cells[i][j] = set.cells[column]
			proofs[i][j] = set.proofs[column]
		}
	}
	return cells, proofs, nil
}

// GetBlobCells returns the requested cells and proofs in mask order.
func (p *BlobPool) GetBlobCells(vhashes []common.Hash, mask types.CustodyBitmap) ([][]*kzg4844.Cell, [][]*kzg4844.Proof, error) {
	return p.getCells(newCellBatch(vhashes), vhashes, mask)
}
