// Copyright 2026 The go-ethereum Authors
// This file is part of go-ethereum.
//
// go-ethereum is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// go-ethereum is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with go-ethereum. If not, see <http://www.gnu.org/licenses/>.

package t8ntool

import (
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/params"
)

// TestLoadTransactionsNullTx loads a txs file whose contents are [null].
// JSON decoding turns that entry into a nil *txWithKey, which used to reach
// signUnsignedTransactions and panic on tx.tx.RawSignatureValues.
// signUnsignedTransactions must reject it instead.
func TestLoadTransactionsNullTx(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "txs.json")
	if err := os.WriteFile(path, []byte(`[null]`), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := loadTransactions(path, nil, &params.ChainConfig{ChainID: big.NewInt(1)})
	if err == nil {
		t.Fatal("loadTransactions accepted a null transaction")
	}
	t.Logf("rejected as expected: %v", err)
}
