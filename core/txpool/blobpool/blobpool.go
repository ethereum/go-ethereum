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

// Package blobpool implements the EIP-4844 blob transaction pool.
package blobpool

import (
	"container/heap"
	"errors"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/lru"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/consensus/misc/eip4844"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/billy"
	"github.com/holiman/uint256"
)

const (
	// blobSize is the protocol constrained byte size of a single blob in a
	// transaction. There can be multiple of these embedded into a single tx.
	blobSize = params.BlobTxFieldElementsPerBlob * params.BlobTxBytesPerFieldElement

	// txAvgSize is an approximate byte size of a transaction metadata to avoid
	// tiny overflows causing all txs to move a shelf higher, wasting disk space.
	txAvgSize = 4 * 1024

	// txBlobOverhead is an approximation of the overhead that an additional blob
	// has on transaction size. This is added to the slotter to avoid tiny
	// overflows causing all txs to move a shelf higher, wasting disk space. A
	// small buffer is added to the proof overhead.
	txBlobOverhead = uint32(kzg4844.CellProofsPerBlob*len(kzg4844.Proof{}) + 64)

	// txMaxSize is the maximum size a single transaction can have, including the
	// blobs. Since blob transactions are pulled instead of pushed, and only a
	// small metadata is kept in ram, the rest is on disk, there is no critical
	// limit that should be enforced. Still, capping it to some sane limit can
	// never hurt, which is aligned with maxBlobsPerTx constraint enforced internally.
	txMaxSize = 1024 * 1024

	// maxBlobsPerTx is the maximum number of blobs that a single transaction can
	// carry. We choose a smaller limit than the protocol-permitted MaxBlobsPerBlock
	// in order to ensure network and txpool stability.
	// Note: if you increase this, validation will fail on txMaxSize.
	maxBlobsPerTx = params.BlobTxMaxBlobs

	// maxTxsPerAccount is the maximum number of blob transactions admitted from
	// a single account. The limit is enforced to minimize the DoS potential of
	// a private tx cancelling publicly propagated blobs.
	//
	// Note, transactions resurrected by a reorg are also subject to this limit,
	// so pushing it down too aggressively might make resurrections non-functional.
	maxTxsPerAccount = 16

	// getRLPCacheSize is the byte budget of the cache of encoded
	// GetPooledTransactions responses. It bounds the memory spent on serving
	// the same blob transactions to multiple (legacy) peers.
	getRLPCacheSize = 16 * 1024 * 1024

	// pendingTransactionStore is the subfolder containing the currently queued
	// blob transactions.
	pendingTransactionStore = "queue"

	// limboedTransactionStore is the subfolder containing the currently included
	// but not yet finalized transaction blobs.
	limboedTransactionStore = "limbo"

	// storeVersion is the current slotter layout used for the billy.Database
	// store.
	storeVersion = 1

	// gappedLifetime is the approximate duration for which nonce-gapped transactions
	// are kept before being dropped. Since gapped is only a reorder buffer and it
	// is expected that the original transactions were inserted in the mempool in
	// nonce order, the duration is kept short to avoid DoS vectors.
	gappedLifetime = 1 * time.Minute

	// maxGappedTxs is the maximum number of gapped transactions kept overall.
	// This is a safety limit to avoid DoS vectors.
	maxGapped = 128

	// announceHeadstart is the number of blocks after the next one whose lowest
	// fees a transaction's fee caps must reach for it to be announced, the next
	// block being built on the head or on the head's parent. At 0, fee caps the
	// next block can include are announced, and nothing less. At 1, a transaction
	// held back for its fee caps at one head and released at the head's child is
	// announced at least a block before a block can include it, while the blob
	// fee rules stay the same.
	announceHeadstart = 0
)

var errLegacyTx = errors.New("legacy transaction format")

// blobTxMeta is the minimal subset of types.BlobTx necessary to validate and
// schedule the blob transactions into the following blocks. Only ever add the
// bare minimum needed fields to keep the size down (and thus number of entries
// larger with the same memory consumption).
type blobTxMeta struct {
	hash    common.Hash   // Transaction hash to maintain the lookup table
	vhashes []common.Hash // Blob versioned hashes to maintain the lookup table
	version byte          // Blob transaction version to determine proof type

	announced bool // Whether the tx has been announced to listeners

	id              uint64 // Storage ID in the pool's persistent store
	storageSize     uint32 // Byte size in the pool's persistent store
	size            uint64 // RLP-encoded size of transaction including the attached blob
	sizeWithoutBlob uint64 // RLP-encoded size of transaction without blob data (for ETH/72)

	custody *types.CustodyBitmap

	nonce      uint64       // Needed to prioritize inclusion order within an account
	costCap    *uint256.Int // Needed to validate cumulative balance sufficiency
	execTipCap *uint256.Int // Needed to prioritize inclusion order across accounts and validate replacement price bump
	execFeeCap *uint256.Int // Needed to validate replacement price bump
	blobFeeCap *uint256.Int // Needed to validate replacement price bump
	execGas    uint64       // Needed to check inclusion validity before reading the blob
	blobGas    uint64       // Needed to check inclusion validity before reading the blob

	firstSeen time.Time // Needed to prioritize inclusion order across accounts at equal tips

	basefeeJumps float64 // Absolute number of 1559 fee adjustments needed to reach the tx's fee cap
	blobfeeJumps float64 // Absolute number of 4844 fee adjustments needed to reach the tx's blob fee cap

	evictionExecTip      *uint256.Int // Worst gas tip across all previous nonces
	evictionExecFeeJumps float64      // Worst base fee (converted to fee jumps) across all previous nonces
	evictionBlobFeeJumps float64      // Worse blob fee (converted to fee jumps) across all previous nonces
}

// BlobTxForPool is the storage representation of a blob transaction in the
// blobpool.
type BlobTxForPool struct {
	Tx          *types.Transaction // tx without sidecar
	CellSidecar *types.BlobTxCellSidecar
}

// Sidecar returns BlobTxSidecar of pooled transaction. Since this function
// recovers the blob field in sidecar, it is expansive and needs to be
// avoided if possible. Returns error if recovery fails (e.g. insufficient cells).
func (ptx *BlobTxForPool) sidecar() (*types.BlobTxSidecar, error) {
	sidecar := ptx.CellSidecar
	blobs, err := kzg4844.RecoverBlobs(sidecar.Cells, sidecar.Custody.Indices())
	if err != nil {
		return nil, err
	}
	return types.NewBlobTxSidecar(sidecar.Version, blobs, sidecar.Commitments, sidecar.Proofs), nil
}

// txSize returns the network size of the transaction without reconstructing it.
//
// The blobpool only holds v1 (cell-proof) sidecars: legacy v0 sidecars are no longer
// accepted into the pool, nor served over the wire protocol. The size therefore assumes
// the v1 wire form [tx, version, blobs, commitments, proofs].
func (ptx *BlobTxForPool) txSize() uint64 {
	sidecar := ptx.CellSidecar

	var commitments, proofs uint64
	for i := range sidecar.Commitments {
		commitments += rlp.BytesSize(sidecar.Commitments[i][:])
	}
	for i := range sidecar.Proofs {
		proofs += rlp.BytesSize(sidecar.Proofs[i][:])
	}
	var blob kzg4844.Blob
	blobs := uint64(len(sidecar.Commitments)) * rlp.BytesSize(blob[:])

	version := uint64(rlp.IntSize(uint64(sidecar.Version)))
	return ptx.Tx.Size() + rlp.ListSize(version+rlp.ListSize(blobs)+rlp.ListSize(commitments)+rlp.ListSize(proofs))
}

// txSizeWithoutBlob returns the eth/72 network size, where the blob payload is dropped
// to an empty list and fetched separately via GetCells.
//
// Like txSize, this assumes the v1 wire form: only v1 sidecars live in the pool (v0 is
// no longer accepted or served), so the version byte is always present, only the blob
// payload becomes an empty list [tx, version, [], commitments, proofs].
func (ptx *BlobTxForPool) txSizeWithoutBlob() uint64 {
	sidecar := ptx.CellSidecar

	var commitments, proofs uint64
	for i := range sidecar.Commitments {
		commitments += rlp.BytesSize(sidecar.Commitments[i][:])
	}
	for i := range sidecar.Proofs {
		proofs += rlp.BytesSize(sidecar.Proofs[i][:])
	}
	version := uint64(rlp.IntSize(uint64(sidecar.Version)))
	return ptx.Tx.Size() + rlp.ListSize(version+rlp.ListSize(0)+rlp.ListSize(commitments)+rlp.ListSize(proofs))
}

// ToTx reconstructs a full Transaction with the sidecar attached.
func (ptx *BlobTxForPool) toTx() (*types.Transaction, error) {
	sc, err := ptx.sidecar()
	if err != nil {
		return nil, err
	}
	return ptx.Tx.WithBlobTxSidecar(sc), nil
}

// newBlobTxForPool decomposes a blob transaction into blobTxForPool type.
func newBlobTxForPool(tx *types.Transaction) (*BlobTxForPool, error) {
	sc := tx.BlobTxSidecar()
	if sc == nil {
		return nil, errors.New("missing blob tx sidecar")
	}
	cells, err := kzg4844.ComputeCells(sc.Blobs)
	if err != nil {
		return nil, err
	}
	sidecar := types.BlobTxCellSidecar{
		Version:     sc.Version,
		Commitments: sc.Commitments,
		Proofs:      sc.Proofs,
		Cells:       cells,
		Custody:     types.CustodyBitmapAll,
	}
	return &BlobTxForPool{
		Tx:          tx.WithoutBlobTxSidecar(),
		CellSidecar: &sidecar,
	}, nil
}

// encodeForNetwork transforms stored BlobTxForPool RLP into the network
// transaction encoding for the given eth protocol version. Used for getRLP.
//
// Stored RLP: [type_byte || tx_fields, [version, [cells], [comms], [proofs], custody]]
//
// eth/69, eth/70: [blobs] is recovered from stored cells via kzg.
//
//	V0: type_byte || rlp([tx_fields, [blobs], [comms], [proofs]])
//	V1: type_byte || rlp([tx_fields, version, [blobs], [comms], [proofs]])
//
// eth/72: [blobs] is replaced by an empty list (cells are fetched separately
//
//	      via GetCells).
//	V0: type_byte || rlp([tx_fields, [], [comms], [proofs]])
//	V1: type_byte || rlp([tx_fields, version, [], [comms], [proofs]])
func encodeForNetwork(storedRLP []byte, version uint) ([]byte, error) {
	elems, err := rlp.SplitListValues(storedRLP)
	if err != nil {
		return nil, fmt.Errorf("invalid BlobTxForPool RLP: %w", err)
	}
	if len(elems) < 2 {
		return nil, fmt.Errorf("BlobTxForPool has %d elements, need at least 2", len(elems))
	}

	// 1. Extract tx byte and other tx fields
	txBytes, _, err := rlp.SplitString(elems[0])
	if err != nil {
		return nil, fmt.Errorf("invalid tx bytes: %w", err)
	}
	if len(txBytes) < 2 {
		return nil, errors.New("tx bytes too short")
	}
	typeByte := txBytes[0]
	txRLP := txBytes[1:]

	// 2. Split the nested CellSidecar list.
	sidecarElems, err := rlp.SplitListValues(elems[1])
	if err != nil {
		return nil, fmt.Errorf("invalid CellSidecar RLP: %w", err)
	}
	if len(sidecarElems) < 5 {
		return nil, fmt.Errorf("CellSidecar has %d elements, need at least 5", len(sidecarElems))
	}

	// 3. Find the version of sidecar.
	sidecarVersion, _, err := rlp.SplitUint64(sidecarElems[0])
	if err != nil || sidecarVersion > 255 || sidecarVersion == 0 {
		return nil, fmt.Errorf("invalid version: %w", err)
	}

	// 4. Extract sidecar elements.
	commitmentsRLP := sidecarElems[2]
	proofsRLP := sidecarElems[3]

	// 5. Build the [blobs] field for the wire format.
	var blobsField []byte
	// todo - Didn't use eth.ETH72 due to circular import error in test
	if version >= 72 {
		// eth/72 omits the blob payload; peers fetch cells separately via GetCells.
		blobsField = []byte{0xc0} // RLP-encoded empty list
	} else {
		// eth/69, eth/70 need actual blobs: recover them from stored cells.
		var cells []kzg4844.Cell
		if err := rlp.DecodeBytes(sidecarElems[1], &cells); err != nil {
			return nil, fmt.Errorf("invalid cells RLP: %w", err)
		}
		var custody types.CustodyBitmap
		if err := rlp.DecodeBytes(sidecarElems[4], &custody); err != nil {
			return nil, fmt.Errorf("invalid custody RLP: %w", err)
		}
		blobs, err := kzg4844.RecoverBlobs(cells, custody.Indices())
		if err != nil {
			return nil, fmt.Errorf("failed to recover blobs: %w", err)
		}
		blobsField, err = rlp.EncodeToBytes(blobs)
		if err != nil {
			return nil, fmt.Errorf("failed to encode blobs: %w", err)
		}
	}

	// 6. Reconstruct into the network format.
	outer := [][]byte{txRLP, sidecarElems[0], blobsField, commitmentsRLP, proofsRLP}
	body, err := rlp.MergeListValues(outer)
	if err != nil {
		return nil, err
	}
	// Prepend type byte and wrap as an RLP string.
	inner := make([]byte, 1+len(body))
	inner[0] = typeByte
	copy(inner[1:], body)
	return rlp.EncodeToBytes(inner)
}

// newBlobTxMeta retrieves the indexed metadata fields from a pooled blob
// transaction and assembles a helper struct to track in memory.
func newBlobTxMeta(id uint64, storageSize uint32, ptx *BlobTxForPool) *blobTxMeta {
	meta := &blobTxMeta{
		hash:            ptx.Tx.Hash(),
		vhashes:         ptx.Tx.BlobHashes(),
		version:         ptx.CellSidecar.Version,
		id:              id,
		storageSize:     storageSize,
		size:            ptx.txSize(),
		sizeWithoutBlob: ptx.txSizeWithoutBlob(),
		nonce:           ptx.Tx.Nonce(),
		costCap:         uint256.MustFromBig(ptx.Tx.Cost()),
		execTipCap:      uint256.MustFromBig(ptx.Tx.GasTipCap()),
		execFeeCap:      uint256.MustFromBig(ptx.Tx.GasFeeCap()),
		blobFeeCap:      uint256.MustFromBig(ptx.Tx.BlobGasFeeCap()),
		execGas:         ptx.Tx.Gas(),
		blobGas:         ptx.Tx.BlobGas(),
		firstSeen:       ptx.Tx.Time(),
		custody:         &ptx.CellSidecar.Custody,
	}
	meta.basefeeJumps = dynamicFeeJumps(meta.execFeeCap)
	meta.blobfeeJumps = dynamicBlobFeeJumps(meta.blobFeeCap)

	return meta
}

// updateBlocked updates the total size of transactions blocked by a partial
// transaction from the given account. It should be called after every p.index
// modification.
func (p *BlobPool) updateBlocked(addr common.Address) {
	blockIndex := -1
	for i, m := range p.index[addr] {
		if m.custody.OneCount() < kzg4844.DataPerBlob {
			blockIndex = i
			break
		}
	}
	if blockIndex < 0 {
		p.blocked -= p.blockedAccount[addr]
		delete(p.blockedAccount, addr)
		return
	}
	var bytes uint64
	for _, m := range p.index[addr][blockIndex:] {
		bytes += uint64(m.storageSize)
	}

	p.blocked = p.blocked - p.blockedAccount[addr] + bytes
	p.blockedAccount[addr] = bytes
}

// BlobPool is the transaction pool dedicated to EIP-4844 blob transactions.
//
// Blob transactions are special snowflakes that are designed for a very specific
// purpose (rollups) and are expected to adhere to that specific use case. These
// behavioural expectations allow us to design a transaction pool that is more robust
// (i.e. resending issues) and more resilient to DoS attacks (e.g. replace-flush
// attacks) than the generic tx pool. These improvements will also mean, however,
// that we enforce a significantly more aggressive strategy on entering and exiting
// the pool:
//
//   - Blob transactions are large. With the initial design aiming for 128KB blobs,
//     we must ensure that these only traverse the network the absolute minimum
//     number of times. Broadcasting to sqrt(peers) is out of the question, rather
//     these should only ever be announced and the remote side should request it if
//     it wants to.
//
//   - Block blob-space is limited. With blocks being capped to a few blob txs, we
//     can make use of the very low expected churn rate within the pool. Notably,
//     we should be able to use a persistent disk backend for the pool, solving
//     the tx resend issue that plagues the generic tx pool, as long as there's no
//     artificial churn (i.e. pool wars).
//
//   - Purpose of blobs are layer-2s. Layer-2s are meant to use blob transactions to
//     commit to their own current state, which is independent of Ethereum mainnet
//     (state, txs). This means that there's no reason for blob tx cancellation or
//     replacement, apart from a potential basefee / miner tip adjustment.
//
//   - Replacements are expensive. Given their size, propagating a replacement
//     blob transaction to an existing one should be aggressively discouraged.
//     Whilst generic transactions can start at 1 Wei gas cost and require a 10%
//     fee bump to replace, we suggest requiring a higher min cost (e.g. 1 gwei)
//     and a more aggressive bump (100%).
//
//   - Cancellation is prohibitive. Evicting an already propagated blob tx is a huge
//     DoS vector. As such, a) replacement (higher-fee) blob txs mustn't invalidate
//     already propagated (future) blob txs (cumulative fee); b) nonce-gapped blob
//     txs are disallowed; c) the presence of blob transactions exclude non-blob
//     transactions.
//
//   - Malicious cancellations are possible. Although the pool might prevent txs
//     that cancel blobs, blocks might contain such transaction (malicious miner
//     or flashbotter). The pool should cap the total number of blob transactions
//     per account as to prevent propagating too much data before cancelling it
//     via a normal transaction. It should nonetheless be high enough to support
//     resurrecting reorged transactions. Perhaps 4-16.
//
//   - It is not the role of the blobpool to serve as a storage for limit orders
//     below market: blob transactions with fee caps way below base fee or blob fee.
//     Therefore, the propagation of blob transactions that are far from being
//     includable is suppressed. The pool will only announce a blob transaction once
//     its fee caps reach the lowest fees that a block can have announceHeadstart
//     blocks after the next one (with the next block built on the head, or on its
//     parent if it reorgs the head out), and will delay the announcement of the
//     others until base fee and/or blob fee is reduced.
//
//   - Local txs are meaningless. Mining pools historically used local transactions
//     for payouts or for backdoor deals. With 1559 in place, the basefee usually
//     dominates the final price, so 0 or non-0 tip doesn't change much. Blob txs
//     retain the 1559 2D gas pricing (and introduce on top a dynamic blob gas fee),
//     so locality is moot. With a disk backed blob pool avoiding the resend issue,
//     there's also no need to save own transactions for later.
//
//   - No-blob blob-txs are bad. Theoretically there's no strong reason to disallow
//     blob txs containing 0 blobs. In practice, admitting such txs into the pool
//     breaks the low-churn invariant as blob constraints don't apply anymore. Even
//     though we could accept blocks containing such txs, a reorg would require moving
//     them back into the blob pool, which can break invariants.
//
//   - Dropping blobs needs delay. When normal transactions are included, they
//     are immediately evicted from the pool since they are contained in the
//     including block. Blobs however are not included in the execution chain,
//     so a mini reorg cannot re-pool "lost" blob transactions. To support reorgs,
//     blobs are retained on disk until they are finalised.
//
//   - Blobs can arrive via flashbots. Blocks might contain blob transactions we
//     have never seen on the network. Since we cannot recover them from blocks
//     either, the engine_newPayload needs to give them to us, and we cache them
//     until finality to support reorgs without tx losses.
//
// Whilst some constraints above might sound overly aggressive, the general idea is
// that the blob pool should work robustly for its intended use case and whilst
// anyone is free to use blob transactions for arbitrary non-rollup use cases,
// they should not be allowed to run amok the network.
//
// Implementation wise there are a few interesting design choices:
//
//   - Adding a transaction to the pool blocks until persisted to disk. This is
//     viable because TPS is low (2-4 blobs per block initially, maybe 8-16 at
//     peak), so natural churn is a couple MB per block. Replacements doing O(n)
//     updates are forbidden and transaction propagation is pull based (i.e. no
//     pileup of pending data).
//
//   - When transactions are chosen for inclusion, the primary criteria is the
//     signer tip (and having a basefee/data fee high enough of course). However,
//     same-tip transactions will be split by their basefee/datafee, preferring
//     those that are closer to the current network limits. The idea being that
//     very relaxed ones can be included even if the fees go up, when the closer
//     ones could already be invalid.
//
//   - Because the maximum number of blobs allowed in a block can change per
//     fork, the pool is designed to handle the maximum number of blobs allowed
//     in the chain's latest defined fork -- even if it isn't active. This
//     avoids needing to upgrade the database around the fork boundary.
//
// When the pool eventually reaches saturation, some old transactions - that may
// never execute - will need to be evicted in favor of newer ones. The eviction
// strategy is quite complex:
//
//   - Exceeding capacity evicts the highest-nonce of the account with the lowest
//     paying blob transaction anywhere in the pooled nonce-sequence, as that tx
//     would be executed the furthest in the future and is thus blocking anything
//     after it. The smallest is deliberately not evicted to avoid a nonce-gap.
//
//   - Analogously, if the pool is full, the consideration price of a new tx for
//     evicting an old one is the smallest price in the entire nonce-sequence of
//     the account. This avoids malicious users DoSing the pool with seemingly
//     high paying transactions hidden behind a low-paying blocked one.
//
//   - Since blob transactions have 3 price parameters: execution tip, execution
//     fee cap and data fee cap, there's no singular parameter to create a total
//     price ordering on. What's more, since the base fee and blob fee can move
//     independently of one another, there's no pre-defined way to combine them
//     into a stable order either. This leads to a multi-dimensional problem to
//     solve after every block.
//
//   - The first observation is that comparing 1559 base fees or 4844 blob fees
//     needs to happen in the context of their dynamism. Since base fees are
//     adjusted continuously and fluctuate, and we want to optimize for effective
//     miner fees, it is better to disregard small base fee cap differences.
//     Instead of considering the exact fee cap values, we should group
//     transactions into buckets based on fee cap values, allowing us to use
//     the miner tip meaningfully as a splitter inside a bucket.
//
//     To create these buckets, rather than looking at the absolute fee
//     differences, the useful metric is the max time it can take to exceed the
//     transaction's fee caps. Base fee changes are multiplicative, so we use a
//     logarithmic scale. Fees jumps up or down in ~1.125 multipliers at max
//     across blocks, so we use log1.125(fee) and rounding to eliminate noise.
//     Specifically, we're interested in the number of jumps needed to go from
//     the current fee to the transaction's cap:
//
//     jumps = floor(log1.125(txfee) - log1.125(basefee))
//
//     For blob fees, EIP-7892 changed the ratio of target to max blobs, and
//     with that also the maximum blob fee decrease in a slot from 1.125 to
//     approx 1.17. therefore, we use:
//
//     blobfeeJumps = floor(log1.17(txBlobfee) - log1.17(blobfee))
//
//   - The second observation is that when ranking executable blob txs, it
//     does not make sense to grant a later eviction priority to txs with high
//     fee caps since it could enable pool wars. As such, any positive priority
//     will be grouped together.
//
//     priority = min(jumps, 0)
//
//   - The third observation is that the basefee and blobfee move independently,
//     so there's no way to split mixed txs on their own (A has higher base fee,
//     B has higher blob fee).
//
//     To establish a total order, we need to reduce the dimensionality of the
//     two base fees (log jumps) to a single value. The interesting aspect from
//     the pool's perspective is how fast will a tx get executable (fees going
//     down, crossing the smaller negative jump counter) or non-executable (fees
//     going up, crossing the smaller positive jump counter). As such, the pool
//     cares only about the min of the two delta values for eviction priority.
//
//     priority = min(deltaBasefee, deltaBlobfee, 0)
//
//   - The above very aggressive dimensionality and noise reduction should result
//     in transaction being grouped into a small number of buckets, the further
//     the fees the larger the buckets. This is good because it allows us to use
//     the miner tip meaningfully as a splitter.
//
// Optimisation tradeoffs:
//
//   - Eviction relies on 3 fee minimums per account (exec tip, exec cap and blob
//     cap). Maintaining these values across all transactions from the account is
//     problematic as each transaction replacement or inclusion would require a
//     rescan of all other transactions to recalculate the minimum. Instead, the
//     pool maintains a rolling minimum across the nonce range. Updating all the
//     minimums will need to be done only starting at the swapped in/out nonce
//     and leading up to the first no-change.
type BlobPool struct {
	config         Config                    // Pool configuration
	reserver       txpool.Reserver           // Address reserver to ensure exclusivity across subpools
	hasPendingAuth func(common.Address) bool // Determine whether the specified address has a pending 7702-auth

	store  billy.Database // Persistent data store for the tx metadata and blobs
	stored uint64         // Useful data size of all transactions on disk
	limbo  *limbo         // Persistent data store for the non-finalized blobs

	// A partial blob transaction (custody count below DataPerBlob) cannot be included
	// in a block. Since an account's transactions are included in nonce order, the first
	// partial transaction blocks all following transactions in one account from
	// inclusion. That transaction and all transactions after it are called the
	// account's "blocked" transactions. To prevent DoS, the total size of blocked transactions
	// is capped by blockedCap separately from the overall data cap. While that cap is
	// exceeded, eviction prefers blocked accounts regardless of the fees they pay; when
	// only the overall data cap is exceeded, eviction remains a pure fee market.

	blocked        uint64                    // Data size of blocked transactions across all accounts
	blockedAccount map[common.Address]uint64 // Per-account blocked transaction bytes
	blockedCap     uint64                    // Maximum blocked data size (Datacap * BlockedRatio)

	cQueue *conversionQueue

	gapped       map[common.Address][]*BlobTxForPool // Transactions that are currently gapped (nonce too high)
	gappedSource map[common.Hash]common.Address      // Source of gapped transactions to allow rechecking on inclusion

	signer types.Signer // Transaction signer to use for sender recovery
	chain  BlockChain   // Chain object to access the state through

	head   atomic.Pointer[types.Header] // Current head of the chain
	state  *state.StateDB               // Current state at the head of the chain
	gasTip atomic.Pointer[uint256.Int]  // Currently accepted minimum gas tip

	lookup *lookup                          // Lookup table mapping blobs to txs and txs to billy entries
	index  map[common.Address][]*blobTxMeta // Blob transactions grouped by accounts, sorted by nonce
	spent  map[common.Address]*uint256.Int  // Expenditure tracking for individual accounts
	evict  *evictHeap                       // Heap of cheapest accounts for eviction when full

	reach [2]struct{ baseFee, blobFee *uint256.Int } // Lowest fees announced transactions reach, one pair of them

	discoverFeed event.Feed // Event feed to send out new tx events on pool discovery (reorg excluded)
	insertFeed   event.Feed // Event feed to send out new tx events on pool inclusion (reorg included)

	// rlpCache memoizes encoded GetPooledTransactions responses, keyed by
	// (tx hash, whether full blobs are needed). It is content-addressed: a
	// pooled tx's encoding is stable, so a cached entry is valid as long as the
	// tx is still in the pool (checked on lookup before serving a hit).
	rlpCache *lru.SizeConstrainedCache[rlpCacheKey, []byte]

	lock sync.RWMutex // Mutex protecting the pool during reorg handling
}

// rlpCacheKey keys the encoded-response cache. full is true for pre eth/72
// requests (which carry full blobs) and false for eth/72+ (blob payload elided).
type rlpCacheKey struct {
	hash common.Hash
	full bool
}

// New creates a new blob transaction pool to gather, sort and filter inbound
// blob transactions from the network.
func New(config Config, chain BlockChain, hasPendingAuth func(common.Address) bool) *BlobPool {
	// Sanitize the input to ensure no vulnerable gas prices are set
	config = (&config).sanitize()

	// Create the transaction pool with its initial settings
	return &BlobPool{
		config:         config,
		hasPendingAuth: hasPendingAuth,
		signer:         types.LatestSigner(chain.Config()),
		chain:          chain,
		lookup:         newLookup(),
		index:          make(map[common.Address][]*blobTxMeta),
		spent:          make(map[common.Address]*uint256.Int),
		blockedAccount: make(map[common.Address]uint64),
		blockedCap:     uint64(float64(config.Datacap) * config.BlockedRatio),
		gapped:         make(map[common.Address][]*BlobTxForPool),
		gappedSource:   make(map[common.Hash]common.Address),
		rlpCache:       lru.NewSizeConstrainedCache[rlpCacheKey, []byte](getRLPCacheSize),
	}
}

// Filter returns whether the given transaction can be consumed by the blob pool.
func (p *BlobPool) Filter(tx *types.Transaction) bool {
	return p.FilterType(tx.Type())
}

// FilterType returns whether the blob pool supports the given transaction type.
func (p *BlobPool) FilterType(kind byte) bool {
	return kind == types.BlobTxType
}

// Init sets the gas price needed to keep a transaction in the pool and the chain
// head to allow balance / nonce checks. The transaction journal will be loaded
// from disk and filtered based on the provided starting settings.
func (p *BlobPool) Init(gasTip uint64, head *types.Header, reserver txpool.Reserver) error {
	p.reserver = reserver

	var (
		queuedir string
		limbodir string
	)
	if p.config.Datadir != "" {
		queuedir = filepath.Join(p.config.Datadir, pendingTransactionStore)
		if err := os.MkdirAll(queuedir, 0700); err != nil {
			return err
		}
		limbodir = filepath.Join(p.config.Datadir, limboedTransactionStore)
		if err := os.MkdirAll(limbodir, 0700); err != nil {
			return err
		}
	}
	// Initialize the state with head block, or fallback to empty one in
	// case the head state is not available (might occur when node is not
	// fully synced).
	state, err := txpool.HeadState(p.chain.Config(), p.chain.StateAt, head)
	if err != nil {
		return err
	}
	p.head.Store(head)
	p.state = state

	// Create new slotter for pre-Osaka blob configuration.
	slotter := newSlotterEIP7594(params.BlobTxMaxBlobs)

	// See if we need to migrate the queue blob store after fusaka
	slotter, err = tryMigrate(p.chain.Config(), slotter, queuedir)
	if err != nil {
		return err
	}
	// Index all transactions on disk and delete anything unprocessable
	var (
		toDelete   []uint64
		convertTxs []uint64
	)
	index := func(id uint64, size uint32, blob []byte) {
		err := p.parseTransaction(id, size, blob)
		// Transactions in legacy format will be queued for cell computation.
		// This entry will be swapped from the store after the conversion.
		if errors.Is(err, errLegacyTx) {
			convertTxs = append(convertTxs, id)
			return
		}
		if err != nil {
			toDelete = append(toDelete, id)
		}
	}
	store, err := billy.Open(billy.Options{Path: queuedir, Repair: true}, slotter, index)
	if err != nil {
		return err
	}
	p.store = store

	p.cQueue = newConversionQueue()

	if len(toDelete) > 0 {
		log.Warn("Dropping invalidated blob transactions", "ids", toDelete)
		dropInvalidMeter.Mark(int64(len(toDelete)))

		for _, id := range toDelete {
			if err := p.store.Delete(id); err != nil {
				p.Close()
				return err
			}
		}
	}

	// Sort the indexed transactions by nonce and delete anything gapped, create
	// the eviction heap of anyone still standing
	for addr := range p.index {
		p.recheck(addr, nil)
	}
	var (
		basefee = uint256.MustFromBig(eip1559.CalcBaseFee(p.chain.Config(), head))
		blobfee = uint256.NewInt(params.BlobTxMinBlobGasprice)
	)
	if head.ExcessBlobGas != nil {
		blobfee = uint256.MustFromBig(eip4844.CalcBlobFee(p.chain.Config(), head))
	}
	p.evict = newPriceHeap(basefee, blobfee, p.index, p.blockedAccount)
	p.setReach(head)

	// Guess what was announced. This is needed because we don't want to
	// participate in the diffusion of transactions where inclusion is blocked by
	// a low base fee transaction. Since we don't persist that info, the best
	// we can do is to assume that anything that could have been announced
	// at current prices, actually was.
	for addr := range p.index {
		for _, tx := range p.index[addr] {
			tx.announced = p.isAnnouncable(tx)
			if !tx.announced {
				break
			}
		}
	}

	// Pool initialized, attach the blob limbo to it to track blobs included
	// recently but not yet finalized
	var convertLimbo []uint64
	p.limbo, convertLimbo, err = newLimbo(p.chain.Config(), limbodir)
	if err != nil {
		p.Close()
		return err
	}
	// Set the configured gas tip, triggering a filtering of anything just loaded
	basefeeGauge.Update(int64(basefee.Uint64()))
	blobfeeGauge.Update(int64(blobfee.Uint64()))

	p.SetGasTip(new(big.Int).SetUint64(gasTip))

	// Since the user might have modified their pool's capacity, evict anything
	// above the current allowance
	for p.stored > p.config.Datacap || p.blocked > p.blockedCap {
		p.evict.setBlockedFirst(p.blocked > p.blockedCap)
		p.drop()
	}
	// Update the metrics and return the constructed pool
	datacapGauge.Update(int64(p.config.Datacap))
	p.updateStorageMetrics()

	if len(convertTxs) > 0 {
		p.cQueue.launchConversion(func() { p.convertLegacyTxs(convertTxs) })
	}
	if len(convertLimbo) > 0 {
		p.cQueue.launchConversion(func() { p.convertLegacyLimbo(convertLimbo) })
	}
	return nil
}

// Close closes down the underlying persistent store.
func (p *BlobPool) Close() error {
	var errs []error
	if p.cQueue != nil {
		p.cQueue.close()
	}
	if p.limbo != nil { // Close might be invoked due to error in constructor, before p,limbo is set
		if err := p.limbo.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if err := p.store.Close(); err != nil {
		errs = append(errs, err)
	}
	switch {
	case errs == nil:
		return nil
	case len(errs) == 1:
		return errs[0]
	default:
		return fmt.Errorf("%v", errs)
	}
}

// parseTransaction is a callback method on pool creation that gets called for
// each transaction on disk to create the in-memory metadata index.
// Announced state is not initialized here, it needs to be initialized separately.
//
// If a legacy types.Transaction is found on disk, it is returned for migration
// in Init (the old ID will be deleted and a new pooledBlobTx written).
// If a pooledBlobTx is found, it is indexed directly and nil is returned.
func (p *BlobPool) parseTransaction(id uint64, size uint32, blob []byte) error {
	var ptx BlobTxForPool
	if err := rlp.DecodeBytes(blob, &ptx); err != nil {
		kind, content, _, splitErr := rlp.Split(blob)
		// check whether it is legacy tx type
		if splitErr == nil && kind == rlp.String && len(content) > 1 && content[0] == 3 {
			return errLegacyTx
		}
		log.Error("Failed to decode blob pool entry", "id", id, "err", err)
		return err
	}
	meta := newBlobTxMeta(id, size, &ptx)
	sender, err := types.Sender(p.signer, ptx.Tx)
	if err != nil {
		// This path is impossible unless the signature validity changes across
		// restarts. For that ever improbable case, recover gracefully by ignoring
		// this data entry.
		log.Error("Failed to recover blob tx sender", "id", id, "hash", ptx.Tx.Hash(), "err", err)
		return err
	}
	return p.trackTransaction(meta, sender)
}

func (p *BlobPool) convertLegacyTxs(ids []uint64) {
	start := time.Now()
	var converted, discarded int

	for _, id := range ids {
		p.lock.Lock()
		data, err := p.store.Get(id)
		if err != nil {
			p.lock.Unlock()
			continue
		}
		if derr := p.store.Delete(id); derr != nil {
			log.Error("Failed to delete legacy blob tx", "id", id, "err", derr)
			p.lock.Unlock()
			continue
		}
		p.lock.Unlock()
		var tx types.Transaction
		if err := rlp.DecodeBytes(data, &tx); err != nil {
			log.Error("Failed to decode legacy blob tx", "id", id, "err", err)
			continue
		}
		ptx, err := newBlobTxForPool(&tx)
		if err != nil {
			log.Error("Failed to convert legacy blob tx", "hash", tx.Hash(), "err", err)
			continue
		}
		if err := p.AddPooledTx(ptx); err != nil {
			log.Debug("Discarded converted blob tx", "hash", tx.Hash(), "err", err)
			discarded++
		} else {
			converted++
		}
	}

	log.Info("Completed blob transaction conversion", "converted", converted, "discarded", discarded, "elapsed", common.PrettyDuration(time.Since(start)))
}

func (p *BlobPool) convertLegacyLimbo(ids []uint64) {
	start := time.Now()
	var converted, discarded int

	for _, id := range ids {
		p.lock.Lock()
		data, err := p.limbo.store.Get(id)
		if err != nil {
			p.lock.Unlock()
			continue
		}
		if derr := p.limbo.store.Delete(id); derr != nil {
			log.Error("Failed to delete legacy blob tx", "id", id, "err", derr)
			p.lock.Unlock()
			continue
		}
		p.lock.Unlock()
		var legacy struct {
			TxHash common.Hash
			Block  uint64
			Tx     *types.Transaction
		}
		if err := rlp.DecodeBytes(data, &legacy); err != nil {
			log.Error("Failed to decode legacy limbo entry", "id", id, "err", err)
			continue
		}
		if legacy.Tx == nil || legacy.Tx.BlobTxSidecar() == nil {
			continue
		}
		ptx, err := newBlobTxForPool(legacy.Tx)
		if err != nil {
			log.Error("Failed to convert legacy limbo entry", "hash", legacy.TxHash, "err", err)
			continue
		}
		p.lock.Lock()
		if err := p.limbo.setAndIndex(ptx, legacy.Block); err != nil {
			log.Error("Failed to re-store converted limbo entry", "hash", legacy.TxHash, "err", err)
			discarded++
		} else {
			converted++
		}
		p.lock.Unlock()
	}

	log.Info("Completed limbo blob conversion", "converted", converted, "discarded", discarded, "elapsed", common.PrettyDuration(time.Since(start)))
}

// trackTransaction registers a transaction's metadata in the pool's indices.
func (p *BlobPool) trackTransaction(meta *blobTxMeta, sender common.Address) error {
	if p.lookup.exists(meta.hash) {
		// This path is only possible after a crash, where deleted items are not
		// removed via the normal shutdown-startup procedure and thus may get
		// partially resurrected.
		log.Error("Rejecting duplicate blob pool entry", "id", meta.id, "hash", meta.hash)
		return fmt.Errorf("duplicate blob entry %d, %s", meta.id, meta.hash)
	}
	if _, ok := p.index[sender]; !ok {
		if err := p.reserver.Hold(sender); err != nil {
			return err
		}
		p.index[sender] = []*blobTxMeta{}
		p.spent[sender] = new(uint256.Int)
	}
	p.index[sender] = append(p.index[sender], meta)
	p.spent[sender] = new(uint256.Int).Add(p.spent[sender], meta.costCap)

	p.lookup.track(meta, sender)
	p.stored += uint64(meta.storageSize)
	return nil
}

// recheck verifies the pool's content for a specific account and drops anything
// that does not fit anymore (dangling or filled nonce, overdraft).
func (p *BlobPool) recheck(addr common.Address, inclusions map[common.Hash]uint64) {
	// Reset supplies inclusion data and runs with the heap and limbo initialized.
	var (
		resetting = inclusions != nil
		txs       = p.index[addr]
	)
	if resetting && txs == nil { // Reset can encounter accounts with no pooled transactions.
		return
	}
	// Sort the transactions belonging to the account so reinjects can be simpler
	sort.Slice(txs, func(i, j int) bool {
		return txs[i].nonce < txs[j].nonce
	})
	// If there is a gap between the chain state and the blob pool, drop
	// all the transactions as they are non-executable. Similarly, if the
	// entire tx range was included, or the sender can no longer send
	// transactions, drop all.
	var (
		next   = p.state.GetNonce(addr)
		gapped = txs[0].nonce > next
		filled = txs[len(txs)-1].nonce < next
	)
	if gapped || filled || !txpool.IsEOA(p.state, addr) {
		var (
			ids    []uint64
			nonces []uint64
		)
		for i := 0; i < len(txs); i++ {
			ids = append(ids, txs[i].id)
			nonces = append(nonces, txs[i].nonce)

			p.stored -= uint64(txs[i].storageSize)
			p.lookup.untrack(txs[i])

			// Preserve blobs for included transactions in limbo.
			if txs[i].nonce < next && resetting {
				p.offload(addr, txs[i].nonce, txs[i].id, inclusions)
			}
		}
		delete(p.index, addr)
		delete(p.spent, addr)
		p.updateBlocked(addr)
		if resetting {
			heap.Remove(p.evict, p.evict.index[addr])
		}
		p.reserver.Release(addr)

		if gapped {
			log.Warn("Dropping dangling blob transactions", "from", addr, "missing", next, "drop", nonces, "ids", ids)
			dropDanglingMeter.Mark(int64(len(ids)))
		} else if filled {
			log.Trace("Dropping filled blob transactions", "from", addr, "filled", nonces, "ids", ids)
			dropFilledMeter.Mark(int64(len(ids)))
		} else {
			log.Trace("Dropping blob transactions of a sender with code", "from", addr, "drop", nonces, "ids", ids)
			dropSenderCodeMeter.Mark(int64(len(ids)))
		}
		for _, id := range ids {
			if err := p.store.Delete(id); err != nil {
				log.Error("Failed to delete blob transaction", "from", addr, "id", id, "err", err)
			}
		}
		return
	}
	// If there is overlap between the chain state and the blob pool, drop
	// anything below the current state
	if txs[0].nonce < next {
		var (
			ids    []uint64
			nonces []uint64
		)
		for len(txs) > 0 && txs[0].nonce < next {
			ids = append(ids, txs[0].id)
			nonces = append(nonces, txs[0].nonce)

			p.spent[addr] = new(uint256.Int).Sub(p.spent[addr], txs[0].costCap)
			p.stored -= uint64(txs[0].storageSize)
			p.lookup.untrack(txs[0])

			if resetting {
				p.offload(addr, txs[0].nonce, txs[0].id, inclusions)
			}
			txs = txs[1:]
		}
		log.Trace("Dropping overlapped blob transactions", "from", addr, "overlapped", nonces, "ids", ids, "left", len(txs))
		dropOverlappedMeter.Mark(int64(len(ids)))

		for _, id := range ids {
			if err := p.store.Delete(id); err != nil {
				log.Error("Failed to delete blob transaction", "from", addr, "id", id, "err", err)
			}
		}
		p.index[addr] = txs
	}
	// Iterate over the transactions to initialize their eviction thresholds
	// and to detect any nonce gaps
	txs[0].evictionExecTip = txs[0].execTipCap
	txs[0].evictionExecFeeJumps = txs[0].basefeeJumps
	txs[0].evictionBlobFeeJumps = txs[0].blobfeeJumps

	for i := 1; i < len(txs); i++ {
		// If there's no nonce gap, initialize the eviction thresholds as the
		// minimum between the cumulative thresholds and the current tx fees
		if txs[i].nonce == txs[i-1].nonce+1 {
			txs[i].evictionExecTip = txs[i-1].evictionExecTip
			if txs[i].evictionExecTip.Cmp(txs[i].execTipCap) > 0 {
				txs[i].evictionExecTip = txs[i].execTipCap
			}
			txs[i].evictionExecFeeJumps = txs[i-1].evictionExecFeeJumps
			if txs[i].evictionExecFeeJumps > txs[i].basefeeJumps {
				txs[i].evictionExecFeeJumps = txs[i].basefeeJumps
			}
			txs[i].evictionBlobFeeJumps = txs[i-1].evictionBlobFeeJumps
			if txs[i].evictionBlobFeeJumps > txs[i].blobfeeJumps {
				txs[i].evictionBlobFeeJumps = txs[i].blobfeeJumps
			}
			continue
		}
		// Sanity check that there's no double nonce. This case would generally
		// be a coding error, so better know about it.
		//
		// Also, Billy behind the blobpool does not journal deletes. A process
		// crash would result in previously deleted entities being resurrected.
		// That could potentially cause a duplicate nonce to appear.
		if txs[i].nonce == txs[i-1].nonce {
			id, _ := p.lookup.storeidOfTx(txs[i].hash)

			log.Error("Dropping repeat nonce blob transaction", "from", addr, "nonce", txs[i].nonce, "id", id)
			dropRepeatedMeter.Mark(1)

			p.spent[addr] = new(uint256.Int).Sub(p.spent[addr], txs[i].costCap)
			p.stored -= uint64(txs[i].storageSize)
			p.lookup.untrack(txs[i])

			if err := p.store.Delete(id); err != nil {
				log.Error("Failed to delete blob transaction", "from", addr, "id", id, "err", err)
			}
			txs = append(txs[:i], txs[i+1:]...)
			p.index[addr] = txs

			i--
			continue
		}
		// Otherwise if there's a nonce gap evict all later transactions
		var (
			ids    []uint64
			nonces []uint64
		)
		for j := i; j < len(txs); j++ {
			ids = append(ids, txs[j].id)
			nonces = append(nonces, txs[j].nonce)

			p.spent[addr] = new(uint256.Int).Sub(p.spent[addr], txs[j].costCap)
			p.stored -= uint64(txs[j].storageSize)
			p.lookup.untrack(txs[j])
		}
		txs = txs[:i]

		log.Error("Dropping gapped blob transactions", "from", addr, "missing", txs[i-1].nonce+1, "drop", nonces, "ids", ids)
		dropGappedMeter.Mark(int64(len(ids)))

		for _, id := range ids {
			if err := p.store.Delete(id); err != nil {
				log.Error("Failed to delete blob transaction", "from", addr, "id", id, "err", err)
			}
		}
		p.index[addr] = txs
		break
	}
	// Ensure that there's no over-draft, this is expected to happen when some
	// transactions get included without publishing on the network
	var (
		balance = p.state.GetBalance(addr)
		spent   = p.spent[addr]
	)
	if spent.Cmp(balance) > 0 {
		// Evict the highest nonce transactions until the pending set falls under
		// the account's available balance
		var (
			ids    []uint64
			nonces []uint64
		)
		for p.spent[addr].Cmp(balance) > 0 {
			last := txs[len(txs)-1]
			txs[len(txs)-1] = nil
			txs = txs[:len(txs)-1]

			ids = append(ids, last.id)
			nonces = append(nonces, last.nonce)

			p.spent[addr] = new(uint256.Int).Sub(p.spent[addr], last.costCap)
			p.stored -= uint64(last.storageSize)
			p.lookup.untrack(last)
		}
		if len(txs) == 0 {
			delete(p.index, addr)
			delete(p.spent, addr)
			if resetting {
				heap.Remove(p.evict, p.evict.index[addr])
			}
			p.reserver.Release(addr)
		} else {
			p.index[addr] = txs
		}
		log.Warn("Dropping overdrafted blob transactions", "from", addr, "balance", balance, "spent", spent, "drop", nonces, "ids", ids)
		dropOverdraftedMeter.Mark(int64(len(ids)))

		for _, id := range ids {
			if err := p.store.Delete(id); err != nil {
				log.Error("Failed to delete blob transaction", "from", addr, "id", id, "err", err)
			}
		}
	}
	// Sanity check that no account can have more queued transactions than the
	// DoS protection threshold.
	if len(txs) > maxTxsPerAccount {
		// Evict the highest nonce transactions until the pending set falls under
		// the account's transaction cap
		var (
			ids    []uint64
			nonces []uint64
		)
		for len(txs) > maxTxsPerAccount {
			last := txs[len(txs)-1]
			txs[len(txs)-1] = nil
			txs = txs[:len(txs)-1]

			ids = append(ids, last.id)
			nonces = append(nonces, last.nonce)

			p.spent[addr] = new(uint256.Int).Sub(p.spent[addr], last.costCap)
			p.stored -= uint64(last.storageSize)
			p.lookup.untrack(last)
		}
		p.index[addr] = txs

		log.Warn("Dropping overcapped blob transactions", "from", addr, "kept", len(txs), "drop", nonces, "ids", ids)
		dropOvercappedMeter.Mark(int64(len(ids)))

		for _, id := range ids {
			if err := p.store.Delete(id); err != nil {
				log.Error("Failed to delete blob transaction", "from", addr, "id", id, "err", err)
			}
		}
	}
	p.updateBlocked(addr)
	// Included cheap transactions might have left the remaining ones better from
	// an eviction point, fix any potential issues in the heap.
	if _, ok := p.index[addr]; ok && resetting {
		heap.Fix(p.evict, p.evict.index[addr])
	}
}

// offload removes a tracked blob transaction from the pool and moves it into the
// limbo for tracking until finality.
//
// The method may log errors for various unexpected scenarios but will not return
// any of it since there's no clear error case. Some errors may be due to coding
// issues, others caused by signers mining MEV stuff or swapping transactions. In
// all cases, the pool needs to continue operating.
func (p *BlobPool) offload(addr common.Address, nonce uint64, id uint64, inclusions map[common.Hash]uint64) {
	data, err := p.store.Get(id)
	if err != nil {
		log.Error("Blobs missing for included transaction", "from", addr, "nonce", nonce, "id", id, "err", err)
		return
	}
	var ptx BlobTxForPool
	if err := rlp.DecodeBytes(data, &ptx); err != nil {
		log.Error("Blobs corrupted for included transaction", "from", addr, "nonce", nonce, "id", id, "err", err)
		return
	}
	block, ok := inclusions[ptx.Tx.Hash()]
	if !ok {
		log.Info("Blob transaction swapped out by signer", "from", addr, "nonce", nonce, "id", id)
		return
	}
	if err := p.limbo.push(&ptx, block); err != nil {
		log.Warn("Failed to offload blob tx into limbo", "err", err)
		return
	}
}

// Reset implements txpool.SubPool, allowing the blob pool's internal state to be
// kept in sync with the main transaction pool's internal state.
func (p *BlobPool) Reset(oldHead, newHead *types.Header) {
	waitStart := time.Now()
	p.lock.Lock()
	resetwaitHist.Update(time.Since(waitStart).Nanoseconds())

	var (
		adds        []*types.Transaction
		announcable []*types.Transaction
	)
	defer func() {
		p.lock.Unlock()

		// Subscribers may access the pool, so notify them only after unlocking
		if len(adds) > 0 {
			p.insertFeed.Send(core.NewTxsEvent{Txs: adds})
		}
		if len(announcable) > 0 {
			p.discoverFeed.Send(core.NewTxsEvent{Txs: announcable})
		}
	}()

	defer func(start time.Time) {
		resettimeHist.Update(time.Since(start).Nanoseconds())
	}(time.Now())

	// Handle reorg buffer timeouts evicting old gapped transactions
	p.evictGapped()

	statedb, err := p.chain.StateAt(newHead.Root, newHead.Number, newHead.Time)
	if err != nil {
		log.Error("Failed to reset blobpool state", "err", err)
		return
	}
	p.head.Store(newHead)
	p.state = statedb

	// Run the reorg between the old and new head and figure out which accounts
	// need to be rechecked and which transactions need to be readded
	rechecks, reinject, inclusions := p.reorg(oldHead, newHead)
	for addr := range rechecks {
		// Blindly push all the lost transactions back into the pool
		for _, tx := range reinject[addr] {
			if err := p.reinject(addr, tx.Hash()); err == nil {
				adds = append(adds, tx.WithoutBlobTxSidecar())
			}
		}
		// Recheck the account's pooled transactions to drop included and
		// invalidated ones
		p.recheck(addr, inclusions)
	}
	// Flush out any blobs from limbo that are older than the latest finality
	if p.chain.Config().IsCancun(newHead.Number, newHead.Time) {
		p.limbo.finalize(p.chain.CurrentFinalBlock())
	}
	// Reset the price heap for the new set of basefee/blobfee pairs
	var (
		basefee = uint256.MustFromBig(eip1559.CalcBaseFee(p.chain.Config(), newHead))
		blobfee = uint256.MustFromBig(big.NewInt(params.BlobTxMinBlobGasprice))
	)
	if newHead.ExcessBlobGas != nil {
		blobfee = uint256.MustFromBig(eip4844.CalcBlobFee(p.chain.Config(), newHead))
	}
	p.evict.reinit(basefee, blobfee, false)
	p.setReach(newHead)

	// Recheck buffered senders and promote transactions whose gaps are filled.
	for from := range p.gapped {
		promoted := p.promoteGapped(from)

		// Buffer the promoted transactions for notification
		adds = append(adds, promoted...)
		announcable = append(announcable, promoted...)
	}

	// Announce transactions that became announcable due to fee changes
	for addr, txs := range p.index {
		for i, meta := range txs {
			if !meta.announced && (i == 0 || txs[i-1].announced) && p.isAnnouncable(meta) {
				// Load the full transaction and strip the sidecar before announcing
				// TODO: this is a bit ugly, as we have everything needed in meta already
				data, err := p.store.Get(meta.id)
				// Technically, we are supposed to set announced only if Get is successful.
				// However, Get failing here indicates a more serious issue (data loss),
				// so we set announced anyway to avoid repeated attempts.
				meta.announced = true
				if err != nil {
					log.Error("Blobs missing for announcable transaction", "from", addr, "nonce", meta.nonce, "id", meta.id, "err", err)
					continue
				}
				var ptx BlobTxForPool
				if err = rlp.DecodeBytes(data, &ptx); err != nil {
					log.Error("Blobs corrupted for announcable transaction", "from", addr, "nonce", meta.nonce, "id", meta.id, "err", err)
					continue
				}
				announcable = append(announcable, ptx.Tx)
				log.Trace("Blob transaction now announcable", "from", addr, "nonce", meta.nonce, "id", meta.id, "hash", ptx.Tx.Hash())
			}
		}
	}
	// Update the basefee and blobfee metrics
	basefeeGauge.Update(int64(basefee.Uint64()))
	blobfeeGauge.Update(int64(blobfee.Uint64()))
	p.updateStorageMetrics()
}

// vhashesByTx returns a snapshot of the mapping between transaction hash and
// versioned hashes.
func (p *BlobPool) vhashesByTx() map[common.Hash][]common.Hash {
	p.lock.RLock()
	defer p.lock.RUnlock()

	out := make(map[common.Hash][]common.Hash)
	for _, txs := range p.index {
		for _, tx := range txs {
			out[tx.hash] = tx.vhashes
		}
	}
	return out
}

// getByVhash reads and decodes the blob transaction which has the given
// versioned hash. Returns nil if unavailable.
func (p *BlobPool) getByVhash(vhash common.Hash) *BlobTxForPool {
	p.lock.RLock()
	txID, exists := p.lookup.storeidOfBlob(vhash)
	p.lock.RUnlock()
	if !exists {
		return nil
	}
	data, err := p.store.Get(txID)
	if err != nil {
		log.Error("Tracked blob transaction missing from store", "id", txID, "err", err)
		return nil
	}
	var ptx BlobTxForPool
	if err := rlp.DecodeBytes(data, &ptx); err != nil {
		log.Error("Blobs corrupted for tracked transaction", "id", txID, "err", err)
		return nil
	}
	return &ptx
}

// reorg finds the accounts to recheck and the blob transactions to requeue when
// switching heads. It also returns the block numbers of included transactions
// for tracking their blobs in limbo.
func (p *BlobPool) reorg(oldHead, newHead *types.Header) (map[common.Address]struct{}, map[common.Address][]*types.Transaction, map[common.Hash]uint64) {
	// If the pool was not yet initialized, don't do anything
	if oldHead == nil {
		return nil, nil, nil
	}
	// If the reorg is too deep, avoid doing it (will happen during snap sync)
	oldNum := oldHead.Number.Uint64()
	newNum := newHead.Number.Uint64()

	if depth := uint64(math.Abs(float64(oldNum) - float64(newNum))); depth > 64 {
		return nil, nil, nil
	}
	// Reorg seems shallow enough to pull in all transactions into memory
	var (
		rechecks   = make(map[common.Address]struct{})
		discarded  = make(map[common.Address][]*types.Transaction)
		included   = make(map[common.Address][]*types.Transaction)
		inclusions = make(map[common.Hash]uint64)

		rem = p.chain.GetBlock(oldHead.Hash(), oldHead.Number.Uint64())
		add = p.chain.GetBlock(newHead.Hash(), newHead.Number.Uint64())
	)
	if add == nil {
		// if the new head is nil, it means that something happened between
		// the firing of newhead-event and _now_: most likely a
		// reorg caused by sync-reversion or explicit sethead back to an
		// earlier block.
		log.Warn("Blobpool reset with missing new head", "number", newHead.Number, "hash", newHead.Hash())
		return nil, nil, nil
	}
	if rem == nil {
		// This can happen if a setHead is performed, where we simply discard
		// the old head from the chain. If that is the case, we don't have the
		// lost transactions anymore, and there's nothing to add.
		if newNum >= oldNum {
			// If we reorged to a same or higher number, then it's not a case
			// of setHead
			log.Warn("Blobpool reset with missing old head",
				"old", oldHead.Hash(), "oldnum", oldNum, "new", newHead.Hash(), "newnum", newNum)
			return nil, nil, nil
		}
		// If the reorg ended up on a lower number, it's indicative of setHead
		// being the cause
		log.Debug("Skipping blobpool reset caused by setHead",
			"old", oldHead.Hash(), "oldnum", oldNum, "new", newHead.Hash(), "newnum", newNum)
		return nil, nil, nil
	}
	// Walk both branches to collect transactions and code changes on the new branch.
	var (
		config            = p.chain.Config()
		missingAccessList bool
	)
	for rem.NumberU64() > add.NumberU64() {
		for _, tx := range rem.Transactions() {
			from, _ := types.Sender(p.signer, tx)

			discarded[from] = append(discarded[from], tx)
		}
		if rem = p.chain.GetBlock(rem.ParentHash(), rem.NumberU64()-1); rem == nil {
			log.Error("Unrooted old chain seen by blobpool", "block", oldHead.Number, "hash", oldHead.Hash())
			return nil, nil, nil
		}
	}
	for add.NumberU64() > rem.NumberU64() {
		for _, tx := range add.Transactions() {
			from, _ := types.Sender(p.signer, tx)

			included[from] = append(included[from], tx)
			inclusions[tx.Hash()] = add.NumberU64()
		}
		if !markCodeChanges(add, rechecks) && config.IsBogota(add.Number(), add.Time()) {
			missingAccessList = true
		}
		if add = p.chain.GetBlock(add.ParentHash(), add.NumberU64()-1); add == nil {
			log.Error("Unrooted new chain seen by blobpool", "block", newHead.Number, "hash", newHead.Hash())
			return nil, nil, nil
		}
	}
	for rem.Hash() != add.Hash() {
		for _, tx := range rem.Transactions() {
			from, _ := types.Sender(p.signer, tx)

			discarded[from] = append(discarded[from], tx)
		}
		if rem = p.chain.GetBlock(rem.ParentHash(), rem.NumberU64()-1); rem == nil {
			log.Error("Unrooted old chain seen by blobpool", "block", oldHead.Number, "hash", oldHead.Hash())
			return nil, nil, nil
		}
		for _, tx := range add.Transactions() {
			from, _ := types.Sender(p.signer, tx)

			included[from] = append(included[from], tx)
			inclusions[tx.Hash()] = add.NumberU64()
		}
		if !markCodeChanges(add, rechecks) && config.IsBogota(add.Number(), add.Time()) {
			missingAccessList = true
		}
		if add = p.chain.GetBlock(add.ParentHash(), add.NumberU64()-1); add == nil {
			log.Error("Unrooted new chain seen by blobpool", "block", newHead.Number, "hash", newHead.Hash())
			return nil, nil, nil
		}
	}
	// Requeue blob transactions from the old branch that were left out of the new one.
	reinject := make(map[common.Address][]*types.Transaction)
	for addr, txs := range discarded {
		rechecks[addr] = struct{}{}
		for _, tx := range types.TxDifference(txs, included[addr]) {
			if p.Filter(tx) {
				reinject[addr] = append(reinject[addr], tx)
			}
		}
	}
	// Update limbo with the block numbers of newly included blob transactions.
	for addr, txs := range included {
		rechecks[addr] = struct{}{}
		for _, tx := range types.TxDifference(txs, discarded[addr]) {
			if p.Filter(tx) {
				p.limbo.update(tx.Hash(), inclusions[tx.Hash()])
			}
		}
	}
	// A block without an access list can still disable an account that did
	// not send a transaction. Check pending senders against the new head state.
	if missingAccessList {
		for addr := range p.index {
			if _, scheduled := rechecks[addr]; !scheduled && !txpool.IsEOA(p.state, addr) {
				rechecks[addr] = struct{}{}
			}
		}
	}
	return rechecks, reinject, inclusions
}

// markCodeChanges adds the accounts whose code the block changed to the ones to
// recheck. It returns whether the block access list was available.
func markCodeChanges(block *types.Block, accounts map[common.Address]struct{}) bool {
	al := block.AccessList()
	if al == nil {
		return false
	}
	for _, account := range *al {
		if len(account.CodeChanges) > 0 {
			accounts[account.Address] = struct{}{}
		}
	}
	return true
}

// reinject blindly pushes a transaction previously included in the chain - and
// just reorged out - into the pool. The transaction is assumed valid (having
// been in the chain), thus the only validation needed is nonce sorting and over-
// draft checks after injection.
//
// Note, the method will not initialize the eviction cache values as those will
// be done once for all transactions belonging to an account after all individual
// transactions are injected back into the pool.
func (p *BlobPool) reinject(addr common.Address, txhash common.Hash) error {
	// Retrieve the associated blob from the limbo. Without the blobs, we cannot
	// add the transaction back into the pool as it is not mineable.
	ptx, err := p.limbo.pull(txhash)
	if err != nil {
		log.Error("Blobs unavailable, dropping reorged tx", "err", err)
		return err
	}
	// TODO: seems like an easy optimization here would be getting the serialized tx
	// from limbo instead of re-serializing it here.

	// Post-Osaka, legacy (v0) blob sidecars are no longer accepted into the pool.
	// A reorged-out legacy blob transaction can therefore not be re-added, so drop
	// it on the floor instead of putting it back.
	head := p.head.Load()
	if p.chain.Config().IsOsaka(head.Number, head.Time) && ptx.CellSidecar.Version == types.BlobSidecarVersion0 {
		log.Debug("Dropping reorged legacy blob transaction", "hash", txhash)
		return errors.New("legacy blob sidecar unsupported post-osaka")
	}
	blob, err := rlp.EncodeToBytes(ptx)
	if err != nil {
		log.Error("Failed to encode transaction for storage", "hash", ptx.Tx.Hash(), "err", err)
		return err
	}
	id, err := p.store.Put(blob)
	if err != nil {
		log.Error("Failed to write transaction into storage", "hash", ptx.Tx.Hash(), "err", err)
		return err
	}
	meta := newBlobTxMeta(id, p.store.Size(id), ptx)

	if _, ok := p.index[addr]; !ok {
		if err := p.reserver.Hold(addr); err != nil {
			log.Warn("Failed to reserve account for blob pool", "tx", ptx.Tx.Hash(), "from", addr, "err", err)
			return err
		}
		p.index[addr] = []*blobTxMeta{meta}
		p.spent[addr] = meta.costCap
		p.evict.Push(addr)
	} else {
		p.index[addr] = append(p.index[addr], meta)
		p.spent[addr] = new(uint256.Int).Add(p.spent[addr], meta.costCap)
	}
	p.lookup.track(meta, addr)
	p.stored += uint64(meta.storageSize)
	return nil
}

// SetGasTip implements txpool.SubPool, allowing the blob pool's gas requirements
// to be kept in sync with the main transaction pool's gas requirements.
func (p *BlobPool) SetGasTip(tip *big.Int) {
	p.lock.Lock()
	defer p.lock.Unlock()

	// Store the new minimum gas tip
	old := p.gasTip.Load()
	newTip := uint256.MustFromBig(tip)
	p.gasTip.Store(newTip)

	// If the min miner fee increased, remove transactions below the new threshold
	if old == nil || newTip.Cmp(old) > 0 {
		for addr, txs := range p.index {
			for i, tx := range txs {
				if tx.execTipCap.Cmp(newTip) < 0 {
					// Drop the offending transaction
					var (
						ids    = []uint64{tx.id}
						nonces = []uint64{tx.nonce}
					)
					p.spent[addr] = new(uint256.Int).Sub(p.spent[addr], txs[i].costCap)
					p.stored -= uint64(tx.storageSize)
					p.lookup.untrack(tx)
					txs[i] = nil

					// Drop everything afterwards, no gaps allowed
					for j, tx := range txs[i+1:] {
						ids = append(ids, tx.id)
						nonces = append(nonces, tx.nonce)

						p.spent[addr] = new(uint256.Int).Sub(p.spent[addr], tx.costCap)
						p.stored -= uint64(tx.storageSize)
						p.lookup.untrack(tx)
						txs[i+1+j] = nil
					}
					// Clear out the dropped transactions from the index
					if i > 0 {
						p.index[addr] = txs[:i]
						p.updateBlocked(addr)
						heap.Fix(p.evict, p.evict.index[addr])
					} else {
						delete(p.index, addr)
						delete(p.spent, addr)

						p.updateBlocked(addr)
						heap.Remove(p.evict, p.evict.index[addr])
						p.reserver.Release(addr)
					}
					// Clear out the transactions from the data store
					log.Warn("Dropping underpriced blob transaction", "from", addr, "rejected", tx.nonce, "tip", tx.execTipCap, "want", tip, "drop", nonces, "ids", ids)
					dropUnderpricedMeter.Mark(int64(len(ids)))

					for _, id := range ids {
						if err := p.store.Delete(id); err != nil {
							log.Error("Failed to delete dropped transaction", "id", id, "err", err)
						}
					}
					break
				}
			}
		}
	}
	log.Debug("Blobpool tip threshold updated", "tip", tip)
	pooltipGauge.Update(tip.Int64())
	p.updateStorageMetrics()
}

// ValidateTxBasics checks whether a transaction is valid according to the consensus
// rules, but does not check state-dependent validation such as sufficient balance.
// This check is meant as an early check which only needs to be performed once,
// and does not require the pool mutex to be held.
func (p *BlobPool) ValidateTxBasics(tx *types.Transaction) error {
	opts := &txpool.ValidationOptions{
		Config:       p.chain.Config(),
		Accept:       1 << types.BlobTxType,
		MaxSize:      txMaxSize,
		MinTip:       p.gasTip.Load().ToBig(),
		MaxBlobCount: maxBlobsPerTx,
	}
	return txpool.ValidateTransaction(tx, p.head.Load(), p.signer, opts)
}

// checkDelegationLimit determines if the tx sender is delegated or has a
// pending delegation, and if so, ensures they have at most one in-flight
// **executable** transaction, e.g. disallow stacked and gapped transactions
// from the account.
func (p *BlobPool) checkDelegationLimit(tx *types.Transaction) error {
	from, _ := types.Sender(p.signer, tx) // validated

	// Short circuit if the sender has neither delegation nor pending delegation.
	if p.state.GetCodeHash(from) == types.EmptyCodeHash {
		// Because there is no exclusive lock held between different subpools
		// when processing transactions, a blob transaction may be accepted
		// while other SetCode transactions with pending authorities from the
		// same address are also accepted simultaneously.
		//
		// This scenario is considered acceptable, as the rule primarily ensures
		// that attackers cannot easily and endlessly stack blob transactions
		// with a delegated or pending delegated sender.
		if p.hasPendingAuth == nil || !p.hasPendingAuth(from) {
			return nil
		}
	}
	// Allow a single in-flight pending transaction.
	pending := p.index[from]
	if len(pending) == 0 {
		return nil
	}
	// If account already has a pending transaction, allow replacement only.
	if len(pending) == 1 && pending[0].nonce == tx.Nonce() {
		return nil
	}
	return txpool.ErrInflightTxLimitReached
}

// validateTx checks whether a transaction is valid according to the consensus
// rules and adheres to some heuristic limits of the local node (price and size).
//
// This function assumes the static validation has been performed already and
// only runs the stateful checks with lock protection.
func (p *BlobPool) validateTx(tx *types.Transaction) error {
	// Ensure the transaction adheres to the stateful pool filters (nonce, balance)
	stateOpts := &txpool.ValidationOptionsWithState{
		State: p.state,

		FirstNonceGap: func(addr common.Address) uint64 {
			// Nonce gaps are permitted in the blob pool, but only as part of the
			// in-memory 'gapped' buffer. We expose the gap here to validateTx,
			// then handle the error by adding to the buffer. The first gap will
			// be the next nonce shifted by however many transactions we already
			// have pooled.
			return p.state.GetNonce(addr) + uint64(len(p.index[addr]))
		},
		UsedAndLeftSlots: func(addr common.Address) (int, int) {
			have := len(p.index[addr])
			if have >= maxTxsPerAccount {
				return have, 0
			}
			return have, maxTxsPerAccount - have
		},
		ExistingExpenditure: func(addr common.Address) *big.Int {
			if spent := p.spent[addr]; spent != nil {
				return spent.ToBig()
			}
			return new(big.Int)
		},
		ExistingCost: func(addr common.Address, nonce uint64) *big.Int {
			next := p.state.GetNonce(addr)
			if uint64(len(p.index[addr])) > nonce-next {
				return p.index[addr][int(nonce-next)].costCap.ToBig()
			}
			return nil
		},
	}
	if err := txpool.ValidateTransactionWithState(tx, p.signer, stateOpts); err != nil {
		return err
	}
	if err := p.checkDelegationLimit(tx); err != nil {
		return err
	}
	// If the transaction replaces an existing one, ensure that price bumps are
	// adhered to.
	var (
		from, _ = types.Sender(p.signer, tx) // already validated above
		next    = p.state.GetNonce(from)
	)
	if uint64(len(p.index[from])) > tx.Nonce()-next {
		prev := p.index[from][int(tx.Nonce()-next)]
		// Ensure the transaction is different than the one tracked locally
		if prev.hash == tx.Hash() {
			return txpool.ErrAlreadyKnown
		}
		// Account can support the replacement, but the price bump must also be met
		switch {
		case tx.GasFeeCapIntCmp(prev.execFeeCap.ToBig()) <= 0:
			return fmt.Errorf("%w: new tx gas fee cap %v <= %v queued", txpool.ErrReplaceUnderpriced, tx.GasFeeCap(), prev.execFeeCap)
		case tx.GasTipCapIntCmp(prev.execTipCap.ToBig()) <= 0:
			return fmt.Errorf("%w: new tx gas tip cap %v <= %v queued", txpool.ErrReplaceUnderpriced, tx.GasTipCap(), prev.execTipCap)
		case tx.BlobGasFeeCapIntCmp(prev.blobFeeCap.ToBig()) <= 0:
			return fmt.Errorf("%w: new tx blob gas fee cap %v <= %v queued", txpool.ErrReplaceUnderpriced, tx.BlobGasFeeCap(), prev.blobFeeCap)
		}
		var (
			multiplier = uint256.NewInt(100 + p.config.PriceBump)
			onehundred = uint256.NewInt(100)

			minGasFeeCap     = new(uint256.Int).Div(new(uint256.Int).Mul(multiplier, prev.execFeeCap), onehundred)
			minGasTipCap     = new(uint256.Int).Div(new(uint256.Int).Mul(multiplier, prev.execTipCap), onehundred)
			minBlobGasFeeCap = new(uint256.Int).Div(new(uint256.Int).Mul(multiplier, prev.blobFeeCap), onehundred)
		)
		switch {
		case tx.GasFeeCapIntCmp(minGasFeeCap.ToBig()) < 0:
			return fmt.Errorf("%w: new tx gas fee cap %v < %v queued + %d%% replacement penalty", txpool.ErrReplaceUnderpriced, tx.GasFeeCap(), prev.execFeeCap, p.config.PriceBump)
		case tx.GasTipCapIntCmp(minGasTipCap.ToBig()) < 0:
			return fmt.Errorf("%w: new tx gas tip cap %v < %v queued + %d%% replacement penalty", txpool.ErrReplaceUnderpriced, tx.GasTipCap(), prev.execTipCap, p.config.PriceBump)
		case tx.BlobGasFeeCapIntCmp(minBlobGasFeeCap.ToBig()) < 0:
			return fmt.Errorf("%w: new tx blob gas fee cap %v < %v queued + %d%% replacement penalty", txpool.ErrReplaceUnderpriced, tx.BlobGasFeeCap(), prev.blobFeeCap, p.config.PriceBump)
		}
	}
	return nil
}

// Has returns an indicator whether subpool has a transaction cached with the
// given hash.
func (p *BlobPool) Has(hash common.Hash) bool {
	p.lock.RLock()
	defer p.lock.RUnlock()

	poolHas := p.lookup.exists(hash)
	_, gapped := p.gappedSource[hash]
	return poolHas || gapped
}

// getRLP returns the raw RLP-encoded pooledBlobTx data from the store.
func (p *BlobPool) getRLP(hash common.Hash) []byte {
	// Track the amount of time waiting to retrieve a fully resolved blob tx from
	// the pool and the amount of time actually spent on pulling the data from disk.
	getStart := time.Now()
	p.lock.RLock()
	getwaitHist.Update(time.Since(getStart).Nanoseconds())
	defer p.lock.RUnlock()

	defer func(start time.Time) {
		gettimeHist.Update(time.Since(start).Nanoseconds())
	}(time.Now())

	// Pull the blob from disk and return an assembled response
	id, ok := p.lookup.storeidOfTx(hash)
	if !ok {
		return nil
	}
	data, err := p.store.Get(id)
	if err != nil {
		log.Error("Tracked blob transaction missing from store", "hash", hash, "id", id, "err", err)
		return nil
	}
	return data
}

// Get returns a transaction if it is contained in the pool, or nil otherwise.
// Note that this function always try to recover full blobs
func (p *BlobPool) Get(hash common.Hash) *types.Transaction {
	data := p.getRLP(hash)
	if len(data) == 0 {
		return nil
	}
	var ptx BlobTxForPool
	if err := rlp.DecodeBytes(data, &ptx); err != nil {
		p.lock.RLock()
		id, _ := p.lookup.storeidOfTx(hash)
		p.lock.RUnlock()
		log.Error("Blobs corrupted for traced transaction", "hash", hash, "id", id, "err", err)
		return nil
	}
	tx, err := ptx.toTx()
	if err != nil {
		log.Error("Failed to recover transaction in blobpool", "hash", hash, "err", err)
		return nil
	}
	return tx
}

// GetRLP returns an RLP-encoded transaction if it is contained in the pool.
//
// The encoded response is memoized: legacy (pre eth/72) peers fetch full blobs
// via GetPooledTransactions, and the same transaction is typically requested
// by multiple peers. Without the cache, each request re-reads the tx from disk
// and re-encodes it, recovering the blobs from the stored cells.
func (p *BlobPool) GetRLP(hash common.Hash, version uint) []byte {
	key := rlpCacheKey{hash: hash, full: version < 72}
	if enc, ok := p.rlpCache.Get(key); ok {
		// The encoding is content-addressed, but only serve it while the tx is
		// still pooled so a hit cannot resurrect a dropped transaction.
		p.lock.RLock()
		_, pooled := p.lookup.storeidOfTx(hash)
		p.lock.RUnlock()
		if pooled {
			getRLPCacheHitMeter.Mark(1)
			return enc
		}
	}
	data := p.getRLP(hash)
	if len(data) == 0 {
		// Not in this pool, do not log.
		return nil
	}
	// Count misses only for transactions the pool actually holds, so the
	// hit/miss ratio reflects cache effectiveness rather than unknown-tx
	// requests.
	getRLPCacheMissMeter.Mark(1)
	rlp, err := encodeForNetwork(data, version)
	if err != nil {
		log.Error("Failed to encode pooled tx into the network type", "hash", hash, "err", err)
		return nil
	}
	p.rlpCache.Add(key, rlp)
	return rlp
}

// GetMetadata returns the transaction type and transaction size with the
// given transaction hash.
//
// The size refers the length of the 'rlp encoding' of a blob transaction
// including the attached blobs.
func (p *BlobPool) GetMetadata(hash common.Hash) *txpool.TxMetadata {
	p.lock.RLock()
	defer p.lock.RUnlock()

	meta, ok := p.lookup.txIndex[hash]
	if !ok {
		return nil
	}
	return &txpool.TxMetadata{
		Type:            types.BlobTxType,
		Size:            meta.size,
		SizeWithoutBlob: meta.sizeWithoutBlob,
	}
}

// getBlobs returns a number of blobs and proofs for the given versioned hashes.
// Blobpool must place responses in the order given in the request, using null
// for any missing blobs.
func (p *BlobPool) getBlobs(vhashes []common.Hash, version byte) (_ []*kzg4844.Blob, _ []kzg4844.Commitment, _ [][]kzg4844.Proof, err error) {
	var (
		blobs       = make([]*kzg4844.Blob, len(vhashes))
		commitments = make([]kzg4844.Commitment, len(vhashes))
		proofs      = make([][]kzg4844.Proof, len(vhashes))

		indices = make(map[common.Hash][]int)
		filled  = make(map[common.Hash]struct{})
	)
	for i, h := range vhashes {
		indices[h] = append(indices[h], i)
	}

	for _, vhash := range vhashes {
		if _, ok := filled[vhash]; ok {
			// Skip vhash that was already resolved in a previous iteration
			continue
		}

		// Retrieve the corresponding blob tx with the vhash.
		p.lock.RLock()
		txID, exists := p.lookup.storeidOfBlob(vhash)
		p.lock.RUnlock()
		if !exists {
			continue
		}
		data, err := p.store.Get(txID)
		if err != nil {
			log.Error("Tracked blob transaction missing from store", "id", txID, "err", err)
			continue
		}

		// Decode the blob transaction
		var ptx BlobTxForPool
		if err := rlp.DecodeBytes(data, &ptx); err != nil {
			log.Error("Blobs corrupted for traced transaction", "id", txID, "err", err)
			continue
		}
		sidecar, err := ptx.sidecar()
		if err != nil {
			log.Error("Failed to recover sidecar in blobpool", "id", txID, "err", err)
			continue
		}
		// Traverse the blobs in the transaction
		for i, hash := range ptx.Tx.BlobHashes() {
			list, ok := indices[hash]
			if !ok {
				continue // non-interesting blob
			}
			// Mark hash as seen.
			filled[hash] = struct{}{}
			if sidecar.Version != version {
				// Skip blobs with incompatible version. Note we still track the blob hash
				// in `filled` here, ensuring that we do not resolve this tx another time.
				continue
			}
			// Get or convert the proof.
			var pf []kzg4844.Proof
			switch version {
			case types.BlobSidecarVersion0:
				pf = []kzg4844.Proof{sidecar.Proofs[i]}
			case types.BlobSidecarVersion1:
				cellProofs, err := sidecar.CellProofsAt(i)
				if err != nil {
					log.Error("Failed to get cell proofs", "id", txID, "err", err)
					continue
				}
				pf = cellProofs
			}
			for _, index := range list {
				blobs[index] = &sidecar.Blobs[i]
				commitments[index] = sidecar.Commitments[i]
				proofs[index] = pf
			}
		}
	}
	return blobs, commitments, proofs, nil
}

// GetBlobHashes returns the blob versioned hashes for a given transaction hash.
func (p *BlobPool) GetBlobHashes(txHash common.Hash) []common.Hash {
	p.lock.RLock()
	defer p.lock.RUnlock()
	vhashes, ok := p.lookup.blobHashesOfTx(txHash)
	if !ok {
		return nil
	}
	return vhashes
}

// GetBlobCells returns cells for the given versioned blob hashes. Nil entries
// mean that the cell was not available.
func (p *BlobPool) GetBlobCells(vhashes []common.Hash, mask types.CustodyBitmap) ([][]*kzg4844.Cell, [][]*kzg4844.Proof, error) {
	var (
		cells  = make([][]*kzg4844.Cell, len(vhashes))
		proofs = make([][]*kzg4844.Proof, len(vhashes))
		vindex = make(map[common.Hash][]int) // Indices of versioned hashes in the request
		filled = make(map[common.Hash]struct{})
	)
	for i, h := range vhashes {
		vindex[h] = append(vindex[h], i)
	}
	requestedIndices := mask.Indices()

	for _, vhash := range vhashes {
		if _, ok := filled[vhash]; ok {
			continue
		}
		p.lock.RLock()
		txID, exists := p.lookup.storeidOfBlob(vhash)
		p.lock.RUnlock()
		if !exists {
			continue
		}
		data, err := p.store.Get(txID)
		if err != nil {
			continue
		}
		var ptx BlobTxForPool
		if err := rlp.DecodeBytes(data, &ptx); err != nil {
			continue
		}
		tx := ptx.Tx
		cellsPerBlob := ptx.CellSidecar.Custody.OneCount()
		storedIndices := ptx.CellSidecar.Custody.Indices()

		for blobIdx, hash := range tx.BlobHashes() {
			indices, ok := vindex[hash]
			if !ok {
				continue
			}
			filled[hash] = struct{}{}

			blobCells := make([]*kzg4844.Cell, len(requestedIndices))
			blobProofs := make([]*kzg4844.Proof, len(requestedIndices))

			for i, cellIdx := range requestedIndices {
				pos := -1
				for k, storedIdx := range storedIndices {
					if storedIdx == cellIdx {
						pos = k
						break
					}
				}
				if pos >= 0 {
					cell := ptx.CellSidecar.Cells[blobIdx*cellsPerBlob+pos]
					blobCells[i] = &cell
					proofIdx := blobIdx*kzg4844.CellProofsPerBlob + int(cellIdx)
					if proofIdx < len(ptx.CellSidecar.Proofs) {
						proof := ptx.CellSidecar.Proofs[proofIdx]
						blobProofs[i] = &proof
					}
				}
			}
			for _, idx := range indices {
				cells[idx] = blobCells
				proofs[idx] = blobProofs
			}
		}
	}
	return cells, proofs, nil
}

// availableBlobs returns whether the blobs are available in the subpool.
func (p *BlobPool) availableBlobs(vhashes []common.Hash) []bool {
	available := make([]bool, len(vhashes))
	p.lock.RLock()
	for i, vhash := range vhashes {
		_, available[i] = p.lookup.storeidOfBlob(vhash)
	}
	p.lock.RUnlock()
	return available
}

// Add inserts a set of blob transactions into the pool if they pass validation (both
// consensus validity and pool restrictions).
func (p *BlobPool) Add(txs []*types.Transaction, sync bool) []error {
	errs := make([]error, len(txs))
	for i, tx := range txs {
		if errs[i] = p.ValidateTxBasics(tx); errs[i] != nil {
			continue
		}
		ptx, err := p.cQueue.convert(tx)
		if err != nil {
			errs[i] = err
			continue
		}
		if err := txpool.ValidateCells(ptx.CellSidecar); err != nil {
			errs[i] = err
			continue
		}
		errs[i] = p.AddPooledTx(ptx)
	}
	return errs
}

// AddPooledTx inserts a new blob transaction into the pool if it passes
// validation (both consensus validity and pool restrictions).
func (p *BlobPool) AddPooledTx(ptx *BlobTxForPool) (err error) {
	// The blob pool blocks on adding a transaction. This is because blob txs are
	// only even pulled from the network, so this method will act as the overload
	// protection for fetches.
	waitStart := time.Now()
	p.lock.Lock()
	addwaitHist.Update(time.Since(waitStart).Nanoseconds())

	var announcable []*types.Transaction
	defer func() {
		// Subscribers may access the pool, so notify them only after unlocking.
		p.lock.Unlock()
		if len(announcable) > 0 {
			p.discoverFeed.Send(core.NewTxsEvent{Txs: announcable})
			p.insertFeed.Send(core.NewTxsEvent{Txs: announcable})
		}
	}()

	defer func(start time.Time) {
		addtimeHist.Update(time.Since(start).Nanoseconds())
	}(time.Now())

	announcable, err = p.addLocked(ptx, true)
	return err
}

// addLocked inserts a new blob transaction into the pool if it passes validation (both
// consensus validity and pool restrictions).
func (p *BlobPool) addLocked(ptx *BlobTxForPool, checkGapped bool) (announcable []*types.Transaction, err error) {
	tx := ptx.Tx

	// Ensure the transaction is valid from all perspectives
	if err := p.validateTx(tx); err != nil {
		log.Trace("Transaction validation failed", "hash", tx.Hash(), "err", err)
		switch {
		case errors.Is(err, txpool.ErrUnderpriced):
			addUnderpricedMeter.Mark(1)
		case errors.Is(err, txpool.ErrTxGasPriceTooLow):
			addUnderpricedMeter.Mark(1)
		case errors.Is(err, core.ErrNonceTooLow):
			addStaleMeter.Mark(1)
		case errors.Is(err, core.ErrNonceTooHigh):
			addGappedMeter.Mark(1)
			// Store the tx in memory, and revalidate later
			from, _ := types.Sender(p.signer, tx)
			allowance := p.gappedAllowance(from)
			if allowance >= 1 && len(p.gappedSource) < maxGapped {
				p.gapped[from] = append(p.gapped[from], ptx)
				p.gappedSource[tx.Hash()] = from
				gappedGauge.Update(int64(len(p.gappedSource)))
				log.Trace("added tx to gapped blob queue", "allowance", allowance, "hash", tx.Hash(), "from", from, "nonce", tx.Nonce(), "qlen", len(p.gapped[from]))
				return nil, nil
			} else {
				// if maxGapped is reached, it is better to give time to gapped
				// transactions by keeping the old and dropping this one.
				// Thus replacing a gapped transaction with another gapped transaction
				// is discouraged.
				addGappedFullMeter.Mark(1)
				log.Trace("no gapped blob queue allowance", "allowance", allowance, "hash", tx.Hash(), "from", from, "nonce", tx.Nonce(), "qlen", len(p.gapped[from]))
			}
		case errors.Is(err, core.ErrInsufficientFunds):
			addOverdraftedMeter.Mark(1)
		case errors.Is(err, txpool.ErrAccountLimitExceeded):
			addOvercappedMeter.Mark(1)
		case errors.Is(err, txpool.ErrReplaceUnderpriced):
			addNoreplaceMeter.Mark(1)
		default:
			addInvalidMeter.Mark(1)
		}
		return nil, err
	}
	// If the address is not yet known, request exclusivity to track the account
	// only by this subpool until all transactions are evicted
	from, _ := types.Sender(p.signer, tx) // already validated above
	if _, ok := p.index[from]; !ok {
		if err := p.reserver.Hold(from); err != nil {
			addNonExclusiveMeter.Mark(1)
			return nil, err
		}
		defer func() {
			// If the transaction is rejected by some post-validation check, remove
			// the lock on the reservation set.
			//
			// Note, `err` here is the named error return, which will be initialized
			// by a return statement before running deferred methods. Take care with
			// removing or subscoping err as it will break this clause.
			if err != nil {
				p.reserver.Release(from)
			}
		}()
	}
	// Transaction permitted into the pool from a nonce and cost perspective,
	// insert it into the database and update the indices
	blob, err := rlp.EncodeToBytes(ptx)
	if err != nil {
		log.Error("Failed to encode transaction for storage", "hash", tx.Hash(), "err", err)
		return nil, err
	}
	id, err := p.store.Put(blob)
	if err != nil {
		return nil, err
	}
	meta := newBlobTxMeta(id, p.store.Size(id), ptx)

	var (
		next   = p.state.GetNonce(from)
		offset = int(tx.Nonce() - next)
		newacc = false
	)
	var oldEvictionExecFeeJumps, oldEvictionBlobFeeJumps float64
	if txs, ok := p.index[from]; ok {
		oldEvictionExecFeeJumps = txs[len(txs)-1].evictionExecFeeJumps
		oldEvictionBlobFeeJumps = txs[len(txs)-1].evictionBlobFeeJumps
	}
	if len(p.index[from]) > offset {
		// Transaction replaces a previously queued one
		dropReplacedMeter.Mark(1)

		prev := p.index[from][offset]
		if err := p.store.Delete(prev.id); err != nil {
			// Shitty situation, but try to recover gracefully instead of going boom
			log.Error("Failed to delete replaced transaction", "id", prev.id, "err", err)
		}
		// Update the transaction index
		p.index[from][offset] = meta
		p.spent[from] = new(uint256.Int).Sub(p.spent[from], prev.costCap)
		p.spent[from] = new(uint256.Int).Add(p.spent[from], meta.costCap)

		p.lookup.untrack(prev)
		p.lookup.track(meta, from)
		p.stored += uint64(meta.storageSize) - uint64(prev.storageSize)
	} else {
		// Transaction extends previously scheduled ones
		p.index[from] = append(p.index[from], meta)
		if _, ok := p.spent[from]; !ok {
			p.spent[from] = new(uint256.Int)
			newacc = true
		}
		p.spent[from] = new(uint256.Int).Add(p.spent[from], meta.costCap)
		p.lookup.track(meta, from)
		p.stored += uint64(meta.storageSize)
	}
	// Recompute the rolling eviction fields. In case of a replacement, this will
	// recompute all subsequent fields. In case of an append, this will only do
	// the fresh calculation.
	txs := p.index[from]

	for i := offset; i < len(txs); i++ {
		// The first transaction will always use itself
		if i == 0 {
			txs[0].evictionExecTip = txs[0].execTipCap
			txs[0].evictionExecFeeJumps = txs[0].basefeeJumps
			txs[0].evictionBlobFeeJumps = txs[0].blobfeeJumps

			continue
		}
		// Subsequent transactions will use a rolling calculation
		txs[i].evictionExecTip = txs[i-1].evictionExecTip
		if txs[i].evictionExecTip.Cmp(txs[i].execTipCap) > 0 {
			txs[i].evictionExecTip = txs[i].execTipCap
		}
		txs[i].evictionExecFeeJumps = txs[i-1].evictionExecFeeJumps
		if txs[i].evictionExecFeeJumps > txs[i].basefeeJumps {
			txs[i].evictionExecFeeJumps = txs[i].basefeeJumps
		}
		txs[i].evictionBlobFeeJumps = txs[i-1].evictionBlobFeeJumps
		if txs[i].evictionBlobFeeJumps > txs[i].blobfeeJumps {
			txs[i].evictionBlobFeeJumps = txs[i].blobfeeJumps
		}
	}
	isBlocked := p.blockedAccount[from] > 0
	p.updateBlocked(from)

	// Update the eviction heap with the new information:
	//   - If the transaction is from a new account, add it to the heap
	//   - If the account had a singleton tx replaced, update the heap (new price caps)
	//   - If the account has a transaction replaced or appended, update the heap if significantly changed
	switch {
	case newacc:
		heap.Push(p.evict, from)

	case len(txs) == 1: // 1 tx and not a new acc, must be replacement
		heap.Fix(p.evict, p.evict.index[from])

	default: // replacement or new append
		evictionExecFeeDiff := oldEvictionExecFeeJumps - txs[len(txs)-1].evictionExecFeeJumps
		evictionBlobFeeDiff := oldEvictionBlobFeeJumps - txs[len(txs)-1].evictionBlobFeeJumps

		if math.Abs(evictionExecFeeDiff) > 0.001 || math.Abs(evictionBlobFeeDiff) > 0.001 || isBlocked != (p.blockedAccount[from] > 0) { // need math.Abs, can go up and down
			heap.Fix(p.evict, p.evict.index[from])
		}
	}
	// If the pool went over the allowed data limit, evict transactions until
	// we're again below the threshold
	for p.stored > p.config.Datacap || p.blocked > p.blockedCap {
		p.evict.setBlockedFirst(p.blocked > p.blockedCap)
		p.drop()
	}
	p.updateStorageMetrics()

	addValidMeter.Mark(1)

	// Transaction was added successfully, but we only announce if it is (close to being)
	// includable and the previous one was already announced.
	if p.isAnnouncable(meta) && (meta.nonce == next || (len(txs) > 1 && txs[offset-1].announced)) {
		meta.announced = true
		announcable = append(announcable, tx.WithoutBlobTxSidecar())
	} else {
		log.Trace("Blob transaction not announcable yet", "hash", tx.Hash(), "nonce", tx.Nonce())
	}

	// check the gapped queue for this account and try to promote
	if checkGapped {
		announcable = append(announcable, p.promoteGapped(from)...)
	}
	return announcable, nil
}

// promoteGapped moves gapped transactions of an account into the pool once their
// nonce gap is filled. It evicts the buffer if the sender can no longer send.
func (p *BlobPool) promoteGapped(from common.Address) (announcable []*types.Transaction) {
	if gtxs, ok := p.gapped[from]; ok && len(gtxs) > 0 {
		if !txpool.IsEOA(p.state, from) {
			for _, gtx := range gtxs {
				delete(p.gappedSource, gtx.Tx.Hash())
			}
			delete(p.gapped, from)
			gappedEvictedMeter.Mark(int64(len(gtxs)))
			gappedGauge.Update(int64(len(p.gappedSource)))
			log.Trace("Evicting gapped blob transactions from a sender with code", "count", len(gtxs), "from", from)
			return nil
		}
		// We have to add in nonce order, but we want to stable sort to cater for situations
		// where transactions are replaced, keeping the original receive order for same nonce
		sort.SliceStable(gtxs, func(i, j int) bool {
			return gtxs[i].Tx.Nonce() < gtxs[j].Tx.Nonce()
		})
		for len(gtxs) > 0 {
			stateNonce := p.state.GetNonce(from)
			firstgap := stateNonce + uint64(len(p.index[from]))

			if gtxs[0].Tx.Nonce() > firstgap {
				// Anything beyond the first gap is not addable yet
				break
			}

			// Drop any buffered transactions that became stale in the meantime (included in chain or replaced)
			// If we arrive to the transaction in the pending range (between the state Nonce and first gap, we
			// try to add them now while removing from here.
			ptx := gtxs[0]
			gtxs[0] = nil
			gtxs = gtxs[1:]
			delete(p.gappedSource, ptx.Tx.Hash())

			if ptx.Tx.Nonce() < stateNonce {
				// Stale, drop it. Eventually we could add to limbo here if hash matches.
				log.Trace("Gapped blob transaction became stale", "hash", ptx.Tx.Hash(), "from", from, "nonce", ptx.Tx.Nonce(), "state", stateNonce, "qlen", len(p.gapped[from]))
				continue
			}

			if ptx.Tx.Nonce() <= firstgap {
				// If we hit the pending range, including the first gap, add it and
				// continue to try to add more. We do not recurse here, but continue
				// to loop instead.
				//
				// We are under lock, so we can add the transaction directly.
				if promoted, err := p.addLocked(ptx, false); err == nil {
					announcable = append(announcable, promoted...)
					gappedPromotedMeter.Mark(1)
					log.Trace("Gapped blob transaction added to pool", "hash", ptx.Tx.Hash(), "from", from, "nonce", ptx.Tx.Nonce(), "qlen", len(p.gapped[from]))
				} else {
					log.Trace("Gapped blob transaction not accepted", "hash", ptx.Tx.Hash(), "from", from, "nonce", ptx.Tx.Nonce(), "err", err)
				}
			}
		}
		if len(gtxs) == 0 {
			delete(p.gapped, from)
		} else {
			p.gapped[from] = gtxs
		}
		gappedGauge.Update(int64(len(p.gappedSource)))
	}
	return announcable
}

// drop removes the worst transaction from the pool. It is primarily used when a
// freshly added transaction overflows the pool and needs to evict something. The
// method is also called on startup if the user resizes their storage, might be an
// expensive run but it should be fine-ish.
func (p *BlobPool) drop() {
	// Peek at the account with the worse transaction set to evict from (Go's heap
	// stores the minimum at index zero of the heap slice) and retrieve it's last
	// transaction.
	var (
		from = p.evict.addrs[0] // cannot call drop on empty pool

		txs  = p.index[from]
		drop = txs[len(txs)-1]
		last = len(txs) == 1
	)
	// Remove the transaction from the pool's index
	if last {
		delete(p.index, from)
		delete(p.spent, from)
		p.reserver.Release(from)
	} else {
		txs[len(txs)-1] = nil
		txs = txs[:len(txs)-1]

		p.index[from] = txs
		p.spent[from] = new(uint256.Int).Sub(p.spent[from], drop.costCap)
	}
	p.stored -= uint64(drop.storageSize)
	p.lookup.untrack(drop)
	isBlocked := p.blockedAccount[from] > 0
	p.updateBlocked(from)

	// Remove the transaction from the pool's eviction heap:
	//   - If the entire account was dropped, pop off the address
	//   - Otherwise, if the new tail has better eviction caps, fix the heap
	if last {
		heap.Pop(p.evict)
	} else {
		tail := txs[len(txs)-1] // new tail, surely exists

		evictionExecFeeDiff := tail.evictionExecFeeJumps - drop.evictionExecFeeJumps
		evictionBlobFeeDiff := tail.evictionBlobFeeJumps - drop.evictionBlobFeeJumps

		if evictionExecFeeDiff > 0.001 || evictionBlobFeeDiff > 0.001 || isBlocked != (p.blockedAccount[from] > 0) { // no need for math.Abs, monotonic decreasing
			heap.Fix(p.evict, 0)
		}
	}
	// Remove the transaction from the data store
	log.Debug("Evicting overflown blob transaction", "from", from, "evicted", drop.nonce, "id", drop.id)
	dropOverflownMeter.Mark(1)

	if err := p.store.Delete(drop.id); err != nil {
		log.Error("Failed to drop evicted transaction", "id", drop.id, "err", err)
	}
}

// Pending retrieves all currently processable transactions, grouped by origin
// account and sorted by nonce.
//
// The transactions can also be pre-filtered by the dynamic fee components to
// reduce allocations and load on downstream subsystems.
func (p *BlobPool) Pending(filter txpool.PendingFilter) (map[common.Address][]*txpool.LazyTransaction, int) {
	// If only plain transactions are requested, this pool is unsuitable as it
	// contains none, don't even bother.
	if !filter.BlobTxs {
		return nil, 0
	}
	// Track the amount of time waiting to retrieve the list of pending blob txs
	// from the pool and the amount of time actually spent on assembling the data.
	// The latter will be pretty much moot, but we've kept it to have symmetric
	// across all user operations.
	pendStart := time.Now()
	p.lock.RLock()
	pendwaitHist.Update(time.Since(pendStart).Nanoseconds())
	defer p.lock.RUnlock()

	execStart := time.Now()
	defer func() {
		pendtimeHist.Update(time.Since(execStart).Nanoseconds())
	}()

	var count int
	pending := make(map[common.Address][]*txpool.LazyTransaction, len(p.index))
	for addr, txs := range p.index {
		lazies := make([]*txpool.LazyTransaction, 0, len(txs))
		for _, tx := range txs {
			// Skip v0 or v1 blob transactions depending on the filter
			if tx.version != filter.BlobVersion {
				break // skip the rest because of nonce ordering
			}

			// If transaction filtering was requested, discard badly priced ones
			if filter.MinTip != nil && filter.BaseFee != nil {
				if tx.execFeeCap.Lt(filter.BaseFee) {
					break // basefee too low, cannot be included, discard rest of txs from the account
				}
				tip := new(uint256.Int).Sub(tx.execFeeCap, filter.BaseFee)
				if tip.Gt(tx.execTipCap) {
					tip = tx.execTipCap
				}
				if tip.Lt(filter.MinTip) {
					break // allowed or remaining tip too low, cannot be included, discard rest of txs from the account
				}
			}
			if filter.BlobFee != nil {
				if tx.blobFeeCap.Lt(filter.BlobFee) {
					break // blobfee too low, cannot be included, discard rest of txs from the account
				}
			}
			if filter.GasLimitCap != 0 {
				if tx.execGas > filter.GasLimitCap {
					break // execution gas limit is too high
				}
			}
			// Skip transactions without enough cells to recover blobs
			if !filter.PartialCells && tx.custody != nil && tx.custody.OneCount() < kzg4844.DataPerBlob {
				break // not enough cells to build a full payload, discard rest of txs from the account
			}
			// Transaction was accepted according to the filter, append to the pending list
			lazies = append(lazies, &txpool.LazyTransaction{
				Pool:      p,
				Hash:      tx.hash,
				Time:      tx.firstSeen,
				GasFeeCap: tx.execFeeCap,
				GasTipCap: tx.execTipCap,
				Gas:       tx.execGas,
				BlobGas:   tx.blobGas,
			})
		}
		if len(lazies) > 0 {
			pending[addr] = lazies
			count += len(lazies)
		}
	}
	return pending, count
}

// updateStorageMetrics retrieves a bunch of stats from the data store and pushes
// them out as metrics.
func (p *BlobPool) updateStorageMetrics() {
	stats := p.store.Infos()

	var (
		dataused uint64
		datareal uint64
		slotused uint64

		oversizedDataused uint64
		oversizedDatagaps uint64
		oversizedSlotused uint64
		oversizedSlotgaps uint64
	)
	for _, shelf := range stats.Shelves {
		slotDataused := shelf.FilledSlots * uint64(shelf.SlotSize)
		slotDatagaps := shelf.GappedSlots * uint64(shelf.SlotSize)

		dataused += slotDataused
		datareal += slotDataused + slotDatagaps
		slotused += shelf.FilledSlots

		metrics.GetOrRegisterGauge(fmt.Sprintf(shelfDatausedGaugeName, shelf.SlotSize/blobSize), nil).Update(int64(slotDataused))
		metrics.GetOrRegisterGauge(fmt.Sprintf(shelfDatagapsGaugeName, shelf.SlotSize/blobSize), nil).Update(int64(slotDatagaps))
		metrics.GetOrRegisterGauge(fmt.Sprintf(shelfSlotusedGaugeName, shelf.SlotSize/blobSize), nil).Update(int64(shelf.FilledSlots))
		metrics.GetOrRegisterGauge(fmt.Sprintf(shelfSlotgapsGaugeName, shelf.SlotSize/blobSize), nil).Update(int64(shelf.GappedSlots))

		maxBlobs := eip4844.LatestMaxBlobsPerBlock(p.chain.Config())
		if shelf.SlotSize/blobSize > uint32(maxBlobs) {
			oversizedDataused += slotDataused
			oversizedDatagaps += slotDatagaps
			oversizedSlotused += shelf.FilledSlots
			oversizedSlotgaps += shelf.GappedSlots
		}
	}
	datausedGauge.Update(int64(dataused))
	datarealGauge.Update(int64(datareal))
	slotusedGauge.Update(int64(slotused))
	blockedGauge.Update(int64(p.blocked))

	oversizedDatausedGauge.Update(int64(oversizedDataused))
	oversizedDatagapsGauge.Update(int64(oversizedDatagaps))
	oversizedSlotusedGauge.Update(int64(oversizedSlotused))
	oversizedSlotgapsGauge.Update(int64(oversizedSlotgaps))

	p.updateLimboMetrics()
}

// updateLimboMetrics retrieves a bunch of stats from the limbo store and pushes
// them out as metrics.
func (p *BlobPool) updateLimboMetrics() {
	stats := p.limbo.store.Infos()

	var (
		dataused uint64
		datareal uint64
		slotused uint64
	)
	for _, shelf := range stats.Shelves {
		slotDataused := shelf.FilledSlots * uint64(shelf.SlotSize)
		slotDatagaps := shelf.GappedSlots * uint64(shelf.SlotSize)

		dataused += slotDataused
		datareal += slotDataused + slotDatagaps
		slotused += shelf.FilledSlots

		metrics.GetOrRegisterGauge(fmt.Sprintf(limboShelfDatausedGaugeName, shelf.SlotSize/blobSize), nil).Update(int64(slotDataused))
		metrics.GetOrRegisterGauge(fmt.Sprintf(limboShelfDatagapsGaugeName, shelf.SlotSize/blobSize), nil).Update(int64(slotDatagaps))
		metrics.GetOrRegisterGauge(fmt.Sprintf(limboShelfSlotusedGaugeName, shelf.SlotSize/blobSize), nil).Update(int64(shelf.FilledSlots))
		metrics.GetOrRegisterGauge(fmt.Sprintf(limboShelfSlotgapsGaugeName, shelf.SlotSize/blobSize), nil).Update(int64(shelf.GappedSlots))
	}
	limboDatausedGauge.Update(int64(dataused))
	limboDatarealGauge.Update(int64(datareal))
	limboSlotusedGauge.Update(int64(slotused))
}

// SubscribeTransactions registers a subscription for new transaction events,
// supporting feeding only newly seen or also resurrected transactions.
func (p *BlobPool) SubscribeTransactions(ch chan<- core.NewTxsEvent, reorgs bool) event.Subscription {
	if reorgs {
		return p.insertFeed.Subscribe(ch)
	} else {
		return p.discoverFeed.Subscribe(ch)
	}
}

// Nonce returns the next nonce of an account, with all transactions executable
// by the pool already applied on top.
func (p *BlobPool) Nonce(addr common.Address) uint64 {
	// We need a write lock here, since state.GetNonce might write the cache.
	p.lock.Lock()
	defer p.lock.Unlock()

	if txs, ok := p.index[addr]; ok {
		return txs[len(txs)-1].nonce + 1
	}
	return p.state.GetNonce(addr)
}

// gappedAllowance returns the number of gapped transactions still
// allowed for the given account. Allowance is based on a slow-start
// logic, allowing more gaps (resource usage) to accounts with a
// higher nonce. Can also return negative values.
func (p *BlobPool) gappedAllowance(addr common.Address) int {
	// Gaps happen, but we don't want to allow too many.
	// Use log10(nonce+1) as the allowance, with a minimum of 0.
	nonce := p.state.GetNonce(addr)
	allowance := int(math.Log10(float64(nonce + 1)))
	// Cap the allowance to the remaining pool space
	return min(allowance, maxTxsPerAccount-len(p.index[addr])) - len(p.gapped[addr])
}

// evictGapped removes the old transactions from the gapped reorder buffer.
// Concurrency: The caller must hold the pool lock before calling this function.
func (p *BlobPool) evictGapped() {
	cutoff := time.Now().Add(-gappedLifetime)
	for from, txs := range p.gapped {
		nonce := p.state.GetNonce(from)

		// Reuse the original slice to avoid extra allocations.
		// This is safe because we only keep references to the
		// original gappedTx objects, and we overwrite the slice
		// for this account after filtering.
		keep := txs[:0]
		for i, gtx := range txs {
			if gtx.Tx.Time().Before(cutoff) || gtx.Tx.Nonce() < nonce {
				// Evict old or stale transactions
				// Should we add stale to limbo here if it would belong?
				delete(p.gappedSource, gtx.Tx.Hash())
				txs[i] = nil // Explicitly nil out evicted element
			} else {
				keep = append(keep, gtx)
			}
		}
		if evicted := len(txs) - len(keep); evicted > 0 {
			gappedEvictedMeter.Mark(int64(evicted))
			log.Trace("Evicting old gapped blob transactions", "count", evicted, "from", from)
		}
		clear(txs[len(keep):])

		if len(keep) == 0 {
			delete(p.gapped, from)
		} else {
			p.gapped[from] = keep
		}
	}
	gappedGauge.Update(int64(len(p.gappedSource)))
}

// setReach sets the lowest fees that a block can have announceHeadstart blocks
// after the next one, a pair with the next block built on the head and one with
// it built on the head's parent. A transaction's fee caps must reach both fees
// of a pair for it to be announced.
func (p *BlobPool) setReach(head *types.Header) {
	for i, fees := range txpool.LowestFees(p.chain.Config(), head, announceHeadstart) {
		p.reach[i].baseFee, p.reach[i].blobFee = new(uint256.Int), new(uint256.Int)
		if fees.BaseFee != nil {
			p.reach[i].baseFee.SetFromBig(fees.BaseFee)
		}
		if fees.BlobFee != nil {
			p.reach[i].blobFee.SetFromBig(fees.BlobFee)
		}
	}
}

// isAnnouncable reports whether a transaction's fee caps reach both lowest fees
// that a block can have announceHeadstart blocks after the next one, with the
// next block built on the head or on the head's parent.
func (p *BlobPool) isAnnouncable(meta *blobTxMeta) bool {
	for _, fees := range p.reach {
		if meta.execFeeCap.Cmp(fees.baseFee) >= 0 && meta.blobFeeCap.Cmp(fees.blobFee) >= 0 {
			return true
		}
	}
	return false
}

// Stats retrieves the current pool stats, namely the number of pending and the
// number of queued (non-executable) transactions.
func (p *BlobPool) Stats() (int, int) {
	p.lock.RLock()
	defer p.lock.RUnlock()

	var pending int
	for _, txs := range p.index {
		pending += len(txs)
	}
	var queue int
	for _, txs := range p.gapped {
		queue += len(txs)
	}
	return pending, queue
}

// Content retrieves the data content of the transaction pool, returning all the
// pending as well as queued transactions, grouped by account and sorted by nonce.
//
// For the blob pool, this method will return nothing for now.
// TODO(karalabe): Abstract out the returned metadata.
func (p *BlobPool) Content() (map[common.Address][]*types.Transaction, map[common.Address][]*types.Transaction) {
	return make(map[common.Address][]*types.Transaction), make(map[common.Address][]*types.Transaction)
}

// ContentFrom retrieves the data content of the transaction pool, returning the
// pending as well as queued transactions of this address, grouped by nonce.
//
// For the blob pool, this method will return nothing for now.
// TODO(karalabe): Abstract out the returned metadata.
func (p *BlobPool) ContentFrom(addr common.Address) ([]*types.Transaction, []*types.Transaction) {
	return []*types.Transaction{}, []*types.Transaction{}
}

// Status returns the known status (unknown/pending/queued) of a transaction
// identified by their hashes.
func (p *BlobPool) Status(hash common.Hash) txpool.TxStatus {
	p.lock.RLock()
	defer p.lock.RUnlock()

	if p.lookup.exists(hash) {
		return txpool.TxStatusPending
	}
	if _, gapped := p.gappedSource[hash]; gapped {
		return txpool.TxStatusQueued
	}
	return txpool.TxStatusUnknown
}

// Withheld implements txpool.SubPool, telling the status of a transaction and,
// if it is pending, whether it is withheld from peers and why, and if its fee
// caps are too low, the fees they must reach: both fees of one of the pairs.
func (p *BlobPool) Withheld(hash common.Hash) (txpool.TxStatus, txpool.Withholding, []txpool.Fees) {
	p.lock.RLock()
	defer p.lock.RUnlock()

	from, ok := p.lookup.senderOfTx(hash)
	if !ok {
		if _, gapped := p.gappedSource[hash]; gapped {
			return txpool.TxStatusQueued, txpool.NotWithheld, nil
		}
		return txpool.TxStatusUnknown, txpool.NotWithheld, nil
	}
	txs := p.index[from]
	for i, meta := range txs {
		if meta.hash != hash {
			continue
		}
		switch {
		case meta.announced:
			return txpool.TxStatusPending, txpool.NotWithheld, nil
		case !p.isAnnouncable(meta):
			return txpool.TxStatusPending, txpool.WithheldLowFee, p.reachFees()
		case i > 0 && !txs[i-1].announced:
			return txpool.TxStatusPending, txpool.WithheldBlocked, nil
		default:
			// Its predecessor was announced after it arrived, by a replacement:
			// the next head checks it
			return txpool.TxStatusPending, txpool.WithheldReview, nil
		}
	}
	return txpool.TxStatusPending, txpool.NotWithheld, nil
}

// reachFees returns the pairs of lowest fees that a transaction's fee caps
// must reach for it to be announced, leaving out a pair that the other one is
// at or below in both fees.
func (p *BlobPool) reachFees() []txpool.Fees {
	var (
		head, parent = p.reach[0], p.reach[1]
		onHead       = txpool.Fees{BaseFee: head.baseFee.ToBig(), BlobFee: head.blobFee.ToBig()}
		onParent     = txpool.Fees{BaseFee: parent.baseFee.ToBig(), BlobFee: parent.blobFee.ToBig()}
	)
	switch {
	case head.baseFee.Cmp(parent.baseFee) <= 0 && head.blobFee.Cmp(parent.blobFee) <= 0:
		return []txpool.Fees{onHead}
	case parent.baseFee.Cmp(head.baseFee) <= 0 && parent.blobFee.Cmp(head.blobFee) <= 0:
		return []txpool.Fees{onParent}
	default:
		return []txpool.Fees{onHead, onParent}
	}
}

// Clear implements txpool.SubPool, removing all tracked transactions
// from the blob pool and persistent store.
//
// Note, do not use this in production / live code. In live code, the pool is
// meant to reset on a separate thread to avoid DoS vectors.
func (p *BlobPool) Clear() {
	p.lock.Lock()
	defer p.lock.Unlock()

	// manually iterating and deleting every entry is super sub-optimal
	// However, Clear is not currently used in production so
	// performance is not critical at the moment.
	for hash := range p.lookup.txIndex {
		id, _ := p.lookup.storeidOfTx(hash)
		if err := p.store.Delete(id); err != nil {
			log.Warn("failed to delete blob tx from backing store", "err", err)
		}
	}
	for hash := range p.lookup.blobIndex {
		id, _ := p.lookup.storeidOfBlob(hash)
		if err := p.store.Delete(id); err != nil {
			log.Warn("failed to delete blob from backing store", "err", err)
		}
	}

	// unreserve each tracked account.  Ideally, we could just clear the
	// reservation map in the parent txpool context.  However, if we clear in
	// parent context, to avoid exposing the subpool lock, we have to lock the
	// reservations and then lock each subpool.
	//
	// This creates the potential for a deadlock situation:
	//
	// * TxPool.Clear locks the reservations
	// * a new transaction is received which locks the subpool mutex
	// * TxPool.Clear attempts to lock subpool mutex
	//
	// The transaction addition may attempt to reserve the sender addr which
	// can't happen until Clear releases the reservation lock.  Clear cannot
	// acquire the subpool lock until the transaction addition is completed.
	for acct := range p.index {
		p.reserver.Release(acct)
	}
	p.lookup = newLookup()
	p.index = make(map[common.Address][]*blobTxMeta)
	p.spent = make(map[common.Address]*uint256.Int)
	p.blockedAccount = make(map[common.Address]uint64)

	// Reset counters and the gapped buffer
	p.stored = 0
	p.blocked = 0
	p.gapped = make(map[common.Address][]*BlobTxForPool)
	p.gappedSource = make(map[common.Hash]common.Address)

	var (
		basefee = uint256.MustFromBig(eip1559.CalcBaseFee(p.chain.Config(), p.head.Load()))
		blobfee = uint256.NewInt(params.BlobTxMinBlobGasprice)
	)
	p.evict = newPriceHeap(basefee, blobfee, p.index, p.blockedAccount)
}

// GetCustody returns the custody bitmap for a given transaction hash.
func (p *BlobPool) GetCustody(hash common.Hash) *types.CustodyBitmap {
	p.lock.RLock()
	defer p.lock.RUnlock()
	if meta := p.lookup.txIndex[hash]; meta != nil {
		return &meta.custody
	}
	return nil
}
