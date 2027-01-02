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
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

// withheldPool is a subpool that tells only the status of its transactions
// and what it withholds.
type withheldPool struct {
	SubPool
	status   map[common.Hash]TxStatus
	withheld map[common.Hash]Withholding
	fees     map[common.Hash][]Fees
}

func (p *withheldPool) Withheld(hash common.Hash) (TxStatus, Withholding, []Fees) {
	return p.status[hash], p.withheld[hash], p.fees[hash]
}

// Tests that the pool asks each subpool in turn, and hands on the answer of the
// one holding the transaction.
func TestWithheld(t *testing.T) {
	var (
		first = &withheldPool{
			status:   map[common.Hash]TxStatus{{1}: TxStatusPending, {2}: TxStatusPending},
			withheld: map[common.Hash]Withholding{{1}: WithheldLowFee},
			fees:     map[common.Hash][]Fees{{1}: {{BaseFee: big.NewInt(1000)}}},
		}
		second = &withheldPool{
			status:   map[common.Hash]TxStatus{{2}: TxStatusPending, {3}: TxStatusPending, {4}: TxStatusPending, {5}: TxStatusQueued},
			withheld: map[common.Hash]Withholding{{2}: WithheldBlocked, {3}: WithheldBlocked, {4}: WithheldLowFee},
			fees:     map[common.Hash][]Fees{{4}: {{BaseFee: big.NewInt(900), BlobFee: big.NewInt(50)}}},
		}
		pool = &TxPool{subpools: []SubPool{first, second}}
	)
	for _, tt := range []struct {
		hash     common.Hash
		status   TxStatus
		withheld Withholding
		fees     []Fees
	}{
		{common.Hash{1}, TxStatusPending, WithheldLowFee, []Fees{{BaseFee: big.NewInt(1000)}}},
		{common.Hash{2}, TxStatusPending, NotWithheld, nil}, // The first subpool holding it answers
		{common.Hash{3}, TxStatusPending, WithheldBlocked, nil},
		{common.Hash{4}, TxStatusPending, WithheldLowFee, []Fees{{BaseFee: big.NewInt(900), BlobFee: big.NewInt(50)}}},
		{common.Hash{5}, TxStatusQueued, NotWithheld, nil},
		{common.Hash{6}, TxStatusUnknown, NotWithheld, nil},
	} {
		status, withheld, fees := pool.Withheld(tt.hash)
		if status != tt.status || withheld != tt.withheld || !reflect.DeepEqual(fees, tt.fees) {
			t.Errorf("%x: %d, withheld as %d with fees %v, want %d, %d with %v", tt.hash[0], status, withheld, fees, tt.status, tt.withheld, tt.fees)
		}
	}
}
