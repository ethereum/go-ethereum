package mip16api

import (
	"context"
	"math/big"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/mip16index"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/tracers/parity"
	"github.com/ethereum/go-ethereum/internal/traceapi"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/rpc"
)

// Backend is the minimal Geth backend interface required by MIP-16 indexing and queries.
type Backend interface {
	traceapi.Backend
	GetReceipts(ctx context.Context, hash common.Hash) (types.Receipts, error)
	SubscribeChainHeadEvent(ch chan<- core.ChainHeadEvent) interface {
		Err() <-chan error
		Unsubscribe()
	}
}

// Indexer maintains the HIST0003/LVWL0003 index alongside Geth's canonical chain.
type Indexer struct {
	dir      string
	engine   *mip16index.Engine
	chain    *core.BlockChain
	traceAPI *traceapi.API

	mu           sync.Mutex
	syncedCh     chan struct{}
	syncedClosed bool
	stopCh       chan struct{}
	wg           sync.WaitGroup
}

func NewIndexer(dir string, chain *core.BlockChain, traceBackend traceapi.Backend) (*Indexer, error) {
	startBlock := uint64(1)
	if cutoff, _ := chain.HistoryPruningCutoff(); cutoff > startBlock {
		startBlock = cutoff
	}
	eng, recovered, err := mip16index.Open(dir, startBlock, mip16index.DefaultConfig())
	if err != nil {
		return nil, err
	}
	if recovered {
		log.Info("MIP-16 index recovered cleanly from live.wal", "dir", dir)
	}
	idx := &Indexer{
		dir:      dir,
		engine:   eng,
		chain:    chain,
		traceAPI: traceapi.NewAPI(traceBackend),
		syncedCh: make(chan struct{}),
		stopCh:   make(chan struct{}),
	}
	idx.wg.Add(1)
	go idx.loop()
	return idx, nil
}

func (idx *Indexer) Stop() error {
	close(idx.stopCh)
	idx.wg.Wait()
	return idx.engine.Close()
}

func (idx *Indexer) Engine() *mip16index.Engine { return idx.engine }

func (idx *Indexer) loop() {
	defer idx.wg.Done()
	ch := make(chan core.ChainHeadEvent, 64)
	sub := idx.chain.SubscribeChainHeadEvent(ch)
	notifyCh := make(chan struct{}, 1)
	drainDone := make(chan struct{})
	// Always drain ChainHeadEvent on a dedicated goroutine so slow historical
	// indexing can never fill the subscription buffer and stall canonical head updates.
	go func() {
		defer close(drainDone)
		defer sub.Unsubscribe()
		for {
			select {
			case <-idx.stopCh:
				return
			case <-sub.Err():
				return
			case <-ch:
				select {
				case notifyCh <- struct{}{}:
				default:
				}
			}
		}
	}()

	idx.syncToHead()
	idx.mu.Lock()
	if !idx.syncedClosed {
		close(idx.syncedCh)
		idx.syncedClosed = true
	}
	idx.mu.Unlock()

	for {
		select {
		case <-idx.stopCh:
			<-drainDone
			return
		case <-drainDone:
			return
		case <-notifyCh:
			idx.syncToHead()
		}
	}
}

func (idx *Indexer) syncToHead() {
	head := idx.chain.CurrentBlock()
	if head == nil {
		return
	}
	headNum := head.Number.Uint64()

	idx.mu.Lock()
	defer idx.mu.Unlock()

	nextNum, err := idx.engine.Reconcile(headNum, func(n uint64) ([32]byte, bool) {
		h := idx.chain.GetCanonicalHash(n)
		return h, h != (common.Hash{})
	})
	if err != nil {
		log.Warn("MIP-16 reconcile failed", "err", err)
		return
	}
	if headNum == 0 || nextNum > headNum {
		return
	}
	// On a fresh empty index against a pruned node (or when pruning overtakes an existing index),
	// advance startBlock to the first available block with complete receipts instead of stalling.
	blockReady := func(bn uint64) (ready bool, ok bool) {
		// A run of empty blocks can precede pruned receipts.
		// Distinguish shutdown abort (`ok=false`) from confirmed pruning (`ready=false, ok=true`).
		for ; ; bn++ {
			select {
			case <-idx.stopCh:
				return false, false
			default:
			}
			b := idx.chain.GetBlockByNumber(bn)
			if b == nil {
				return false, true
			}
			if n := len(b.Transactions()); n != 0 {
				return len(idx.chain.GetReceiptsByHash(b.Hash())) == n, true
			}
			if bn == headNum {
				return true, true
			}
		}
	}
	findFirstReady := func(start uint64) (uint64, bool) {
		if start > headNum {
			return start, false
		}
		ready, ok := blockReady(start)
		if !ok {
			return start, false
		}
		if ready {
			return start, true
		}
		headReady, ok := blockReady(headNum)
		if !ok || !headReady {
			return start, false
		}
		lo, hi := start+1, headNum
		for lo < hi {
			mid := lo + (hi-lo)/2
			midReady, ok := blockReady(mid)
			if !ok {
				return start, false
			}
			if midReady {
				hi = mid
			} else {
				lo = mid + 1
			}
		}
		return lo, true
	}
	if _, _, hasRange := idx.engine.IndexedRange(); !hasRange {
		start := nextNum
		if cutoff, _ := idx.chain.HistoryPruningCutoff(); cutoff > start {
			start = cutoff
		}
		newStart, ok := findFirstReady(start)
		if !ok {
			return
		}
		if newStart != nextNum {
			idx.engine.SetStartBlockIfEmpty(newStart)
			nextNum = newStart
		}
	} else {
		cutoff, _ := idx.chain.HistoryPruningCutoff()
		if cutoff > nextNum || idx.chain.GetBlockByNumber(nextNum) == nil {
			start := nextNum
			if cutoff > start {
				start = cutoff
			}
			newStart, ok := findFirstReady(start)
			if !ok {
				return
			}
			if newStart > nextNum {
				log.Warn("MIP-16 index pruned gap detected; resetting index to new contiguous floor", "prevNext", nextNum, "newFloor", newStart)
				if err := idx.engine.ResetToFloor(newStart); err != nil {
					log.Warn("MIP-16 ResetToFloor failed", "err", err)
					return
				}
				nextNum = newStart
			}
		}
	}

	ctx := context.Background()
	cfg := idx.chain.Config()
	for n := nextNum; n <= headNum; n++ {
		select {
		case <-idx.stopCh:
			return
		default:
		}
		blk := idx.chain.GetBlockByNumber(n)
		if blk == nil {
			break
		}
		txs := blk.Transactions()
		var receipts types.Receipts
		if len(txs) > 0 {
			receipts = idx.chain.GetReceiptsByHash(blk.Hash())
			if len(receipts) != len(txs) {
				log.Warn("MIP-16 incomplete receipts, deferring block", "block", n, "got", len(receipts), "want", len(txs))
				return
			}
		}
		var traces []*parity.Frame
		blockTraced := true
		if len(txs) > 0 {
			tr, err := traceapi.BlockAll(ctx, idx.traceAPI, rpc.BlockNumber(n))
			if err != nil || len(tr) == 0 {
				blockTraced = false
			} else if idx.chain.GetCanonicalHash(n) != blk.Hash() {
				return
			} else {
				traces = tr
			}
		}
		ev := extractBlockPostings(cfg, blk, receipts, traces)
		ev.BlockHash = blk.Hash()
		ev.ParentHash = blk.ParentHash()
		ev.Miner = blk.Coinbase()
		ev.Timestamp = blk.Time()
		ev.Traced = blockTraced
		if err := idx.engine.PushBlock(ev); err != nil {
			log.Warn("MIP-16 PushBlock failed", "block", n, "err", err)
			return
		}
	}
}

func extractBlockPostings(cfg *paramsChainConfig, blk *types.Block, receipts types.Receipts, traces []*parity.Frame) mip16index.BlockEvent {
	txs := blk.Transactions()
	ev := mip16index.BlockEvent{
		BlockNum: blk.NumberU64(),
		TxCount:  uint32(len(txs)),
	}
	if len(txs) == 0 {
		return ev
	}
	signer := types.MakeSigner(cfg, blk.Number(), blk.Time())
	add := func(h42 uint64, txIdx uint32) {
		ev.Postings = append(ev.Postings, mip16index.Posting{H42: h42, TxIdx: txIdx})
	}

	for i, tx := range txs {
		ti := uint32(i)
		from, err := types.Sender(signer, tx)
		if err == nil {
			add(mip16index.HashTagAddr(mip16index.TagTxFrom, from), ti)
		}
		var rc *types.Receipt
		if i < len(receipts) {
			rc = receipts[i]
		}
		to := tx.To()
		if to != nil {
			add(mip16index.HashTagAddr(mip16index.TagTxTo, *to), ti)
			if len(tx.Data()) >= 4 {
				var sel [4]byte
				copy(sel[:], tx.Data()[:4])
				add(mip16index.HashTagAddrSel(mip16index.TagTxToSel, *to, sel), ti)
			}
		} else if rc != nil && rc.ContractAddress != (common.Address{}) {
			add(mip16index.HashTagAddr(mip16index.TagTxTo, rc.ContractAddress), ti)
		} else if err == nil {
			created := crypto.CreateAddress(from, tx.Nonce())
			add(mip16index.HashTagAddr(mip16index.TagTxTo, created), ti)
		}
		if tx.Value().Sign() > 0 && (rc == nil || rc.Status == types.ReceiptStatusSuccessful) {
			if err == nil {
				add(mip16index.HashTagAddr(mip16index.TagTxEthOut, from), ti)
			}
			if to != nil {
				add(mip16index.HashTagAddr(mip16index.TagTxEthIn, *to), ti)
			} else if rc != nil && rc.ContractAddress != (common.Address{}) {
				add(mip16index.HashTagAddr(mip16index.TagTxEthIn, rc.ContractAddress), ti)
			}
		}
		if rc != nil {
			for _, lg := range rc.Logs {
				add(mip16index.HashTagAddr(mip16index.TagLogAddr, lg.Address), ti)
				for tp, topic := range lg.Topics {
					if tp >= 4 {
						break
					}
					add(mip16index.HashTagTopic(tp, topic), ti)
				}
				if len(lg.Topics) >= 1 {
					add(mip16index.HashTagAddrT0(lg.Address, lg.Topics[0]), ti)
					if len(lg.Topics) >= 2 {
						add(mip16index.HashTagT0Ti(mip16index.TagLogT0T1, lg.Topics[0], lg.Topics[1]), ti)
					}
					if len(lg.Topics) >= 3 {
						add(mip16index.HashTagT0Ti(mip16index.TagLogT0T2, lg.Topics[0], lg.Topics[2]), ti)
					}
				}
			}
		}
	}

	// Trace postings (if traces were computed for this block).
	for _, fr := range traces {
		if fr.Location == nil || fr.Location.TransactionPosition == nil {
			continue
		}
		ti := uint32(*fr.Location.TransactionPosition)
		var (
			from   common.Address
			to     *common.Address
			val    *big.Int
			input  []byte
			typStr string
		)
		switch a := fr.Action.(type) {
		case parity.CallAction:
			from = a.From
			t := a.To
			to = &t
			if a.Value != nil {
				val = a.Value.ToInt()
			}
			input = a.Input
			typStr = a.CallType
		case *parity.CallAction:
			from = a.From
			t := a.To
			to = &t
			if a.Value != nil {
				val = a.Value.ToInt()
			}
			input = a.Input
			typStr = a.CallType
		case parity.CreateAction:
			from = a.From
			if a.Value != nil {
				val = a.Value.ToInt()
			}
			input = a.Init
			typStr = "create"
			if r, ok := fr.Result.(parity.CreateResult); ok {
				t := r.Address
				to = &t
			} else if r, ok := fr.Result.(*parity.CreateResult); ok && r != nil {
				t := r.Address
				to = &t
			}
		case *parity.CreateAction:
			from = a.From
			if a.Value != nil {
				val = a.Value.ToInt()
			}
			input = a.Init
			typStr = "create"
			if r, ok := fr.Result.(parity.CreateResult); ok {
				t := r.Address
				to = &t
			} else if r, ok := fr.Result.(*parity.CreateResult); ok && r != nil {
				t := r.Address
				to = &t
			}
		case parity.SuicideAction:
			from = a.Address
			t := a.RefundAddress
			to = &t
			if a.Balance != nil {
				val = a.Balance.ToInt()
			}
			typStr = "suicide"
		case *parity.SuicideAction:
			from = a.Address
			t := a.RefundAddress
			to = &t
			if a.Balance != nil {
				val = a.Balance.ToInt()
			}
			typStr = "suicide"
		default:
			continue
		}
		add(mip16index.HashTagAddr(mip16index.TagTraceFrom, from), ti)
		if to != nil {
			add(mip16index.HashTagAddr(mip16index.TagTraceTo, *to), ti)
			if len(input) >= 4 {
				var sel [4]byte
				copy(sel[:], input[:4])
				add(mip16index.HashTagAddrSel(mip16index.TagTraceToSel, *to, sel), ti)
			}
		}
		if val != nil && val.Sign() > 0 && typStr != "delegatecall" && typStr != "callcode" {
			add(mip16index.HashTagAddr(mip16index.TagEthOut, from), ti)
			if to != nil {
				add(mip16index.HashTagAddr(mip16index.TagEthIn, *to), ti)
			}
			if len(fr.TraceAddress) > 0 {
				add(mip16index.HashTagAddr(mip16index.TagIntEthOut, from), ti)
				if to != nil {
					add(mip16index.HashTagAddr(mip16index.TagIntEthIn, *to), ti)
				}
			}
		}
	}
	return ev
}
