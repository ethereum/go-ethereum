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

package framepool

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// ValidateTxBasics checks stateless consensus and public-mempool policy before
// any sender-state access. Prefix shape and budgets precede cryptography.
func (p *FramePool) ValidateTxBasics(tx *types.Transaction) error {
	head := p.head.Load()
	prefix, err := p.classify(tx, head)
	if err != nil {
		return err
	}
	return p.verifyProtocolClaims(tx, head, prefix)
}

func (p *FramePool) validatePolicy(tx *types.Transaction, head *types.Header) error {
	if head == nil {
		return ErrHeadChanged
	}
	return txpool.ValidateTransaction(tx, head, p.signer, &txpool.ValidationOptions{
		Config: p.chain.Config(), Accept: 1 << types.FrameTxType,
		MaxSize: txMaxSize, MinTip: p.gasTip.Load().ToBig(),
	})
}

func (p *FramePool) classify(tx *types.Transaction, head *types.Header) (Prefix, error) {
	if err := p.validatePolicy(tx, head); err != nil {
		return Prefix{}, err
	}
	sender := *tx.FrameSender() // Shared validation checked the type and sender.
	return ClassifyPrefix(tx.Frames(), sender)
}

// verifyProtocolClaims evaluates the proof frames whose verifier is a
// protocol verifier, which depend on no state, in frame order, stopping at
// the first claim that does not hold. Proof frames with contract verifiers
// are left to the prefix simulation, which takes the claims checked here as
// holding.
func (p *FramePool) verifyProtocolClaims(tx *types.Transaction, head *types.Header, prefix Prefix) error {
	if prefix.ProofFrames == 0 {
		return nil
	}
	rules := p.chain.Config().Rules(head.Number, head.Difficulty == nil || head.Difficulty.Sign() == 0, head.Time)
	// The same canonical signature hash core.TransactionToMessage installs;
	// types.Sender alone verifies nothing.
	return verifyProtocolClaims(tx.Frames()[:prefix.ProofFrames], *tx.FrameSender(), p.signer.Hash(tx), rules)
}

// verifyProtocolClaims evaluates the protocol verifiers among the given proof
// frames natively. A frame whose budget cannot cover its verifier fails its
// claim as it would in a block.
func verifyProtocolClaims(proofs []types.Frame, sender common.Address, sigHash common.Hash, rules params.Rules) error {
	for i := range proofs {
		frame := &proofs[i]
		verifier, ok := vm.LookupProtocolVerifier(rules, frame.ResolvedTarget(sender))
		if !ok {
			continue
		}
		if frame.GasLimits.Execution < params.WarmAccountAccessAmsterdam+verifier.Gas {
			return fmt.Errorf("%w: proof frame %d cannot cover its verifier", core.ErrFrameTxInvalidExecution, i)
		}
		key, msg, proof := frame.ResolveClaim(sigHash)
		input := make([]byte, 0, params.FrameTxClaimLength+len(proof))
		input = append(append(append(input, key[:]...), msg[:]...), proof...)
		if !verifier.Verify(input) {
			return fmt.Errorf("%w: proof frame %d claim does not hold", core.ErrFrameTxInvalidExecution, i)
		}
	}
	return nil
}

// Add validates and immediately integrates the batch. Protocol-verifier claims
// are checked once per admission; prefix simulations always run outside the
// pool lock.
func (p *FramePool) Add(txs []*types.Transaction, _ bool) []error {
	errs := make([]error, len(txs))
	for i, tx := range txs {
		errs[i] = p.add(tx, false)
		if errs[i] != nil {
			rejectedMeter.Mark(1)
		}
	}
	return errs
}

// add validates a frame transaction and, if it passes, inserts it into the
// pool, replacing the sender's pending transaction when the fees are bumped.
// Reset sets reorg when reinjecting transactions from displaced blocks: it
// already owns the generation, so the call skips the reset wait, and the
// acceptance is announced only to reorg-inclusive subscribers. Rejections
// after any prefix execution carry txpool.ErrValidationExecuted.
func (p *FramePool) add(tx *types.Transaction, reorg bool) error {
	validatedHead := p.head.Load()
	prefix, err := p.classify(tx, validatedHead)
	if err != nil {
		return err
	}
	entry := &frameTx{tx: tx, sender: *tx.FrameSender(), prefix: prefix, index: -1, simResult: new(simResult)}
	if prefix.ExpiryFrame >= 0 {
		entry.expiryDeadline = &entry.prefix.ExpiryDeadline
	}
	if err := p.precheck(entry); err != nil {
		return err
	}
	if err := p.verifyProtocolClaims(tx, validatedHead, prefix); err != nil {
		return err
	}
	if p.hasPendingAuth != nil && p.hasPendingAuth(entry.sender) {
		return txpool.ErrInflightTxLimitReached
	}
	var executed bool
	// The simulation runs without the pool lock, so a Reset can land meanwhile
	// and make its result stale. Retry against the new head once, then give up
	// with a retryable error rather than chase a moving head indefinitely.
	for range admitAttempts {
		// A Reset owns the generation until its fresh results are committed.
		// Wait without the pool lock before taking a reconciled head snapshot.
		p.lock.RLock()
		done := p.resetDone
		p.lock.RUnlock()
		if done != nil && !reorg {
			<-done
		}
		// Read-state checks populate StateDB caches, so take a write lock.
		p.lock.Lock()
		if p.closed {
			p.lock.Unlock()
			return ErrClosed
		}
		if p.resetDone != nil && !reorg {
			p.lock.Unlock()
			continue
		}
		if p.unreconciled {
			p.lock.Unlock()
			return rejected(errUnreconciled, executed)
		}
		head, generation := p.head.Load(), p.generation
		err = p.precheckState(entry)
		p.lock.Unlock()
		if err != nil {
			return rejected(err, executed)
		}
		// Fork rules and the block gas limit may have changed since the basics
		// check. Recheck only on a head change, without verifying claims.
		if head != validatedHead {
			err = p.validatePolicy(tx, head)
			if err == nil {
				validatedHead = head
			}
		}
		if err == nil {
			var result *simResult
			statedb, stateErr := p.chain.StateAt(head.Root, head.Number, head.Time)
			if stateErr != nil {
				err = stateErr
			} else {
				executed = true
				result, err = p.simulate(head, statedb, tx, prefix)
				entry.simResult = result
			}
		}
		p.lock.Lock()
		if generation != p.generation || (p.resetDone != nil && !reorg) {
			p.lock.Unlock()
			continue
		}
		if p.closed {
			p.lock.Unlock()
			return ErrClosed
		}
		if err == nil {
			err = p.commit(entry)
		}
		if err == nil {
			p.announce(tx, reorg)
		}
		p.lock.Unlock()
		return rejected(err, executed)
	}
	return rejected(ErrHeadChanged, executed)
}

// admitAttempts bounds how many times add simulates a transaction when a
// Reset invalidates the head it was simulated against.
const admitAttempts = 2

// errUnreconciled rejects admissions while the pool's read state is stale.
var errUnreconciled = fmt.Errorf("%w: head state unavailable", ErrHeadChanged)

// rejected marks a rejection reached after executing the validation prefix,
// keeping the cause matchable. Duplicates of accepted transactions, which only
// concurrent deliveries can reach after execution, stay unmarked.
func rejected(err error, executed bool) error {
	if err == nil || !executed || errors.Is(err, txpool.ErrAlreadyKnown) {
		return err
	}
	return fmt.Errorf("%w (%w)", err, txpool.ErrValidationExecuted)
}

// precheckState rejects, before any prefix execution, a transaction whose
// sender nonce or payer capacity already fails at the pool's read state. The
// payer is static: the target of the payment-approving prefix frame. commit
// rechecks the payer against the simulated approval. The caller holds the
// write lock.
func (p *FramePool) precheckState(entry *frameTx) error {
	nonce, next := p.state.GetNonce(entry.sender), entry.tx.Nonce()
	if next < nonce {
		return fmt.Errorf("%w: address %v, tx: %d state: %d", core.ErrNonceTooLow, entry.sender, next, nonce)
	}
	if next > nonce {
		return fmt.Errorf("%w: address %v, tx: %d state: %d", core.ErrNonceTooHigh, entry.sender, next, nonce)
	}
	payer := entry.prefix.Payer
	coded := entry.prefix.PayFrame >= 0 && p.state.GetCodeSize(payer) != 0
	return p.checkPayer(entry, p.txs[entry.sender], payer, p.state.GetBalance(payer), coded)
}

// checkPayer checks aggregate payer exposure and the non-canonical paymaster
// cap, crediting a same-payer replacement. The caller holds at least a read lock.
func (p *FramePool) checkPayer(entry, old *frameTx, payer common.Address, balance *uint256.Int, coded bool) error {
	var exposure uint256.Int
	var count int
	if usage := p.payers[payer]; usage != nil {
		exposure.Set(&usage.reserved)
		count = usage.coded
	}
	if old != nil && old.payer == payer {
		exposure.Sub(&exposure, &old.maxCost)
		if old.codedPaymaster {
			count--
		}
	}
	if _, overflow := exposure.AddOverflow(&exposure, &entry.maxCost); overflow || exposure.Gt(balance) {
		return core.ErrInsufficientFunds
	}
	if coded && count >= MaxPendingTxsUsingNonCanonicalPaymaster {
		return txpool.ErrInflightTxLimitReached
	}
	return nil
}

// precheck cheaply rejects gossip duplicates and uncompetitive transactions
// before signature verification or prefix simulation. These decisions use only
// static transaction fields and the pool's current contents and pricing keys.
// commit repeats them authoritatively after the expensive work.
func (p *FramePool) precheck(entry *frameTx) error {
	p.lock.RLock()
	defer p.lock.RUnlock()
	if p.closed {
		return ErrClosed
	}
	if p.all[entry.tx.Hash()] != nil {
		return txpool.ErrAlreadyKnown
	}
	// The payer's reservation is the transaction's max_fee, the upper bound
	// of its escrow at any base fees (EIP-8141). feeCap is that budget's
	// per-gas view, which the miner prices against the base fee.
	entry.maxCost.Set(entry.tx.FrameMaxFee())
	entry.feeCap.Set(uint256.MustFromBig(entry.tx.GasFeeCap()))
	entry.tipCap.Set(uint256.MustFromBig(entry.tx.GasTipCap()))
	old, err := p.checkReplacement(entry)
	if err != nil {
		return err
	}
	entry.effectiveTip = entry.tx.EffectiveGasTipValue(p.baseFee)
	_, err = p.capacityVictims(entry, old, false)
	return err
}

// checkReplacement is shared by the read-only precheck and the atomic commit.
// The caller holds at least a read lock.
func (p *FramePool) checkReplacement(entry *frameTx) (*frameTx, error) {
	old := p.txs[entry.sender]
	if old != nil {
		if old.tx.Nonce() != entry.tx.Nonce() {
			return nil, ErrSenderPending
		}
		if !p.bumped(&old.maxCost, &entry.maxCost) || !p.bumped(&old.tipCap, &entry.tipCap) {
			return nil, txpool.ErrReplaceUnderpriced
		}
	}
	return old, nil
}

// commit computes all policy decisions before taking a new sender hold, then
// performs only infallible mutations. A replacement retains its existing hold.
// The caller queues the acceptance announcement under the same lock.
func (p *FramePool) commit(entry *frameTx) error {
	if p.all[entry.tx.Hash()] != nil {
		return txpool.ErrAlreadyKnown
	}
	if entry.tipCap.Lt(p.gasTip.Load()) {
		return txpool.ErrTxGasPriceTooLow
	}
	if p.hasPendingAuth != nil && p.hasPendingAuth(entry.sender) {
		return txpool.ErrInflightTxLimitReached
	}
	old, err := p.checkReplacement(entry)
	if err != nil {
		return err
	}
	if err := p.checkPayer(entry, old, entry.payer, entry.payerBalance, entry.codedPaymaster); err != nil {
		return err
	}
	entry.effectiveTip = entry.tx.EffectiveGasTipValue(p.baseFee)
	victims, err := p.capacityVictims(entry, old, true)
	if err != nil {
		return err
	}
	if old == nil {
		if err := p.reserver.Hold(entry.sender); err != nil {
			return err
		}
	}
	// No fallible operations remain after the hold. In particular capacity
	// selection did not pop the eviction heap or change payer accounting.
	for _, victim := range victims {
		p.remove(victim, true)
		evictedMeter.Mark(1)
	}
	if old != nil {
		p.remove(old, false)
		replacedMeter.Mark(1)
	}
	p.insert(entry)
	p.updateMetrics()
	acceptedMeter.Mark(1)
	return nil
}

func (p *FramePool) bumped(old, next *uint256.Int) bool {
	if next.Cmp(old) <= 0 {
		return false
	}
	// Cross-multiply to avoid rounding a fractional percentage bump down and
	// to avoid wrapping even for a uint64 configuration or 256-bit fees.
	factor := new(big.Int).Add(new(big.Int).SetUint64(p.config.PriceBump), big.NewInt(100))
	threshold := new(big.Int).Mul(old.ToBig(), factor)
	return new(big.Int).Mul(next.ToBig(), big.NewInt(100)).Cmp(threshold) >= 0
}

// capacityVictims checks that entry outranks every required eviction candidate.
// collect is false for the early check, avoiding allocation of a victim list.
func (p *FramePool) capacityVictims(entry, old *frameTx, collect bool) ([]*frameTx, error) {
	used := p.slots
	if old != nil {
		used -= numSlots(old.tx)
	}
	needed := numSlots(entry.tx)
	if needed <= p.config.GlobalSlots-used {
		return nil, nil
	}
	needed -= p.config.GlobalSlots - used
	if len(p.evict) == 0 {
		return nil, txpool.ErrUnderpriced
	}
	cursor := evictionCursor{heap: p.evict, front: []int{0}}
	var victims []*frameTx
	for needed > 0 {
		victim := cursor.next()
		if victim == nil {
			return nil, txpool.ErrUnderpriced
		}
		if victim == old {
			continue
		}
		if comparePriority(entry, victim) <= 0 {
			return nil, txpool.ErrUnderpriced
		}
		if collect {
			victims = append(victims, victim)
		}
		needed -= min(needed, numSlots(victim.tx))
	}
	return victims, nil
}
