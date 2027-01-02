package mip16api

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/history"
	"github.com/ethereum/go-ethereum/core/mip16index"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/tracers/parity"
	"github.com/ethereum/go-ethereum/internal/ethapi"
	"github.com/ethereum/go-ethereum/internal/traceapi"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
)

type paramsChainConfig = params.ChainConfig

const (
	defaultMaxObjects    = 10_000
	candidateBatchBlocks = 64
	errCodeInvalid       = -32602
	errCodeUnavail       = -32001
	errCodeLimit         = -32005
)

type rpcErr struct {
	code int
	msg  string
}

func (e *rpcErr) Error() string  { return e.msg }
func (e *rpcErr) ErrorCode() int { return e.code }

func invalidErr(format string, args ...any) error {
	return &rpcErr{code: errCodeInvalid, msg: fmt.Sprintf(format, args...)}
}

func unavailErr(format string, args ...any) error {
	return &rpcErr{code: errCodeUnavail, msg: fmt.Sprintf(format, args...)}
}

func limitErr(format string, args ...any) error {
	return &rpcErr{code: errCodeLimit, msg: fmt.Sprintf(format, args...)}
}

func isLimitErr(err error) bool {
	var re rpc.Error
	return errors.As(err, &re) && re.ErrorCode() == errCodeLimit
}

// QueryBackend is the subset of EthAPIBackend needed by API.
type QueryBackend interface {
	traceapi.Backend
	GetReceipts(ctx context.Context, hash common.Hash) (types.Receipts, error)
	HistoryPruningCutoff() uint64
}

// API serves the MIP-16 eth_query* RPC methods on the "eth" namespace.
type API struct {
	backend  QueryBackend
	traceAPI *traceapi.API
	indexer  *Indexer
}

func NewAPI(backend QueryBackend, indexer *Indexer) *API {
	return &API{
		backend:  backend,
		traceAPI: traceapi.NewAPI(backend),
		indexer:  indexer,
	}
}

type QueryBlockRef struct {
	Number     hexutil.Uint64 `json:"number"`
	Hash       common.Hash    `json:"hash"`
	ParentHash common.Hash    `json:"parentHash"`
}

type QueryResponse struct {
	Data        map[string][]map[string]any `json:"data"`
	FromBlock   QueryBlockRef               `json:"fromBlock"`
	ToBlock     QueryBlockRef               `json:"toBlock"`
	CursorBlock QueryBlockRef               `json:"cursorBlock"`
}

type queryKind struct {
	primary   string
	relations []string
	filters   []string
}

var (
	kindBlocks       = queryKind{"blocks", nil, []string{"miner"}}
	kindTransactions = queryKind{"transactions", []string{"blocks"}, []string{"from", "to", "selector"}}
	kindLogs         = queryKind{"logs", []string{"blocks", "transactions"}, []string{"address", "topics"}}
	kindTraces       = queryKind{"traces", []string{"blocks", "transactions"}, []string{"from", "to", "selector", "includeReverted"}}
	kindTransfers    = queryKind{"transfers", []string{"blocks", "transactions"}, []string{"from", "to", "includeReverted"}}
)

var allowedFields = map[string]map[string]bool{
	"blocks": {
		"number": true, "hash": true, "parentHash": true, "nonce": true, "sha3Uncles": true,
		"logsBloom": true, "transactionsRoot": true, "stateRoot": true, "receiptsRoot": true,
		"miner": true, "difficulty": true, "extraData": true, "size": true,
		"gasLimit": true, "gasUsed": true, "timestamp": true, "mixHash": true, "baseFeePerGas": true,
		"withdrawalsRoot": true, "blobGasUsed": true, "excessBlobGas": true, "parentBeaconBlockRoot": true,
		"requestsHash": true,
	},
	"transactions": {
		"hash": true, "blockHash": true, "blockNumber": true, "blockTimestamp": true,
		"transactionIndex": true, "from": true, "to": true, "value": true, "gas": true,
		"gasPrice": true, "maxFeePerGas": true, "maxPriorityFeePerGas": true, "maxFeePerBlobGas": true,
		"input": true, "nonce": true, "type": true, "accessList": true, "chainId": true,
		"blobVersionedHashes": true, "authorizationList": true, "v": true, "r": true, "s": true, "yParity": true,
		"status": true, "root": true, "cumulativeGasUsed": true, "gasUsed": true,
		"effectiveGasPrice": true, "contractAddress": true, "logsBloom": true, "blobGasUsed": true, "blobGasPrice": true,
	},
	"logs": {
		"address": true, "topics": true, "data": true, "blockNumber": true, "blockHash": true,
		"blockTimestamp": true, "transactionHash": true, "transactionIndex": true, "logIndex": true, "removed": true,
	},
	"traces": {
		"type": true, "from": true, "to": true, "value": true, "gas": true, "gasUsed": true,
		"input": true, "output": true, "error": true, "reverted": true, "blockHash": true,
		"blockNumber": true, "transactionHash": true, "transactionIndex": true, "traceAddress": true,
	},
	"transfers": {
		"type": true, "from": true, "to": true, "value": true, "gas": true, "gasUsed": true,
		"input": true, "output": true, "error": true, "reverted": true, "blockHash": true,
		"blockNumber": true, "transactionHash": true, "transactionIndex": true, "traceAddress": true,
	},
}

var queryTags = map[string]rpc.BlockNumber{
	"earliest":  rpc.EarliestBlockNumber,
	"latest":    rpc.LatestBlockNumber,
	"safe":      rpc.SafeBlockNumber,
	"finalized": rpc.FinalizedBlockNumber,
}

type queryRequest struct {
	from, to       rpc.BlockNumber
	fromSet, toSet bool
	desc           bool
	target         uint64
	filter         map[string]json.RawMessage
	fields         map[string]map[string]bool // nil value means "all"
}

func nonEmptyFilterValue(v json.RawMessage) bool {
	s := strings.TrimSpace(string(v))
	if s == "null" {
		return false
	}
	var list []json.RawMessage
	if json.Unmarshal(v, &list) == nil {
		if len(list) == 0 {
			return false
		}
		for _, elem := range list {
			if strings.TrimSpace(string(elem)) == "null" {
				return false
			}
		}
	}
	return true
}

func parseRequest(raw json.RawMessage, k queryKind) (*queryRequest, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, invalidErr("request must be an object")
	}
	r := &queryRequest{
		fields: map[string]map[string]bool{k.primary: nil},
	}
	for key, v := range obj {
		switch key {
		case "fromBlock", "toBlock", "target":
			var sv string
			if err := json.Unmarshal(v, &sv); err != nil {
				return nil, invalidErr("invalid %s", key)
			}
			bn, isTag := queryTags[sv]
			if !isTag || key == "target" {
				if !strings.HasPrefix(sv, "0x") {
					return nil, invalidErr("invalid %s", key)
				}
				n, err := hexutil.DecodeUint64(sv)
				if err != nil || (key == "target" && n == 0) {
					return nil, invalidErr("invalid %s", key)
				}
				if key == "target" {
					r.target = n
					continue
				}
				bn = rpc.BlockNumber(n)
				if bn < 0 {
					return nil, unavailErr("block %d exceeds supported height", n)
				}
			}
			if key == "fromBlock" {
				r.from, r.fromSet = bn, true
			} else {
				r.to, r.toSet = bn, true
			}
		case "order":
			var o string
			if err := json.Unmarshal(v, &o); err != nil || (o != "asc" && o != "desc") {
				return nil, invalidErr("order must be asc or desc")
			}
			r.desc = o == "desc"
		case "filter":
			if err := json.Unmarshal(v, &r.filter); err != nil || r.filter == nil {
				return nil, invalidErr("filter must be an object")
			}
			for fname, fval := range r.filter {
				if !slices.Contains(k.filters, fname) {
					return nil, invalidErr("unknown filter %q", fname)
				}
				if fname != "topics" && !nonEmptyFilterValue(fval) {
					return nil, invalidErr("filter %q must be a non-null value or non-empty array", fname)
				}
			}
		case "fields":
			var sel map[string]json.RawMessage
			if err := json.Unmarshal(v, &sel); err != nil || sel == nil {
				return nil, invalidErr("fields must be an object")
			}
			if _, ok := sel[k.primary]; !ok {
				return nil, invalidErr("fields must select %s", k.primary)
			}
			r.fields = make(map[string]map[string]bool, len(sel))
			for typ, fraw := range sel {
				if typ != k.primary && !slices.Contains(k.relations, typ) {
					return nil, invalidErr("unsupported relation %q", typ)
				}
				var allStr string
				if json.Unmarshal(fraw, &allStr) == nil && allStr == "all" {
					r.fields[typ] = nil
					continue
				}
				var flist []string
				if err := json.Unmarshal(fraw, &flist); err != nil || len(flist) == 0 {
					return nil, invalidErr("fields.%s must be \"all\" or a non-empty array", typ)
				}
				fm := make(map[string]bool, len(flist))
				for _, fn := range flist {
					if !allowedFields[typ][fn] {
						return nil, invalidErr("unsupported %s field %q", typ, fn)
					}
					fm[fn] = true
				}
				r.fields[typ] = fm
			}
		default:
			return nil, invalidErr("unknown request key %q", key)
		}
	}
	return r, nil
}

func parseAddresses(v json.RawMessage) ([]common.Address, error) {
	var strs []string
	if len(v) > 0 && v[0] == '"' {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return nil, invalidErr("invalid address filter")
		}
		strs = []string{s}
	} else if err := json.Unmarshal(v, &strs); err != nil || len(strs) == 0 {
		return nil, invalidErr("invalid address filter")
	}
	out := make([]common.Address, len(strs))
	for i, s := range strs {
		if !strings.HasPrefix(s, "0x") || len(s) != 42 {
			return nil, invalidErr("invalid address %q", s)
		}
		b, err := hex.DecodeString(s[2:])
		if err != nil || len(b) != 20 {
			return nil, invalidErr("invalid address %q", s)
		}
		copy(out[i][:], b)
	}
	return out, nil
}

func parseSelectors(v json.RawMessage) ([][4]byte, error) {
	var strs []string
	if len(v) > 0 && v[0] == '"' {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return nil, invalidErr("invalid selector filter")
		}
		strs = []string{s}
	} else if err := json.Unmarshal(v, &strs); err != nil || len(strs) == 0 {
		return nil, invalidErr("invalid selector filter")
	}
	out := make([][4]byte, len(strs))
	for i, s := range strs {
		if !strings.HasPrefix(s, "0x") || len(s) != 10 {
			return nil, invalidErr("invalid selector %q", s)
		}
		b, err := hex.DecodeString(s[2:])
		if err != nil || len(b) != 4 {
			return nil, invalidErr("invalid selector %q", s)
		}
		copy(out[i][:], b)
	}
	return out, nil
}

func parseHash(s string) (common.Hash, error) {
	if !strings.HasPrefix(s, "0x") || len(s) != 66 {
		return common.Hash{}, invalidErr("invalid topic %q", s)
	}
	b, err := hex.DecodeString(s[2:])
	if err != nil || len(b) != 32 {
		return common.Hash{}, invalidErr("invalid topic %q", s)
	}
	var h common.Hash
	copy(h[:], b)
	return h, nil
}

func parseTopics(v json.RawMessage) ([][]common.Hash, error) {
	if strings.TrimSpace(string(v)) == "null" {
		return nil, invalidErr("topics must not be null")
	}
	var rawList []json.RawMessage
	if err := json.Unmarshal(v, &rawList); err != nil || len(rawList) == 0 || len(rawList) > 4 {
		return nil, invalidErr("topics must be an array of 1..4 entries")
	}
	out := make([][]common.Hash, len(rawList))
	for i, entry := range rawList {
		es := strings.TrimSpace(string(entry))
		if es == "null" {
			out[i] = nil
			continue
		}
		if len(es) > 0 && es[0] == '"' {
			var s string
			if err := json.Unmarshal(entry, &s); err != nil {
				return nil, invalidErr("invalid topic")
			}
			h, err := parseHash(s)
			if err != nil {
				return nil, err
			}
			out[i] = []common.Hash{h}
			continue
		}
		var arr []json.RawMessage
		if err := json.Unmarshal(entry, &arr); err != nil || len(arr) == 0 {
			return nil, invalidErr("topics entry must be hash, null, or non-empty array")
		}
		hs := make([]common.Hash, len(arr))
		for j, item := range arr {
			var s string
			if err := json.Unmarshal(item, &s); err != nil {
				return nil, invalidErr("topics entry array must contain only hashes")
			}
			h, err := parseHash(s)
			if err != nil {
				return nil, err
			}
			hs[j] = h
		}
		out[i] = hs
	}
	return out, nil
}

func headerToRef(h *types.Header) QueryBlockRef {
	return QueryBlockRef{
		Number:     hexutil.Uint64(h.Number.Uint64()),
		Hash:       h.Hash(),
		ParentHash: h.ParentHash,
	}
}

func recordBlockHash(touched map[uint64]common.Hash, bn uint64, h common.Hash) error {
	if prev, ok := touched[bn]; ok && prev != h {
		return unavailErr("query range changed during execution")
	}
	touched[bn] = h
	return nil
}

func (api *API) resolveRange(ctx context.Context, r *queryRequest) (fromRef, toRef QueryBlockRef, err error) {
	head, err := api.backend.HeaderByNumber(ctx, rpc.LatestBlockNumber)
	if err != nil || head == nil {
		return QueryBlockRef{}, QueryBlockRef{}, unavailErr("latest block unavailable")
	}
	headNum := head.Number.Uint64()
	headRef := headerToRef(head)

	resolveTag := func(bn rpc.BlockNumber, isSet bool, def rpc.BlockNumber) (QueryBlockRef, error) {
		if !isSet {
			bn = def
		}
		if bn == rpc.LatestBlockNumber {
			return headRef, nil
		}
		if bn >= 0 {
			u := uint64(bn)
			if u > headNum {
				return QueryBlockRef{}, unavailErr("block %d exceeds head %d", u, headNum)
			}
			if u == headNum {
				return headRef, nil
			}
			return api.blockRef(ctx, u)
		}
		h, err := api.backend.HeaderByNumber(ctx, bn)
		if err != nil || h == nil {
			return QueryBlockRef{}, unavailErr("block tag %d unavailable", bn)
		}
		return headerToRef(h), nil
	}

	defFrom, defTo := rpc.EarliestBlockNumber, rpc.LatestBlockNumber
	if r.desc {
		defFrom, defTo = rpc.LatestBlockNumber, rpc.EarliestBlockNumber
	}
	fromRef, err = resolveTag(r.from, r.fromSet, defFrom)
	if err != nil {
		return QueryBlockRef{}, QueryBlockRef{}, err
	}
	toRef, err = resolveTag(r.to, r.toSet, defTo)
	if err != nil {
		return QueryBlockRef{}, QueryBlockRef{}, err
	}
	from, to := uint64(fromRef.Number), uint64(toRef.Number)
	if (!r.desc && from > to) || (r.desc && from < to) {
		return QueryBlockRef{}, QueryBlockRef{}, invalidErr("inverted block range %d..%d for order desc=%v", from, to, r.desc)
	}
	return fromRef, toRef, nil
}

func (api *API) verifyCanonical(ctx context.Context, fromRef, toRef, curRef QueryBlockRef, touched map[uint64]common.Hash) error {
	check := func(bn uint64, want common.Hash) error {
		h, err := api.backend.HeaderByNumber(ctx, rpc.BlockNumber(bn))
		if err != nil || h == nil || h.Hash() != want {
			return unavailErr("query range changed during execution")
		}
		return nil
	}
	if err := check(uint64(fromRef.Number), fromRef.Hash); err != nil {
		return err
	}
	if toRef.Number != fromRef.Number {
		if err := check(uint64(toRef.Number), toRef.Hash); err != nil {
			return err
		}
	} else if toRef.Hash != fromRef.Hash {
		return unavailErr("query range changed during execution")
	}
	if curRef.Number != fromRef.Number && curRef.Number != toRef.Number {
		if err := check(uint64(curRef.Number), curRef.Hash); err != nil {
			return err
		}
	}
	for bn, h := range touched {
		if err := check(bn, h); err != nil {
			return err
		}
	}
	return nil
}

func (api *API) blockRef(ctx context.Context, n uint64) (QueryBlockRef, error) {
	h, err := api.backend.HeaderByNumber(ctx, rpc.BlockNumber(n))
	if err != nil || h == nil {
		return QueryBlockRef{}, unavailErr("header %d unavailable", n)
	}
	return QueryBlockRef{
		Number:     hexutil.Uint64(n),
		Hash:       h.Hash(),
		ParentHash: h.ParentHash,
	}, nil
}

func projectMap(m map[string]any, sel map[string]bool) map[string]any {
	if sel == nil {
		return m
	}
	out := make(map[string]any, len(sel))
	for k := range sel {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	return out
}

func (api *API) marshalBlock(ctx context.Context, n uint64, sel map[string]bool) (map[string]any, common.Hash, error) {
	needSize := sel == nil || sel["size"]
	var h *types.Header
	var sz hexutil.Uint64
	if needSize {
		blk, err := api.backend.BlockByNumber(ctx, rpc.BlockNumber(n))
		if err != nil || blk == nil {
			return nil, common.Hash{}, unavailErr("block %d unavailable", n)
		}
		h = blk.Header()
		sz = hexutil.Uint64(blk.Size())
	} else {
		var err error
		h, err = api.backend.HeaderByNumber(ctx, rpc.BlockNumber(n))
		if err != nil || h == nil {
			return nil, common.Hash{}, unavailErr("header %d unavailable", n)
		}
	}
	m := ethapi.RPCMarshalHeader(h)
	delete(m, "transactions")
	delete(m, "uncles")
	delete(m, "withdrawals")
	if needSize {
		m["size"] = sz
	}
	return projectMap(m, sel), h.Hash(), nil
}

func marshalMergedTx(cfg *params.ChainConfig, blk *types.Block, tx *types.Transaction, rc *types.Receipt, idx int, sel map[string]bool) (map[string]any, error) {
	rpcTx := ethapi.NewRPCTransaction(tx, blk.Hash(), blk.NumberU64(), blk.Time(), uint64(idx), blk.BaseFee(), cfg)
	// Marshal RPCTransaction to map via JSON so exact Geth field formatting is preserved.
	rawTx, _ := json.Marshal(rpcTx)
	m := make(map[string]any, 32)
	_ = json.Unmarshal(rawTx, &m)
	if rc != nil {
		signer := types.MakeSigner(cfg, blk.Number(), blk.Time())
		rm := ethapi.MarshalReceipt(rc, blk.Hash(), blk.NumberU64(), signer, tx, idx)
		delete(rm, "logs")
		delete(rm, "transactionHash")
		for k, v := range rm {
			if _, exists := m[k]; !exists {
				m[k] = v
			}
		}
		if sel != nil && sel["status"] {
			if _, hasStatus := m["status"]; !hasStatus {
				return nil, unavailErr("pre-Byzantium receipt status unavailable")
			}
		}
	}
	return projectMap(m, sel), nil
}

func marshalLog(lg *types.Log, blockTime uint64, sel map[string]bool) map[string]any {
	topics := lg.Topics
	if topics == nil {
		topics = []common.Hash{}
	}
	m := map[string]any{
		"address":          lg.Address,
		"topics":           topics,
		"data":             hexutil.Bytes(lg.Data),
		"blockNumber":      hexutil.Uint64(lg.BlockNumber),
		"blockTimestamp":   hexutil.Uint64(blockTime),
		"transactionHash":  lg.TxHash,
		"transactionIndex": hexutil.Uint(lg.TxIndex),
		"blockHash":        lg.BlockHash,
		"logIndex":         hexutil.Uint(lg.Index),
		"removed":          lg.Removed,
	}
	return projectMap(m, sel)
}

func addrsToRaw(addrs []common.Address) [][20]byte {
	out := make([][20]byte, len(addrs))
	for i, a := range addrs {
		out[i] = a
	}
	return out
}

func topicsToRaw(topics [][]common.Hash) [][][32]byte {
	out := make([][][32]byte, len(topics))
	for i, alts := range topics {
		if len(alts) == 0 {
			continue
		}
		row := make([][32]byte, len(alts))
		for j, h := range alts {
			row[j] = h
		}
		out[i] = row
	}
	return out
}

func (api *API) queryCandidatesBatchPlan(plan mip16index.ClausePlanFunc, lo, hi uint64, desc, needTraces bool, maxBlocks int) ([]mip16index.BlockTx, uint64, bool, bool) {
	if api.indexer == nil || plan == nil {
		return nil, 0, false, false
	}
	return api.indexer.Engine().QueryCandidatesBatchPlanChecked(plan, lo, hi, desc, needTraces, maxBlocks, func(n uint64) ([32]byte, bool) {
		h := api.indexer.chain.GetCanonicalHash(n)
		return h, h != (common.Hash{})
	})
}

func wrapTraceErr(bn uint64, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return limitErr("trace query budget exceeded at block %d: %v", bn, err)
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline") || strings.Contains(lower, "execution aborted") {
		return limitErr("trace query budget exceeded at block %d: %v", bn, err)
	}
	var pe *history.PrunedHistoryError
	if errors.As(err, &pe) {
		return unavailErr("history for block %d unavailable: %v", bn, err)
	}
	var re rpc.Error
	if errors.As(err, &re) {
		code := re.ErrorCode()
		if code == errCodeLimit {
			return err
		}
		if code == errCodeUnavail || code == 4444 || code == -32000 {
			return unavailErr("traces for block %d unavailable: %v", bn, err)
		}
		return err
	}
	return unavailErr("traces for block %d unavailable: %v", bn, err)
}

func (api *API) checkHistoryRange(ctx context.Context, lo, hi uint64, needBody, needReceipts, needState bool) error {
	if hi == 0 || (!needBody && !needReceipts && !needState) {
		return nil
	}
	probeLo := lo
	if probeLo == 0 {
		probeLo = 1
	}
	if cutoff := api.backend.HistoryPruningCutoff(); cutoff > 1 && probeLo < cutoff {
		return unavailErr("history before block %d unavailable", cutoff)
	}
	probeBlock := func(bn uint64) error {
		blk, err := api.backend.BlockByNumber(ctx, rpc.BlockNumber(bn))
		if err != nil || blk == nil {
			return unavailErr("block %d unavailable", bn)
		}
		if needReceipts {
			if _, err := api.requireReceipts(ctx, blk); err != nil {
				return err
			}
		}
		if needState {
			parentBlk, err := api.backend.BlockByNumber(ctx, rpc.BlockNumber(bn-1))
			if err != nil || parentBlk == nil {
				return unavailErr("parent block %d unavailable", bn-1)
			}
			_, release, err := api.backend.StateAtBlock(ctx, parentBlk, nil, true, false)
			if err != nil {
				return unavailErr("historical state for block %d unavailable: %v", bn, err)
			}
			if release != nil {
				release()
			}
		}
		return nil
	}
	if err := probeBlock(probeLo); err != nil {
		return err
	}
	if hi <= probeLo {
		return nil
	}
	if err := probeBlock(hi); err != nil {
		return err
	}
	first := probeLo + 1
	if first >= hi {
		return nil
	}
	// The freezer retains a contiguous interval of canonical bodies and receipts.
	// Outside it, an indexed hit or a short page can skip a missing record.
	db := api.backend.ChainDb()
	if db == nil {
		return nil
	}
	if frozen, err := db.Ancients(); err == nil && frozen > first {
		tail, err := db.Tail(rawdb.ChainFreezerBlockDataGroup)
		if err != nil || tail > first {
			return unavailErr("history for block %d unavailable", first)
		}
		first = frozen
	}
	for n := first; n < hi; n++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		hash := rawdb.ReadCanonicalHash(db, n)
		if hash == (common.Hash{}) || !rawdb.HasBody(db, hash, n) {
			return unavailErr("block %d unavailable", n)
		}
		if needReceipts && !rawdb.HasReceipts(db, hash, n) {
			if h := rawdb.ReadHeader(db, hash, n); h == nil || h.TxHash != types.EmptyTxsHash {
				return unavailErr("receipts for block %d unavailable", n)
			}
		}
	}
	return nil
}

var txReceiptFields = map[string]bool{
	"status":            true,
	"root":              true,
	"cumulativeGasUsed": true,
	"gasUsed":           true,
	"effectiveGasPrice": true,
	"contractAddress":   true,
	"logsBloom":         true,
	"blobGasUsed":       true,
	"blobGasPrice":      true,
}

func needsReceiptFields(sel map[string]bool) bool {
	if sel == nil {
		return true
	}
	for k := range sel {
		if txReceiptFields[k] {
			return true
		}
	}
	return false
}

func (api *API) requireReceipts(ctx context.Context, blk *types.Block) (types.Receipts, error) {
	if len(blk.Transactions()) == 0 {
		return nil, nil
	}
	rcs, err := api.backend.GetReceipts(ctx, blk.Hash())
	if err != nil || len(rcs) != len(blk.Transactions()) {
		return nil, unavailErr("receipts for block %d unavailable", blk.NumberU64())
	}
	return rcs, nil
}

func (api *API) finishResponse(ctx context.Context, primary string, items []map[string]any, r *queryRequest, fromRef, toRef QueryBlockRef, cursor uint64, refBlocks []uint64, refTxs []mip16index.BlockTx, touched map[uint64]common.Hash) (*QueryResponse, error) {
	if items == nil {
		items = []map[string]any{}
	}
	if touched == nil {
		touched = make(map[uint64]common.Hash)
	}
	data := map[string][]map[string]any{primary: items}

	// Build deduplicated ordered relations.
	if blkSel, want := r.fields["blocks"]; want && primary != "blocks" {
		slices.Sort(refBlocks)
		refBlocks = slices.Compact(refBlocks)
		if r.desc {
			slices.Reverse(refBlocks)
		}
		blks := make([]map[string]any, 0, len(refBlocks))
		for _, bn := range refBlocks {
			bm, bh, err := api.marshalBlock(ctx, bn, blkSel)
			if err != nil {
				return nil, err
			}
			if err := recordBlockHash(touched, bn, bh); err != nil {
				return nil, err
			}
			blks = append(blks, bm)
		}
		data["blocks"] = blks
	}
	if txSel, want := r.fields["transactions"]; want && primary != "transactions" {
		slices.SortFunc(refTxs, func(a, b mip16index.BlockTx) int {
			if a.BlockNum != b.BlockNum {
				if a.BlockNum < b.BlockNum {
					return -1
				}
				return 1
			}
			if a.TxIndex < b.TxIndex {
				return -1
			}
			if a.TxIndex > b.TxIndex {
				return 1
			}
			return 0
		})
		refTxs = slices.Compact(refTxs)
		if r.desc {
			slices.Reverse(refTxs)
		}
		txObjs := make([]map[string]any, 0, len(refTxs))
		cfg := api.backend.ChainConfig()
		needRc := needsReceiptFields(txSel)
		var cachedBlk *types.Block
		var cachedRc types.Receipts
		for _, bt := range refTxs {
			if cachedBlk == nil || cachedBlk.NumberU64() != bt.BlockNum {
				var err error
				cachedBlk, err = api.backend.BlockByNumber(ctx, rpc.BlockNumber(bt.BlockNum))
				if err != nil || cachedBlk == nil {
					return nil, unavailErr("block %d unavailable", bt.BlockNum)
				}
				if err := recordBlockHash(touched, bt.BlockNum, cachedBlk.Hash()); err != nil {
					return nil, err
				}
				cachedRc = nil
				if needRc {
					cachedRc, err = api.requireReceipts(ctx, cachedBlk)
					if err != nil {
						return nil, err
					}
				}
			}
			if int(bt.TxIndex) >= len(cachedBlk.Transactions()) {
				return nil, unavailErr("query range changed during execution")
			}
			var rc *types.Receipt
			if int(bt.TxIndex) < len(cachedRc) {
				rc = cachedRc[bt.TxIndex]
			}
			mt, err := marshalMergedTx(cfg, cachedBlk, cachedBlk.Transactions()[bt.TxIndex], rc, int(bt.TxIndex), txSel)
			if err != nil {
				return nil, err
			}
			txObjs = append(txObjs, mt)
		}
		data["transactions"] = txObjs
	}

	var curRef QueryBlockRef
	switch cursor {
	case uint64(fromRef.Number):
		curRef = fromRef
	case uint64(toRef.Number):
		curRef = toRef
	default:
		var err error
		curRef, err = api.blockRef(ctx, cursor)
		if err != nil {
			return nil, err
		}
	}
	if err := recordBlockHash(touched, cursor, curRef.Hash); err != nil {
		return nil, err
	}
	if err := api.verifyCanonical(ctx, fromRef, toRef, curRef, touched); err != nil {
		return nil, err
	}
	return &QueryResponse{
		Data:        data,
		FromBlock:   fromRef,
		ToBlock:     toRef,
		CursorBlock: curRef,
	}, nil
}

func (api *API) limitFor(r *queryRequest) uint64 {
	if r.target > 0 && r.target < defaultMaxObjects {
		return r.target
	}
	return defaultMaxObjects
}

// QueryBlocks implements eth_queryBlocks.
func (api *API) QueryBlocks(ctx context.Context, raw json.RawMessage) (*QueryResponse, error) {
	r, err := parseRequest(raw, kindBlocks)
	if err != nil {
		return nil, err
	}
	var miners []common.Address
	if v, ok := r.filter["miner"]; ok {
		miners, err = parseAddresses(v)
		if err != nil {
			return nil, err
		}
	}
	fromRef, toRef, err := api.resolveRange(ctx, r)
	if err != nil {
		return nil, err
	}
	from, to := uint64(fromRef.Number), uint64(toRef.Number)
	lo, hi := from, to
	if r.desc {
		lo, hi = to, from
	}
	touched := make(map[uint64]common.Hash)
	limit := api.limitFor(r)
	sel := r.fields["blocks"]
	needSize := sel == nil || sel["size"]
	if needSize {
		if err := api.checkHistoryRange(ctx, lo, hi, true, false, false); err != nil {
			return nil, err
		}
	}
	var items []map[string]any
	cursor := to
	step := int64(1)
	if r.desc {
		step = -1
	}
	for n := int64(from); ; n += step {
		bn := uint64(n)
		h, err := api.backend.HeaderByNumber(ctx, rpc.BlockNumber(bn))
		if err != nil || h == nil {
			return nil, unavailErr("header %d unavailable", bn)
		}
		if err := recordBlockHash(touched, bn, h.Hash()); err != nil {
			return nil, err
		}
		if len(miners) == 0 || slices.Contains(miners, h.Coinbase) {
			bm, bh, err := api.marshalBlock(ctx, bn, sel)
			if err != nil {
				return nil, err
			}
			if err := recordBlockHash(touched, bn, bh); err != nil {
				return nil, err
			}
			items = append(items, bm)
		}
		cursor = bn
		if uint64(len(items)) >= limit || bn == to {
			break
		}
	}
	return api.finishResponse(ctx, "blocks", items, r, fromRef, toRef, cursor, nil, nil, touched)
}

// QueryTransactions implements eth_queryTransactions.
func (api *API) QueryTransactions(ctx context.Context, raw json.RawMessage) (*QueryResponse, error) {
	r, err := parseRequest(raw, kindTransactions)
	if err != nil {
		return nil, err
	}
	var froms, tos []common.Address
	var sels [][4]byte
	if v, ok := r.filter["from"]; ok {
		if froms, err = parseAddresses(v); err != nil {
			return nil, err
		}
	}
	if v, ok := r.filter["to"]; ok {
		if tos, err = parseAddresses(v); err != nil {
			return nil, err
		}
	}
	if v, ok := r.filter["selector"]; ok {
		if sels, err = parseSelectors(v); err != nil {
			return nil, err
		}
	}
	fromRef, toRef, err := api.resolveRange(ctx, r)
	if err != nil {
		return nil, err
	}
	from, to := uint64(fromRef.Number), uint64(toRef.Number)
	touched := make(map[uint64]common.Hash)
	lo, hi := from, to
	if r.desc {
		lo, hi = to, from
	}
	limit := api.limitFor(r)
	sel := r.fields["transactions"]
	needRc := needsReceiptFields(sel)
	cfg := api.backend.ChainConfig()
	if err := api.checkHistoryRange(ctx, lo, hi, true, needRc, false); err != nil {
		return nil, err
	}

	rawFroms, rawTos := addrsToRaw(froms), addrsToRaw(tos)
	txPlan := func(flags uint32, allTraced bool) ([][]uint64, bool) {
		return mip16index.BuildTxClauses(rawFroms, rawTos, sels, flags, allTraced)
	}

	var items []map[string]any
	var refBlocks []uint64
	cursor := to

	matchTx := func(blk *types.Block, rc *types.Receipt, tx *types.Transaction, idx int) bool {
		if len(froms) > 0 {
			signer := types.MakeSigner(cfg, blk.Number(), blk.Time())
			sender, err := types.Sender(signer, tx)
			if err != nil || !slices.Contains(froms, sender) {
				return false
			}
		}
		if len(tos) > 0 {
			if tx.To() == nil || !slices.Contains(tos, *tx.To()) {
				return false
			}
		}
		if len(sels) > 0 {
			if len(tx.Data()) < 4 {
				return false
			}
			var s [4]byte
			copy(s[:], tx.Data()[:4])
			if !slices.Contains(sels, s) {
				return false
			}
		}
		return true
	}

	cands, lastBlk, hasMore, ok := api.queryCandidatesBatchPlan(txPlan, lo, hi, r.desc, false, candidateBatchBlocks)
	if ok {
		curLo, curHi := lo, hi
		for {
			// Group candidates by block so pagination stays strictly block-aligned.
			for i := 0; i < len(cands); {
				bn := cands[i].BlockNum
				j := i
				for j < len(cands) && cands[j].BlockNum == bn {
					j++
				}
				blk, err := api.backend.BlockByNumber(ctx, rpc.BlockNumber(bn))
				if err != nil || blk == nil {
					return nil, unavailErr("block %d unavailable", bn)
				}
				if err := recordBlockHash(touched, bn, blk.Hash()); err != nil {
					return nil, err
				}
				var rcs types.Receipts
				if needRc {
					rcs, err = api.requireReceipts(ctx, blk)
					if err != nil {
						return nil, err
					}
				}
				for k := i; k < j; k++ {
					ti := int(cands[k].TxIndex)
					if ti >= len(blk.Transactions()) {
						return nil, unavailErr("query range changed during execution")
					}
					tx := blk.Transactions()[ti]
					var rc *types.Receipt
					if ti < len(rcs) {
						rc = rcs[ti]
					}
					if matchTx(blk, rc, tx, ti) {
						mt, err := marshalMergedTx(cfg, blk, tx, rc, ti, sel)
						if err != nil {
							return nil, err
						}
						items = append(items, mt)
						refBlocks = append(refBlocks, bn)
					}
				}
				cursor = bn
				if uint64(len(items)) >= limit {
					break
				}
				i = j
			}
			if uint64(len(items)) >= limit {
				break
			}
			if !hasMore {
				cursor = to
				break
			}
			if r.desc {
				curHi = lastBlk - 1
			} else {
				curLo = lastBlk + 1
			}
			cands, lastBlk, hasMore, ok = api.queryCandidatesBatchPlan(txPlan, curLo, curHi, r.desc, false, candidateBatchBlocks)
			if !ok {
				return nil, unavailErr("query range changed during execution")
			}
		}
	} else {
		step := int64(1)
		if r.desc {
			step = -1
		}
		for n := int64(from); ; n += step {
			bn := uint64(n)
			blk, err := api.backend.BlockByNumber(ctx, rpc.BlockNumber(bn))
			if err != nil || blk == nil {
				return nil, unavailErr("block %d unavailable", bn)
			}
			if err := recordBlockHash(touched, bn, blk.Hash()); err != nil {
				return nil, err
			}
			txs := blk.Transactions()
			if len(txs) > 0 {
				var rcs types.Receipts
				if needRc {
					rcs, err = api.requireReceipts(ctx, blk)
					if err != nil {
						return nil, err
					}
				}
				if r.desc {
					for i := len(txs) - 1; i >= 0; i-- {
						var rc *types.Receipt
						if i < len(rcs) {
							rc = rcs[i]
						}
						if matchTx(blk, rc, txs[i], i) {
							mt, err := marshalMergedTx(cfg, blk, txs[i], rc, i, sel)
							if err != nil {
								return nil, err
							}
							items = append(items, mt)
							refBlocks = append(refBlocks, bn)
						}
					}
				} else {
					for i := 0; i < len(txs); i++ {
						var rc *types.Receipt
						if i < len(rcs) {
							rc = rcs[i]
						}
						if matchTx(blk, rc, txs[i], i) {
							mt, err := marshalMergedTx(cfg, blk, txs[i], rc, i, sel)
							if err != nil {
								return nil, err
							}
							items = append(items, mt)
							refBlocks = append(refBlocks, bn)
						}
					}
				}
			}
			cursor = bn
			if uint64(len(items)) >= limit || bn == to {
				break
			}
		}
	}
	return api.finishResponse(ctx, "transactions", items, r, fromRef, toRef, cursor, refBlocks, nil, touched)
}

// QueryLogs implements eth_queryLogs.
func (api *API) QueryLogs(ctx context.Context, raw json.RawMessage) (*QueryResponse, error) {
	r, err := parseRequest(raw, kindLogs)
	if err != nil {
		return nil, err
	}
	var addrs []common.Address
	var topics [][]common.Hash
	if v, ok := r.filter["address"]; ok {
		if addrs, err = parseAddresses(v); err != nil {
			return nil, err
		}
	}
	if v, ok := r.filter["topics"]; ok {
		if topics, err = parseTopics(v); err != nil {
			return nil, err
		}
	}
	fromRef, toRef, err := api.resolveRange(ctx, r)
	if err != nil {
		return nil, err
	}
	from, to := uint64(fromRef.Number), uint64(toRef.Number)
	touched := make(map[uint64]common.Hash)
	lo, hi := from, to
	if r.desc {
		lo, hi = to, from
	}
	limit := api.limitFor(r)
	sel := r.fields["logs"]
	if err := api.checkHistoryRange(ctx, lo, hi, true, true, false); err != nil {
		return nil, err
	}

	rawAddrs, rawTopics := addrsToRaw(addrs), topicsToRaw(topics)
	logPlan := func(flags uint32, _ bool) ([][]uint64, bool) {
		return mip16index.BuildLogClauses(rawAddrs, rawTopics, flags)
	}

	matchLog := func(lg *types.Log) bool {
		if len(addrs) > 0 && !slices.Contains(addrs, lg.Address) {
			return false
		}
		if len(lg.Topics) < len(topics) {
			return false
		}
		for pos, want := range topics {
			if len(want) == 0 {
				continue
			}
			if !slices.Contains(want, lg.Topics[pos]) {
				return false
			}
		}
		return true
	}

	var items []map[string]any
	var refBlocks []uint64
	var refTxs []mip16index.BlockTx
	cursor := to

	scanBlockLogs := func(bn uint64, txSubset []uint32) error {
		h, err := api.backend.HeaderByNumber(ctx, rpc.BlockNumber(bn))
		if err != nil || h == nil {
			return unavailErr("header %d unavailable", bn)
		}
		if err := recordBlockHash(touched, bn, h.Hash()); err != nil {
			return err
		}
		if bn == 0 {
			return nil
		}
		blk, err := api.backend.BlockByNumber(ctx, rpc.BlockNumber(bn))
		if err != nil || blk == nil {
			return unavailErr("block %d unavailable", bn)
		}
		if err := recordBlockHash(touched, bn, blk.Hash()); err != nil {
			return err
		}
		if h.ReceiptHash == types.EmptyRootHash && len(blk.Transactions()) == 0 {
			return nil
		}
		rcs, err := api.requireReceipts(ctx, blk)
		if err != nil {
			return err
		}
		emitRc := func(ti int) error {
			if ti >= len(rcs) {
				return unavailErr("query range changed during execution")
			}
			lgs := rcs[ti].Logs
			if r.desc {
				for li := len(lgs) - 1; li >= 0; li-- {
					if matchLog(lgs[li]) {
						items = append(items, marshalLog(lgs[li], h.Time, sel))
						refBlocks = append(refBlocks, bn)
						refTxs = append(refTxs, mip16index.BlockTx{BlockNum: bn, TxIndex: uint32(ti)})
					}
				}
			} else {
				for li := 0; li < len(lgs); li++ {
					if matchLog(lgs[li]) {
						items = append(items, marshalLog(lgs[li], h.Time, sel))
						refBlocks = append(refBlocks, bn)
						refTxs = append(refTxs, mip16index.BlockTx{BlockNum: bn, TxIndex: uint32(ti)})
					}
				}
			}
			return nil
		}
		if txSubset != nil {
			for _, ti := range txSubset {
				if err := emitRc(int(ti)); err != nil {
					return err
				}
			}
		} else if r.desc {
			for ti := len(rcs) - 1; ti >= 0; ti-- {
				if err := emitRc(ti); err != nil {
					return err
				}
			}
		} else {
			for ti := 0; ti < len(rcs); ti++ {
				if err := emitRc(ti); err != nil {
					return err
				}
			}
		}
		return nil
	}

	cands, lastBlk, hasMore, ok := api.queryCandidatesBatchPlan(logPlan, lo, hi, r.desc, false, candidateBatchBlocks)
	if ok {
		curLo, curHi := lo, hi
		var sub []uint32
		for {
			for i := 0; i < len(cands); {
				bn := cands[i].BlockNum
				sub = sub[:0]
				for i < len(cands) && cands[i].BlockNum == bn {
					sub = append(sub, cands[i].TxIndex)
					i++
				}
				if err := scanBlockLogs(bn, sub); err != nil {
					return nil, err
				}
				cursor = bn
				if uint64(len(items)) >= limit {
					break
				}
			}
			if uint64(len(items)) >= limit {
				break
			}
			if !hasMore {
				cursor = to
				break
			}
			if r.desc {
				curHi = lastBlk - 1
			} else {
				curLo = lastBlk + 1
			}
			cands, lastBlk, hasMore, ok = api.queryCandidatesBatchPlan(logPlan, curLo, curHi, r.desc, false, candidateBatchBlocks)
			if !ok {
				return nil, unavailErr("query range changed during execution")
			}
		}
	} else {
		step := int64(1)
		if r.desc {
			step = -1
		}
		for n := int64(from); ; n += step {
			bn := uint64(n)
			if err := scanBlockLogs(bn, nil); err != nil {
				return nil, err
			}
			cursor = bn
			if uint64(len(items)) >= limit || bn == to {
				break
			}
		}
	}
	return api.finishResponse(ctx, "logs", items, r, fromRef, toRef, cursor, refBlocks, refTxs, touched)
}

type flatFrame struct {
	typ          string
	from         common.Address
	to           *common.Address
	value        *big.Int
	gas          uint64
	gasUsed      uint64
	input        []byte
	output       []byte
	errStr       string
	reverted     bool
	blockHash    common.Hash
	blockNumber  uint64
	txHash       common.Hash
	txIndex      uint64
	traceAddress []uint64
}

func (f *flatFrame) toMap(sel map[string]bool) map[string]any {
	val := f.value
	if val == nil {
		val = big.NewInt(0)
	}
	var errVal any
	if f.errStr != "" {
		errVal = f.errStr
	}
	ta := f.traceAddress
	if ta == nil {
		ta = []uint64{}
	}
	inp := f.input
	if inp == nil {
		inp = []byte{}
	}
	out := f.output
	if out == nil {
		out = []byte{}
	}
	m := map[string]any{
		"type":             f.typ,
		"from":             f.from,
		"to":               f.to,
		"value":            (*hexutil.Big)(val),
		"gas":              hexutil.Uint64(f.gas),
		"gasUsed":          hexutil.Uint64(f.gasUsed),
		"input":            hexutil.Bytes(inp),
		"output":           hexutil.Bytes(out),
		"error":            errVal,
		"reverted":         f.reverted,
		"blockHash":        f.blockHash,
		"blockNumber":      hexutil.Uint64(f.blockNumber),
		"transactionHash":  f.txHash,
		"transactionIndex": hexutil.Uint64(f.txIndex),
		"traceAddress":     ta,
	}
	return projectMap(m, sel)
}

func convertBlockFrames(traces []*parity.Frame, includeReverted bool) []flatFrame {
	var out []flatFrame
	// Track ancestor revert per transaction.
	curTx := ^uint64(0)
	revertedDepth := -1
	for _, fr := range traces {
		if fr.Location == nil || fr.Location.TransactionPosition == nil || fr.Location.TransactionHash == nil {
			continue
		}
		ti := *fr.Location.TransactionPosition
		if ti != curTx {
			curTx = ti
			revertedDepth = -1
		}
		if revertedDepth >= 0 && len(fr.TraceAddress) <= revertedDepth {
			revertedDepth = -1
		}
		reverted := revertedDepth >= 0 || fr.Error != ""
		if revertedDepth < 0 && fr.Error != "" {
			revertedDepth = len(fr.TraceAddress)
		}
		if reverted && !includeReverted {
			continue
		}
		ff := flatFrame{
			errStr:       fr.Error,
			reverted:     reverted,
			blockHash:    fr.Location.BlockHash,
			blockNumber:  fr.Location.BlockNumber,
			txHash:       *fr.Location.TransactionHash,
			txIndex:      ti,
			traceAddress: fr.TraceAddress,
		}
		switch a := fr.Action.(type) {
		case parity.CallAction:
			ff.typ = strings.ToUpper(a.CallType)
			ff.from = a.From
			t := a.To
			ff.to = &t
			if a.Value != nil {
				ff.value = a.Value.ToInt()
			}
			ff.gas = uint64(a.Gas)
			ff.input = a.Input
		case *parity.CallAction:
			ff.typ = strings.ToUpper(a.CallType)
			ff.from = a.From
			t := a.To
			ff.to = &t
			if a.Value != nil {
				ff.value = a.Value.ToInt()
			}
			ff.gas = uint64(a.Gas)
			ff.input = a.Input
		case parity.CreateAction:
			ff.typ = "CREATE"
			if a.CreationMethod != "" {
				ff.typ = strings.ToUpper(a.CreationMethod)
			}
			ff.from = a.From
			if a.Value != nil {
				ff.value = a.Value.ToInt()
			}
			ff.gas = uint64(a.Gas)
			ff.input = a.Init
		case *parity.CreateAction:
			ff.typ = "CREATE"
			if a.CreationMethod != "" {
				ff.typ = strings.ToUpper(a.CreationMethod)
			}
			ff.from = a.From
			if a.Value != nil {
				ff.value = a.Value.ToInt()
			}
			ff.gas = uint64(a.Gas)
			ff.input = a.Init
		case parity.SuicideAction:
			ff.typ = "SELFDESTRUCT"
			ff.from = a.Address
			t := a.RefundAddress
			ff.to = &t
			if a.Balance != nil {
				ff.value = a.Balance.ToInt()
			}
		case *parity.SuicideAction:
			ff.typ = "SELFDESTRUCT"
			ff.from = a.Address
			t := a.RefundAddress
			ff.to = &t
			if a.Balance != nil {
				ff.value = a.Balance.ToInt()
			}
		default:
			continue
		}
		switch res := fr.Result.(type) {
		case parity.CallResult:
			ff.gasUsed = uint64(res.GasUsed)
			ff.output = res.Output
		case *parity.CallResult:
			if res != nil {
				ff.gasUsed = uint64(res.GasUsed)
				ff.output = res.Output
			}
		case parity.CreateResult:
			ff.gasUsed = uint64(res.GasUsed)
			ff.output = res.Code
			t := res.Address
			ff.to = &t
		case *parity.CreateResult:
			if res != nil {
				ff.gasUsed = uint64(res.GasUsed)
				ff.output = res.Code
				t := res.Address
				ff.to = &t
			}
		case nil:
			ff.gasUsed = fr.GasUsedOnError
		}
		out = append(out, ff)
	}
	return out
}

func (api *API) queryFrames(ctx context.Context, raw json.RawMessage, k queryKind, transfersOnly bool) (*QueryResponse, error) {
	r, err := parseRequest(raw, k)
	if err != nil {
		return nil, err
	}
	var froms, tos []common.Address
	var sels [][4]byte
	includeReverted := false
	if v, ok := r.filter["from"]; ok {
		if froms, err = parseAddresses(v); err != nil {
			return nil, err
		}
	}
	if v, ok := r.filter["to"]; ok {
		if tos, err = parseAddresses(v); err != nil {
			return nil, err
		}
	}
	if v, ok := r.filter["selector"]; ok {
		if sels, err = parseSelectors(v); err != nil {
			return nil, err
		}
	}
	if v, ok := r.filter["includeReverted"]; ok {
		if err := json.Unmarshal(v, &includeReverted); err != nil {
			return nil, invalidErr("includeReverted must be boolean")
		}
	}
	fromRef, toRef, err := api.resolveRange(ctx, r)
	if err != nil {
		return nil, err
	}
	from, to := uint64(fromRef.Number), uint64(toRef.Number)
	touched := make(map[uint64]common.Hash)
	lo, hi := from, to
	if r.desc {
		lo, hi = to, from
	}
	limit := api.limitFor(r)
	sel := r.fields[k.primary]
	txSel, wantTx := r.fields["transactions"]
	if err := api.checkHistoryRange(ctx, lo, hi, true, wantTx && needsReceiptFields(txSel), true); err != nil {
		return nil, err
	}

	rawFroms, rawTos := addrsToRaw(froms), addrsToRaw(tos)
	framePlan := func(flags uint32, _ bool) ([][]uint64, bool) {
		return mip16index.BuildFrameClauses(rawFroms, rawTos, sels, transfersOnly, flags)
	}

	matchFrame := func(ff *flatFrame) bool {
		if transfersOnly {
			if ff.value == nil || ff.value.Sign() <= 0 {
				return false
			}
			if ff.typ == "DELEGATECALL" || ff.typ == "CALLCODE" {
				return false
			}
		}
		if len(froms) > 0 && !slices.Contains(froms, ff.from) {
			return false
		}
		if len(tos) > 0 {
			if ff.to == nil || !slices.Contains(tos, *ff.to) {
				return false
			}
		}
		if len(sels) > 0 {
			if len(ff.input) < 4 {
				return false
			}
			matched := false
			for _, s := range sels {
				if bytes.Equal(ff.input[:4], s[:]) {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
		}
		return true
	}

	var items []map[string]any
	var refBlocks []uint64
	var refTxs []mip16index.BlockTx
	cursor := to

	scanBlock := func(bn uint64, txSet map[uint32]bool) error {
		if bn == 0 {
			return nil
		}
		blk, err := api.backend.BlockByNumber(ctx, rpc.BlockNumber(bn))
		if err != nil || blk == nil {
			return unavailErr("block %d unavailable", bn)
		}
		if err := recordBlockHash(touched, bn, blk.Hash()); err != nil {
			return err
		}
		if len(blk.Transactions()) == 0 {
			parentBlk, err := api.backend.BlockByNumber(ctx, rpc.BlockNumber(bn-1))
			if err != nil || parentBlk == nil {
				return unavailErr("parent block %d unavailable", bn-1)
			}
			_, release, err := api.backend.StateAtBlock(ctx, parentBlk, nil, true, false)
			if err != nil {
				return unavailErr("historical state for block %d unavailable: %v", bn, err)
			}
			if release != nil {
				release()
			}
			return nil
		}
		traces, err := traceapi.BlockAll(ctx, api.traceAPI, rpc.BlockNumber(bn))
		if err != nil {
			return wrapTraceErr(bn, err)
		}
		frames := convertBlockFrames(traces, includeReverted)
		var matched []flatFrame
		for i := range frames {
			ff := &frames[i]
			if err := recordBlockHash(touched, bn, ff.blockHash); err != nil {
				return err
			}
			if txSet != nil && !txSet[uint32(ff.txIndex)] {
				continue
			}
			if matchFrame(ff) {
				matched = append(matched, *ff)
			}
		}
		if r.desc {
			slices.Reverse(matched)
		}
		for i := range matched {
			ff := &matched[i]
			items = append(items, ff.toMap(sel))
			refBlocks = append(refBlocks, bn)
			refTxs = append(refTxs, mip16index.BlockTx{BlockNum: bn, TxIndex: uint32(ff.txIndex)})
		}
		return nil
	}

	completedAny := false
	lastDoneBlk := from
	cands, lastBlk, hasMore, ok := api.queryCandidatesBatchPlan(framePlan, lo, hi, r.desc, true, candidateBatchBlocks)
	if ok {
		curLo, curHi := lo, hi
	idxLoop:
		for {
			for i := 0; i < len(cands); {
				bn := cands[i].BlockNum
				if bn != from && (!completedAny || (r.desc && bn+1 < lastDoneBlk) || (!r.desc && bn > lastDoneBlk+1)) {
					completedAny = true
					if r.desc {
						lastDoneBlk = bn + 1
					} else {
						lastDoneBlk = bn - 1
					}
				}
				txSet := make(map[uint32]bool)
				for i < len(cands) && cands[i].BlockNum == bn {
					txSet[cands[i].TxIndex] = true
					i++
				}
				if err := scanBlock(bn, txSet); err != nil {
					if isLimitErr(err) && completedAny {
						cursor = lastDoneBlk
						break idxLoop
					}
					return nil, err
				}
				completedAny = true
				lastDoneBlk = bn
				cursor = bn
				if uint64(len(items)) >= limit {
					break
				}
			}
			if uint64(len(items)) >= limit {
				break
			}
			if !hasMore {
				cursor = to
				break
			}
			completedAny = true
			lastDoneBlk = lastBlk
			if r.desc {
				curHi = lastBlk - 1
			} else {
				curLo = lastBlk + 1
			}
			cands, lastBlk, hasMore, ok = api.queryCandidatesBatchPlan(framePlan, curLo, curHi, r.desc, true, candidateBatchBlocks)
			if !ok {
				return nil, unavailErr("query range changed during execution")
			}
		}
	} else {
		step := int64(1)
		if r.desc {
			step = -1
		}
		for n := int64(from); ; n += step {
			bn := uint64(n)
			if err := scanBlock(bn, nil); err != nil {
				if isLimitErr(err) && completedAny {
					cursor = lastDoneBlk
					break
				}
				return nil, err
			}
			completedAny = true
			lastDoneBlk = bn
			cursor = bn
			if uint64(len(items)) >= limit || bn == to {
				break
			}
		}
	}
	return api.finishResponse(ctx, k.primary, items, r, fromRef, toRef, cursor, refBlocks, refTxs, touched)
}

// QueryTraces implements eth_queryTraces.
func (api *API) QueryTraces(ctx context.Context, raw json.RawMessage) (*QueryResponse, error) {
	return api.queryFrames(ctx, raw, kindTraces, false)
}

// QueryTransfers implements eth_queryTransfers.
func (api *API) QueryTransfers(ctx context.Context, raw json.RawMessage) (*QueryResponse, error) {
	return api.queryFrames(ctx, raw, kindTransfers, true)
}
