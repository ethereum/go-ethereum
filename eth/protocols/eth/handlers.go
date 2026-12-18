// Copyright 2021 The go-ethereum Authors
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
	"errors"
	"fmt"
	"math"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/p2p/tracker"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
)

func handleGetBlockHeaders(backend Backend, msg Decoder, peer *Peer) error {
	// Decode the complex header query
	var query GetBlockHeadersPacket
	if err := msg.Decode(&query); err != nil {
		return err
	}
	response := ServiceGetBlockHeadersQuery(backend.Chain(), query.GetBlockHeadersRequest, peer)
	return peer.ReplyBlockHeadersRLP(query.RequestId, response)
}

// ServiceGetBlockHeadersQuery assembles the response to a header query. It is
// exposed to allow external packages to test protocol behavior.
func ServiceGetBlockHeadersQuery(chain *core.BlockChain, query *GetBlockHeadersRequest, peer *Peer) []rlp.RawValue {
	if query.Amount == 0 {
		return nil
	}
	if query.Skip == 0 {
		// The fast path: when the request is for a contiguous segment of headers.
		return serviceContiguousBlockHeaderQuery(chain, query)
	} else {
		return serviceNonContiguousBlockHeaderQuery(chain, query, peer)
	}
}

func serviceNonContiguousBlockHeaderQuery(chain *core.BlockChain, query *GetBlockHeadersRequest, peer *Peer) []rlp.RawValue {
	hashMode := query.Origin.Hash != (common.Hash{})
	first := true
	maxNonCanonical := uint64(100)

	// Gather headers until the fetch or network limits is reached
	var (
		bytes   common.StorageSize
		headers []rlp.RawValue
		unknown bool
		lookups int
	)
	for !unknown && len(headers) < int(query.Amount) && bytes < softResponseLimit &&
		len(headers) < maxHeadersServe && lookups < 2*maxHeadersServe {
		lookups++
		// Retrieve the next header satisfying the query
		var origin *types.Header
		if hashMode {
			if first {
				first = false
				origin = chain.GetHeaderByHash(query.Origin.Hash)
				if origin != nil {
					query.Origin.Number = origin.Number.Uint64()
				}
			} else {
				origin = chain.GetHeader(query.Origin.Hash, query.Origin.Number)
			}
		} else {
			origin = chain.GetHeaderByNumber(query.Origin.Number)
		}
		if origin == nil {
			break
		}
		if rlpData, err := rlp.EncodeToBytes(origin); err != nil {
			log.Crit("Unable to encode our own headers", "err", err)
		} else {
			headers = append(headers, rlp.RawValue(rlpData))
			bytes += common.StorageSize(len(rlpData))
		}
		// Advance to the next header of the query
		switch {
		case hashMode && query.Reverse:
			// Hash based traversal towards the genesis block
			ancestor := query.Skip + 1
			if ancestor == 0 {
				unknown = true
			} else {
				query.Origin.Hash, query.Origin.Number = chain.GetAncestor(query.Origin.Hash, query.Origin.Number, ancestor, &maxNonCanonical)
				unknown = (query.Origin.Hash == common.Hash{})
			}
		case hashMode && !query.Reverse:
			// Hash based traversal towards the leaf block
			var (
				current = origin.Number.Uint64()
				next    = current + query.Skip + 1
			)
			if next <= current {
				peer.Log().Warn("GetBlockHeaders skip overflow attack", "current", current, "skip", query.Skip, "next", next)
				unknown = true
			} else {
				if header := chain.GetHeaderByNumber(next); header != nil {
					nextHash := header.Hash()
					expOldHash, _ := chain.GetAncestor(nextHash, next, query.Skip+1, &maxNonCanonical)
					if expOldHash == query.Origin.Hash {
						query.Origin.Hash, query.Origin.Number = nextHash, next
					} else {
						unknown = true
					}
				} else {
					unknown = true
				}
			}
		case query.Reverse:
			// Number based traversal towards the genesis block
			current := query.Origin.Number
			ancestor := current - (query.Skip + 1)
			if ancestor >= current { // check for underflow
				unknown = true
			} else {
				query.Origin.Number = ancestor
			}

		case !query.Reverse:
			current := query.Origin.Number
			next := current + query.Skip + 1
			if next <= current { // check for overflow
				unknown = true
			} else {
				query.Origin.Number = next
			}
		}
	}
	return headers
}

func serviceContiguousBlockHeaderQuery(chain *core.BlockChain, query *GetBlockHeadersRequest) []rlp.RawValue {
	count := query.Amount
	if count > maxHeadersServe {
		count = maxHeadersServe
	}
	if query.Origin.Hash == (common.Hash{}) {
		// Number mode, just return the canon chain segment. The backend
		// delivers in [N, N-1, N-2..] descending order, so we need to
		// accommodate for that.
		from := query.Origin.Number
		if !query.Reverse {
			from = from + count - 1
		}
		headers := chain.GetHeadersFrom(from, count)
		if !query.Reverse {
			for i, j := 0, len(headers)-1; i < j; i, j = i+1, j-1 {
				headers[i], headers[j] = headers[j], headers[i]
			}
		}
		return headers
	}
	// Hash mode.
	var (
		headers []rlp.RawValue
		hash    = query.Origin.Hash
		header  = chain.GetHeaderByHash(hash)
	)
	if header != nil {
		rlpData, _ := rlp.EncodeToBytes(header)
		headers = append(headers, rlpData)
	} else {
		// We don't even have the origin header
		return headers
	}
	num := header.Number.Uint64()
	if !query.Reverse {
		// Theoretically, we are tasked to deliver header by hash H, and onwards.
		// However, if H is not canon, we will be unable to deliver any descendants of
		// H.
		if canonHash := chain.GetCanonicalHash(num); canonHash != hash {
			// Not canon, we can't deliver descendants
			return headers
		}
		descendants := chain.GetHeadersFrom(num+count-1, count-1)
		for i, j := 0, len(descendants)-1; i < j; i, j = i+1, j-1 {
			descendants[i], descendants[j] = descendants[j], descendants[i]
		}
		headers = append(headers, descendants...)
		return headers
	}
	{ // Last mode: deliver ancestors of H
		for i := uint64(1); i < count; i++ {
			header = chain.GetHeaderByHash(header.ParentHash)
			if header == nil {
				break
			}
			rlpData, _ := rlp.EncodeToBytes(header)
			headers = append(headers, rlpData)
		}
		return headers
	}
}

func handleGetBlockBodies(backend Backend, msg Decoder, peer *Peer) error {
	// Decode the block body retrieval message
	var query GetBlockBodiesPacket
	if err := msg.Decode(&query); err != nil {
		return err
	}
	response := ServiceGetBlockBodiesQuery(backend.Chain(), query.GetBlockBodiesRequest)
	return peer.ReplyBlockBodiesRLP(query.RequestId, response)
}

// ServiceGetBlockBodiesQuery assembles the response to a body query. It is
// exposed to allow external packages to test protocol behavior.
func ServiceGetBlockBodiesQuery(chain *core.BlockChain, query GetBlockBodiesRequest) []rlp.RawValue {
	// Gather blocks until the fetch or network limits is reached
	var (
		bytes  int
		bodies []rlp.RawValue
	)
	for lookups, hash := range query {
		if bytes >= softResponseLimit || len(bodies) >= maxBodiesServe ||
			lookups >= 2*maxBodiesServe {
			break
		}
		data := chain.GetBodyRLP(hash)
		if len(data) == 0 {
			break // If we don't have this block's body, stop serving.
		}
		bodies = append(bodies, data)
		bytes += len(data)
	}
	return bodies
}

func handleGetReceipts69(backend Backend, msg Decoder, peer *Peer) error {
	// Decode the block receipts retrieval message
	var query GetReceiptsPacket69
	if err := msg.Decode(&query); err != nil {
		return err
	}
	response := ServiceGetReceiptsQuery69(backend.Chain(), query.GetReceiptsRequest)
	return peer.ReplyReceiptsRLP69(query.RequestId, response)
}

func handleGetReceipts70(backend Backend, msg Decoder, peer *Peer) error {
	var query GetReceiptsPacket70
	if err := msg.Decode(&query); err != nil {
		return err
	}
	response, lastBlockIncomplete := serviceGetReceiptsQuery70(backend.Chain(), query.GetReceiptsRequest, query.FirstBlockReceiptIndex)
	return peer.ReplyReceiptsRLP70(query.RequestId, response, lastBlockIncomplete)
}

// ServiceGetReceiptsQuery69 assembles the response to a receipt query.
// It does not send the bloom filters for the receipts. It is exposed
// to allow external packages to test protocol behavior.
func ServiceGetReceiptsQuery69(chain *core.BlockChain, query GetReceiptsRequest) rlp.RawList[*ReceiptList] {
	var (
		bytes    int
		receipts rlp.RawList[*ReceiptList]
	)
	for lookups, hash := range query {
		if bytes >= softResponseLimit || receipts.Len() >= maxReceiptsServe || lookups >= 2*maxReceiptsServe {
			break
		}

		// Retrieve the requested block's receipts
		results := chain.GetReceiptsRLP(hash)
		if results == nil {
			break // Don't have this block's receipts, stop serving.
		}
		body := chain.GetBodyRLP(hash)
		if body == nil {
			break // The block body is missing, stop serving.
		}
		results, _, err := blockReceiptsToNetwork(results, body, receiptQueryParams{})
		if err != nil {
			log.Error("Error in block receipts conversion", "hash", hash, "err", err)
			break
		}
		receipts.AppendRaw(results)
		bytes += len(results)
	}
	return receipts
}

// serviceGetReceiptsQuery70 assembles the response to a receipt query.
// If the receipts exceed 10 MiB, it trims them and sets the
// lastBlockIncomplete flag. Indices smaller than firstBlockReceiptIndex
// are omitted from the first block receipt list.
func serviceGetReceiptsQuery70(chain *core.BlockChain, query GetReceiptsRequest, firstBlockReceiptIndex uint64) (rlp.RawList[*ReceiptList], bool) {
	var (
		bytes    int
		receipts rlp.RawList[*ReceiptList]
	)
	for i, hash := range query {
		if bytes >= softResponseLimit || receipts.Len() >= maxReceiptsServe {
			break
		}
		results := chain.GetReceiptsRLP(hash)
		// If we don't have this block's receipts or body, stop serving.
		if results == nil {
			break
		}
		body := chain.GetBodyRLP(hash)
		if body == nil {
			break
		}
		q := receiptQueryParams{sizeLimit: uint64(maxPacketSize - receiptsEnvelopeReserve - bytes)}
		if i == 0 {
			q.firstIndex = firstBlockReceiptIndex
		}
		results, incomplete, err := blockReceiptsToNetwork(results, body, q)
		if err != nil {
			log.Error("Error in block receipts conversion", "hash", hash, "err", err)
			break
		}
		if results == nil {
			// This case triggers when the first receipt of the block receipts list doesn't
			// fit. We don't append anything to the response here and consider it finished.
			break
		}
		receipts.AppendRaw(results)
		bytes += len(results)
		if incomplete {
			return receipts, true
		}
	}
	return receipts, false
}

func handleBlockHeaders(backend Backend, msg Decoder, peer *Peer) error {
	// A batch of headers arrived to one of our previous requests
	res := new(BlockHeadersPacket)
	if err := msg.Decode(res); err != nil {
		return err
	}
	tresp := tracker.Response{ID: res.RequestId, MsgCode: BlockHeadersMsg, Size: res.List.Len()}
	if err := peer.tracker.Fulfil(tresp); err != nil {
		return fmt.Errorf("BlockHeaders: %w", err)
	}
	headers, err := res.List.Items()
	if err != nil {
		return fmt.Errorf("BlockHeaders: %w", err)
	}

	metadata := func() (any, error) {
		hashes := make([]common.Hash, len(headers))
		for i, header := range headers {
			hashes[i] = header.Hash()
		}
		return hashes, nil
	}
	return peer.dispatchResponse(&Response{
		id:   res.RequestId,
		code: BlockHeadersMsg,
		Res:  (*BlockHeadersRequest)(&headers),
	}, metadata)
}

func handleBlockBodies(backend Backend, msg Decoder, peer *Peer) error {
	// A batch of block bodies arrived to one of our previous requests
	res := new(BlockBodiesPacket)
	if err := msg.Decode(res); err != nil {
		return err
	}

	// Check against the request.
	length := res.List.Len()
	tresp := tracker.Response{ID: res.RequestId, MsgCode: BlockBodiesMsg, Size: length}
	if err := peer.tracker.Fulfil(tresp); err != nil {
		return fmt.Errorf("BlockBodies: %w", err)
	}

	// Collect items and dispatch.
	items, err := res.List.Items()
	if err != nil {
		return fmt.Errorf("BlockBodies: %w", err)
	}
	for i := range items {
		if err := checkBodyItemCounts(&items[i]); err != nil {
			return fmt.Errorf("BlockBodies: body %d: %w", i, err)
		}
	}
	metadata := func() (any, error) { return hashBodyParts(items) }
	return peer.dispatchResponse(&Response{
		id:   res.RequestId,
		code: BlockBodiesMsg,
		Res:  (*BlockBodiesResponse)(&items),
	}, metadata)
}

const (
	minTxEncodedSize         = 1 + 9      // Min size for RLP encoded transaction
	minWithdrawalEncodedSize = 1 + 3 + 21 // Min size for RLP encoded withdrawal
	minReceiptEncodedSize    = 1 + 4      // Min size for RLP encoded receipt
)

// checkBodyItemCounts rejects bodies containing more transactions or withdrawals
// than can fit in their encoded size.
func checkBodyItemCounts(body *BlockBody) error {
	if n := body.Transactions.Len(); n*minTxEncodedSize > len(body.Transactions.Content()) {
		return fmt.Errorf("%d transactions in %d bytes", n, len(body.Transactions.Content()))
	}
	if body.Withdrawals != nil {
		if n := body.Withdrawals.Len(); n*minWithdrawalEncodedSize > len(body.Withdrawals.Content()) {
			return fmt.Errorf("%d withdrawals in %d bytes", n, len(body.Withdrawals.Content()))
		}
	}
	return nil
}

// checkReceiptItemCounts rejects receipt lists containing more receipts than
// can fit in their encoded size.
func checkReceiptItemCounts(lists []*ReceiptList) error {
	for i, list := range lists {
		if n := list.items.Len(); n*minReceiptEncodedSize > len(list.items.Content()) {
			return fmt.Errorf("list %d: %d receipts in %d bytes", i, n, len(list.items.Content()))
		}
	}
	return nil
}

// BlockBodyHashes contains the lists of block body part roots for a list of block bodies.
type BlockBodyHashes struct {
	TransactionRoots []common.Hash
	WithdrawalRoots  []common.Hash
	UncleHashes      []common.Hash
}

func hashBodyParts(items []BlockBody) (BlockBodyHashes, error) {
	h := BlockBodyHashes{
		TransactionRoots: make([]common.Hash, len(items)),
		WithdrawalRoots:  make([]common.Hash, len(items)),
		UncleHashes:      make([]common.Hash, len(items)),
	}
	hasher := trie.NewStackTrie(nil)
	for i, body := range items {
		// txs
		var txErr error
		txsList := newDerivableRawList(&body.Transactions, func(tx []byte, buf *bytes.Buffer) {
			if txErr == nil {
				txErr = writeTxForHash(tx, buf)
			}
		})
		h.TransactionRoots[i] = types.DeriveSha(txsList, hasher)
		if txErr != nil {
			return BlockBodyHashes{}, fmt.Errorf("BlockBodies: body %d: %w", i, txErr)
		}
		// uncles
		if body.Uncles.Len() == 0 {
			h.UncleHashes[i] = types.EmptyUncleHash
		} else {
			h.UncleHashes[i] = crypto.Keccak256Hash(body.Uncles.Bytes())
		}
		// withdrawals
		if body.Withdrawals != nil {
			wdlist := newDerivableRawList(body.Withdrawals, nil)
			h.WithdrawalRoots[i] = types.DeriveSha(wdlist, hasher)
		}
	}
	return h, nil
}

// derivableRawList implements types.DerivableList for a serialized RLP list.
type derivableRawList struct {
	data    []byte
	offsets []uint32
	write   func([]byte, *bytes.Buffer)
}

func newDerivableRawList[T any](list *rlp.RawList[T], write func([]byte, *bytes.Buffer)) *derivableRawList {
	dl := derivableRawList{data: list.Content(), write: write}
	if dl.write == nil {
		// default transform is identity
		dl.write = func(b []byte, buf *bytes.Buffer) { buf.Write(b) }
	}
	// Assert to ensure 32-bit offsets are valid. This can never trigger
	// unless a block body component or p2p receipt list is larger than 4GB.
	if uint(len(dl.data)) > math.MaxUint32 {
		panic("list data too big for derivableRawList")
	}
	it := list.ContentIterator()
	dl.offsets = make([]uint32, list.Len())
	for i := 0; it.Next(); i++ {
		dl.offsets[i] = uint32(it.Offset())
	}
	return &dl
}

// Len returns the number of items in the list.
func (dl *derivableRawList) Len() int {
	return len(dl.offsets)
}

// EncodeIndex writes the i'th item to the buffer.
func (dl *derivableRawList) EncodeIndex(i int, buf *bytes.Buffer) {
	start := dl.offsets[i]
	end := uint32(len(dl.data))
	if i != len(dl.offsets)-1 {
		end = dl.offsets[i+1]
	}
	dl.write(dl.data[start:end], buf)
}

// writeTxForHash checks a transaction's wire encoding and writes its encoding
// for the transaction trie.
func writeTxForHash(tx []byte, buf *bytes.Buffer) error {
	kind, content, _, err := rlp.Split(tx)
	if err != nil {
		return fmt.Errorf("malformed transaction RLP: %w", err)
	}
	switch kind {
	case rlp.List:
		// Legacy transactions use the complete RLP list in the trie.
		buf.Write(tx)
	case rlp.String:
		if len(content) < 2 {
			return errors.New("typed transaction is missing its type byte or payload")
		}
		// Only strip the wrapper if the contents start with an EIP-2718 type byte.
		//
		// The trie value for a legacy transaction is its complete RLP list.
		// If a peer wraps that list in an RLP string, stripping the string
		// recovers the same list bytes, so the transaction root still matches.
		// The string's contents start with an RLP list prefix (0xc0-0xff),
		// which is outside the EIP-2718 type byte range (0x00-0x7f).
		if txType := content[0]; txType > 0x7f {
			return fmt.Errorf("invalid typed transaction prefix 0x%02x", txType)
		}
		// Keep the type byte and full payload in the trie value. Any blob
		// sidecar bytes change the computed root, so the downloader rejects
		// a body carrying a sidecar when checking it against a valid header.
		buf.Write(content)
	default:
		return errors.New("transaction must be an RLP list or string")
	}
	return nil
}

func handleReceipts69(backend Backend, msg Decoder, peer *Peer) error {
	// A batch of receipts arrived to one of our previous requests
	res := new(ReceiptsPacket69)
	if err := msg.Decode(res); err != nil {
		return err
	}

	tresp := tracker.Response{ID: res.RequestId, MsgCode: ReceiptsMsg, Size: res.List.Len()}
	if err := peer.tracker.Fulfil(tresp); err != nil {
		return fmt.Errorf("Receipts: %w", err)
	}

	receiptLists, err := res.List.Items()
	if err != nil {
		return fmt.Errorf("Receipts: %w", err)
	}
	if err := checkReceiptItemCounts(receiptLists); err != nil {
		return fmt.Errorf("Receipts: %w", err)
	}
	return dispatchReceipts(res.RequestId, receiptLists, peer)
}

func handleReceipts70(backend Backend, msg Decoder, peer *Peer) error {
	res := new(ReceiptsPacket70)
	if err := msg.Decode(res); err != nil {
		return err
	}

	tresp := tracker.Response{ID: res.RequestId, MsgCode: ReceiptsMsg, Size: res.List.Len()}
	if err := peer.tracker.Fulfil(tresp); err != nil {
		return fmt.Errorf("Receipts: %w", err)
	}
	receiptLists, err := res.List.Items()
	if err != nil {
		return fmt.Errorf("Receipts: %w", err)
	}
	if err := checkReceiptItemCounts(receiptLists); err != nil {
		return fmt.Errorf("Receipts: %w", err)
	}

	err = peer.bufferReceipts(res.RequestId, receiptLists, res.LastBlockIncomplete)
	if err != nil {
		return err
	}
	if res.LastBlockIncomplete {
		// Request the remaining receipts from the same peer.
		return peer.requestPartialReceipts(res.RequestId)
	}
	if complete := peer.flushReceipts(res.RequestId); complete != nil {
		receiptLists = complete
	}
	return dispatchReceipts(res.RequestId, receiptLists, peer)
}

// dispatchReceipts submits a receipt response to the dispatcher.
func dispatchReceipts(requestId uint64, receiptLists []*ReceiptList, peer *Peer) error {
	metadata := func() (any, error) {
		hasher := trie.NewStackTrie(nil)
		hashes := make([]common.Hash, len(receiptLists))
		for i := range receiptLists {
			hashes[i] = types.DeriveSha(receiptLists[i].Derivable(), hasher)
		}
		return hashes, nil
	}

	var enc ReceiptsRLPResponse
	for i := range receiptLists {
		encReceipts, err := receiptLists[i].EncodeForStorage()
		if err != nil {
			return fmt.Errorf("Receipts: invalid list %d: %v", i, err)
		}
		enc = append(enc, encReceipts)
	}
	return peer.dispatchResponse(&Response{
		id:   requestId,
		code: ReceiptsMsg,
		Res:  &enc,
	}, metadata)
}

func handleNewPooledTransactionHashes(backend Backend, msg Decoder, peer *Peer) error {
	// New transaction announcement arrived, make sure we have
	// a valid and fresh chain to handle them
	if !backend.AcceptTxs() {
		return nil
	}
	ann := new(NewPooledTransactionHashesPacket71)
	if err := msg.Decode(ann); err != nil {
		return err
	}
	if len(ann.Hashes) != len(ann.Types) || len(ann.Hashes) != len(ann.Sizes) {
		return fmt.Errorf("NewPooledTransactionHashes: invalid len of fields in %v %v %v", len(ann.Hashes), len(ann.Types), len(ann.Sizes))
	}
	// Schedule all the unknown hashes for retrieval
	for _, hash := range ann.Hashes {
		peer.MarkTransaction(hash)
	}
	return backend.Handle(peer, ann)
}

func handleNewPooledTransactionHashes72(backend Backend, msg Decoder, peer *Peer) error {
	// New transaction announcement arrived, make sure we have
	// a valid and fresh chain to handle them
	if !backend.AcceptTxs() {
		return nil
	}
	ann := new(NewPooledTransactionHashesPacket72)
	if err := msg.Decode(ann); err != nil {
		return err
	}
	if len(ann.Hashes) != len(ann.Types) || len(ann.Hashes) != len(ann.Sizes) {
		return fmt.Errorf("NewPooledTransactionHashes: invalid len of fields in %v %v %v", len(ann.Hashes), len(ann.Types), len(ann.Sizes))
	}
	// Schedule all the unknown hashes for retrieval
	for _, hash := range ann.Hashes {
		peer.MarkTransaction(hash)
	}
	return backend.Handle(peer, ann)
}

func handleGetPooledTransactions(backend Backend, msg Decoder, peer *Peer) error {
	// Decode the pooled transactions retrieval message
	var query GetPooledTransactionsPacket
	if err := msg.Decode(&query); err != nil {
		return err
	}
	hashes, txs := answerGetPooledTransactions(backend, query.GetPooledTransactionsRequest, peer.version)
	return peer.ReplyPooledTransactionsRLP(query.RequestId, hashes, txs)
}

func answerGetPooledTransactions(backend Backend, query GetPooledTransactionsRequest, version uint) ([]common.Hash, []rlp.RawValue) {
	// Gather transactions until the fetch or network limits is reached
	var (
		bytes  int
		hashes []common.Hash
		txs    []rlp.RawValue
	)
	for i, hash := range query {
		if bytes >= softResponseLimit || i >= maxPooledTxServe {
			break
		}
		// Retrieve the requested transaction, skipping if unknown to us
		encoded := backend.TxPool().GetRLP(hash, version)
		if len(encoded) == 0 {
			continue
		}
		hashes = append(hashes, hash)
		txs = append(txs, encoded)
		bytes += len(encoded)
	}
	return hashes, txs
}

func handleTransactions(backend Backend, msg Decoder, peer *Peer) error {
	// Transactions arrived, make sure we have a valid and fresh chain to handle them
	if !backend.AcceptTxs() {
		return nil
	}
	// Transactions can be processed, parse all of them and deliver to the pool
	var txs TransactionsPacket
	if err := msg.Decode(&txs); err != nil {
		return err
	}
	if txs.Len() > maxTransactionAnnouncements {
		return fmt.Errorf("too many transactions")
	}
	return backend.Handle(peer, &txs)
}

func handlePooledTransactions(backend Backend, msg Decoder, peer *Peer) error {
	// Transactions arrived, make sure we have a valid and fresh chain to handle them
	if !backend.AcceptTxs() {
		return nil
	}

	// Check against request and decode.
	var resp PooledTransactionsPacket
	if err := msg.Decode(&resp); err != nil {
		return err
	}
	tresp := tracker.Response{
		ID:      resp.RequestId,
		MsgCode: PooledTransactionsMsg,
		Size:    resp.List.Len(),
	}
	if err := peer.tracker.Fulfil(tresp); err != nil {
		return fmt.Errorf("PooledTransactions: %w", err)
	}

	return backend.Handle(peer, &resp)
}

func handleBlockRangeUpdate(backend Backend, msg Decoder, peer *Peer) error {
	var update BlockRangeUpdatePacket
	if err := msg.Decode(&update); err != nil {
		return err
	}
	if err := update.Validate(); err != nil {
		return err
	}
	// We don't do anything with these messages for now, just store them on the peer.
	peer.lastRange.Store(&update)
	return nil
}

func handleGetCells(backend Backend, msg Decoder, peer *Peer) error {
	// Decode the cell retrieval message
	var query GetCellsRequestPacket
	if err := msg.Decode(&query); err != nil {
		return err
	}
	hashes, cells, custody := answerGetCells(backend, GetCellsRequest{Hashes: query.Hashes, Mask: query.Mask})
	return peer.ReplyCells(query.RequestId, hashes, cells, custody)
}

func answerGetCells(backend Backend, query GetCellsRequest) ([]common.Hash, [][]kzg4844.Cell, types.CustodyBitmap) {
	var (
		cellCounts int
		hashes     []common.Hash
		cells      [][]kzg4844.Cell
	)
	maxCells := softResponseLimit / 2048
	for i, hash := range query.Hashes {
		if cellCounts >= maxCells || i >= maxCellsServe {
			break
		}
		// Look up the blob versioned hashes for this transaction
		vhashes := backend.BlobPool().GetBlobHashes(hash)
		if len(vhashes) == 0 {
			continue
		}
		blobCells, _, _ := backend.BlobPool().GetBlobCells(vhashes, query.Mask)

		// Flatten per-blob cells into a single slice. If any blob has a nil
		// entry (unavailable cell), skip the entire transaction.
		var flat []kzg4844.Cell
		skip := false
		for _, bc := range blobCells {
			if bc == nil {
				skip = true
				break
			}
			for _, c := range bc {
				if c == nil {
					skip = true
					break
				}
				flat = append(flat, *c)
			}
			if skip {
				break
			}
		}
		if skip || len(flat) == 0 {
			continue
		}
		hashes = append(hashes, hash)
		cells = append(cells, flat)
		cellCounts += len(flat)
	}
	return hashes, cells, query.Mask
}

func handleCells(backend Backend, msg Decoder, peer *Peer) error {
	var cellsResponse CellsPacket
	if err := msg.Decode(&cellsResponse); err != nil {
		return err
	}
	tresp := tracker.Response{
		ID:      cellsResponse.RequestId,
		MsgCode: CellsMsg,
		Size:    cellsResponse.Cells.Len(),
	}
	if err := peer.tracker.Fulfil(tresp); err != nil {
		return fmt.Errorf("Cells: %w", err)
	}
	return backend.Handle(peer, &CellsResponse{
		Hashes: cellsResponse.Hashes,
		Cells:  cellsResponse.Cells,
		Mask:   cellsResponse.Mask,
	})
}

// handleGetBlockAccessLists serves a GetBlockAccessLists request.
func handleGetBlockAccessLists(backend Backend, msg Decoder, peer *Peer) error {
	var query GetBlockAccessListsPacket
	if err := msg.Decode(&query); err != nil {
		return err
	}
	response := serviceGetBlockAccessListsQuery(backend.Chain(), query.GetBlockAccessListsRequest)
	return peer.ReplyBlockAccessLists(query.RequestId, response)
}

// serviceGetBlockAccessListsQuery assembles the response to a BAL query.
// Unavailable BALs are returned as empty list entries.
func serviceGetBlockAccessListsQuery(chain *core.BlockChain, query GetBlockAccessListsRequest) rlp.RawList[rlp.RawValue] {
	var (
		bytes int
		bals  rlp.RawList[rlp.RawValue]
	)
	for _, hash := range query {
		if bytes >= softResponseLimit || bals.Len() >= maxBALsServe {
			break
		}
		data := chain.GetAccessListRLP(hash)
		if len(data) == 0 {
			// The signal for missing BAL is the empty string, because
			// an empty list is also a valid BAL.
			bals.AppendRaw(rlp.EmptyString)
			continue
		}
		bals.AppendRaw(data)
		bytes += len(data)
	}
	return bals
}

// handleBlockAccessLists processes an incoming BlockAccessLists response,
// validates it against the request tracker, and dispatches it to the waiting caller.
func handleBlockAccessLists(backend Backend, msg Decoder, peer *Peer) error {
	res := new(BlockAccessListPacket)
	if err := msg.Decode(res); err != nil {
		return err
	}
	tresp := tracker.Response{ID: res.RequestId, MsgCode: BlockAccessListsMsg, Size: res.List.Len()}
	if err := peer.tracker.Fulfil(tresp); err != nil {
		return fmt.Errorf("BlockAccessLists: %w", err)
	}
	bals, err := res.List.Items()
	if err != nil {
		return fmt.Errorf("BlockAccessLists: %w", err)
	}

	metadata := func() (any, error) {
		hashes := make([]common.Hash, len(bals))
		for i := range bals {
			// Unavailable BALs (signaled by the empty string) are marked
			// with the zero hash
			if bytes.Equal(bals[i], rlp.EmptyString) {
				continue
			}
			hashes[i] = crypto.Keccak256Hash(bals[i])
		}
		return hashes, nil
	}

	return peer.dispatchResponse(&Response{
		id:   res.RequestId,
		code: BlockAccessListsMsg,
		Res:  (*BlockAccessListResponse)(&bals),
	}, metadata)
}
