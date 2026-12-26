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

package simulated

import (
	"context"

	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

// SimulateV1 executes unsigned calls on top of a selected base state without
// submitting transactions or committing blocks. Calls within a simulation can
// observe state changes from preceding calls. Each invocation starts from the
// selected base state; a nil selector uses the latest block. Callers comparing
// alternative sequences can pin the same base block hash across invocations.
// Simulation results do not guarantee future transaction execution outcomes.
func (n *Backend) SimulateV1(ctx context.Context, opts ethclient.SimulateOptions, blockNrOrHash *rpc.BlockNumberOrHash) ([]ethclient.SimulateBlockResult, error) {
	return n.client.SimulateV1(ctx, opts, blockNrOrHash)
}
