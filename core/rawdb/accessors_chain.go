// Copyright 2018 The go-ethereum Authors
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
	"bytes"
	"encoding/binary"
	"fmt"
	"math/big"
	"slices"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/misc/eip4844"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
)

// ReadCanonicalHash retrieves the hash assigned to a canonical block number.
func ReadCanonicalHash(db ethdb.Reader, number uint64) common.Hash {
	var data []byte
	db.ReadAncients(func(reader ethdb.AncientReaderOp) error {
		data, _ = reader.Ancient(ChainFreezerHashTable, number)
		if len(data) == 0 {
			// Get it by hash from leveldb
			data, _ = db.Get(headerHashKey(number))
		}
		return nil
	})
	return common.BytesToHash(data)
}

// WriteCanonicalHash stores the hash assigned to a canonical block number.
func WriteCanonicalHash(db ethdb.KeyValueWriter, hash common.Hash, number uint64) {
	if err := db.Put(headerHashKey(number), hash.Bytes()); err != nil {
		log.Crit("Failed to store number to hash mapping", "err", err)
	}
}

// DeleteCanonicalHash removes the number to hash canonical mapping.
func DeleteCanonicalHash(db ethdb.KeyValueWriter, number uint64) {
	if err := db.Delete(headerHashKey(number)); err != nil {
		log.Crit("Failed to delete number to hash mapping", "err", err)
	}
}

// ReadAllHashes retrieves all the hashes assigned to blocks at a certain heights,
// both canonical and reorged forks included.
func ReadAllHashes(db ethdb.Iteratee, number uint64) []common.Hash {
	prefix := headerKeyPrefix(number)

	hashes := make([]common.Hash, 0, 1)
	it := db.NewIterator(prefix, nil)
	defer it.Release()

	for it.Next() {
		if key := it.Key(); len(key) == len(prefix)+32 {
			hashes = append(hashes, common.BytesToHash(key[len(key)-32:]))
		}
	}
	return hashes
}

type NumberHash struct {
	Number uint64
	Hash   common.Hash
}

// ReadHeaderNumber returns the header number assigned to a hash.
func ReadHeaderNumber(db ethdb.KeyValueReader, hash common.Hash) (uint64, bool) {
	data, _ := db.Get(headerNumberKey(hash))
	if len(data) != 8 {
		return 0, false
	}
	number := binary.BigEndian.Uint64(data)
	return number, true
}

// WriteHeaderNumber stores the hash->number mapping.
func WriteHeaderNumber(db ethdb.KeyValueWriter, hash common.Hash, number uint64) {
	key := headerNumberKey(hash)
	enc := encodeBlockNumber(number)
	if err := db.Put(key, enc); err != nil {
		log.Crit("Failed to store hash to number mapping", "err", err)
	}
}

// DeleteHeaderNumber removes hash->number mapping.
func DeleteHeaderNumber(db ethdb.KeyValueWriter, hash common.Hash) {
	if err := db.Delete(headerNumberKey(hash)); err != nil {
		log.Crit("Failed to delete hash to number mapping", "err", err)
	}
}

// ReadHeadHeaderHash retrieves the hash of the current canonical head header.
func ReadHeadHeaderHash(db ethdb.KeyValueReader) common.Hash {
	data, _ := db.Get(headHeaderKey)
	if len(data) == 0 {
		return common.Hash{}
	}
	return common.BytesToHash(data)
}

// WriteHeadHeaderHash stores the hash of the current canonical head header.
func WriteHeadHeaderHash(db ethdb.KeyValueWriter, hash common.Hash) {
	if err := db.Put(headHeaderKey, hash.Bytes()); err != nil {
		log.Crit("Failed to store last header's hash", "err", err)
	}
}

// ReadHeadBlockHash retrieves the hash of the current canonical head block.
func ReadHeadBlockHash(db ethdb.KeyValueReader) common.Hash {
	data, _ := db.Get(headBlockKey)
	if len(data) == 0 {
		return common.Hash{}
	}
	return common.BytesToHash(data)
}

// WriteHeadBlockHash stores the head block's hash.
func WriteHeadBlockHash(db ethdb.KeyValueWriter, hash common.Hash) {
	if err := db.Put(headBlockKey, hash.Bytes()); err != nil {
		log.Crit("Failed to store last block's hash", "err", err)
	}
}

// ReadHeadFastBlockHash retrieves the hash of the current fast-sync head block.
func ReadHeadFastBlockHash(db ethdb.KeyValueReader) common.Hash {
	data, _ := db.Get(headFastBlockKey)
	if len(data) == 0 {
		return common.Hash{}
	}
	return common.BytesToHash(data)
}

// WriteHeadFastBlockHash stores the hash of the current fast-sync head block.
func WriteHeadFastBlockHash(db ethdb.KeyValueWriter, hash common.Hash) {
	if err := db.Put(headFastBlockKey, hash.Bytes()); err != nil {
		log.Crit("Failed to store last fast block's hash", "err", err)
	}
}

// ReadFinalizedBlockHash retrieves the hash of the finalized block.
func ReadFinalizedBlockHash(db ethdb.KeyValueReader) common.Hash {
	data, _ := db.Get(headFinalizedBlockKey)
	if len(data) == 0 {
		return common.Hash{}
	}
	return common.BytesToHash(data)
}

// WriteFinalizedBlockHash stores the hash of the finalized block.
func WriteFinalizedBlockHash(db ethdb.KeyValueWriter, hash common.Hash) {
	if err := db.Put(headFinalizedBlockKey, hash.Bytes()); err != nil {
		log.Crit("Failed to store last finalized block's hash", "err", err)
	}
}

// ReadLastPivotNumber retrieves the number of the last pivot block. If the node
// has never attempted snap sync, the last pivot will always be nil. The marker
// is written during snap sync and never cleared, so that a rewind below the
// pivot can be detected.
func ReadLastPivotNumber(db ethdb.KeyValueReader) *uint64 {
	data, _ := db.Get(lastPivotKey)
	if len(data) == 0 {
		return nil
	}
	var pivot uint64
	if err := rlp.DecodeBytes(data, &pivot); err != nil {
		log.Error("Invalid pivot block number in database", "err", err)
		return nil
	}
	return &pivot
}

// WriteLastPivotNumber stores the number of the last pivot block.
func WriteLastPivotNumber(db ethdb.KeyValueWriter, pivot uint64) {
	enc, err := rlp.EncodeToBytes(pivot)
	if err != nil {
		log.Crit("Failed to encode pivot block number", "err", err)
	}
	if err := db.Put(lastPivotKey, enc); err != nil {
		log.Crit("Failed to store pivot block number", "err", err)
	}
}

// ReadTxIndexTail retrieves the number of oldest indexed block
// whose transaction indices has been indexed.
func ReadTxIndexTail(db ethdb.KeyValueReader) *uint64 {
	data, _ := db.Get(txIndexTailKey)
	if len(data) != 8 {
		return nil
	}
	number := binary.BigEndian.Uint64(data)
	return &number
}

// WriteTxIndexTail stores the number of oldest indexed block
// into database.
func WriteTxIndexTail(db ethdb.KeyValueWriter, number uint64) {
	if err := db.Put(txIndexTailKey, encodeBlockNumber(number)); err != nil {
		log.Crit("Failed to store the transaction index tail", "err", err)
	}
}

// DeleteTxIndexTail deletes the number of oldest indexed block
// from database.
func DeleteTxIndexTail(db ethdb.KeyValueWriter) {
	if err := db.Delete(txIndexTailKey); err != nil {
		log.Crit("Failed to delete the transaction index tail", "err", err)
	}
}

// ReadHeaderRange returns the rlp-encoded headers, starting at 'number', and going
// backwards towards genesis. This method assumes that the caller already has
// placed a cap on count, to prevent DoS issues.
// Since this method operates in head-towards-genesis mode, it will return an empty
// slice in case the head ('number') is missing. Hence, the caller must ensure that
// the head ('number') argument is actually an existing header.
//
// N.B: Since the input is a number, as opposed to a hash, it's implicit that
// this method only operates on canon headers.
func ReadHeaderRange(db ethdb.Reader, number uint64, count uint64) []rlp.RawValue {
	var rlpHeaders []rlp.RawValue
	if count == 0 {
		return rlpHeaders
	}
	i := number
	if count-1 > number {
		// It's ok to request block 0, 1 item
		count = number + 1
	}
	limit, _ := db.Ancients()
	// First read live blocks
	if i >= limit {
		// If we need to read live blocks, we need to figure out the hash first
		hash := ReadCanonicalHash(db, number)
		for ; i >= limit && count > 0; i-- {
			if data, _ := db.Get(headerKey(i, hash)); len(data) > 0 {
				rlpHeaders = append(rlpHeaders, data)
				// Get the parent hash for next query
				hash = types.HeaderParentHashFromRLP(data)
			} else {
				break // Maybe got moved to ancients
			}
			count--
		}
	}
	if count == 0 {
		return rlpHeaders
	}
	// read remaining from ancients, cap at 2M
	data, err := db.AncientRange(ChainFreezerHeaderTable, i+1-count, count, 2*1024*1024)
	if err != nil {
		log.Error("Failed to read headers from freezer", "err", err)
		return rlpHeaders
	}
	if uint64(len(data)) != count {
		log.Warn("Incomplete read of headers from freezer", "wanted", count, "read", len(data))
		return rlpHeaders
	}
	// The data is on the order [h, h+1, .., n] -- reordering needed
	for i := range data {
		rlpHeaders = append(rlpHeaders, data[len(data)-1-i])
	}
	return rlpHeaders
}

// ReadHeaderRLP retrieves a block header in its raw RLP database encoding.
func ReadHeaderRLP(db ethdb.Reader, hash common.Hash, number uint64) rlp.RawValue {
	var data []byte
	db.ReadAncients(func(reader ethdb.AncientReaderOp) error {
		// First try to look up the data in ancient database. Extra hash
		// comparison is necessary since ancient database only maintains
		// the canonical data.
		data, _ = reader.Ancient(ChainFreezerHeaderTable, number)
		if len(data) > 0 && crypto.Keccak256Hash(data) == hash {
			return nil
		}
		// If not, try reading from leveldb
		data, _ = db.Get(headerKey(number, hash))
		return nil
	})
	return data
}

// HasHeader verifies the existence of a block header corresponding to the hash.
func HasHeader(db ethdb.Reader, hash common.Hash, number uint64) bool {
	if isCanon(db, number, hash) {
		return true
	}
	if has, err := db.Has(headerKey(number, hash)); !has || err != nil {
		return false
	}
	return true
}

// ReadHeader retrieves the block header corresponding to the hash.
func ReadHeader(db ethdb.Reader, hash common.Hash, number uint64) *types.Header {
	data := ReadHeaderRLP(db, hash, number)
	if len(data) == 0 {
		return nil
	}
	header := new(types.Header)
	if err := rlp.DecodeBytes(data, header); err != nil {
		log.Error("Invalid block header RLP", "hash", hash, "err", err)
		return nil
	}
	return header
}

// WriteHeader stores a block header into the database and also stores the hash-
// to-number mapping.
func WriteHeader(db ethdb.KeyValueWriter, header *types.Header) {
	var (
		hash   = header.Hash()
		number = header.Number.Uint64()
	)
	// Write the hash -> number mapping
	WriteHeaderNumber(db, hash, number)

	// Write the encoded header
	data, err := rlp.EncodeToBytes(header)
	if err != nil {
		log.Crit("Failed to RLP encode header", "err", err)
	}
	key := headerKey(number, hash)
	if err := db.Put(key, data); err != nil {
		log.Crit("Failed to store header", "err", err)
	}
}

// DeleteHeader removes all block header data associated with a hash.
func DeleteHeader(db ethdb.KeyValueWriter, hash common.Hash, number uint64) {
	deleteHeaderWithoutNumber(db, hash, number)
	if err := db.Delete(headerNumberKey(hash)); err != nil {
		log.Crit("Failed to delete hash to number mapping", "err", err)
	}
}

// deleteHeaderWithoutNumber removes only the block header but does not remove
// the hash to number mapping.
func deleteHeaderWithoutNumber(db ethdb.KeyValueWriter, hash common.Hash, number uint64) {
	if err := db.Delete(headerKey(number, hash)); err != nil {
		log.Crit("Failed to delete header", "err", err)
	}
}

// isCanon is an internal utility method, to check whether the given number/hash
// is part of the ancient (canon) set.
func isCanon(reader ethdb.AncientReaderOp, number uint64, hash common.Hash) bool {
	h, err := reader.Ancient(ChainFreezerHashTable, number)
	if err != nil {
		return false
	}
	return bytes.Equal(h, hash[:])
}

// ReadBodyRLP retrieves the block body (transactions and uncles) in RLP encoding.
func ReadBodyRLP(db ethdb.Reader, hash common.Hash, number uint64) rlp.RawValue {
	// First try to look up the data in ancient database. Extra hash
	// comparison is necessary since ancient database only maintains
	// the canonical data.
	var data []byte
	db.ReadAncients(func(reader ethdb.AncientReaderOp) error {
		// Check if the data is in ancients
		if isCanon(reader, number, hash) {
			data, _ = reader.Ancient(ChainFreezerBodiesTable, number)
			return nil
		}
		// If not, try reading from leveldb
		data, _ = db.Get(blockBodyKey(number, hash))
		return nil
	})
	return data
}

// ReadCanonicalBodyRLP retrieves the block body (transactions and uncles) for the
// canonical block at number, in RLP encoding. Optionally it takes the block hash
// to avoid looking it up
func ReadCanonicalBodyRLP(db ethdb.Reader, number uint64, hash *common.Hash) rlp.RawValue {
	var data []byte
	db.ReadAncients(func(reader ethdb.AncientReaderOp) error {
		data, _ = reader.Ancient(ChainFreezerBodiesTable, number)
		if len(data) > 0 {
			return nil
		}
		// Block is not in ancients, read from leveldb by hash and number.
		if hash != nil {
			data, _ = db.Get(blockBodyKey(number, *hash))
		} else {
			// Note: ReadCanonicalHash cannot be used here because it also
			// calls ReadAncients internally.
			hashBytes, _ := db.Get(headerHashKey(number))
			data, _ = db.Get(blockBodyKey(number, common.BytesToHash(hashBytes)))
		}
		return nil
	})
	return data
}

// WriteBodyRLP stores an RLP encoded block body into the database.
func WriteBodyRLP(db ethdb.KeyValueWriter, hash common.Hash, number uint64, rlp rlp.RawValue) {
	if err := db.Put(blockBodyKey(number, hash), rlp); err != nil {
		log.Crit("Failed to store block body", "err", err)
	}
}

// HasBody verifies the existence of a block body corresponding to the hash.
func HasBody(db ethdb.Reader, hash common.Hash, number uint64) bool {
	if isCanon(db, number, hash) {
		return true
	}
	if has, err := db.Has(blockBodyKey(number, hash)); !has || err != nil {
		return false
	}
	return true
}

// ReadBody retrieves the block body corresponding to the hash.
func ReadBody(db ethdb.Reader, hash common.Hash, number uint64) *types.Body {
	data := ReadBodyRLP(db, hash, number)
	if len(data) == 0 {
		return nil
	}
	body := new(types.Body)
	if err := rlp.DecodeBytes(data, body); err != nil {
		log.Error("Invalid block body RLP", "hash", hash, "err", err)
		return nil
	}
	return body
}

// WriteBody stores a block body into the database.
func WriteBody(db ethdb.KeyValueWriter, hash common.Hash, number uint64, body *types.Body) {
	data, err := rlp.EncodeToBytes(body)
	if err != nil {
		log.Crit("Failed to RLP encode body", "err", err)
	}
	WriteBodyRLP(db, hash, number, data)
}

// DeleteBody removes all block body data associated with a hash.
func DeleteBody(db ethdb.KeyValueWriter, hash common.Hash, number uint64) {
	if err := db.Delete(blockBodyKey(number, hash)); err != nil {
		log.Crit("Failed to delete block body", "err", err)
	}
}

// HasReceipts verifies the existence of all the transaction receipts belonging
// to a block.
func HasReceipts(db ethdb.Reader, hash common.Hash, number uint64) bool {
	if isCanon(db, number, hash) {
		return true
	}
	if has, err := db.Has(blockReceiptsKey(number, hash)); !has || err != nil {
		return false
	}
	return true
}

// ReadReceiptsRLP retrieves all the transaction receipts belonging to a block in RLP encoding.
func ReadReceiptsRLP(db ethdb.Reader, hash common.Hash, number uint64) rlp.RawValue {
	var data []byte
	db.ReadAncients(func(reader ethdb.AncientReaderOp) error {
		// Check if the data is in ancients
		if isCanon(reader, number, hash) {
			data, _ = reader.Ancient(ChainFreezerReceiptTable, number)
			return nil
		}
		// If not, try reading from leveldb
		data, _ = db.Get(blockReceiptsKey(number, hash))
		return nil
	})
	return data
}

// ReadCanonicalReceiptsRLP retrieves the receipts RLP for the canonical block at
// number, in RLP encoding. Optionally it takes the block hash to avoid looking it up.
func ReadCanonicalReceiptsRLP(db ethdb.Reader, number uint64, hash *common.Hash) rlp.RawValue {
	var data []byte
	db.ReadAncients(func(reader ethdb.AncientReaderOp) error {
		data, _ = reader.Ancient(ChainFreezerReceiptTable, number)
		if len(data) > 0 {
			return nil
		}
		// Block is not in ancients, read from leveldb by hash and number.
		if hash != nil {
			data, _ = db.Get(blockReceiptsKey(number, *hash))
		} else {
			// Note: ReadCanonicalHash cannot be used here because it also
			// calls ReadAncients internally.
			hashBytes, _ := db.Get(headerHashKey(number))
			data, _ = db.Get(blockReceiptsKey(number, common.BytesToHash(hashBytes)))
		}
		return nil
	})
	return data
}

// ReadRawReceipts retrieves all the transaction receipts belonging to a block.
// The receipt metadata fields and the Bloom are not guaranteed to be populated,
// so they should not be used. Use ReadReceipts instead if the metadata is needed.
func ReadRawReceipts(db ethdb.Reader, hash common.Hash, number uint64) types.Receipts {
	// Retrieve the flattened receipt slice
	data := ReadReceiptsRLP(db, hash, number)
	if len(data) == 0 {
		return nil
	}
	// Convert the receipts from their storage form to their internal representation
	storageReceipts := []*types.ReceiptForStorage{}
	if err := rlp.DecodeBytes(data, &storageReceipts); err != nil {
		log.Error("Invalid receipt array RLP", "hash", hash, "err", err)
		return nil
	}
	receipts := make(types.Receipts, len(storageReceipts))
	for i, storageReceipt := range storageReceipts {
		receipts[i] = (*types.Receipt)(storageReceipt)
	}
	return receipts
}

// ReadReceipts retrieves all the transaction receipts belonging to a block, including
// its corresponding metadata fields. If it is unable to populate these metadata
// fields then nil is returned.
//
// The current implementation populates these metadata fields by reading the receipts'
// corresponding block body, so if the block body is not found it will return nil even
// if the receipt itself is stored.
func ReadReceipts(db ethdb.Reader, hash common.Hash, number uint64, time uint64, config *params.ChainConfig) types.Receipts {
	// We're deriving many fields from the block body, retrieve beside the receipt
	receipts := ReadRawReceipts(db, hash, number)
	if receipts == nil {
		return nil
	}
	body := ReadBody(db, hash, number)
	if body == nil {
		log.Error("Missing body but have receipt", "hash", hash, "number", number)
		return nil
	}
	header := ReadHeader(db, hash, number)

	var baseFee *big.Int
	if header == nil {
		baseFee = big.NewInt(0)
	} else {
		baseFee = header.BaseFee
	}
	// Compute effective blob gas price.
	var blobGasPrice *big.Int
	if header != nil && header.ExcessBlobGas != nil {
		blobGasPrice = eip4844.CalcBlobFee(config, header)
	}
	if err := receipts.DeriveFields(config, hash, number, time, baseFee, blobGasPrice, body.Transactions); err != nil {
		log.Error("Failed to derive block receipts fields", "hash", hash, "number", number, "err", err)
		return nil
	}
	return receipts
}

// WriteReceipts stores all the transaction receipts belonging to a block.
func WriteReceipts(db ethdb.KeyValueWriter, hash common.Hash, number uint64, receipts types.Receipts) {
	// Convert the receipts into their storage form and serialize them
	storageReceipts := make([]*types.ReceiptForStorage, len(receipts))
	for i, receipt := range receipts {
		storageReceipts[i] = (*types.ReceiptForStorage)(receipt)
	}
	bytes, err := rlp.EncodeToBytes(storageReceipts)
	if err != nil {
		log.Crit("Failed to encode block receipts", "err", err)
	}
	// Store the flattened receipt slice
	if err := db.Put(blockReceiptsKey(number, hash), bytes); err != nil {
		log.Crit("Failed to store block receipts", "err", err)
	}
}

// WriteRawReceipts stores all the transaction receipts belonging to a block.
func WriteRawReceipts(db ethdb.KeyValueWriter, hash common.Hash, number uint64, receipts rlp.RawValue) {
	// Store the flattened receipt slice
	if err := db.Put(blockReceiptsKey(number, hash), receipts); err != nil {
		log.Crit("Failed to store block receipts", "err", err)
	}
}

// DeleteReceipts removes all receipt data associated with a block hash.
func DeleteReceipts(db ethdb.KeyValueWriter, hash common.Hash, number uint64) {
	if err := db.Delete(blockReceiptsKey(number, hash)); err != nil {
		log.Crit("Failed to delete block receipts", "err", err)
	}
}

// HasAccessList verifies the existence of a block access list for a block.
func HasAccessList(db ethdb.Reader, hash common.Hash, number uint64) bool {
	has, _ := db.Has(accessListKey(number, hash))
	return has
}

// ReadAccessListRLP retrieves the RLP-encoded block access list for a block.
func ReadAccessListRLP(db ethdb.Reader, hash common.Hash, number uint64) rlp.RawValue {
	var data []byte
	db.ReadAncients(func(reader ethdb.AncientReaderOp) error {
		// Ancients maintain only canonical data. For a non-canonical hash at an
		// ancient height, fall back to the key-value store.
		if isCanon(reader, number, hash) {
			data, _ = reader.Ancient(ChainFreezerBALTable, number)
			if len(data) > 0 {
				return nil
			}
		}
		data, _ = db.Get(accessListKey(number, hash))
		return nil
	})
	return data
}

// ReadAccessList retrieves and decodes the block access list for a block.
func ReadAccessList(db ethdb.Reader, hash common.Hash, number uint64) *bal.BlockAccessList {
	data := ReadAccessListRLP(db, hash, number)
	if len(data) == 0 {
		return nil
	}
	b := new(bal.BlockAccessList)
	if err := rlp.DecodeBytes(data, b); err != nil {
		log.Error("Invalid BAL RLP", "hash", hash, "err", err)
		return nil
	}
	return b
}

// WriteAccessList RLP-encodes and stores a block access list in the active KV store.
func WriteAccessList(db ethdb.KeyValueWriter, hash common.Hash, number uint64, b *bal.BlockAccessList) {
	bytes, err := rlp.EncodeToBytes(b)
	if err != nil {
		log.Crit("Failed to encode BAL", "err", err)
	}
	WriteAccessListRLP(db, hash, number, bytes)
}

// WriteAccessListRLP stores a pre-encoded block access list in the active KV store.
func WriteAccessListRLP(db ethdb.KeyValueWriter, hash common.Hash, number uint64, encoded rlp.RawValue) {
	if err := db.Put(accessListKey(number, hash), encoded); err != nil {
		log.Crit("Failed to store BAL", "err", err)
	}
}

// DeleteAccessList removes a block access list from the active KV store.
func DeleteAccessList(db ethdb.KeyValueWriter, hash common.Hash, number uint64) {
	if err := db.Delete(accessListKey(number, hash)); err != nil {
		log.Crit("Failed to delete BAL", "err", err)
	}
}

// ReceiptLogs is a barebone version of ReceiptForStorage which only keeps
// the list of logs. When decoding a stored receipt into this object we
// avoid creating the bloom filter.
type receiptLogs struct {
	Logs []*types.Log
}

// DecodeRLP implements rlp.Decoder.
func (r *receiptLogs) DecodeRLP(s *rlp.Stream) error {
	var rs types.ReceiptForStorage
	if err := rs.DecodeRLP(s); err != nil {
		return err
	}
	r.Logs = rs.Logs
	return nil
}

// ReadLogs retrieves the logs for all transactions in a block. In case
// receipts is not found, a nil is returned.
// Note: ReadLogs does not derive unstored log fields.
func ReadLogs(db ethdb.Reader, hash common.Hash, number uint64) [][]*types.Log {
	// Retrieve the flattened receipt slice
	data := ReadReceiptsRLP(db, hash, number)
	if len(data) == 0 {
		return nil
	}
	receipts := []*receiptLogs{}
	if err := rlp.DecodeBytes(data, &receipts); err != nil {
		log.Error("Invalid receipt array RLP", "hash", hash, "err", err)
		return nil
	}

	logs := make([][]*types.Log, len(receipts))
	for i, receipt := range receipts {
		logs[i] = receipt.Logs
	}
	return logs
}

// ReadBlock retrieves an entire block corresponding to the hash, assembling it
// back from the stored header and body. If either the header or body could not
// be retrieved nil is returned.
//
// Note, due to concurrent download of header and block body the header and thus
// canonical hash can be stored in the database but the body data not (yet).
func ReadBlock(db ethdb.Reader, hash common.Hash, number uint64) *types.Block {
	header := ReadHeader(db, hash, number)
	if header == nil {
		return nil
	}
	body := ReadBody(db, hash, number)
	if body == nil {
		return nil
	}
	block := types.NewBlockWithHeader(header).WithBody(*body)

	// Best-effort assembly of the block access list from the database.
	if header.BlockAccessListHash != nil {
		al := ReadAccessList(db, hash, number)
		block = block.WithAccessListUnsafe(al)
	}
	return block
}

// WriteBlock serializes a block into the database, header and body separately.
func WriteBlock(db ethdb.KeyValueWriter, block *types.Block) {
	hash, number := block.Hash(), block.NumberU64()
	WriteBody(db, hash, number, block.Body())
	WriteHeader(db, block.Header())

	if accessList := block.AccessList(); accessList != nil {
		WriteAccessList(db, hash, number, accessList)
	}
}

// WriteAncientBlocks writes entire block data into ancient store and returns the total written size.
func WriteAncientBlocks(db ethdb.AncientWriter, blocks []*types.Block, receipts []rlp.RawValue) (int64, error) {
	return db.ModifyAncients(func(op ethdb.AncientWriteOp) error {
		for i, block := range blocks {
			header := block.Header()
			if err := writeAncientBlock(op, block, header, receipts[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

func writeAncientBlock(op ethdb.AncientWriteOp, block *types.Block, header *types.Header, receipts rlp.RawValue) error {
	num := block.NumberU64()
	if err := op.AppendRaw(ChainFreezerHashTable, num, block.Hash().Bytes()); err != nil {
		return fmt.Errorf("can't add block %d hash: %v", num, err)
	}
	if err := op.Append(ChainFreezerHeaderTable, num, header); err != nil {
		return fmt.Errorf("can't append block header %d: %v", num, err)
	}
	if err := op.Append(ChainFreezerBodiesTable, num, block.Body()); err != nil {
		return fmt.Errorf("can't append block body %d: %v", num, err)
	}
	if err := op.Append(ChainFreezerReceiptTable, num, receipts); err != nil {
		return fmt.Errorf("can't append block %d receipts: %v", num, err)
	}
	// Block access lists are only retrieved (best effort) for blocks close to
	// the head of the network chain; a nil entry is stored as the absence
	// placeholder for anything the network no longer serves.
	if list := block.AccessList(); list != nil {
		if err := op.Append(ChainFreezerBALTable, num, list); err != nil {
			return fmt.Errorf("can't append block %d bals: %v", num, err)
		}
	} else {
		if err := op.AppendRaw(ChainFreezerBALTable, num, nil); err != nil {
			return fmt.Errorf("can't append block %d bals: %v", num, err)
		}
	}
	return nil
}

// WriteAncientHeaderChain writes the supplied headers along with nil block
// bodies and receipts into the ancient store. It's supposed to be used for
// storing chain segment before the chain cutoff.
func WriteAncientHeaderChain(db ethdb.AncientWriter, headers []*types.Header) (int64, error) {
	return db.ModifyAncients(func(op ethdb.AncientWriteOp) error {
		for _, header := range headers {
			num := header.Number.Uint64()
			if err := op.AppendRaw(ChainFreezerHashTable, num, header.Hash().Bytes()); err != nil {
				return fmt.Errorf("can't add block %d hash: %v", num, err)
			}
			if err := op.Append(ChainFreezerHeaderTable, num, header); err != nil {
				return fmt.Errorf("can't append block header %d: %v", num, err)
			}
			if err := op.AppendRaw(ChainFreezerBodiesTable, num, nil); err != nil {
				return fmt.Errorf("can't append block body %d: %v", num, err)
			}
			if err := op.AppendRaw(ChainFreezerReceiptTable, num, nil); err != nil {
				return fmt.Errorf("can't append block %d receipts: %v", num, err)
			}
			// The assumption is held that BAL of ancient block is no longer available
			// (it may still reachable, but it's not worthwhile to even retrieve it
			// from the network). A nil entry is stored in the BAL table as the absence
			// placeholder.
			if err := op.AppendRaw(ChainFreezerBALTable, num, nil); err != nil {
				return fmt.Errorf("can't append block %d bals: %v", num, err)
			}
		}
		return nil
	})
}

// DeleteBlock removes all block data associated with a hash.
func DeleteBlock(db ethdb.KeyValueWriter, hash common.Hash, number uint64) {
	DeleteReceipts(db, hash, number)
	DeleteHeader(db, hash, number)
	DeleteBody(db, hash, number)
	DeleteAccessList(db, hash, number)
}

// DeleteBlockWithoutNumber removes all block data associated with a hash, except
// the hash to number mapping.
func DeleteBlockWithoutNumber(db ethdb.KeyValueWriter, hash common.Hash, number uint64) {
	DeleteReceipts(db, hash, number)
	deleteHeaderWithoutNumber(db, hash, number)
	DeleteBody(db, hash, number)
	DeleteAccessList(db, hash, number)
}

const (
	legacyBadBlockToKeep = 10
	badBlockToKeep       = 64
)

// badBlockLock protects the index and its entries across multi-key operations.
var badBlockLock sync.RWMutex

type badBlockRef struct {
	Hash   common.Hash
	Number *big.Int
}

type badBlock struct {
	Header *types.Header
	Body   *types.Body

	// Detail is optional and trailing, so that bad blocks reported by other
	// clients, which carry none of it, still decode cleanly. It is populated for
	// blocks that were built locally but then failed to re-import (a
	// build-vs-import inconsistency), to aid debugging.
	Detail *ExecutionDetail `rlp:"optional"`
}

// ExecutionDetail records the execution details when a local block is produced.
type ExecutionDetail struct {
	// AccessList is the EIP-7928 block-level access list attached to the block.
	AccessList *bal.BlockAccessList

	// Receipts are the receipts produced during local block building.
	Receipts []*types.ReceiptForStorage

	// Reason is the error that made the block fail to re-import.
	Reason string

	// Reverted holds the transactions that were executed during local block
	// building but then reverted (excluded from the block), with the index
	// each was assigned. They allow the build process to be fully replayed.
	Reverted []*RevertedTx
}

// RevertedTx records a transaction that was executed during local block building
// but then reverted (and excluded from the block), along with the index it was
// assigned when tried.
type RevertedTx struct {
	Index uint32
	Tx    *types.Transaction
}

// toBlock reconstructs the stored block, re-attaching the access list if present.
func (b *badBlock) toBlock() *types.Block {
	block := types.NewBlockWithHeader(b.Header)
	if b.Body != nil {
		block = block.WithBody(*b.Body)
	}
	if b.Detail != nil && b.Detail.AccessList != nil && len(*b.Detail.AccessList) > 0 {
		block = block.WithAccessListUnsafe(b.Detail.AccessList)
	}
	return block
}

// readBadBlockData distinguishes absent keys from read errors across backends.
func readBadBlockData(db ethdb.KeyValueReader, key []byte) ([]byte, error) {
	blob, err := db.Get(key)
	if err != nil {
		if exists, hasErr := db.Has(key); hasErr == nil && !exists {
			return nil, nil
		}
	}
	return blob, err
}

func readBadBlockIndex(db ethdb.KeyValueReader) ([]badBlockRef, error) {
	blob, err := readBadBlockData(db, badBlockIndexKey)
	if err != nil || blob == nil {
		return nil, err
	}
	var refs []badBlockRef
	if err := rlp.DecodeBytes(blob, &refs); err != nil {
		return nil, err
	}
	return refs, nil
}

func readLegacyBadBlocks(db ethdb.KeyValueReader) ([]*badBlock, error) {
	blob, err := readBadBlockData(db, legacyBadBlockKey)
	if err != nil || blob == nil {
		return nil, err
	}
	var blocks []*badBlock
	if err := rlp.DecodeBytes(blob, &blocks); err != nil {
		log.Warn("Discarding undecodable bad block history", "error", err)
		return nil, nil
	}
	return blocks, nil
}

func readBadBlockEntry(db ethdb.KeyValueReader, hash common.Hash) *badBlock {
	blob, err := db.Get(badBlockKey(hash))
	if err != nil || len(blob) == 0 {
		return nil
	}
	var bad badBlock
	if err := rlp.DecodeBytes(blob, &bad); err != nil {
		return nil
	}
	return &bad
}

func readBadBlock(db ethdb.KeyValueReader, hash common.Hash) *badBlock {
	badBlockLock.RLock()
	defer badBlockLock.RUnlock()

	if bad := readBadBlockEntry(db, hash); bad != nil {
		return bad
	}
	legacy, _ := readLegacyBadBlocks(db)
	for _, bad := range legacy {
		if bad.Header.Hash() == hash {
			return bad
		}
	}
	return nil
}

func readBadBlocks(db ethdb.KeyValueReader) []*badBlock {
	badBlockLock.RLock()
	defer badBlockLock.RUnlock()

	refs, err := readBadBlockIndex(db)
	if err != nil || refs == nil {
		legacy, _ := readLegacyBadBlocks(db)
		return legacy
	}
	var blocks []*badBlock
	for _, ref := range refs {
		if bad := readBadBlockEntry(db, ref.Hash); bad != nil {
			blocks = append(blocks, bad)
		}
	}
	return blocks
}

// ReadBadBlock retrieves the bad block with the corresponding block hash.
func ReadBadBlock(db ethdb.Reader, hash common.Hash) *types.Block {
	if bad := readBadBlock(db, hash); bad != nil {
		return bad.toBlock()
	}
	return nil
}

// ReadAllBadBlocks retrieves all the bad blocks in the database.
// All returned blocks are sorted in reverse order by number.
func ReadAllBadBlocks(db ethdb.Reader) []*types.Block {
	var blocks []*types.Block
	for _, bad := range readBadBlocks(db) {
		blocks = append(blocks, bad.toBlock())
	}
	return blocks
}

// ReadAllBadBlocksWithDetails retrieves all bad blocks together with the raw
// execution detail recorded for each, in the same order as ReadAllBadBlocks. The
// detail is nil for blocks that carry none. It is returned unpacked so callers
// can transport it verbatim, which BadBlockDetails cannot express.
func ReadAllBadBlocksWithDetails(db ethdb.Reader) ([]*types.Block, []*ExecutionDetail) {
	var (
		blocks  []*types.Block
		details []*ExecutionDetail
	)
	for _, bad := range readBadBlocks(db) {
		blocks = append(blocks, bad.toBlock())
		details = append(details, bad.Detail)
	}
	return blocks, details
}

// BadBlockDetails carries a bad block together with any locally-built receipts,
// access list and failure reason recorded alongside it.
type BadBlockDetails struct {
	Block    *types.Block   // block as stored (carries the access list if present)
	Receipts types.Receipts // receipts from local block building, nil if not recorded
	Reason   string         // reason the block failed to re-import, empty if not recorded
	Reverted []*RevertedTx  // txs tried-and-reverted during local build, nil if not recorded
}

// ReadBadBlockWithDetails retrieves a bad block along with the extra debugging
// information recorded for build-vs-import mismatches. Returns nil if not found.
func ReadBadBlockWithDetails(db ethdb.Reader, hash common.Hash) *BadBlockDetails {
	bad := readBadBlock(db, hash)
	if bad == nil {
		return nil
	}
	details := &BadBlockDetails{
		Block: bad.toBlock(),
	}
	if detail := bad.Detail; detail != nil {
		details.Reason = detail.Reason
		details.Reverted = detail.Reverted

		if len(detail.Receipts) > 0 {
			details.Receipts = make(types.Receipts, len(detail.Receipts))
			for i, r := range detail.Receipts {
				details.Receipts[i] = (*types.Receipt)(r)
			}
		}
	}
	return details
}

// WriteBadBlock serializes the bad block into the database, retaining up to
// badBlockToKeep bad blocks with the highest block numbers.
func WriteBadBlock(db ethdb.KeyValueStore, block *types.Block) {
	WriteBadBlockWithDetails(db, block, nil)
}

// WriteBadBlockWithDetails serializes a bad block into the database together with
// the execution detail recorded for it, which may be nil for blocks that carry
// none.
func WriteBadBlockWithDetails(db ethdb.KeyValueStore, block *types.Block, detail *ExecutionDetail) {
	badBlockLock.Lock()
	defer badBlockLock.Unlock()

	refs, err := readBadBlockIndex(db)
	if err != nil {
		log.Error("Failed to read bad block index", "err", err)
		return
	}
	batch := db.NewBatch()
	defer batch.Close()

	migrating := refs == nil
	if migrating {
		refs, err = migrateLegacyBadBlocks(db, batch)
		if err != nil {
			log.Error("Failed to migrate bad blocks", "err", err)
			return
		}
	}

	hash, number := block.Hash(), block.Number()
	duplicate := slices.ContainsFunc(refs, func(ref badBlockRef) bool { return ref.Hash == hash })
	if duplicate {
		log.Info("Skip duplicated bad block", "number", number, "hash", hash)
	}
	if !duplicate && (len(refs) < badBlockToKeep || number.Cmp(refs[len(refs)-1].Number) > 0) {
		// A block's access list is not part of its RLP encoding, so the
		// detail is the only place it survives.
		if detail == nil && block.AccessList() != nil {
			detail = &ExecutionDetail{AccessList: block.AccessList()}
		}
		bb := &badBlock{
			Header: block.Header(),
			Body:   block.Body(),
			Detail: detail,
		}
		if err := writeBadBlockEntry(batch, hash, bb); err != nil {
			log.Crit("Failed to store bad block", "err", err)
		}
		refs = append(refs, badBlockRef{Hash: hash, Number: number})

		slices.SortStableFunc(refs, func(a, b badBlockRef) int { return b.Number.Cmp(a.Number) })
		if len(refs) > badBlockToKeep {
			if err := batch.Delete(badBlockKey(refs[badBlockToKeep].Hash)); err != nil {
				log.Crit("Failed to evict bad block", "err", err)
			}
			refs = refs[:badBlockToKeep]
		}
	} else if !migrating {
		return
	}
	data, err := rlp.EncodeToBytes(refs)
	if err != nil {
		log.Crit("Failed to encode bad block index", "err", err)
	}
	if err := batch.Put(badBlockIndexKey, data); err != nil {
		log.Crit("Failed to store bad block index", "err", err)
	}
	if err := batch.Write(); err != nil {
		log.Crit("Failed to write bad blocks", "err", err)
	}
}

func migrateLegacyBadBlocks(db ethdb.KeyValueReader, batch ethdb.Batch) ([]badBlockRef, error) {
	legacy, err := readLegacyBadBlocks(db)
	if err != nil {
		return nil, err
	}
	// The legacy list is already sorted by descending block number.
	legacy = legacy[:min(len(legacy), legacyBadBlockToKeep)]

	refs := make([]badBlockRef, 0, len(legacy))
	for _, bad := range legacy {
		hash := bad.Header.Hash()
		if err := writeBadBlockEntry(batch, hash, bad); err != nil {
			return nil, err
		}
		refs = append(refs, badBlockRef{
			Hash:   hash,
			Number: bad.Header.Number,
		})
	}
	if err := batch.Delete(legacyBadBlockKey); err != nil {
		return nil, err
	}
	return refs, nil
}

func writeBadBlockEntry(db ethdb.KeyValueWriter, hash common.Hash, bad *badBlock) error {
	data, err := rlp.EncodeToBytes(bad)
	if err != nil {
		return err
	}
	return db.Put(badBlockKey(hash), data)
}

// ReadHeadHeader returns the current canonical head header.
func ReadHeadHeader(db ethdb.Reader) *types.Header {
	headHeaderHash := ReadHeadHeaderHash(db)
	if headHeaderHash == (common.Hash{}) {
		return nil
	}
	headHeaderNumber, ok := ReadHeaderNumber(db, headHeaderHash)
	if !ok {
		return nil
	}
	return ReadHeader(db, headHeaderHash, headHeaderNumber)
}

// ReadHeadBlock returns the current canonical head block.
func ReadHeadBlock(db ethdb.Reader) *types.Block {
	headBlockHash := ReadHeadBlockHash(db)
	if headBlockHash == (common.Hash{}) {
		return nil
	}
	headBlockNumber, ok := ReadHeaderNumber(db, headBlockHash)
	if !ok {
		return nil
	}
	return ReadBlock(db, headBlockHash, headBlockNumber)
}
