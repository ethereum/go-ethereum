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

// Package catalyst implements the temporary eth1/eth2 RPC integration.
package catalyst

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/ethereum/go-ethereum/beacon/engine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/blobpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth"
	"github.com/ethereum/go-ethereum/eth/downloader"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/eth/fetcher"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/internal/telemetry"
	"github.com/ethereum/go-ethereum/internal/version"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/miner"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/params/forks"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
)

// Register adds the engine API and related APIs to the full node.
func Register(stack *node.Node, backend *eth.Ethereum) error {
	stack.RegisterAPIs([]rpc.API{
		newTestingAPI(backend),
		{
			Namespace:     "engine",
			Service:       NewConsensusAPI(backend),
			Authenticated: true,
		},
	})
	return nil
}

const (
	// invalidBlockHitEviction is the number of times an invalid block can be
	// referenced in forkchoice update or new payload before it is attempted
	// to be reprocessed again.
	invalidBlockHitEviction = 128

	// invalidTipsetsCap is the max number of recent block hashes tracked that
	// have lead to some bad ancestor block. It's just an OOM protection.
	invalidTipsetsCap = 512

	// beaconUpdateStartupTimeout is the time to wait for a beacon client to get
	// attached before starting to issue warnings.
	beaconUpdateStartupTimeout = 30 * time.Second

	// beaconUpdateConsensusTimeout is the max time allowed for a beacon client
	// to send a consensus update before it's considered offline and the user is
	// warned.
	beaconUpdateConsensusTimeout = 2 * time.Minute

	// beaconUpdateWarnFrequency is the frequency at which to warn the user that
	// the beacon client is offline.
	beaconUpdateWarnFrequency = 5 * time.Minute
)

// Backend is the part of the eth service that the engine API uses.
type Backend interface {
	BlockChain() *core.BlockChain
	ChainDb() ethdb.Database
	Downloader() *downloader.Downloader
	Synced() bool
	SetSynced()
	EngineMaxReorgDepth() uint64
	TxPool() *txpool.TxPool
	Miner() *miner.Miner
	BlobCache() *blobpool.Cache
	BlobFetcher() *fetcher.BlobFetcher
}

type ConsensusAPI struct {
	eth Backend

	// maxReorgDepth is the maximum reorg depth accepted via forkchoiceUpdated
	// (0 = no limit). Configured via ethconfig.Config.EngineMaxReorgDepth.
	maxReorgDepth uint64

	remoteBlocks *headerQueue  // Cache of remote payloads received
	localBlocks  *payloadQueue // Cache of local payloads generated

	// The forkchoice update and new payload method require us to return the
	// latest valid hash in an invalid chain. To support that return, we need
	// to track historical bad blocks as well as bad tipsets in case a chain
	// is constantly built on it.
	//
	// There are a few important caveats in this mechanism:
	//   - The bad block tracking is ephemeral, in-memory only. We must never
	//     persist any bad block information to disk as a bug in Geth could end
	//     up blocking a valid chain, even if a later Geth update would accept
	//     it.
	//   - Bad blocks will get forgotten after a certain threshold of import
	//     attempts and will be retried. The rationale is that if the network
	//     really-really-really tries to feed us a block, we should give it a
	//     new chance, perhaps us being racey instead of the block being legit
	//     bad (this happened in Geth at a point with import vs. pending race).
	//   - Tracking all the blocks built on top of the bad one could be a bit
	//     problematic, so we will only track the head chain segment of a bad
	//     chain to allow discarding progressing bad chains and side chains,
	//     without tracking too much bad data.
	invalidBlocksHits map[common.Hash]int           // Ephemeral cache to track invalid blocks and their hit count
	invalidTipsets    map[common.Hash]*types.Header // Ephemeral cache to track invalid tipsets and their bad ancestor
	invalidLock       sync.Mutex                    // Protects the invalid maps from concurrent access

	// Geth can appear to be stuck or do strange things if the beacon client is
	// offline or is sending us strange data. Stash some update stats away so
	// that we can warn the user and not have them open issues on our tracker.
	lastTransitionUpdate atomic.Int64
	lastForkchoiceUpdate atomic.Int64
	lastNewPayloadUpdate atomic.Int64

	forkchoiceLock sync.Mutex // Lock for the forkChoiceUpdated method
	newPayloadLock sync.Mutex // Lock for the NewPayload method

	// Unknown forkchoice heads are fetched from the network in the background, one at a
	// time; a head requested meanwhile replaces the waiting one. A fetch in progress is
	// not cancelled: the waiting head is fetched after it. A fetched head is synced to
	// unless a later forkchoice update was handled without a fetch (fetchEpoch).
	headFetchLock sync.Mutex
	headFetching  bool
	headFetchNext *headFetch
	fetchEpoch    uint64 // forkchoice updates handled without a fetch; protected by forkchoiceLock

	// Callbacks for triggering sync and head fetching.
	// These are replaced in some unit tests.
	startBeaconSync func(head, finalized *types.Header) error     // starts a beacon sync
	fetchHeader     func(hash common.Hash) (*types.Header, error) // fetches a header from peers
}

// NewConsensusAPI creates a new consensus api for the given backend.
// The underlying blockchain needs to have a valid terminal total difficulty set.
//
// This function creates a long-lived object with an attached background thread.
// For testing or other short-term use cases, please use NewConsensusAPIWithoutHeartbeat.
func NewConsensusAPI(eth Backend) *ConsensusAPI {
	api := newConsensusAPIWithoutHeartbeat(eth)
	go api.heartbeat()
	return api
}

// NewConsensusAPIWithoutHeartbeat creates a new consensus api for the given
// backend without the background thread that watches for a beacon client, so
// it can be dropped together with a short-lived backend, such as one built to
// run an engine test fixture.
func NewConsensusAPIWithoutHeartbeat(eth Backend) *ConsensusAPI {
	return newConsensusAPIWithoutHeartbeat(eth)
}

// newConsensusAPIWithoutHeartbeat creates a new consensus api for the SimulatedBeacon Node.
func newConsensusAPIWithoutHeartbeat(eth Backend) *ConsensusAPI {
	if eth.BlockChain().Config().TerminalTotalDifficulty == nil {
		log.Warn("Engine API started but chain not configured for merge yet")
	}
	api := &ConsensusAPI{
		eth:               eth,
		maxReorgDepth:     eth.EngineMaxReorgDepth(),
		remoteBlocks:      newHeaderQueue(),
		localBlocks:       newPayloadQueue(),
		invalidBlocksHits: make(map[common.Hash]int),
		invalidTipsets:    make(map[common.Hash]*types.Header),
		// default callbacks
		startBeaconSync: eth.Downloader().BeaconSync,
		fetchHeader:     eth.Downloader().GetHeader,
	}
	eth.Downloader().SetBadBlockCallback(api.setInvalidAncestor)
	return api
}

// headFetch is an unknown forkchoice head to resolve from the network.
type headFetch struct {
	head, finalized common.Hash
	epoch           uint64 // fetchEpoch of the forkchoice update that requested it
}

// startHeaderFetch resolves an unknown forkchoice head from the network in the background and
// starts syncing to it. Only the latest request waits while one is in flight.
func (api *ConsensusAPI) startHeaderFetch(req *headFetch) {
	api.headFetchLock.Lock()
	defer api.headFetchLock.Unlock()

	api.headFetchNext = req
	if api.headFetching {
		return
	}
	api.headFetching = true
	go func() {
		for {
			api.headFetchLock.Lock()
			req := api.headFetchNext
			api.headFetchNext = nil
			if req == nil {
				api.headFetching = false
				api.headFetchLock.Unlock()
				return
			}
			api.headFetchLock.Unlock()

			// A head requested again while it was being fetched is known by now:
			// don't fetch it twice.
			header := api.remoteBlocks.get(req.head)
			if header == nil {
				var err error
				if header, err = api.fetchHeader(req.head); err != nil {
					log.Warn("Could not retrieve unknown head from peers", "hash", req.head, "err", err)
					continue
				}
				api.remoteBlocks.put(header.Hash(), header)
			}
			api.syncFetchedHead(header, req)
		}
	}()
}

// syncFetchedHead syncs to a head fetched in the background, unless a forkchoice update has
// been handled without a fetch since it was requested (applied, ignored or rejected): the
// consensus client has moved on, maybe to another branch, and syncing to the old head would
// restart the sync onto it (or replay an older finalized hash). Later updates that only
// requested heads still being fetched don't count: the fetched head is usually progress
// towards those (on another branch it's wasted work, as with a synchronous fetch), and
// dropping it would stall the sync whenever fetches are slower than the heads change. The
// check and the sync happen under the forkchoice lock, like a sync that an update starts
// itself.
func (api *ConsensusAPI) syncFetchedHead(header *types.Header, req *headFetch) {
	api.forkchoiceLock.Lock()
	defer api.forkchoiceLock.Unlock()

	if req.epoch != api.fetchEpoch {
		log.Debug("Dropping fetched forkchoice head, superseded", "hash", header.Hash())
		return
	}
	if err := api.beaconSync(header, req.finalized); err != nil {
		log.Warn("Failed to sync to the forkchoice head", "hash", header.Hash(), "err", err)
	}
}

// beaconSync starts syncing to a forkchoice head whose header is known.
func (api *ConsensusAPI) beaconSync(header *types.Header, finalizedHash common.Hash) error {
	// If the finalized hash is known, we can direct the downloader to move
	// potentially more data to the freezer from the get go.
	finalized := api.remoteBlocks.get(finalizedHash)
	if finalized == nil {
		finalized = api.eth.BlockChain().GetHeaderByHash(finalizedHash)
	}
	context := []interface{}{"number", header.Number, "hash", header.Hash()}
	if finalizedHash != (common.Hash{}) {
		if finalized == nil {
			context = append(context, []interface{}{"finalized", "unknown"}...)
		} else {
			context = append(context, []interface{}{"finalized", finalized.Number}...)
		}
	}
	log.Info("Forkchoice requested sync to new head", context...)
	return api.startBeaconSync(header, finalized)
}

// ForkchoiceUpdatedV1 has several responsibilities:
//
// We try to set our blockchain to the headBlock.
//
// If the total difficulty was not reached: we return INVALID.
//
// If the finalizedBlockHash is set: we check if we have the finalizedBlockHash in our db,
// if not we start a sync.
//
// If there are payloadAttributes: we try to assemble a block with the payloadAttributes
// and return its payloadID.
func (api *ConsensusAPI) ForkchoiceUpdatedV1(ctx context.Context, update engine.ForkchoiceStateV1, payloadAttributes *engine.PayloadAttributes) (engine.ForkChoiceResponse, error) {
	if payloadAttributes != nil {
		switch {
		case payloadAttributes.Withdrawals != nil || payloadAttributes.BeaconRoot != nil:
			return engine.STATUS_INVALID, paramsErr("withdrawals and beacon root not supported in V1")
		case !api.checkFork(payloadAttributes.Timestamp, forks.Paris, forks.Shanghai):
			return engine.STATUS_INVALID, paramsErr("fcuV1 called post-shanghai")
		}
	}
	return api.forkchoiceUpdated(ctx, update, payloadAttributes, nil, engine.PayloadV1, false)
}

// ForkchoiceUpdatedV2 is equivalent to V1 with the addition of withdrawals in the payload
// attributes. It supports both PayloadAttributesV1 and PayloadAttributesV2.
func (api *ConsensusAPI) ForkchoiceUpdatedV2(ctx context.Context, update engine.ForkchoiceStateV1, params *engine.PayloadAttributes) (engine.ForkChoiceResponse, error) {
	return api.forkchoiceUpdated(ctx, update, params, api.verifyAttributesV2, engine.PayloadV2, false)
}

// ForkchoiceUpdatedV3 is equivalent to V2 with the addition of parent beacon block root
// in the payload attributes. It supports only PayloadAttributesV3.
func (api *ConsensusAPI) ForkchoiceUpdatedV3(ctx context.Context, update engine.ForkchoiceStateV1, params *engine.PayloadAttributes) (engine.ForkChoiceResponse, error) {
	return api.forkchoiceUpdated(ctx, update, params, api.verifyAttributesV3, engine.PayloadV3, false)
}

// ForkchoiceUpdatedV4 is equivalent to V3 with the addition of slot number
// in the payload attributes. It supports only PayloadAttributesV4.
func (api *ConsensusAPI) ForkchoiceUpdatedV4(ctx context.Context, update engine.ForkchoiceStateV1, params *engine.PayloadAttributes, custodyColumns *types.CustodyBitmap) (engine.ForkChoiceResponse, error) {
	if custodyColumns != nil {
		api.eth.BlobFetcher().UpdateCustody(*custodyColumns)
	}
	return api.forkchoiceUpdated(ctx, update, params, api.verifyAttributesV4, engine.PayloadV4, false)
}

// verifyAttributesV2 checks the payload attributes given to forkchoiceUpdatedV2.
func (api *ConsensusAPI) verifyAttributesV2(params *engine.PayloadAttributes) error {
	if err := checkWithdrawals(params.Withdrawals); err != nil {
		return err
	}
	switch {
	case params.BeaconRoot != nil:
		return attributesErr("unexpected beacon root")
	case api.checkFork(params.Timestamp, forks.Paris) && params.Withdrawals != nil:
		return attributesErr("withdrawals before shanghai")
	case api.checkFork(params.Timestamp, forks.Shanghai) && params.Withdrawals == nil:
		return attributesErr("missing withdrawals")
	case !api.checkFork(params.Timestamp, forks.Paris, forks.Shanghai):
		return unsupportedForkErr("fcuV2 must only be called with paris or shanghai payloads")
	}
	return nil
}

// verifyAttributesV3 checks the payload attributes given to forkchoiceUpdatedV3.
func (api *ConsensusAPI) verifyAttributesV3(params *engine.PayloadAttributes) error {
	if err := checkWithdrawals(params.Withdrawals); err != nil {
		return err
	}
	switch {
	case params.Withdrawals == nil:
		return attributesErr("missing withdrawals")
	case params.BeaconRoot == nil:
		return attributesErr("missing beacon root")
	case !api.checkFork(params.Timestamp, forks.Cancun, forks.Prague, forks.Osaka, forks.BPO1, forks.BPO2):
		return unsupportedForkErr("fcuV3 must only be called for cancun/prague/osaka payloads")
	}
	return nil
}

// verifyAttributesV4 checks the payload attributes given to forkchoiceUpdatedV4.
func (api *ConsensusAPI) verifyAttributesV4(params *engine.PayloadAttributes) error {
	if err := checkWithdrawals(params.Withdrawals); err != nil {
		return err
	}
	switch {
	case params.Withdrawals == nil:
		return attributesErr("missing withdrawals")
	case params.BeaconRoot == nil:
		return attributesErr("missing beacon root")
	case params.SlotNumber == nil:
		return attributesErr("missing slot number")
	case params.TargetGasLimit == nil:
		return attributesErr("missing target gas limit")
	case !api.checkFork(params.Timestamp, forks.Amsterdam, forks.BPO3, forks.BPO4, forks.BPO5, forks.Bogota):
		return unsupportedForkErr("fcuV4 must only be called for amsterdam payloads")
	}
	return nil
}

// checkWithdrawals rejects null entries in the withdrawals list. The engine API
// schema only allows withdrawal objects, but JSON decoding accepts null entries
// as nil pointers, which payload building would dereference.
func checkWithdrawals(withdrawals []*types.Withdrawal) error {
	for i, w := range withdrawals {
		if w == nil {
			return attributesErr(fmt.Sprintf("withdrawal %d is null", i))
		}
	}
	return nil
}

// forkchoiceUpdated applies the forkchoice state, then checks the payload
// attributes with verify (if set) and starts building a payload.
func (api *ConsensusAPI) forkchoiceUpdated(ctx context.Context, update engine.ForkchoiceStateV1, payloadAttributes *engine.PayloadAttributes, verify func(*engine.PayloadAttributes) error, payloadVersion engine.PayloadVersion, payloadWitness bool) (result engine.ForkChoiceResponse, err error) {
	ctx, _, spanEnd := telemetry.StartSpan(ctx, "engine.forkchoiceUpdated")
	defer spanEnd(&err)

	api.forkchoiceLock.Lock()
	defer api.forkchoiceLock.Unlock()

	log.Trace("Engine API request received", "method", "ForkchoiceUpdated", "head", update.HeadBlockHash, "finalized", update.FinalizedBlockHash, "safe", update.SafeBlockHash)

	// An update that doesn't fetch its head from the network is applied, ignored or
	// rejected right here, which makes the heads fetched for earlier updates stale.
	fetching := false
	defer func() {
		if !fetching {
			api.fetchEpoch++
		}
	}()
	if update.HeadBlockHash == (common.Hash{}) {
		log.Warn("Forkchoice requested update to zero hash")
		return engine.STATUS_INVALID, nil // TODO(karalabe): Why does someone send us this?
	}
	// Stash away the last update to warn the user if the beacon client goes offline
	api.lastForkchoiceUpdate.Store(time.Now().Unix())

	// Check whether we have the block yet in our database or not. If not, we'll
	// need to either trigger a sync, or to reject this forkchoice update for a
	// reason.
	chain := api.eth.BlockChain()
	block := chain.GetBlockByHash(update.HeadBlockHash)
	if block == nil {
		// If this block was previously invalidated, keep rejecting it here too
		if res := api.checkInvalidAncestor(update.HeadBlockHash, update.HeadBlockHash); res != nil {
			return engine.ForkChoiceResponse{PayloadStatus: *res, PayloadID: nil}, nil
		}
		header := api.remoteBlocks.get(update.HeadBlockHash)
		if header == nil {
			// The head hash is unknown locally: resolve it from the `eth` network in the
			// background (peers are asked one after another, which can take longer than
			// the consensus client waits for this call), then sync to it.
			log.Debug("Fetching the unknown forkchoice head from network", "hash", update.HeadBlockHash)
			fetching = true
			api.startHeaderFetch(&headFetch{head: update.HeadBlockHash, finalized: update.FinalizedBlockHash, epoch: api.fetchEpoch})
			return engine.STATUS_SYNCING, nil
		}
		// Header advertised via a past newPayload request. Start syncing to it.
		if err := api.beaconSync(header, update.FinalizedBlockHash); err != nil {
			return engine.STATUS_SYNCING, err
		}
		return engine.STATUS_SYNCING, nil
	}
	// Block is known locally, just sanity check that the beacon client does not
	// attempt to push us back to before the merge.
	if block.Difficulty().BitLen() > 0 && block.NumberU64() > 0 {
		ph := api.eth.BlockChain().GetHeader(block.ParentHash(), block.NumberU64()-1)
		if ph == nil {
			return engine.STATUS_INVALID, errors.New("parent unavailable for difficulty check")
		}
		if ph.Difficulty.Sign() == 0 && block.Difficulty().Sign() > 0 {
			log.Error("Parent block is already post-ttd", "number", block.NumberU64(), "hash", update.HeadBlockHash, "diff", block.Difficulty(), "age", common.PrettyAge(time.Unix(int64(block.Time()), 0)))
			return engine.ForkChoiceResponse{PayloadStatus: engine.INVALID_TERMINAL_BLOCK, PayloadID: nil}, nil
		}
	}
	valid := func(id *engine.PayloadID) engine.ForkChoiceResponse {
		return engine.ForkChoiceResponse{
			PayloadStatus: engine.PayloadStatusV1{
				Status:          engine.VALID,
				LatestValidHash: &update.HeadBlockHash,
			},
			PayloadID: id,
		}
	}
	var (
		// canonical whether the specified head block is already canonical
		canonical = chain.GetCanonicalHash(block.NumberU64()) == update.HeadBlockHash

		// moveHead whether the chain head move is required:
		// - new head is on a side chain
		// - new head is canonical, but is different with current head
		moveHead = !canonical || chain.CurrentBlock().Hash() != update.HeadBlockHash
	)
	// The specified head block is already canonicalized and it's different
	// with the current chain head (above or below), check if the movement
	// is allowed.
	if canonical && moveHead {
		if finalized := chain.CurrentFinalBlock(); finalized != nil && block.NumberU64() < finalized.Number.Uint64() {
			log.Info("Skipping beacon update to finalized ancestor", "number", block.NumberU64(), "hash", update.HeadBlockHash)
			return valid(nil), nil
		}
		// A canonical block above the current head (the index outlived a head
		// rewind, e.g. after an unclean shutdown) is a forward move, not a reorg.
		if current := chain.CurrentBlock().Number.Uint64(); block.NumberU64() < current {
			depth := current - block.NumberU64()
			if api.maxReorgDepth > 0 && depth > api.maxReorgDepth {
				log.Warn("Refusing too deep reorg", "depth", depth, "head", update.HeadBlockHash)
				return engine.STATUS_INVALID, engine.TooDeepReorg.With(fmt.Errorf("reorg depth %d exceeds limit %d", depth, api.maxReorgDepth))
			}
		}
		if !api.eth.Synced() {
			log.Info("Ignoring beacon update to old head while syncing", "number", block.NumberU64(), "hash", update.HeadBlockHash)
			return valid(nil), nil
		}
	}
	// Check finalized and safe against the requested head before applying the update.
	finalBlock, err := checkForkchoiceBlock(chain, block, update.FinalizedBlockHash, "final")
	if err != nil {
		return engine.STATUS_INVALID, err
	}
	safeBlock, err := checkForkchoiceBlock(chain, block, update.SafeBlockHash, "safe")
	if err != nil {
		return engine.STATUS_INVALID, err
	}
	if moveHead {
		if latestValid, err := chain.SetCanonical(block); err != nil {
			log.Error("Error setting canonical", "number", block.NumberU64(), "hash", update.HeadBlockHash, "error", err)
			return engine.ForkChoiceResponse{PayloadStatus: engine.PayloadStatusV1{Status: engine.INVALID, LatestValidHash: &latestValid}}, err
		}
	}
	api.eth.SetSynced()

	if finalBlock != nil {
		chain.SetFinalized(finalBlock.Header())
	}
	if safeBlock != nil {
		chain.SetSafe(safeBlock.Header())
	}
	// If payload generation was requested, create a new block to be potentially
	// sealed by the beacon client. The payload will be requested later, and we
	// will replace it arbitrarily many times in between.
	if payloadAttributes != nil {
		// The spec checks attributes only after the forkchoice state is
		// applied, so a rejected request still moves the head.
		if verify != nil {
			if err := verify(payloadAttributes); err != nil {
				return valid(nil), err
			}
		}
		args := &miner.BuildPayloadArgs{
			Parent:         update.HeadBlockHash,
			Timestamp:      payloadAttributes.Timestamp,
			FeeRecipient:   payloadAttributes.SuggestedFeeRecipient,
			Random:         payloadAttributes.Random,
			Withdrawals:    payloadAttributes.Withdrawals,
			BeaconRoot:     payloadAttributes.BeaconRoot,
			SlotNum:        payloadAttributes.SlotNumber,
			TargetGasLimit: payloadAttributes.TargetGasLimit,
			Version:        payloadVersion,
		}
		id := args.Id()
		// If we already are busy generating this work, then we do not need
		// to start a second process.
		if api.localBlocks.has(id) {
			return valid(&id), nil
		}
		payload, err := api.eth.Miner().BuildPayload(ctx, args, payloadWitness)
		if err != nil {
			log.Error("Failed to build payload", "err", err)
			return valid(nil), engine.InvalidPayloadAttributes.With(err)
		}
		api.localBlocks.put(id, payload)
		return valid(&id), nil
	}
	return valid(nil), nil
}

// checkForkchoiceBlock resolves an optional forkchoice block on the head chain.
func checkForkchoiceBlock(chain *core.BlockChain, head *types.Block, hash common.Hash, name string) (*types.Block, error) {
	if hash == (common.Hash{}) {
		return nil, nil
	}
	block := chain.GetBlockByHash(hash)
	if block == nil {
		log.Warn("Forkchoice block not available in database", "type", name, "hash", hash)
		return nil, engine.InvalidForkChoiceState.With(fmt.Errorf("%s block not available in database", name))
	}
	if !blockOnChain(chain, head, block) {
		log.Warn("Forkchoice block not on head chain", "type", name, "number", block.NumberU64(), "hash", hash)
		return nil, engine.InvalidForkChoiceState.With(fmt.Errorf("%s block not in canonical chain", name))
	}
	return block, nil
}

// blockOnChain reports whether block belongs to the chain ending at head.
func blockOnChain(chain *core.BlockChain, head, block *types.Block) bool {
	headNumber, number := head.NumberU64(), block.NumberU64()
	if number >= headNumber {
		return number == headNumber && block.Hash() == head.Hash()
	}
	// Start from the known parent link and walk only until the canonical index
	// can answer the lookup, or until we reach the requested height.
	parentNumber := headNumber - 1
	distance := parentNumber - number
	maxNonCanonical := distance
	hash, _ := chain.GetAncestor(head.ParentHash(), parentNumber, distance, &maxNonCanonical)
	return hash == block.Hash()
}

// ExchangeTransitionConfigurationV1 checks the given configuration against
// the configuration of the node.
func (api *ConsensusAPI) ExchangeTransitionConfigurationV1(config engine.TransitionConfigurationV1) (*engine.TransitionConfigurationV1, error) {
	log.Trace("Engine API request received", "method", "ExchangeTransitionConfiguration", "ttd", config.TerminalTotalDifficulty)
	if config.TerminalTotalDifficulty == nil {
		return nil, errors.New("invalid terminal total difficulty")
	}
	// Stash away the last update to warn the user if the beacon client goes offline
	api.lastTransitionUpdate.Store(time.Now().Unix())

	ttd := api.config().TerminalTotalDifficulty
	if ttd == nil || ttd.Cmp(config.TerminalTotalDifficulty.ToInt()) != 0 {
		log.Warn("Invalid TTD configured", "geth", ttd, "beacon", config.TerminalTotalDifficulty)
		return nil, fmt.Errorf("invalid ttd: execution %v consensus %v", ttd, config.TerminalTotalDifficulty)
	}
	if config.TerminalBlockHash != (common.Hash{}) {
		if hash := api.eth.BlockChain().GetCanonicalHash(uint64(config.TerminalBlockNumber)); hash == config.TerminalBlockHash {
			return &engine.TransitionConfigurationV1{
				TerminalTotalDifficulty: (*hexutil.Big)(ttd),
				TerminalBlockHash:       config.TerminalBlockHash,
				TerminalBlockNumber:     config.TerminalBlockNumber,
			}, nil
		}
		return nil, errors.New("invalid terminal block hash")
	}
	return &engine.TransitionConfigurationV1{TerminalTotalDifficulty: (*hexutil.Big)(ttd)}, nil
}

// GetPayloadV1 returns a cached payload by id.
func (api *ConsensusAPI) GetPayloadV1(payloadID engine.PayloadID) (*engine.ExecutableData, error) {
	data, err := api.getPayload(
		payloadID,
		false,
		[]engine.PayloadVersion{engine.PayloadV1},
		nil,
	)
	if err != nil {
		return nil, err
	}
	return data.ExecutionPayload, nil
}

// GetPayloadV2 returns a cached payload by id.
func (api *ConsensusAPI) GetPayloadV2(payloadID engine.PayloadID) (*engine.ExecutionPayloadEnvelope, error) {
	return api.getPayload(
		payloadID,
		false,
		[]engine.PayloadVersion{engine.PayloadV1, engine.PayloadV2},
		[]forks.Fork{forks.Paris, forks.Shanghai},
	)
}

// GetPayloadV3 returns a cached payload by id. This endpoint should only
// be used for the Cancun fork.
func (api *ConsensusAPI) GetPayloadV3(payloadID engine.PayloadID) (*engine.ExecutionPayloadEnvelope, error) {
	return api.getPayload(
		payloadID,
		false,
		[]engine.PayloadVersion{engine.PayloadV3},
		[]forks.Fork{forks.Cancun},
	)
}

// GetPayloadV4 returns a cached payload by id. This endpoint should only
// be used for the Prague fork.
func (api *ConsensusAPI) GetPayloadV4(payloadID engine.PayloadID) (*engine.ExecutionPayloadEnvelope, error) {
	return api.getPayload(
		payloadID,
		false,
		[]engine.PayloadVersion{engine.PayloadV3},
		[]forks.Fork{forks.Prague},
	)
}

// GetPayloadV5 returns a cached payload by id. This endpoint should only
// be used after the Osaka fork.
//
// This method follows the same specification as engine_getPayloadV4 with
// changes of returning BlobsBundleV2 with BlobSidecar version 1.
func (api *ConsensusAPI) GetPayloadV5(payloadID engine.PayloadID) (*engine.ExecutionPayloadEnvelope, error) {
	return api.getPayload(
		payloadID,
		false,
		[]engine.PayloadVersion{engine.PayloadV3},
		[]forks.Fork{
			forks.Osaka,
			forks.BPO1,
			forks.BPO2,
		})
}

// GetPayloadV6 returns a cached payload by id. This endpoint should only
// be used after the Amsterdam fork.
func (api *ConsensusAPI) GetPayloadV6(payloadID engine.PayloadID) (*engine.ExecutionPayloadEnvelope, error) {
	return api.getPayload(
		payloadID,
		false,
		[]engine.PayloadVersion{engine.PayloadV4},
		[]forks.Fork{
			forks.Amsterdam,
			forks.BPO3,
			forks.BPO4,
			forks.BPO5,
			forks.Bogota,
		})
}

// getPayload will retrieve the specified payload and verify it conforms to the
// endpoint's allowed payload versions and forks.
//
// Note passing nil `forks`, `versions` disables the respective check.
func (api *ConsensusAPI) getPayload(payloadID engine.PayloadID, full bool, versions []engine.PayloadVersion, forks []forks.Fork) (*engine.ExecutionPayloadEnvelope, error) {
	log.Trace("Engine API request received", "method", "GetPayload", "id", payloadID)
	if versions != nil && !payloadID.Is(versions...) {
		return nil, engine.UnsupportedFork
	}
	data := api.localBlocks.get(payloadID, full)
	if data == nil {
		return nil, engine.UnknownPayload
	}
	if forks != nil && !api.checkFork(data.ExecutionPayload.Timestamp, forks...) {
		return nil, engine.UnsupportedFork
	}

	return data, nil
}

// GetBlobsV1 returns a blob from the transaction pool.
//
// Specification:
//
// Given an array of blob versioned hashes client software MUST respond with an
// array of BlobAndProofV1 objects with matching versioned hashes, respecting the
// order of versioned hashes in the input array.
//
// Client software MUST place responses in the order given in the request, using
// null for any missing blobs. For instance:
//
// if the request is [A_versioned_hash, B_versioned_hash, C_versioned_hash] and
// client software has data for blobs A and C, but doesn't have data for B, the
// response MUST be [A, null, C].
//
// Client software MUST support request sizes of at least 128 blob versioned hashes.
// The client MUST return -38004: Too large request error if the number of requested
// blobs is too large.
//
// Client software MAY return an array of all null entries if syncing or otherwise
// unable to serve blob pool data.
func (api *ConsensusAPI) GetBlobsV1(ctx context.Context, hashes []common.Hash) (result engine.BlobAndProofListV1, err error) {
	var (
		filled int
		attrs  = []telemetry.Attribute{
			telemetry.IntAttribute("blobs.requested", len(hashes)),
		}
	)
	ctx, span, spanEnd := telemetry.StartSpan(ctx, "engine.getBlobsV1", attrs...)
	defer func() {
		span.SetAttributes(telemetry.IntAttribute("blobs.filled", filled))
		spanEnd(&err)
	}()

	// Reject the request if Osaka has been activated.
	// follow https://github.com/ethereum/execution-apis/blob/main/src/engine/osaka.md#cancun-api
	head := api.eth.BlockChain().CurrentHeader()
	if !api.checkFork(head.Time, forks.Cancun, forks.Prague) {
		return nil, unsupportedForkErr("engine_getBlobsV1 is only available at Cancun/Prague fork")
	}
	if len(hashes) > 128 {
		return nil, engine.TooLargeRequest.With(fmt.Errorf("requested blob count too large: %v", len(hashes)))
	}
	blobs, _, proofs, err := api.eth.BlobCache().GetBlobs(ctx, hashes, types.BlobSidecarVersion0)
	if err != nil {
		return nil, engine.InvalidParams.With(err)
	}
	res := make(engine.BlobAndProofListV1, len(hashes))
	for i := 0; i < len(blobs); i++ {
		// Skip the non-existing blob
		if blobs[i] == nil {
			continue
		}
		res[i] = &engine.BlobAndProofV1{
			Blob:  blobs[i][:],
			Proof: proofs[i][0][:],
		}
		filled++
	}
	return res, nil
}

// GetBlobsV2 returns a blob from the transaction pool.
//
// Specification:
// Refer to the specification for engine_getBlobsV1 with changes of the following:
//
// Given an array of blob versioned hashes client software MUST respond with an
// array of BlobAndProofV2 objects with matching versioned hashes, respecting
// the order of versioned hashes in the input array.
//
// Client software MUST return null in case of any missing or older version blobs.
// For instance,
//
//   - if the request is [A_versioned_hash, B_versioned_hash, C_versioned_hash] and
//     client software has data for blobs A and C, but doesn't have data for B, the
//     response MUST be null.
//
//   - if the request is [A_versioned_hash_for_blob_with_blob_proof], the response
//     MUST be null as well.
//
// Client software MUST support request sizes of at least 128 blob versioned
// hashes. The client MUST return -38004: Too large request error if the number
// of requested blobs is too large.
//
// Client software MUST return null if syncing or otherwise unable to serve
// blob pool data.
func (api *ConsensusAPI) GetBlobsV2(ctx context.Context, hashes []common.Hash) (engine.BlobAndProofListV2, error) {
	head := api.eth.BlockChain().CurrentHeader()
	if api.config().LatestFork(head.Time) < forks.Osaka {
		return nil, nil
	}
	return api.getBlobs(ctx, hashes, true)
}

// GetBlobsV3 returns a set of blobs from the transaction pool. Same as
// GetBlobsV2, except will return partial responses in case there is a missing
// blob.
func (api *ConsensusAPI) GetBlobsV3(ctx context.Context, hashes []common.Hash) (engine.BlobAndProofListV2, error) {
	head := api.eth.BlockChain().CurrentHeader()
	if api.config().LatestFork(head.Time) < forks.Osaka {
		return nil, nil
	}
	return api.getBlobs(ctx, hashes, false)
}

// getBlobs returns all available blobs. In v2, partial responses are not allowed,
// while v3 supports partial responses.
func (api *ConsensusAPI) getBlobs(ctx context.Context, hashes []common.Hash, v2 bool) (result engine.BlobAndProofListV2, err error) {
	var (
		filled int
		attrs  = []telemetry.Attribute{
			telemetry.IntAttribute("blobs.requested", len(hashes)),
		}
	)
	ctx, span, spanEnd := telemetry.StartSpan(ctx, "engine.getBlobs", attrs...)
	defer func() {
		span.SetAttributes(telemetry.IntAttribute("blobs.filled", filled))
		spanEnd(&err)
	}()

	if len(hashes) > 128 {
		return nil, engine.TooLargeRequest.With(fmt.Errorf("requested blob count too large: %v", len(hashes)))
	}
	// The blob pool cannot be served while the node is syncing.
	if !api.eth.Synced() {
		return nil, nil
	}
	available := 0
	for _, ok := range api.eth.BlobCache().HasBlobs(ctx, hashes) {
		if ok {
			available++
		}
	}
	getBlobsRequestedCounter.Inc(int64(len(hashes)))
	getBlobsAvailableCounter.Inc(int64(available))

	// Short circuit if partial response is not allowed
	if v2 && available != len(hashes) {
		getBlobsRequestMiss.Inc(1)
		return nil, nil
	}
	// Retrieve blobs from the pool. This operation is expensive and may involve
	// heavy disk I/O.
	blobs, _, proofs, err := api.eth.BlobCache().GetBlobs(ctx, hashes, types.BlobSidecarVersion1)
	if err != nil {
		return nil, engine.InvalidParams.With(err)
	}
	// Validate the blobs from the pool and assemble the response
	res := make(engine.BlobAndProofListV2, len(hashes))
	for i := range blobs {
		// The blob has been evicted since the last AvailableBlobs call.
		// Return null if partial response is not allowed.
		if blobs[i] == nil {
			if !v2 {
				continue
			} else {
				getBlobsRequestMiss.Inc(1)
				return nil, nil
			}
		}
		var cellProofs []hexutil.Bytes
		for _, proof := range proofs[i] {
			cellProofs = append(cellProofs, proof[:])
		}
		res[i] = &engine.BlobAndProofV2{
			Blob:       blobs[i][:],
			CellProofs: cellProofs,
		}
		filled++
	}
	if filled == len(hashes) {
		getBlobsRequestCompleteHit.Inc(1)
	} else if filled > 0 {
		getBlobsRequestPartialHit.Inc(1)
	} else {
		getBlobsRequestMiss.Inc(1)
	}
	return res, nil
}

// GetBlobsV4 returns cell-level blob data from the transaction pool.
// V4 returns only the requested cells as specified by the indices_bitarray.
func (api *ConsensusAPI) GetBlobsV4(hashes []common.Hash, indicesBitarray types.CustodyBitmap) ([]*engine.BlobCellsAndProofsV1, error) {
	head := api.eth.BlockChain().CurrentHeader()
	// Sparse blobpool is not necessarily coupled with the Amsterdam fork and
	// can technically be supported after the Osaka fork
	// (where cell proofs are introduced).
	if api.config().LatestFork(head.Time) < forks.Osaka {
		return nil, nil
	}
	if len(hashes) > 128 {
		return nil, engine.TooLargeRequest.With(fmt.Errorf("requested blob count too large: %v", len(hashes)))
	}
	// The blob pool cannot be served while the node is syncing.
	if !api.eth.Synced() {
		return nil, nil
	}
	cells, proofs, err := api.eth.BlobCache().GetCells(hashes, indicesBitarray)
	if err != nil {
		return nil, engine.InvalidParams.With(err)
	}
	var (
		res      = make([]*engine.BlobCellsAndProofsV1, len(hashes))
		hitCount int
	)
	getBlobsRequestedCounter.Inc(int64(len(hashes)))
	for i := range hashes {
		if cells[i] == nil || proofs[i] == nil {
			continue
		}
		hitCount++
		blobCells := make([]*hexutil.Bytes, len(cells[i]))
		for j, cell := range cells[i] {
			if cell != nil {
				b := hexutil.Bytes(cell[:])
				blobCells[j] = &b
			}
		}
		blobProofs := make([]*hexutil.Bytes, len(proofs[i]))
		for j, proof := range proofs[i] {
			if proof != nil {
				b := hexutil.Bytes(proof[:])
				blobProofs[j] = &b
			}
		}
		res[i] = &engine.BlobCellsAndProofsV1{
			BlobCells: blobCells,
			Proofs:    blobProofs,
		}
	}
	getBlobsAvailableCounter.Inc(int64(hitCount))
	if hitCount == len(hashes) {
		getBlobsRequestCompleteHit.Inc(1)
	} else if hitCount > 0 {
		getBlobsRequestPartialHit.Inc(1)
	} else {
		getBlobsRequestMiss.Inc(1)
	}
	return res, nil
}

// HasBlobs reports availability for the requested blob-versioned-hashes.
func (api *ConsensusAPI) HasBlobs(hashes []common.Hash) []bool {
	return api.eth.BlobCache().HasBlobs(context.Background(), hashes)
}

// Helper for NewPayload* methods.
var invalidStatus = engine.PayloadStatusV1{Status: engine.INVALID}

// NewPayloadV1 creates an Eth1 block, inserts it in the chain, and returns the status of the chain.
func (api *ConsensusAPI) NewPayloadV1(ctx context.Context, params engine.ExecutableData) (engine.PayloadStatusV1, error) {
	if params.Withdrawals != nil {
		return invalidStatus, paramsErr("withdrawals not supported in V1")
	}
	return api.newPayload(ctx, params, nil, nil, nil, false)
}

// NewPayloadV2 creates an Eth1 block, inserts it in the chain, and returns the status of the chain.
func (api *ConsensusAPI) NewPayloadV2(ctx context.Context, params engine.ExecutableData) (engine.PayloadStatusV1, error) {
	var (
		cancun   = api.config().IsCancun(api.config().LondonBlock, params.Timestamp)
		shanghai = api.config().IsShanghai(api.config().LondonBlock, params.Timestamp)
	)
	switch {
	case cancun:
		return invalidStatus, paramsErr("can't use newPayloadV2 post-cancun")
	case shanghai && params.Withdrawals == nil:
		return invalidStatus, paramsErr("nil withdrawals post-shanghai")
	case !shanghai && params.Withdrawals != nil:
		return invalidStatus, paramsErr("non-nil withdrawals pre-shanghai")
	case params.ExcessBlobGas != nil:
		return invalidStatus, paramsErr("non-nil excessBlobGas pre-cancun")
	case params.BlobGasUsed != nil:
		return invalidStatus, paramsErr("non-nil blobGasUsed pre-cancun")
	}
	return api.newPayload(ctx, params, nil, nil, nil, false)
}

// NewPayloadV3 creates an Eth1 block, inserts it in the chain, and returns the status of the chain.
func (api *ConsensusAPI) NewPayloadV3(ctx context.Context, params engine.ExecutableData, versionedHashes []common.Hash, beaconRoot *common.Hash) (engine.PayloadStatusV1, error) {
	switch {
	case params.Withdrawals == nil:
		return invalidStatus, paramsErr("nil withdrawals post-shanghai")
	case params.ExcessBlobGas == nil:
		return invalidStatus, paramsErr("nil excessBlobGas post-cancun")
	case params.BlobGasUsed == nil:
		return invalidStatus, paramsErr("nil blobGasUsed post-cancun")
	case versionedHashes == nil:
		return invalidStatus, paramsErr("nil versionedHashes post-cancun")
	case beaconRoot == nil:
		return invalidStatus, paramsErr("nil beaconRoot post-cancun")
	case !api.checkFork(params.Timestamp, forks.Cancun):
		return invalidStatus, unsupportedForkErr("newPayloadV3 must only be called for cancun payloads")
	}
	return api.newPayload(ctx, params, versionedHashes, beaconRoot, nil, false)
}

// NewPayloadV4 creates an Eth1 block, inserts it in the chain, and returns the status of the chain.
func (api *ConsensusAPI) NewPayloadV4(ctx context.Context, params engine.ExecutableData, versionedHashes []common.Hash, beaconRoot *common.Hash, executionRequests []hexutil.Bytes) (engine.PayloadStatusV1, error) {
	switch {
	case params.Withdrawals == nil:
		return invalidStatus, paramsErr("nil withdrawals post-shanghai")
	case params.ExcessBlobGas == nil:
		return invalidStatus, paramsErr("nil excessBlobGas post-cancun")
	case params.BlobGasUsed == nil:
		return invalidStatus, paramsErr("nil blobGasUsed post-cancun")
	case versionedHashes == nil:
		return invalidStatus, paramsErr("nil versionedHashes post-cancun")
	case beaconRoot == nil:
		return invalidStatus, paramsErr("nil beaconRoot post-cancun")
	case executionRequests == nil:
		return invalidStatus, paramsErr("nil executionRequests post-prague")
	case params.SlotNumber != nil:
		return invalidStatus, paramsErr("slotNumber not supported pre-amsterdam")
	case params.BlockAccessList != nil:
		return invalidStatus, paramsErr("block access list not supported pre-amsterdam")
	case !api.checkFork(params.Timestamp, forks.Prague, forks.Osaka, forks.BPO1, forks.BPO2):
		return invalidStatus, unsupportedForkErr("newPayloadV4 must only be called for prague/osaka payloads")
	}
	requests := convertRequests(executionRequests)
	if err := validateRequests(requests); err != nil {
		return engine.PayloadStatusV1{Status: engine.INVALID}, engine.InvalidParams.With(err)
	}
	return api.newPayload(ctx, params, versionedHashes, beaconRoot, requests, false)
}

// NewPayloadV5 creates an Eth1 block, inserts it in the chain, and returns the status of the chain.
func (api *ConsensusAPI) NewPayloadV5(ctx context.Context, params engine.ExecutableData, versionedHashes []common.Hash, beaconRoot *common.Hash, executionRequests []hexutil.Bytes) (engine.PayloadStatusV1, error) {
	switch {
	case params.Withdrawals == nil:
		return invalidStatus, paramsErr("nil withdrawals post-shanghai")
	case params.ExcessBlobGas == nil:
		return invalidStatus, paramsErr("nil excessBlobGas post-cancun")
	case params.BlobGasUsed == nil:
		return invalidStatus, paramsErr("nil blobGasUsed post-cancun")
	case versionedHashes == nil:
		return invalidStatus, paramsErr("nil versionedHashes post-cancun")
	case beaconRoot == nil:
		return invalidStatus, paramsErr("nil beaconRoot post-cancun")
	case executionRequests == nil:
		return invalidStatus, paramsErr("nil executionRequests post-prague")
	case params.SlotNumber == nil:
		return invalidStatus, paramsErr("nil slotnumber post-amsterdam")
	case params.BlockAccessList == nil:
		// Post-Amsterdam the access list field is always present, an empty
		// block still carries the RLP encoding of an empty list. A field that
		// is present but does not decode (including the empty byte string) is
		// not a params error, the payload is rejected as INVALID further down.
		return invalidStatus, paramsErr("missing block access list post-amsterdam")
	case !api.checkFork(params.Timestamp, forks.Amsterdam, forks.BPO3, forks.BPO4, forks.BPO5, forks.Bogota):
		return invalidStatus, unsupportedForkErr("newPayloadV5 must only be called for amsterdam payloads")
	}
	requests := convertRequests(executionRequests)
	if err := validateRequests(requests); err != nil {
		return engine.PayloadStatusV1{Status: engine.INVALID}, engine.InvalidParams.With(err)
	}
	return api.newPayload(ctx, params, versionedHashes, beaconRoot, requests, false)
}

// payloadToBlock builds the block of a payload. The senders are recovered in the
// background while the block is hashed and checked, so execution finds them ready.
func (api *ConsensusAPI) payloadToBlock(params engine.ExecutableData, versionedHashes []common.Hash, beaconRoot *common.Hash, requests [][]byte) (*types.Block, error) {
	txs, err := engine.DecodeTransactions(params.Transactions)
	if err != nil {
		return nil, err
	}
	core.SenderCacher().Recover(types.MakeSigner(api.config(), new(big.Int).SetUint64(params.Number), params.Timestamp), txs)
	return engine.ExecutableDataToBlockWithTxs(params, txs, versionedHashes, beaconRoot, requests)
}

func (api *ConsensusAPI) newPayload(ctx context.Context, params engine.ExecutableData, versionedHashes []common.Hash, beaconRoot *common.Hash, requests [][]byte, witness bool) (result engine.PayloadStatusV1, err error) {
	// The locking here is, strictly, not required. Without these locks, this can happen:
	//
	// 1. NewPayload( execdata-N ) is invoked from the CL. It goes all the way down to
	//      api.eth.BlockChain().InsertBlockWithoutSetHead, where it is blocked on
	//      e.g database compaction.
	// 2. The call times out on the CL layer, which issues another NewPayload (execdata-N) call.
	//    Similarly, this also get stuck on the same place. Importantly, since the
	//    first call has not gone through, the early checks for "do we already have this block"
	//    will all return false.
	// 3. When the db compaction ends, then N calls inserting the same payload are processed
	//    sequentially.
	// Hence, we use a lock here, to be sure that the previous call has finished before we
	// check whether we already have the block locally.
	var attrs = []telemetry.Attribute{
		telemetry.Int64Attribute("block.number", int64(params.Number)),
		telemetry.StringAttribute("block.hash", params.BlockHash.Hex()),
		telemetry.IntAttribute("tx.count", len(params.Transactions)),
	}
	ctx, _, spanEnd := telemetry.StartSpan(ctx, "engine.newPayload", attrs...)
	defer spanEnd(&err)
	api.newPayloadLock.Lock()
	defer api.newPayloadLock.Unlock()

	// The slow block log reports the time from here to the start of the processing
	ctx = core.WithPrepareStart(ctx, time.Now())

	log.Trace("Engine API request received", "method", "NewPayload", "number", params.Number, "hash", params.BlockHash)
	block, err := api.payloadToBlock(params, versionedHashes, beaconRoot, requests)
	if err != nil {
		bgu := "nil"
		if params.BlobGasUsed != nil {
			bgu = strconv.Itoa(int(*params.BlobGasUsed))
		}
		ebg := "nil"
		if params.ExcessBlobGas != nil {
			ebg = strconv.Itoa(int(*params.ExcessBlobGas))
		}
		slotNum := "nil"
		if params.SlotNumber != nil {
			slotNum = strconv.Itoa(int(*params.SlotNumber))
		}
		log.Warn("Invalid NewPayload params",
			"params.Number", params.Number,
			"params.ParentHash", params.ParentHash,
			"params.BlockHash", params.BlockHash,
			"params.StateRoot", params.StateRoot,
			"params.FeeRecipient", params.FeeRecipient,
			"params.LogsBloom", common.PrettyBytes(params.LogsBloom),
			"params.Random", params.Random,
			"params.GasLimit", params.GasLimit,
			"params.GasUsed", params.GasUsed,
			"params.Timestamp", params.Timestamp,
			"params.ExtraData", common.PrettyBytes(params.ExtraData),
			"params.BaseFeePerGas", params.BaseFeePerGas,
			"params.BlobGasUsed", bgu,
			"params.ExcessBlobGas", ebg,
			"params.SlotNumber", slotNum,
			"len(params.Transactions)", len(params.Transactions),
			"len(params.Withdrawals)", len(params.Withdrawals),
			"beaconRoot", beaconRoot,
			"len(requests)", len(requests),
			"error", err)
		return api.invalid(err, nil), nil
	}
	// Stash away the last update to warn the user if the beacon client goes offline
	api.lastNewPayloadUpdate.Store(time.Now().Unix())

	// If we already have the block locally, ignore the entire execution and just
	// return a fake success.
	if block := api.eth.BlockChain().GetBlockByHash(params.BlockHash); block != nil {
		log.Warn("Ignoring already known beacon payload", "number", params.Number, "hash", params.BlockHash, "age", common.PrettyAge(time.Unix(int64(block.Time()), 0)))
		hash := block.Hash()
		return engine.PayloadStatusV1{Status: engine.VALID, LatestValidHash: &hash}, nil
	}
	// If this block was rejected previously, keep rejecting it
	if res := api.checkInvalidAncestor(block.Hash(), block.Hash()); res != nil {
		return *res, nil
	}
	// If the parent is missing, we - in theory - could trigger a sync, but that
	// would also entail a reorg. That is problematic if multiple sibling blocks
	// are being fed to us, and even more so, if some semi-distant uncle shortens
	// our live chain. As such, payload execution will not permit reorgs and thus
	// will not trigger a sync cycle. That is fine though, if we get a fork choice
	// update after legit payload executions.
	parent := api.eth.BlockChain().GetBlock(block.ParentHash(), block.NumberU64()-1)
	if parent == nil {
		return api.delayPayloadImport(block), nil
	}
	if block.Time() <= parent.Time() {
		log.Warn("Invalid timestamp", "parent", parent.Time(), "block", block.Time())
		return api.invalid(errors.New("invalid timestamp"), parent.Header()), nil
	}
	// Another corner case: if the node is in snap sync mode, but the CL client
	// tries to make it import a block. That should be denied as pushing something
	// into the database directly will conflict with the assumptions of snap sync
	// that it has an empty db that it can fill itself.
	if api.eth.Downloader().ConfigSyncMode() == ethconfig.SnapSync {
		// If the client is started at genesis of a test network with snap sync
		// enabled, just try to import the block since there is nothing to sync.
		if block.NumberU64() != 1 {
			return api.delayPayloadImport(block), nil
		}
	}
	if !api.eth.BlockChain().HasBlockAndState(block.ParentHash(), block.NumberU64()-1) {
		api.remoteBlocks.put(block.Hash(), block.Header())
		log.Warn("State not available, ignoring new payload")
		return engine.PayloadStatusV1{Status: engine.ACCEPTED}, nil
	}
	log.Trace("Inserting block without sethead", "hash", block.Hash(), "number", block.Number())
	start := time.Now()
	proofs, err := api.eth.BlockChain().InsertBlockWithoutSetHead(ctx, block, witness)
	processingTime := time.Since(start)
	if err != nil {
		log.Warn("NewPayload: inserting block failed", "error", err)

		// If this block was also built locally, its local build succeeded while
		// re-import now fails.
		localBlock, localReceipts, revertedTxs, revertedIdx := api.localBlocks.getWithDetails(block.Root())
		if localBlock != nil {
			log.Warn("NewPayload: locally-built block failed to import", "number", localBlock.NumberU64(), "hash", localBlock.Hash(), "root", localBlock.Root())

			reverted := make([]*rawdb.RevertedTx, len(revertedTxs))
			for i, tx := range revertedTxs {
				reverted[i] = &rawdb.RevertedTx{
					Index: revertedIdx[i],
					Tx:    tx,
				}
			}
			receipts := make([]*types.ReceiptForStorage, len(localReceipts))
			for i, r := range localReceipts {
				receipts[i] = (*types.ReceiptForStorage)(r)
			}
			rawdb.WriteBadBlockWithDetails(api.eth.ChainDb(), localBlock, &rawdb.ExecutionDetail{
				AccessList: localBlock.AccessList(),
				Receipts:   receipts,
				Reason:     err.Error(),
				Reverted:   reverted,
			})
		}
		api.invalidLock.Lock()
		api.invalidBlocksHits[block.Hash()] = 1
		api.invalidTipsets[block.Hash()] = block.Header()
		api.invalidLock.Unlock()

		return api.invalid(err, parent.Header()), nil
	}
	hash := block.Hash()

	// Emit NewPayloadEvent for ethstats reporting
	api.eth.BlockChain().SendNewPayloadEvent(core.NewPayloadEvent{
		Hash:           hash,
		Number:         block.NumberU64(),
		ProcessingTime: processingTime,
	})

	// If witness collection was requested, inject that into the result too
	var ow *hexutil.Bytes
	if proofs != nil {
		ow = new(hexutil.Bytes)
		*ow, _ = rlp.EncodeToBytes(proofs)
	}
	return engine.PayloadStatusV1{Status: engine.VALID, Witness: ow, LatestValidHash: &hash}, nil
}

// delayPayloadImport stashes the given block away for import at a later time,
// either via a forkchoice update or a sync extension. This method is meant to
// be called by the newpayload command when the block seems to be ok, but some
// prerequisite prevents it from being processed (e.g. no parent, or snap sync).
func (api *ConsensusAPI) delayPayloadImport(block *types.Block) engine.PayloadStatusV1 {
	// Sanity check that this block's parent is not on a previously invalidated
	// chain. If it is, mark the block as invalid too.
	if res := api.checkInvalidAncestor(block.ParentHash(), block.Hash()); res != nil {
		return *res
	}
	// Stash the block away for a potential forced forkchoice update to it
	// at a later time.
	api.remoteBlocks.put(block.Hash(), block.Header())

	// Although we don't want to trigger a sync, if there is one already in
	// progress, try to extend it with the current payload request to relieve
	// some strain from the forkchoice update.
	err := api.eth.Downloader().BeaconExtend(block.Header())
	if err == nil {
		log.Debug("Payload accepted for sync extension", "number", block.NumberU64(), "hash", block.Hash())
		return engine.PayloadStatusV1{Status: engine.SYNCING}
	}
	// Either no beacon sync was started yet, or it rejected the delivered
	// payload as non-integrate on top of the existing sync. We'll just
	// have to rely on the beacon client to forcefully update the head with
	// a forkchoice update request.
	if api.eth.Downloader().ConfigSyncMode() == ethconfig.FullSync {
		// In full sync mode, failure to import a well-formed block can only mean
		// that the parent state is missing and the syncer rejected extending the
		// current cycle with the new payload.
		log.Warn("Ignoring payload with missing parent", "number", block.NumberU64(), "hash", block.Hash(), "parent", block.ParentHash(), "reason", err)
	} else {
		// In non-full sync mode (i.e. snap sync) all payloads are rejected until
		// snap sync terminates as snap sync relies on direct database injections
		// and cannot afford concurrent out-if-band modifications via imports.
		log.Warn("Ignoring payload while snap syncing", "number", block.NumberU64(), "hash", block.Hash(), "reason", err)
	}
	return engine.PayloadStatusV1{Status: engine.SYNCING}
}

// setInvalidAncestor is a callback for the downloader to notify us if a bad block
// is encountered during the async sync.
func (api *ConsensusAPI) setInvalidAncestor(invalid *types.Header, origin *types.Header) {
	api.invalidLock.Lock()
	defer api.invalidLock.Unlock()

	api.invalidTipsets[origin.Hash()] = invalid
	api.invalidBlocksHits[invalid.Hash()]++
}

// checkInvalidAncestor checks whether the specified chain end links to a known
// bad ancestor. If yes, it constructs the payload failure response to return.
func (api *ConsensusAPI) checkInvalidAncestor(check common.Hash, head common.Hash) *engine.PayloadStatusV1 {
	api.invalidLock.Lock()
	defer api.invalidLock.Unlock()

	// If the hash to check is unknown, return valid
	invalid, ok := api.invalidTipsets[check]
	if !ok {
		return nil
	}
	// If the bad hash was hit too many times, evict it and try to reprocess in
	// the hopes that we have a data race that we can exit out of.
	badHash := invalid.Hash()

	api.invalidBlocksHits[badHash]++
	if api.invalidBlocksHits[badHash] >= invalidBlockHitEviction {
		log.Error("Too many bad block import attempt, trying", "number", invalid.Number, "hash", badHash)
		delete(api.invalidBlocksHits, badHash)

		for descendant, badHeader := range api.invalidTipsets {
			if badHeader.Hash() == badHash {
				delete(api.invalidTipsets, descendant)
			}
		}
		return nil
	}
	// Not too many failures yet, mark the head of the invalid chain as invalid
	if check != head {
		log.Warn("Marked new chain head as invalid", "hash", head, "badnumber", invalid.Number, "badhash", badHash)
		for len(api.invalidTipsets) >= invalidTipsetsCap {
			for key := range api.invalidTipsets {
				delete(api.invalidTipsets, key)
				break
			}
		}
		api.invalidTipsets[head] = invalid
	}
	// If the last valid hash is the terminal pow block, return 0x0 for latest valid hash
	lastValid := &invalid.ParentHash
	if header := api.eth.BlockChain().GetHeader(invalid.ParentHash, invalid.Number.Uint64()-1); header != nil && header.Difficulty.Sign() != 0 {
		lastValid = &common.Hash{}
	}
	failure := "links to previously rejected block"
	return &engine.PayloadStatusV1{
		Status:          engine.INVALID,
		LatestValidHash: lastValid,
		ValidationError: &failure,
	}
}

// invalid returns a response "INVALID" with the latest valid hash supplied by latest.
func (api *ConsensusAPI) invalid(err error, latestValid *types.Header) engine.PayloadStatusV1 {
	var currentHash *common.Hash
	if latestValid != nil {
		if latestValid.Difficulty.BitLen() != 0 {
			// Set latest valid hash to 0x0 if parent is PoW block
			currentHash = &common.Hash{}
		} else {
			// Otherwise set latest valid hash to parent hash
			h := latestValid.Hash()
			currentHash = &h
		}
	}
	errorMsg := err.Error()
	return engine.PayloadStatusV1{Status: engine.INVALID, LatestValidHash: currentHash, ValidationError: &errorMsg}
}

// heartbeat loops indefinitely, and checks if there have been beacon client updates
// received in the last while. If not - or if they but strange ones - it warns the
// user that something might be off with their consensus node.
func (api *ConsensusAPI) heartbeat() {
	// Sleep a bit on startup since there's obviously no beacon client yet
	// attached, so no need to print scary warnings to the user.
	time.Sleep(beaconUpdateStartupTimeout)

	// If the network is not yet merged/merging, don't bother continuing.
	if api.config().TerminalTotalDifficulty == nil {
		return
	}

	var offlineLogged time.Time

	for {
		// Sleep a bit and retrieve the last known consensus updates
		time.Sleep(5 * time.Second)

		lastTransitionUpdate := time.Unix(api.lastTransitionUpdate.Load(), 0)
		lastForkchoiceUpdate := time.Unix(api.lastForkchoiceUpdate.Load(), 0)
		lastNewPayloadUpdate := time.Unix(api.lastNewPayloadUpdate.Load(), 0)

		// If there have been no updates for the past while, warn the user
		// that the beacon client is probably offline
		if time.Since(lastForkchoiceUpdate) <= beaconUpdateConsensusTimeout || time.Since(lastNewPayloadUpdate) <= beaconUpdateConsensusTimeout {
			offlineLogged = time.Time{}
			continue
		}
		if time.Since(offlineLogged) > beaconUpdateWarnFrequency {
			if lastForkchoiceUpdate.IsZero() && lastNewPayloadUpdate.IsZero() {
				if lastTransitionUpdate.IsZero() {
					log.Warn("Post-merge network, but no beacon client seen. Please launch one to follow the chain!")
				} else {
					log.Warn("Beacon client online, but never received consensus updates. Please ensure your beacon client is operational to follow the chain!")
				}
			} else {
				log.Warn("Beacon client online, but no consensus updates received in a while. Please fix your beacon client to follow the chain!")
			}
			offlineLogged = time.Now()
		}
		continue
	}
}

// config retrieves the chain's fork configuration.
func (api *ConsensusAPI) config() *params.ChainConfig {
	return api.eth.BlockChain().Config()
}

// checkFork returns true if the latest fork at the given timestamp
// is one of the forks provided.
func (api *ConsensusAPI) checkFork(timestamp uint64, forks ...forks.Fork) bool {
	latest := api.config().LatestFork(timestamp)
	for _, fork := range forks {
		if latest == fork {
			return true
		}
	}
	return false
}

// ExchangeCapabilities returns the current methods provided by this node.
func (api *ConsensusAPI) ExchangeCapabilities(caps []string) []string {
	valueT := reflect.TypeOf(api)

	// If the CL supports getBlobsV4, we call EnableCell() on the
	// blob cache to skip the blob recovery process. This is a
	// one-directional toggle, which assumes that once the CL
	// supports getBlobsV4, it will not fall back to getBlobsV3
	// again.
	cellmode := slices.Contains(caps, "engine_getBlobsV4")
	api.eth.BlobCache().SetCellMode(cellmode)

	ourCaps := make([]string, 0, valueT.NumMethod())
	for i := 0; i < valueT.NumMethod(); i++ {
		name := []rune(valueT.Method(i).Name)
		if string(name) == "ExchangeCapabilities" {
			continue
		}
		ourCaps = append(ourCaps, "engine_"+string(unicode.ToLower(name[0]))+string(name[1:]))
	}
	return ourCaps
}

// GetClientVersionV1 exchanges client version data of this node.
func (api *ConsensusAPI) GetClientVersionV1(info engine.ClientVersionV1) []engine.ClientVersionV1 {
	log.Trace("Engine API request received", "method", "GetClientVersionV1", "info", info.String())
	commit := make([]byte, 4)
	if vcs, ok := version.VCS(); ok {
		commit = common.FromHex(vcs.Commit)[0:4]
	}
	return []engine.ClientVersionV1{
		{
			Code:    engine.ClientCode,
			Name:    engine.ClientName,
			Version: version.WithMeta,
			Commit:  hexutil.Encode(commit),
		},
	}
}

// GetPayloadBodiesByHashV1 implements engine_getPayloadBodiesByHashV1 which allows for retrieval of a list
// of block bodies by the engine api.
func (api *ConsensusAPI) GetPayloadBodiesByHashV1(hashes []common.Hash) []*engine.ExecutionPayloadBody {
	bodies := make([]*engine.ExecutionPayloadBody, len(hashes))
	for i, hash := range hashes {
		block := api.eth.BlockChain().GetBlockByHash(hash)
		bodies[i] = getBody(block)
	}
	return bodies
}

// GetPayloadBodiesByHashV2 implements engine_getPayloadBodiesByHashV2 which allows for retrieval of a list
// of block bodies by the engine api.
func (api *ConsensusAPI) GetPayloadBodiesByHashV2(hashes []common.Hash) []*engine.ExecutionPayloadBodyV2 {
	bodies := make([]*engine.ExecutionPayloadBodyV2, len(hashes))
	for i, hash := range hashes {
		block := api.eth.BlockChain().GetBlockByHash(hash)
		bodies[i] = getBodyV2(block)
	}
	return bodies
}

// GetPayloadBodiesByRangeV1 implements engine_getPayloadBodiesByRangeV1 which allows for retrieval of a range
// of block bodies by the engine api.
func (api *ConsensusAPI) GetPayloadBodiesByRangeV1(start, count hexutil.Uint64) ([]*engine.ExecutionPayloadBody, error) {
	return getBodiesByRange(api, start, count, getBody)
}

// GetPayloadBodiesByRangeV2 implements engine_getPayloadBodiesByRangeV2 which allows for retrieval of a range
// of block bodies by the engine api.
func (api *ConsensusAPI) GetPayloadBodiesByRangeV2(start, count hexutil.Uint64) ([]*engine.ExecutionPayloadBodyV2, error) {
	return getBodiesByRange(api, start, count, getBodyV2)
}

func getBodiesByRange[T any](api *ConsensusAPI, start, count hexutil.Uint64, getBody func(*types.Block) *T) ([]*T, error) {
	if start == 0 || count == 0 {
		return nil, engine.InvalidParams.With(fmt.Errorf("invalid start or count, start: %v count: %v", start, count))
	}
	if count > 1024 {
		return nil, engine.TooLargeRequest.With(fmt.Errorf("requested count too large: %v", count))
	}
	// limit count up until current
	current := api.eth.BlockChain().CurrentBlock().Number.Uint64()
	last := uint64(start) + uint64(count) - 1
	if last > current {
		last = current
	}
	bodies := make([]*T, 0, uint64(count))
	for i := uint64(start); i <= last; i++ {
		block := api.eth.BlockChain().GetBlockByNumber(i)
		bodies = append(bodies, getBody(block))
	}
	return bodies, nil
}

func getBody(block *types.Block) *engine.ExecutionPayloadBody {
	if block == nil {
		return nil
	}

	var result engine.ExecutionPayloadBody

	result.TransactionData = make([]hexutil.Bytes, len(block.Transactions()))
	for j, tx := range block.Transactions() {
		result.TransactionData[j], _ = tx.MarshalBinary()
	}

	// Post-shanghai withdrawals MUST be set to empty slice instead of nil
	result.Withdrawals = block.Withdrawals()
	if block.Withdrawals() == nil && block.Header().WithdrawalsHash != nil {
		result.Withdrawals = []*types.Withdrawal{}
	}

	return &result
}

func getBodyV2(block *types.Block) *engine.ExecutionPayloadBodyV2 {
	body := getBody(block)
	if body == nil {
		return nil
	}
	var balData *hexutil.Bytes
	if bal := block.AccessList(); bal != nil {
		// Ignore the RLP encoding error just in case, interpreting
		// the BAL as unavailable.
		if enc, err := rlp.EncodeToBytes(bal); err == nil {
			balData = (*hexutil.Bytes)(&enc)
		}
	}
	return &engine.ExecutionPayloadBodyV2{
		ExecutionPayloadBody: *body,
		BlockAccessList:      balData,
	}
}

// convertRequests converts a hex requests slice to plain [][]byte.
func convertRequests(hex []hexutil.Bytes) [][]byte {
	if hex == nil {
		return nil
	}
	req := make([][]byte, len(hex))
	for i := range hex {
		req[i] = hex[i]
	}
	return req
}

// validateRequests checks that requests are ordered by their type and are not empty.
func validateRequests(requests [][]byte) error {
	for i, req := range requests {
		// No empty requests.
		if len(req) < 2 {
			return fmt.Errorf("empty request: %v", req)
		}
		// Check that requests are ordered by their type.
		// Each type must appear only once.
		if i > 0 && req[0] <= requests[i-1][0] {
			return fmt.Errorf("invalid request order: %v", req)
		}
	}
	return nil
}

// paramsErr is a helper function for creating an InvalidPayloadAttributes
// Engine API error.
func paramsErr(msg string) error {
	return engine.InvalidParams.With(errors.New(msg))
}

// attributesErr is a helper function for creating an InvalidPayloadAttributes
// Engine API error.
func attributesErr(msg string) error {
	return engine.InvalidPayloadAttributes.With(errors.New(msg))
}

// unsupportedForkErr is a helper function for creating an UnsupportedFork
// Engine API error.
func unsupportedForkErr(msg string) error {
	return engine.UnsupportedFork.With(errors.New(msg))
}
