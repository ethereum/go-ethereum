// Copyright 2024 The go-ethereum Authors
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

package ethapi

import (
	"errors"
	"fmt"
	"testing"

	"github.com/ethereum/go-ethereum/core"
)

func TestTxValidationError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code int
	}{
		{
			name: "intrinsic gas",
			err:  fmt.Errorf("%w: have 30000, want 37000", core.ErrIntrinsicGas),
			code: ErrCodeIntrinsicGas,
		},
		{
			name: "floor data gas",
			err:  fmt.Errorf("%w: have 50000, want 61000", core.ErrFloorDataGas),
			code: ErrCodeIntrinsicGas,
		},
		{
			name: "floor data gas with intrinsic cost",
			err:  fmt.Errorf("%w: intrinsic cost 37000, floor: 61000", core.ErrFloorDataGas),
			code: ErrCodeIntrinsicGas,
		},
		{
			name: "unknown error",
			err:  errors.New("some internal error"),
			code: ErrCodeInternalError,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := txValidationError(tc.err)
			if got == nil {
				t.Fatalf("txValidationError returned nil, want code %d", tc.code)
			}
			if got.Code != tc.code {
				t.Errorf("wrong error code: have %d, want %d (message: %q)", got.Code, tc.code, got.Message)
			}
			if got.Message != tc.err.Error() {
				t.Errorf("wrong error message: have %q, want %q", got.Message, tc.err.Error())
			}
		})
	}
	if got := txValidationError(nil); got != nil {
		t.Errorf("txValidationError(nil) = %v, want nil", got)
	}
}
