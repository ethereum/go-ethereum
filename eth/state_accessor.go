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
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/triedb/database"
)

// stateAtBlock opens the live state or, if it has been pruned, its history.
func (eth *Ethereum) stateAtBlock(ctx context.Context, block *types.Block) (*state.StateDB, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	header := block.Header()
	statedb, err := eth.blockchain.StateAt(header.Root, header.Number, header.Time)
	if err == nil {
		return statedb, nil
	}
	return eth.blockchain.HistoricState(header.Root, header.Number, header.Time)
}

// stateAtTransaction returns the execution environment of a certain
// transaction.
//
// Note: when a block is empty and the state for tx index 0 is requested, this
// function will return the state of block after the pre-block operations have
// been completed (e.g. updating system contracts), but before post-block
// operations are completed (e.g. processing withdrawals).
func (eth *Ethereum) stateAtTransaction(ctx context.Context, block *types.Block, txIndex int) (*types.Transaction, vm.BlockContext, *state.StateDB, error) {
	// Short circuit if it's genesis block.
	if block.NumberU64() == 0 {
		return nil, vm.BlockContext{}, nil, errors.New("no transaction in genesis")
	}
	// Create the parent state database
	parent := eth.blockchain.GetBlock(block.ParentHash(), block.NumberU64()-1)
	if parent == nil {
		return nil, vm.BlockContext{}, nil, fmt.Errorf("%w: parent %#x not found", database.ErrStateUnavailable, block.ParentHash())
	}
	statedb, err := eth.stateAtBlock(ctx, parent)
	if err != nil {
		return nil, vm.BlockContext{}, nil, err
	}
	vmctx := core.NewEVMBlockContext(block.Header(), eth.blockchain, nil)
	evm := vm.NewEVM(vmctx, statedb, eth.blockchain.Config(), vm.Config{})
	defer evm.Release()

	// Abort the replay when the request is cancelled. Release returns the EVM
	// to a pool, so a running cancellation must finish before it.
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { evm.Cancel(); close(stopped) })
	defer func() {
		if !stop() {
			<-stopped
		}
	}()
	// Run pre-execution system calls
	core.PreExecution(ctx, block.BeaconRoot(), parent.Header(), eth.blockchain.Config(), evm, block.Number(), block.Time())
	if err := ctx.Err(); err != nil {
		return nil, vm.BlockContext{}, nil, err
	}
	if err := statedb.Error(); err != nil {
		return nil, vm.BlockContext{}, nil, err
	}
	if txIndex == 0 && len(block.Transactions()) == 0 {
		return nil, vmctx, statedb, nil
	}
	// Recompute transactions up to the target index.
	signer := types.MakeSigner(eth.blockchain.Config(), block.Number(), block.Time())
	for idx, tx := range block.Transactions() {
		if idx == txIndex {
			return tx, vmctx, statedb, nil
		}
		// Assemble the transaction call message and return if the requested offset
		msg, err := core.TransactionToMessage(tx, signer, block.BaseFee())
		if err != nil {
			return nil, vm.BlockContext{}, nil, fmt.Errorf("transaction %#x: %w", tx.Hash(), err)
		}
		// Not yet the searched for transaction, execute on top of the current state
		statedb.SetTxContext(tx.Hash(), idx, uint32(idx+1))
		_, err = core.ApplyMessage(evm, msg, nil)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, vm.BlockContext{}, nil, ctxErr
		}
		// A failed state read can cause the transaction to fail, so it takes
		// precedence.
		if stateErr := statedb.Error(); stateErr != nil {
			return nil, vm.BlockContext{}, nil, stateErr
		}
		if err != nil {
			return nil, vm.BlockContext{}, nil, fmt.Errorf("transaction %#x failed: %w", tx.Hash(), err)
		}
		// Ensure any modifications are committed to the state
		statedb.Finalise(evm.GetRules())
	}
	return nil, vm.BlockContext{}, nil, fmt.Errorf("transaction index %d out of range for block %#x", txIndex, block.Hash())
}
