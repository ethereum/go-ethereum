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
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// TestEngineHeaderReads checks that an engine tracking the header values the
// executions read reports each task's, also those a frame the task's call made
// read, and that one not tracking them reports none.
func TestEngineHeaderReads(t *testing.T) {
	contracts := []struct {
		addr  common.Address
		code  string
		reads HeaderReads
	}{
		{common.HexToAddress("0xd0"), "0x425000", ReadTime},                           // TIMESTAMP
		{common.HexToAddress("0xd1"), "0x445000", ReadRandom},                         // PREVRANDAO
		{common.HexToAddress("0xd2"), "0x4244505000", ReadTime | ReadRandom},          // both
		{common.HexToAddress("0xd3"), "0x6000600060006000600060d05af15000", ReadTime}, // CALL(GAS, 0xd0, 0, 0, 0, 0, 0)
		{common.HexToAddress("0xd4"), "0x60005460010160005500", 0},                    // the counter
		{common.HexToAddress("0xd5"), "0x455000", ReadGasLimit},                       // GASLIMIT
		{common.HexToAddress("0xd6"), "0x4b5000", ReadSlot},                           // SLOTNUM, from Amsterdam
	}
	amsterdam := *params.MergedTestChainConfig
	amsterdam.AmsterdamTime = new(uint64)
	for _, config := range []*params.ChainConfig{params.MergedTestChainConfig, &amsterdam} {
		calls := contracts
		if config.AmsterdamTime == nil {
			calls = calls[:len(calls)-1]
		}
		extra := make(types.GenesisAlloc)
		for _, c := range calls {
			extra[c.addr] = types.Account{Code: common.FromHex(c.code), Nonce: 1}
		}
		for _, track := range []bool{false, true} {
			env := newTestEnvWith(t, config, len(calls), extra)
			state, cfg := env.parent(2)
			cfg.TrackHeader = track
			e, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			var tasks []*Task
			for i, c := range calls {
				tasks = append(tasks, e.NewTask(env.tx(i, c.addr, 0), env.addrs[i], nil))
			}
			block := &testBlock{env: env, state: state}
			if stopped, err := e.Run(tasks, block); stopped || err != nil {
				t.Fatalf("run: stopped %v, err %v", stopped, err)
			}
			if len(block.applied) != len(tasks) {
				t.Fatalf("Amsterdam %v, track %v: applied %d executions, want %d", config.AmsterdamTime != nil, track, len(block.applied), len(tasks))
			}
			for i, task := range tasks {
				want := calls[i].reads
				if !track {
					want = 0
				}
				if have := task.HeaderReads(); have != want {
					t.Errorf("Amsterdam %v, track %v, call of %x: header reads %b, want %b", config.AmsterdamTime != nil, track, calls[i].addr, have, want)
				}
			}
		}
	}
}
