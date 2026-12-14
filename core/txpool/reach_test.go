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

package txpool

import (
	"math/big"
	"math/rand"
	"testing"

	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/consensus/misc/eip4844"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// Tests the reach on base fees around the rounding, for zero to 255 jumps.
func TestReachBaseFee(t *testing.T) {
	max := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	maxAt255, _ := new(big.Int).SetString("10466118940416371993061871087998990947500841045443010337771131673", 10)

	tests := []struct {
		basefee *big.Int
		jumps   uint8
		want    *big.Int
	}{
		{basefee: big.NewInt(900), jumps: 1, want: big.NewInt(800)},                       // exactly 8/9
		{basefee: big.NewInt(901), jumps: 1, want: big.NewInt(801)},                       // 800.9, rounded up
		{basefee: big.NewInt(11_544_106_391), jumps: 1, want: big.NewInt(10_261_427_904)}, // 10,261,427,903.1
		{basefee: big.NewInt(900), jumps: 0, want: big.NewInt(900)},                       // the base fee itself
		{basefee: big.NewInt(900), jumps: 2, want: big.NewInt(712)},                       // 711.1, rounded up
		{basefee: big.NewInt(810), jumps: 2, want: big.NewInt(640)},                       // exactly 64/81
		{basefee: big.NewInt(1), jumps: 1, want: big.NewInt(1)},                           // 0.89, rounded up
		{basefee: big.NewInt(0), jumps: 1, want: big.NewInt(0)},                           // no base fee to reach
		{basefee: nil, jumps: 1, want: nil},                                               // before EIP-1559
		{basefee: max, jumps: 1, want: new(big.Int).Add(new(big.Int).Div(new(big.Int).Lsh(max, 3), big.NewInt(9)), big.NewInt(1))},
		{basefee: big.NewInt(1), jumps: 255, want: big.NewInt(1)}, // the most jumps, rounded up
		{basefee: max, jumps: 255, want: maxAt255},
	}
	for i, tt := range tests {
		have := ReachBaseFee(tt.basefee, tt.jumps)
		if (have == nil) != (tt.want == nil) || (have != nil && have.Cmp(tt.want) != 0) {
			t.Errorf("test %d: reach mismatch: have %v, want %v", i, have, tt.want)
		}
	}
}

// Tests the reach against its definition on random base fees: the result r is
// the smallest fee cap with r * 9^jumps >= baseFee * 8^jumps.
func TestReachBaseFeeRandom(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	for i := 0; i < 100_000; i++ {
		// Draw the base fee over all magnitudes
		basefee := new(big.Int).SetUint64(rnd.Uint64() >> uint(rnd.Intn(64)))
		jumps := uint8(rnd.Intn(4))

		var (
			nine  = new(big.Int).Exp(big.NewInt(9), big.NewInt(int64(jumps)), nil)
			eight = new(big.Int).Exp(big.NewInt(8), big.NewInt(int64(jumps)), nil)
			reach = func(feeCap *big.Int) bool {
				return new(big.Int).Mul(feeCap, nine).Cmp(new(big.Int).Mul(basefee, eight)) >= 0
			}
		)
		have := ReachBaseFee(basefee, jumps)
		if !reach(have) {
			t.Fatalf("base fee %d, %d jumps: %d doesn't reach", basefee, jumps, have)
		}
		if have.Sign() > 0 && reach(new(big.Int).Sub(have, big.NewInt(1))) {
			t.Fatalf("base fee %d, %d jumps: %d isn't the lowest that reaches", basefee, jumps, have)
		}
	}
}

// Tests the lowest base fee of the next block and the two after it, after heads
// that used their gas target, all their gas or none, and around the London fork.
func TestLowestBaseFee(t *testing.T) {
	const limit = 30_000_000

	forkAt10 := *params.TestChainConfig
	forkAt10.LondonBlock = big.NewInt(10)

	noLondon := *params.TestChainConfig
	noLondon.LondonBlock = nil

	tests := []struct {
		config  *params.ChainConfig
		number  int64
		basefee int64 // The head's own, -1 for none
		gasused uint64
		want    [3]int64 // At 0, 1 and 2 blocks after the next one, -1 for none
	}{
		// A head at its gas target: the next block pays the same on it or on
		// its parent, and each empty block after it an eighth less
		{params.TestChainConfig, 100, 900, limit / 2, [3]int64{900, 788, 690}},

		// A full head: the next block pays 900 on it, but 800 on its parent
		{params.TestChainConfig, 100, 800, limit, [3]int64{800, 700, 613}},

		// An empty head: the next block pays 875 on it, 1000 on its parent
		{params.TestChainConfig, 100, 1000, 0, [3]int64{875, 766, 671}},

		// An eighth of a base fee under 8 rounds down to nothing
		{params.TestChainConfig, 100, 7, limit, [3]int64{7, 7, 7}},
		{params.TestChainConfig, 100, 0, 0, [3]int64{0, 0, 0}},

		// The first London block: a block replacing it pays the initial base
		// fee too
		{&forkAt10, 10, params.InitialBaseFee, limit / 2, [3]int64{1_000_000_000, 875_000_000, 765_625_000}},

		// Before London: a block replacing the head has no base fee
		{&forkAt10, 9, -1, limit / 2, [3]int64{-1, -1, -1}},
		{&noLondon, 100, -1, limit / 2, [3]int64{-1, -1, -1}},
	}
	for i, tt := range tests {
		head := &types.Header{
			Number:   big.NewInt(tt.number),
			GasLimit: limit,
			GasUsed:  tt.gasused,
		}
		if tt.basefee >= 0 {
			head.BaseFee = big.NewInt(tt.basefee)
		}
		for blocks, want := range tt.want {
			have := LowestBaseFee(tt.config, head, uint64(blocks))
			switch {
			case want < 0 && have != nil:
				t.Errorf("test %d, %d blocks: lowest base fee mismatch: have %v, want none", i, blocks, have)
			case want >= 0 && (have == nil || have.Cmp(big.NewInt(want)) != 0):
				t.Errorf("test %d, %d blocks: lowest base fee mismatch: have %v, want %d", i, blocks, have, want)
			}
		}
	}
}

// Tests on random heads, for the next block and the three after it, that no
// block has a base fee below LowestBaseFee(config, head, blocks) up to that
// many blocks after the next one, whether the next block builds on the head or
// on its parent and whatever gas each block uses, and that a block reaches it.
func TestLowestBaseFeeRandom(t *testing.T) {
	const depth = 3

	var (
		config = params.TestChainConfig
		rnd    = rand.New(rand.NewSource(1))
	)
	for i := 0; i < 2_000; i++ {
		limit := params.MinGasLimit + rnd.Uint64()%60_000_000
		head := &types.Header{
			Number:   big.NewInt(1 + rnd.Int63n(1_000_000)),
			GasLimit: limit,
			GasUsed:  rnd.Uint64() % (limit + 1),
			BaseFee:  new(big.Int).SetUint64(rnd.Uint64() >> uint(rnd.Intn(64))),
		}
		// The lowest base fee each block has on any path: every block after
		// the next one uses no gas, some or all of it
		var (
			lowest [depth + 1]*big.Int
			walk   func(block int, basefee *big.Int)
		)
		walk = func(block int, basefee *big.Int) {
			if lowest[block] == nil || basefee.Cmp(lowest[block]) < 0 {
				lowest[block] = basefee
			}
			if block == depth {
				return
			}
			for _, gasused := range []uint64{0, rnd.Uint64() % (limit + 1), limit} {
				walk(block+1, eip1559.CalcBaseFee(config, &types.Header{
					Number:   new(big.Int).Add(head.Number, big.NewInt(int64(block+1))),
					GasLimit: limit,
					GasUsed:  gasused,
					BaseFee:  basefee,
				}))
			}
		}
		// The next block, built on the head or on its parent
		walk(0, eip1559.CalcBaseFee(config, head))
		walk(0, head.BaseFee)

		for blocks := 0; blocks <= depth; blocks++ {
			want := LowestBaseFee(config, head, uint64(blocks))
			for block := 0; block <= blocks; block++ {
				if lowest[block].Cmp(want) < 0 {
					t.Fatalf("head %+v: base fee %v at %d blocks after the next one, under the lowest %v at %d", head, lowest[block], block, want, blocks)
				}
			}
			if lowest[blocks].Cmp(want) != 0 {
				t.Fatalf("head %+v: no block at %d blocks after the next one reaches the lowest base fee %v, only %v", head, blocks, want, lowest[blocks])
			}
		}
	}
}

// Tests the lowest fees of the next block and the two after it, as a pair on the
// head and one on its parent, after heads that used their blob target, all
// their blob gas or none, with and without EIP-7918.
func TestLowestFees(t *testing.T) {
	const (
		limit  = 30_000_000
		blob   = params.BlobTxBlobGasPerBlob
		target = 6 * blob // The Prague target, also at Osaka without a config of its own
		max    = 9 * blob
		excess = 20 * target // A blob fee of 23 wei
	)
	osaka := params.MergedTestChainConfig

	prague := *params.MergedTestChainConfig
	prague.OsakaTime = nil

	cancun := *params.MergedTestChainConfig
	cancun.PragueTime, cancun.OsakaTime = nil, nil

	fee := func(config *params.ChainConfig, excess uint64) *big.Int {
		return eip4844.CalcBlobFee(config, &types.Header{ExcessBlobGas: &excess})
	}
	// The blob fees at 0, 1 and 2 blocks after the next one: the head's own
	// excess blob gas on its parent, and on the head its excess, used blob gas
	// and a target less, each empty block after the next one a target less
	falling := func(config *params.ChainConfig, onHead, onParent uint64, step uint64) (fees [3][2]*big.Int) {
		for i := range fees {
			fees[i] = [2]*big.Int{fee(config, onHead-uint64(i)*step), fee(config, onParent-uint64(i)*step)}
		}
		return fees
	}
	tests := []struct {
		config  *params.ChainConfig
		basefee int64
		excess  uint64
		used    uint64
		want    [3][2]*big.Int // Blob fees on the head and on its parent, at 0, 1 and 2 blocks after the next one
	}{
		// A head at its blob target: the next block has the same excess on it
		// or on its parent
		{&prague, 16, excess, target, falling(&prague, excess, excess, target)},

		// A full head: the next block has more excess on it than on its parent
		{&prague, 16, excess, max, falling(&prague, excess+max-target, excess, target)},

		// An empty head: the next block has a target less on it
		{&prague, 16, excess, 0, falling(&prague, excess-target, excess, target)},

		// Cancun's parameters
		{&cancun, 16, excess, 0, falling(&cancun, excess-3*blob, excess, 3*blob)},

		// An excess under the target falls to none
		{&prague, 16, target / 2, 0, [3][2]*big.Int{
			{fee(&prague, 0), fee(&prague, target/2)},
			{fee(&prague, 0), fee(&prague, 0)},
			{fee(&prague, 0), fee(&prague, 0)},
		}},
		// EIP-7918: at a base fee whose reserve price exceeds the blob price, an
		// empty block keeps the excess; two blocks on, the value takes the
		// excess to fall anyway
		{osaka, 1_000_000_000, excess, 0, [3][2]*big.Int{
			{fee(osaka, excess), fee(osaka, excess)},
			{fee(osaka, excess), fee(osaka, excess)},
			{fee(osaka, excess-target), fee(osaka, excess-target)},
		}},
		{&prague, 1_000_000_000, excess, 0, falling(&prague, excess-target, excess, target)},

		// Below the reserve price, EIP-7918 changes nothing
		{osaka, 16, excess, 0, falling(osaka, excess-target, excess, target)},
	}
	for i, tt := range tests {
		head := &types.Header{
			Number:        big.NewInt(100),
			GasLimit:      limit,
			GasUsed:       limit / 2,
			BaseFee:       big.NewInt(tt.basefee),
			ExcessBlobGas: &tt.excess,
			BlobGasUsed:   &tt.used,
		}
		for blocks, want := range tt.want {
			for path, have := range LowestFees(tt.config, head, uint64(blocks)) {
				if have.BlobFee == nil || have.BlobFee.Cmp(want[path]) != 0 {
					t.Errorf("test %d, %d blocks, path %d: lowest blob fee mismatch: have %v, want %v", i, blocks, path, have.BlobFee, want[path])
				}
			}
		}
	}
	// A full head without blobs: the next block pays a higher base fee on the
	// head than on its parent, and a lower blob fee
	var used uint64
	head := &types.Header{
		Number:        big.NewInt(100),
		GasLimit:      limit,
		GasUsed:       limit,
		BaseFee:       big.NewInt(800),
		ExcessBlobGas: new(uint64),
		BlobGasUsed:   &used,
	}
	*head.ExcessBlobGas = excess
	want := [2]Fees{
		{BaseFee: big.NewInt(900), BlobFee: fee(&prague, excess-target)},
		{BaseFee: big.NewInt(800), BlobFee: fee(&prague, excess)},
	}
	if have := LowestFees(&prague, head, 0); have[0].BaseFee.Cmp(want[0].BaseFee) != 0 || have[0].BlobFee.Cmp(want[0].BlobFee) != 0 ||
		have[1].BaseFee.Cmp(want[1].BaseFee) != 0 || have[1].BlobFee.Cmp(want[1].BlobFee) != 0 {
		t.Errorf("full head without blobs: lowest fees mismatch: have %v, want %v", have, want)
	}
	// At the last head before London, the next block has the initial base fee
	// on the head, and none on its parent; at the first London head, the same
	// on both
	forkAt10 := *params.TestChainConfig
	forkAt10.LondonBlock = big.NewInt(10)
	for blocks, want := range []int64{params.InitialBaseFee, params.InitialBaseFee * 7 / 8} {
		before := LowestFees(&forkAt10, &types.Header{Number: big.NewInt(9), GasLimit: limit, GasUsed: limit / 2}, uint64(blocks))
		if before[0].BaseFee == nil || before[0].BaseFee.Cmp(big.NewInt(want)) != 0 || before[1].BaseFee != nil {
			t.Errorf("%d blocks, last head before London: lowest base fees mismatch: have %v and %v, want %d and none", blocks, before[0].BaseFee, before[1].BaseFee, want)
		}
		first := LowestFees(&forkAt10, &types.Header{Number: big.NewInt(10), GasLimit: limit, GasUsed: limit / 2, BaseFee: big.NewInt(params.InitialBaseFee)}, uint64(blocks))
		for path, have := range first {
			if have.BaseFee == nil || have.BaseFee.Cmp(big.NewInt(want)) != 0 {
				t.Errorf("%d blocks, path %d, first London head: lowest base fee mismatch: have %v, want %d", blocks, path, have.BaseFee, want)
			}
		}
	}
	// No blob fees at a head before Cancun, nor before EIP-1559, also if it
	// carries excess blob gas, nor where no blobs are allowed
	late := *params.MergedTestChainConfig
	late.CancunTime = new(uint64)
	*late.CancunTime = 1000
	late.PragueTime, late.OsakaTime = nil, nil

	none := *params.MergedTestChainConfig
	none.BlobScheduleConfig = &params.BlobScheduleConfig{
		Cancun: params.DefaultCancunBlobConfig,
		Prague: &params.BlobConfig{Target: 0, Max: 0, UpdateFraction: params.DefaultPragueBlobConfig.UpdateFraction},
	}
	var zero uint64
	for blocks := uint64(0); blocks < 3; blocks++ {
		for i, tt := range []struct {
			config *params.ChainConfig
			head   *types.Header
		}{
			{&prague, &types.Header{Number: big.NewInt(100), BaseFee: big.NewInt(16)}},
			{&late, &types.Header{Number: big.NewInt(100), BaseFee: big.NewInt(16), ExcessBlobGas: &zero, BlobGasUsed: &zero}},
			{&none, &types.Header{Number: big.NewInt(100), BaseFee: big.NewInt(params.InitialBaseFee), ExcessBlobGas: &zero, BlobGasUsed: &zero}},
		} {
			for path, have := range LowestFees(tt.config, tt.head, blocks) {
				if have.BlobFee != nil {
					t.Errorf("head %d, %d blocks, path %d: lowest blob fee without blobs: have %v, want none", i, blocks, path, have.BlobFee)
				}
			}
		}
	}
}

// Tests on random heads, for the next block and the three after it, that no
// block has a base fee or a blob fee below its pair of LowestFees(config, head,
// blocks) up to that many blocks after the next one, whatever gas and blob gas
// each block uses, with the next block built on the head or on its parent. A
// block reaches both fees of the pair at the next block and the one after, and
// without EIP-7918 further on too; the base fee always.
func TestLowestFeesRandom(t *testing.T) {
	const depth = 3

	prague := *params.MergedTestChainConfig
	prague.OsakaTime = nil

	for _, config := range []*params.ChainConfig{params.MergedTestChainConfig, &prague} {
		var (
			rnd   = rand.New(rand.NewSource(1))
			blobs = uint64(eip4844.MaxBlobsPerBlock(config, 0))
		)
		for i := 0; i < 1_000; i++ {
			var (
				excess = rnd.Uint64() % (1 << 27)
				used   = rnd.Uint64() % (blobs + 1) * params.BlobTxBlobGasPerBlob
				limit  = params.MinGasLimit + rnd.Uint64()%60_000_000
			)
			head := &types.Header{
				Number:        big.NewInt(1 + rnd.Int63n(1_000_000)),
				GasLimit:      limit,
				GasUsed:       rnd.Uint64() % (limit + 1),
				BaseFee:       new(big.Int).SetUint64(rnd.Uint64() >> uint(rnd.Intn(64))),
				ExcessBlobGas: &excess,
				BlobGasUsed:   &used,
			}
			// The next block, built on the head or on its parent
			start := [2]struct {
				excess  uint64
				basefee *big.Int
			}{
				{eip4844.CalcExcessBlobGas(config, head, head.Time), eip1559.CalcBaseFee(config, head)},
				{excess, head.BaseFee},
			}
			for path := range start {
				// The lowest fees each block has on any path from this next
				// block: every block uses no gas or all of it, some or none,
				// and no blobs, all or some
				var (
					base, blob [depth + 1]*big.Int
					walk       func(block int, excess uint64, basefee *big.Int)
				)
				walk = func(block int, excess uint64, basefee *big.Int) {
					fee := eip4844.CalcBlobFee(config, &types.Header{ExcessBlobGas: &excess})
					if blob[block] == nil || fee.Cmp(blob[block]) < 0 {
						blob[block] = fee
					}
					if base[block] == nil || basefee.Cmp(base[block]) < 0 {
						base[block] = basefee
					}
					if block == depth {
						return
					}
					some := rnd.Uint64() % (blobs + 1) * params.BlobTxBlobGasPerBlob
					for _, use := range [][2]uint64{{0, 0}, {rnd.Uint64() % (limit + 1), some}, {limit, blobs * params.BlobTxBlobGasPerBlob}, {limit, 0}} {
						parent := &types.Header{
							Number:        new(big.Int).Add(head.Number, big.NewInt(int64(block+1))),
							GasLimit:      limit,
							GasUsed:       use[0],
							BaseFee:       basefee,
							ExcessBlobGas: &excess,
							BlobGasUsed:   &use[1],
						}
						walk(block+1, eip4844.CalcExcessBlobGas(config, parent, head.Time), eip1559.CalcBaseFee(config, parent))
					}
				}
				walk(0, start[path].excess, start[path].basefee)

				for blocks := 0; blocks <= depth; blocks++ {
					want := LowestFees(config, head, uint64(blocks))[path]
					for block := 0; block <= blocks; block++ {
						if base[block].Cmp(want.BaseFee) < 0 || blob[block].Cmp(want.BlobFee) < 0 {
							t.Fatalf("head %+v, path %d: fees %v and %v at %d blocks after the next one, under the lowest %v at %d", head, path, base[block], blob[block], block, want, blocks)
						}
					}
					if base[blocks].Cmp(want.BaseFee) != 0 {
						t.Fatalf("head %+v, path %d: no block at %d blocks after the next one reaches the lowest base fee %v, only %v", head, path, blocks, want.BaseFee, base[blocks])
					}
					if (blocks <= 1 || !config.IsOsaka(config.LondonBlock, head.Time)) && blob[blocks].Cmp(want.BlobFee) != 0 {
						t.Fatalf("head %+v, path %d: no block at %d blocks after the next one reaches the lowest blob fee %v, only %v", head, path, blocks, want.BlobFee, blob[blocks])
					}
				}
			}
		}
	}
}
