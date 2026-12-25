// Copyright 2024 The go-ethereum Authors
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
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
)

type txMetadata struct {
	sender          common.Address // the sender of the transaction
	id              uint64         // the billy id of transaction
	size            uint64         // the RLP encoded size of transaction (blobs are included)
	sizeWithoutBlob uint64         // the RLP encoded size without blob data (for ETH/72 announcements)
	custody         types.CustodyBitmap
	vhashes         []common.Hash // blob versioned hashes for the transaction
}

// lookup maps blob versioned hashes to transaction hashes that include them,
// transaction hashes to billy entries that include them, transaction hashes
// to the transaction size
type lookup struct {
	blobIndex map[common.Hash]map[common.Hash]struct{} // vhash->txhash
	txIndex   map[common.Hash]*txMetadata              // txhash->meta
}

// newLookup creates a new index for tracking blob to tx; and tx to billy mappings.
func newLookup() *lookup {
	return &lookup{
		blobIndex: make(map[common.Hash]map[common.Hash]struct{}),
		txIndex:   make(map[common.Hash]*txMetadata),
	}
}

// exists returns whether a transaction is already tracked or not.
func (l *lookup) exists(txhash common.Hash) bool {
	_, exists := l.txIndex[txhash]
	return exists
}

// senderOfTx returns the sender of a tracked transaction.
func (l *lookup) senderOfTx(txhash common.Hash) (common.Address, bool) {
	meta, ok := l.txIndex[txhash]
	if !ok {
		return common.Address{}, false
	}
	return meta.sender, true
}

// storeidOfTx returns the datastore storage item id of a transaction.
func (l *lookup) storeidOfTx(txhash common.Hash) (uint64, bool) {
	meta, ok := l.txIndex[txhash]
	if !ok {
		return 0, false
	}
	return meta.id, true
}

// blobHashesOfTx returns the blob versioned hashes for a transaction.
func (l *lookup) blobHashesOfTx(txhash common.Hash) ([]common.Hash, bool) {
	meta, ok := l.txIndex[txhash]
	if !ok {
		return nil, false
	}
	return meta.vhashes, true
}

// blobSource finds a transaction with enough cells to recover the full blob.
func (l *lookup) blobSource(vhash common.Hash) (common.Hash, bool) {
	for tx := range l.blobIndex[vhash] {
		meta := l.txIndex[tx]
		if meta != nil && meta.custody.OneCount() >= kzg4844.DataPerBlob {
			return tx, true
		}
	}
	return common.Hash{}, false
}

// cellSources selects transactions supplying the available columns in mask.
// It prefers a single transaction covering the entire mask. Otherwise, each
// selected transaction adds at least one column, and some columns may remain
// unavailable. The boolean reports whether the blob hash is known, even when
// the source list is empty.
func (l *lookup) cellSources(hash common.Hash, mask types.CustodyBitmap) ([]common.Hash, bool) {
	txs := l.blobIndex[hash]
	if mask == (types.CustodyBitmap{}) {
		return nil, len(txs) > 0
	}
	var (
		missing = mask
		sources []common.Hash
	)
	for tx := range txs {
		meta := l.txIndex[tx]
		if meta == nil {
			continue
		}
		if mask.Difference(meta.custody) == (types.CustodyBitmap{}) {
			return []common.Hash{tx}, true
		}
		if rest := missing.Difference(meta.custody); rest != missing {
			sources = append(sources, tx)
			missing = rest
		}
	}
	return sources, len(txs) > 0
}

// sizeOfTx returns the RLP-encoded size of transaction
func (l *lookup) sizeOfTx(txhash common.Hash) (uint64, bool) {
	meta, ok := l.txIndex[txhash]
	if !ok {
		return 0, false
	}
	return meta.size, true
}

// track inserts a new set of mappings from blob versioned hashes to transaction
// hashes; and from transaction hashes to datastore storage item ids and senders.
func (l *lookup) track(tx *blobTxMeta, sender common.Address) {
	// Map all the blobs to the transaction hash
	for _, vhash := range tx.vhashes {
		if _, ok := l.blobIndex[vhash]; !ok {
			l.blobIndex[vhash] = make(map[common.Hash]struct{})
		}
		l.blobIndex[vhash][tx.hash] = struct{}{} // may be double mapped if a tx contains the same blob twice
	}
	// Map the transaction hash to the datastore id and RLP-encoded transaction size
	l.txIndex[tx.hash] = &txMetadata{
		sender:          sender,
		id:              tx.id,
		size:            tx.size,
		sizeWithoutBlob: tx.sizeWithoutBlob,
		custody:         *tx.custody,
		vhashes:         tx.vhashes,
	}
}

// untrack removes a set of mappings from blob versioned hashes to transaction
// hashes from the blob index.
func (l *lookup) untrack(tx *blobTxMeta) {
	// Unmap the transaction hash from the datastore id
	delete(l.txIndex, tx.hash)

	// Unmap all the blobs from the transaction hash
	for _, vhash := range tx.vhashes {
		delete(l.blobIndex[vhash], tx.hash) // may be double deleted if a tx contains the same blob twice
		if len(l.blobIndex[vhash]) == 0 {
			delete(l.blobIndex, vhash)
		}
	}
}
