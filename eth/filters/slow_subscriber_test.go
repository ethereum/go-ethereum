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

package filters

import (
	"encoding/json"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
)

// TestSlowClientConnectionIsClosed checks that a newHeads client that reads more slowly
// than blocks arrive is disconnected once events had to be dropped, instead of
// silently missing them.
func TestSlowClientConnectionIsClosed(t *testing.T) {
	t.Parallel()

	var (
		db           = rawdb.NewMemoryDatabase()
		backend, sys = newTestFilterSystem(db, Config{})
		api          = NewFilterAPI(sys)
		genesis      = &core.Genesis{
			Config:  params.TestChainConfig,
			BaseFee: big.NewInt(params.InitialBaseFee),
		}
		_, chain, _            = core.GenerateChainWithGenesis(genesis, ethash.NewFaker(), 400, func(i int, gen *core.BlockGen) {})
		server                 = rpc.NewServer()
		clientConn, serverConn = net.Pipe()
	)
	defer server.Stop()
	if err := server.RegisterName("eth", api); err != nil {
		t.Fatal(err)
	}
	go server.ServeCodec(rpc.NewCodec(serverConn), 0)

	request := map[string]any{"id": 1, "method": "eth_subscribe", "jsonrpc": "2.0", "params": []any{"newHeads"}}
	go json.NewEncoder(clientConn).Encode(&request)

	dec := json.NewDecoder(clientConn)
	var resp json.RawMessage
	if err := dec.Decode(&resp); err != nil { // the subscription id
		t.Fatal(err)
	}

	// The client reads one message at a time and slowly, so it is alive but behind.
	closed := make(chan int)
	go func() {
		received := 0
		for {
			var msg json.RawMessage
			if err := dec.Decode(&msg); err != nil {
				closed <- received
				return
			}
			received++
			time.Sleep(5 * time.Millisecond)
		}
	}()

	for _, blk := range chain {
		backend.chainFeed.Send(core.ChainEvent{Header: blk.Header()})
	}
	select {
	case n := <-closed:
		if n >= len(chain) {
			t.Fatalf("client received all %d headers, nothing was dropped", n)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("connection of a client that missed events was not closed")
	}
}
