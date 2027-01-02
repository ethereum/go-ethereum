package mip16api

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/history"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/eth/tracers/parity"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
)

func TestConvertBlockFramesExceptionalHaltGasUsed(t *testing.T) {
	pos := uint64(0)
	txHash := common.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111")
	blkHash := common.HexToHash("0x2222222222222222222222222222222222222222222222222222222222222222")
	loc := &parity.Location{
		BlockHash:           blkHash,
		BlockNumber:         7,
		TransactionHash:     &txHash,
		TransactionPosition: &pos,
	}
	frames := []*parity.Frame{
		{
			Type:           "call",
			TraceAddress:   []uint64{},
			Error:          "Bad instruction",
			GasUsedOnError: 50_000,
			Action: parity.CallAction{
				CallType: "call",
				From:     common.HexToAddress("0x1"),
				To:       common.HexToAddress("0x2"),
				Gas:      hexutil.Uint64(50_000),
				Value:    (*hexutil.Big)(big.NewInt(0)),
			},
			Location: loc,
		},
		{
			Type:           "call",
			TraceAddress:   []uint64{0},
			Error:          "Insufficient balance for transfer",
			GasUsedOnError: 0,
			Action: parity.CallAction{
				CallType: "call",
				From:     common.HexToAddress("0x2"),
				To:       common.HexToAddress("0x3"),
				Gas:      hexutil.Uint64(2300),
				Value:    (*hexutil.Big)(big.NewInt(1)),
			},
			Location: loc,
		},
	}
	got := convertBlockFrames(frames, true)
	if len(got) != 2 {
		t.Fatalf("got %d frames, want 2", len(got))
	}
	if got[0].gasUsed != 50_000 {
		t.Fatalf("halt gasUsed = %d, want 50000", got[0].gasUsed)
	}
	if got[1].gasUsed != 0 {
		t.Fatalf("precheck gasUsed = %d, want 0", got[1].gasUsed)
	}
}

type mockQueryBackend struct {
	chain         *core.BlockChain
	db            ethdb.Database
	cutoff        uint64
	dropBodyBelow uint64
	dropState     bool
	bodyReads     atomic.Int64
}

func (b *mockQueryBackend) HeaderByHash(_ context.Context, hash common.Hash) (*types.Header, error) {
	return b.chain.GetHeaderByHash(hash), nil
}
func (b *mockQueryBackend) HeaderByNumber(_ context.Context, number rpc.BlockNumber) (*types.Header, error) {
	if number == rpc.LatestBlockNumber {
		return b.chain.CurrentBlock(), nil
	}
	if number == rpc.EarliestBlockNumber {
		return b.chain.GetHeaderByNumber(b.cutoff), nil
	}
	if number < 0 {
		return nil, nil
	}
	return b.chain.GetHeaderByNumber(uint64(number)), nil
}
func (b *mockQueryBackend) CurrentHeader() *types.Header { return b.chain.CurrentBlock() }
func (b *mockQueryBackend) BlockByHash(_ context.Context, hash common.Hash) (*types.Block, error) {
	b.bodyReads.Add(1)
	blk := b.chain.GetBlockByHash(hash)
	if blk != nil && blk.NumberU64() > 0 && (blk.NumberU64() < b.cutoff || blk.NumberU64() < b.dropBodyBelow) {
		return nil, &history.PrunedHistoryError{}
	}
	return blk, nil
}
func (b *mockQueryBackend) BlockByNumber(_ context.Context, number rpc.BlockNumber) (*types.Block, error) {
	b.bodyReads.Add(1)
	var bn uint64
	if number == rpc.LatestBlockNumber {
		bn = b.chain.CurrentBlock().Number.Uint64()
	} else if number == rpc.EarliestBlockNumber {
		bn = b.cutoff
	} else if number < 0 {
		return nil, nil
	} else {
		bn = uint64(number)
	}
	if bn > 0 && (bn < b.cutoff || bn < b.dropBodyBelow) {
		return nil, &history.PrunedHistoryError{}
	}
	return b.chain.GetBlockByNumber(bn), nil
}
func (b *mockQueryBackend) GetCanonicalTransaction(txHash common.Hash) (bool, *types.Transaction, common.Hash, uint64, uint64) {
	l, tx := b.chain.GetCanonicalTransaction(txHash)
	if l == nil || tx == nil {
		return false, nil, common.Hash{}, 0, 0
	}
	return true, tx, l.BlockHash, l.BlockIndex, l.Index
}
func (b *mockQueryBackend) TxIndexDone() bool                { return true }
func (b *mockQueryBackend) RPCGasCap() uint64                { return 50_000_000 }
func (b *mockQueryBackend) ChainConfig() *params.ChainConfig { return b.chain.Config() }
func (b *mockQueryBackend) Engine() consensus.Engine         { return b.chain.Engine() }
func (b *mockQueryBackend) ChainDb() ethdb.Database          { return b.db }
func (b *mockQueryBackend) Pending() (*types.Block, types.Receipts, *state.StateDB) {
	return nil, nil, nil
}
func (b *mockQueryBackend) RPCEVMTimeout() time.Duration { return 5 * time.Second }
func (b *mockQueryBackend) HistoryPruningCutoff() uint64 { return b.cutoff }
func (b *mockQueryBackend) GetReceipts(_ context.Context, hash common.Hash) (types.Receipts, error) {
	return b.chain.GetReceiptsByHash(hash), nil
}
func (b *mockQueryBackend) StateAtBlock(_ context.Context, block *types.Block, _ *state.StateDB, _ bool, _ bool) (*state.StateDB, tracers.StateReleaseFunc, error) {
	if b.dropState {
		return nil, nil, errors.New("missing trie node")
	}
	st, err := b.chain.StateAt(block.Root(), block.Number(), block.Time())
	if err != nil {
		return nil, nil, err
	}
	return st, func() {}, nil
}
func (b *mockQueryBackend) StateAtTransaction(_ context.Context, block *types.Block, txIndex int) (*types.Transaction, vm.BlockContext, *state.StateDB, tracers.StateReleaseFunc, error) {
	if b.dropState {
		return nil, vm.BlockContext{}, nil, nil, errors.New("missing trie node")
	}
	parent := b.chain.GetBlock(block.ParentHash(), block.NumberU64()-1)
	if parent == nil {
		return nil, vm.BlockContext{}, nil, nil, errors.New("parent block not found")
	}
	st, err := b.chain.StateAt(parent.Root(), parent.Number(), parent.Time())
	if err != nil {
		return nil, vm.BlockContext{}, nil, nil, err
	}
	vmctx := core.NewEVMBlockContext(block.Header(), b.chain, nil)
	return block.Transactions()[txIndex], vmctx, st, func() {}, nil
}

func buildTestChainForMip16(t *testing.T, nBlocks int) (*core.BlockChain, ethdb.Database, common.Address, common.Address) {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := common.HexToAddress("0x000000000000000000000000000000000000beef")
	gspec := &core.Genesis{
		Config: params.AllEthashProtocolChanges,
		Alloc:  types.GenesisAlloc{sender: {Balance: new(big.Int).Exp(big.NewInt(10), big.NewInt(21), nil)}},
	}
	db := rawdb.NewMemoryDatabase()
	engine := ethash.NewFaker()
	_, blocks, _ := core.GenerateChainWithGenesis(gspec, engine, nBlocks, func(i int, g *core.BlockGen) {
		// Put a tx only in blocks 2, 10, 20; keep all other blocks empty (including block 1).
		bn := i + 1
		if bn == 2 || bn == 10 || bn == 20 {
			nonce := g.TxNonce(sender)
			tx, signErr := types.SignTx(types.NewTransaction(nonce, recipient, big.NewInt(1000), 21_000, big.NewInt(1_000_000_000), nil), types.LatestSigner(gspec.Config), key)
			if signErr != nil {
				t.Fatal(signErr)
			}
			g.AddTx(tx)
		}
	})
	chain, err := core.NewBlockChain(db, gspec, engine, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(chain.Stop)
	if _, err := chain.InsertChain(blocks); err != nil {
		t.Fatal(err)
	}
	return chain, db, sender, recipient
}

func assertUnavailableErr(t *testing.T, label string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected -32001 error, got nil", label)
	}
	var re rpc.Error
	if !errors.As(err, &re) || re.ErrorCode() != errCodeUnavail {
		t.Fatalf("%s: expected error code -32001, got %T (%v)", label, err, err)
	}
}

func TestFreshIndexAfterPrunedReceipts(t *testing.T) {
	chain, db, _, _ := buildTestChainForMip16(t, 25)
	chain.Stop()
	// Only blocks 2, 10 and 20 have transactions. Empty blocks are not receipt checkpoints.
	for _, n := range []uint64{2, 10} {
		rawdb.DeleteReceipts(db, rawdb.ReadCanonicalHash(db, n), n)
	}
	view, err := core.NewBlockChain(db, nil, ethash.NewFaker(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.Stop)
	idx, err := NewIndexer(t.TempDir(), view, &mockQueryBackend{chain: view, db: db})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Stop() })
	idx.syncToHead()
	if lo, hi, ok := idx.Engine().IndexedRange(); !ok || lo != 11 || hi != 25 {
		t.Fatalf("indexed (%d..%d, ok=%v), want 11..25", lo, hi, ok)
	}
}

func TestMip16GenesisIndexAndPrunedHistoryErrors(t *testing.T) {
	chain, db, sender, recipient := buildTestChainForMip16(t, 25)
	be := &mockQueryBackend{chain: chain, db: db}

	idx, err := NewIndexer(t.TempDir(), chain, be)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Stop() })
	idx.syncToHead()

	apiIndexed := NewAPI(be, idx)
	apiScan := NewAPI(be, nil)
	ctx := context.Background()

	// 1. Including genesis (0x0..latest) must use the index and NOT scan all 26 bodies.
	be.bodyReads.Store(0)
	reqGen, _ := json.Marshal(map[string]any{
		"fromBlock": "0x0",
		"toBlock":   "0x19",
		"filter":    map[string]any{"to": recipient},
	})
	resp, err := apiIndexed.QueryTransactions(ctx, reqGen)
	if err != nil {
		t.Fatalf("genesis indexed QueryTransactions failed: %v", err)
	}
	if len(resp.Data["transactions"]) != 3 {
		t.Fatalf("got %d txs, want 3", len(resp.Data["transactions"]))
	}
	// 2 probe reads (lo=1, hi=25) + 3 matching blocks = 5 reads (vs 26+ for full scan).
	if reads := be.bodyReads.Load(); reads > 6 {
		t.Fatalf("genesis query bypassed index: %d body reads (want <= 6)", reads)
	}

	for _, bound := range []string{"0x99", "0x8000000000000000", "0xffffffffffffffff"} {
		raw, _ := json.Marshal(map[string]string{"toBlock": bound})
		_, err := apiIndexed.QueryBlocks(ctx, raw)
		assertUnavailableErr(t, bound, err)
	}

	// 2. Simulated pruning via HistoryPruningCutoff: BOTH indexed AND scan must return -32001.
	be.cutoff = 5
	noMatchAddr := common.HexToAddress("0x000000000000000000000000000000000000dead")
	txReq, _ := json.Marshal(map[string]any{"fromBlock": "0x1", "toBlock": "0x19", "filter": map[string]any{"from": noMatchAddr}})
	logReq, _ := json.Marshal(map[string]any{"fromBlock": "0x1", "toBlock": "0x19", "filter": map[string]any{"address": noMatchAddr}})
	traceReq, _ := json.Marshal(map[string]any{"fromBlock": "0x1", "toBlock": "0x19", "filter": map[string]any{"from": noMatchAddr}})
	xferReq, _ := json.Marshal(map[string]any{"fromBlock": "0x1", "toBlock": "0x19", "filter": map[string]any{"from": noMatchAddr}})
	blkSizeReq, _ := json.Marshal(map[string]any{"fromBlock": "0x1", "toBlock": "0x19", "filter": map[string]any{"miner": noMatchAddr}})
	descReq, _ := json.Marshal(map[string]any{"fromBlock": "0x19", "toBlock": "0x1", "order": "desc", "target": "0x1", "filter": map[string]any{"from": sender}})

	for name, api := range map[string]*API{"indexed": apiIndexed, "scan": apiScan} {
		_, err = api.QueryTransactions(ctx, txReq)
		assertUnavailableErr(t, name+"/tx", err)
		_, err = api.QueryTransactions(ctx, descReq)
		assertUnavailableErr(t, name+"/tx-desc", err)
		_, err = api.QueryLogs(ctx, logReq)
		assertUnavailableErr(t, name+"/logs", err)
		_, err = api.QueryTraces(ctx, traceReq)
		assertUnavailableErr(t, name+"/traces", err)
		_, err = api.QueryTransfers(ctx, xferReq)
		assertUnavailableErr(t, name+"/transfers", err)
		_, err = api.QueryBlocks(ctx, blkSizeReq)
		assertUnavailableErr(t, name+"/blocks-size", err)
	}

	// 3. Simulated empty-block body pruning even when HistoryPruningCutoff == 0:
	// block 1 is empty (EmptyRootHash), so QueryLogs scan & indexed must still return -32001.
	be.cutoff = 0
	be.dropBodyBelow = 2
	emptyRangeLogReq, _ := json.Marshal(map[string]any{"fromBlock": "0x1", "toBlock": "0x1", "filter": map[string]any{"address": noMatchAddr}})
	for name, api := range map[string]*API{"indexed": apiIndexed, "scan": apiScan} {
		_, err = api.QueryLogs(ctx, emptyRangeLogReq)
		assertUnavailableErr(t, name+"/empty-pruned-logs", err)
	}

	// 4. Simulated pruned historical state (bodies intact): traces & transfers MUST return -32001.
	be.dropBodyBelow = 0
	be.dropState = true
	for name, api := range map[string]*API{"indexed": apiIndexed, "scan": apiScan} {
		_, err = api.QueryTraces(ctx, traceReq)
		assertUnavailableErr(t, name+"/pruned-state-traces", err)
		_, err = api.QueryTransfers(ctx, xferReq)
		assertUnavailableErr(t, name+"/pruned-state-transfers", err)
	}

	// 5. Omitted bounds and explicit "earliest" MUST resolve identically on pruned nodes.
	be.dropState = false
	be.cutoff = 5
	for _, tc := range []struct {
		name  string
		omReq map[string]any
		exReq map[string]any
	}{
		{
			"asc",
			map[string]any{"toBlock": "0x19", "filter": map[string]any{"to": recipient}},
			map[string]any{"fromBlock": "earliest", "toBlock": "0x19", "filter": map[string]any{"to": recipient}},
		},
		{
			"desc",
			map[string]any{"fromBlock": "0x19", "order": "desc", "filter": map[string]any{"to": recipient}},
			map[string]any{"fromBlock": "0x19", "toBlock": "earliest", "order": "desc", "filter": map[string]any{"to": recipient}},
		},
	} {
		omRaw, _ := json.Marshal(tc.omReq)
		exRaw, _ := json.Marshal(tc.exReq)
		omResp, err := apiIndexed.QueryTransactions(ctx, omRaw)
		if err != nil {
			t.Fatalf("omitted %s failed: %v", tc.name, err)
		}
		exResp, err := apiIndexed.QueryTransactions(ctx, exRaw)
		if err != nil {
			t.Fatalf("explicit earliest %s failed: %v", tc.name, err)
		}
		if omResp.FromBlock != exResp.FromBlock || omResp.ToBlock != exResp.ToBlock {
			t.Fatalf("%s bound mismatch: omitted=(%d..%d) explicit=(%d..%d)",
				tc.name, omResp.FromBlock.Number, omResp.ToBlock.Number, exResp.FromBlock.Number, exResp.ToBlock.Number)
		}
	}

	// The range includes the gap even if the first page or all candidate blocks avoid it.
	be.cutoff = 0
	hash := rawdb.ReadCanonicalHash(db, 10)
	receipts := rawdb.ReadReceiptsRLP(db, hash, 10)
	rawdb.DeleteReceipts(db, hash, 10)
	joined, _ := json.Marshal(map[string]any{
		"fromBlock": "0x1", "toBlock": "0x19", "filter": map[string]any{"from": noMatchAddr},
		"fields": map[string]any{"traces": "all", "transactions": []string{"status"}},
	})
	for name, api := range map[string]*API{"indexed": apiIndexed, "scan": apiScan} {
		_, err = api.QueryLogs(ctx, logReq)
		assertUnavailableErr(t, name+"/interior-receipts", err)
		_, err = api.QueryTraces(ctx, joined)
		assertUnavailableErr(t, name+"/joined-receipts", err)
	}
	rawdb.WriteRawReceipts(db, hash, 10, receipts)
	rawdb.DeleteBody(db, rawdb.ReadCanonicalHash(db, 13), 13)
	for name, api := range map[string]*API{"indexed": apiIndexed, "scan": apiScan} {
		_, err = api.QueryTransactions(ctx, descReq)
		assertUnavailableErr(t, name+"/interior-body", err)
	}

	// 6. Fresh indexer against a pruned chain (missing early bodies) must start at first available block instead of stalling.
	chain2, db2, _, _ := buildTestChainForMip16(t, 25)
	chain2.Stop() // flush state & head to db2 before reopening pruned view
	for n := uint64(1); n < 10; n++ {
		h := rawdb.ReadCanonicalHash(db2, n)
		rawdb.DeleteBody(db2, h, n)
	}
	prunedChain, err := core.NewBlockChain(db2, nil, ethash.NewFaker(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(prunedChain.Stop)
	prunedBe := &mockQueryBackend{chain: prunedChain, db: db2, cutoff: 10}
	prunedIdx, err := NewIndexer(t.TempDir(), prunedChain, prunedBe)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = prunedIdx.Stop() })
	prunedIdx.syncToHead()
	lo, hi, ok := prunedIdx.Engine().IndexedRange()
	if !ok || lo != 10 || hi != 25 {
		t.Fatalf("fresh pruned indexer stalled: got (%d..%d, ok=%v), want (10..25, true); head=%d b1=%v b10=%v b25=%v",
			lo, hi, ok, prunedChain.CurrentBlock().Number.Uint64(),
			prunedChain.GetBlockByNumber(1) != nil,
			prunedChain.GetBlockByNumber(10) != nil,
			prunedChain.GetBlockByNumber(25) != nil)
	}
}
