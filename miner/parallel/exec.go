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

package parallel

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/speculative"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/log"
)

var errUnavailable = errors.New("transaction no longer available")

// execute executes the transaction of t on the state its position sees, and
// records the execution, with the header values it read if the engine tracks
// them. It reports the EVM to running before it starts.
func (e *Engine) execute(t *Task, running func(*Task, *vm.EVM)) (res *speculative.Result, reads HeaderReads, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Error("Speculative transaction execution panicked", "hash", t.lazy.Hash, "err", r, "stack", string(debug.Stack()))
			res, err = nil, fmt.Errorf("execution panicked: %v", r)
		}
	}()
	tx := t.lazy.Resolve()
	if tx == nil {
		return nil, 0, errUnavailable
	}
	msg, err := core.TransactionToMessage(tx, e.signer, e.cfg.Header.BaseFee)
	if err != nil {
		return nil, 0, err
	}
	reader := newVersionedReader(t.pos, e.store, e.cfg.Reader)
	sdb, err := state.NewWithReader(e.cfg.Root, e.cfg.Database, reader)
	if err != nil {
		return nil, 0, err
	}
	rec := speculative.NewRecorder(sdb, reader, e.cfg.Coinbase)
	rec.SetSender(t.sender, speculative.UpfrontCost(tx))

	blockCtx := e.blockCtx
	blockCtx.GetHash = core.GetHashFn(e.cfg.Header, e.cfg.Chain) // keeps a cache of its own
	blockCtx.CanTransfer = rec.CanTransfer
	var vmConfig vm.Config
	if e.cfg.TrackHeader {
		vmConfig.Tracer = reads.hooks()
	}
	evm := vm.NewEVM(blockCtx, rec, e.cfg.ChainConfig, vmConfig)
	defer evm.Release()
	evm.SetJumpDestCache(e.cfg.JumpDests)
	evm.SetPrecompileCache(e.cfg.Precompiles)
	if running != nil {
		running(t, evm)
	}
	gp := core.NewGasPool(e.cfg.Header.GasLimit)
	sdb.SetTxContext(tx.Hash(), t.pos, uint32(t.pos+1))
	receipt, accessList, err := core.ApplyTransactionWithEVM(context.Background(), msg, gp, sdb, e.cfg.Header.Number, common.Hash{}, e.cfg.Header.Time, tx, evm)
	if err != nil {
		return nil, 0, err
	}
	if err := sdb.Error(); err != nil {
		return nil, 0, err
	}
	if res, err = rec.Result(); err != nil {
		return nil, 0, err
	}
	res.Receipt, res.AccessList = receipt, accessList
	res.ExecutionGas, res.StateGas = gp.CumulativeExecution(), gp.CumulativeState()
	if e.cfg.Shared {
		res.Share()
	}
	return res, reads, nil
}
