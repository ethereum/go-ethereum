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
