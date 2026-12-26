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

package params

import (
	"testing"

	"github.com/ethereum/go-ethereum/params"
)

// TestGloasMatchesAmsterdam checks that the Gloas epoch of each network starts
// at the Amsterdam activation time of the execution chain.
func TestGloasMatchesAmsterdam(t *testing.T) {
	const secondsPerSlot = 12

	for _, tt := range []struct {
		name  string
		light *ChainConfig
		exec  *params.ChainConfig
	}{
		{"mainnet", MainnetLightConfig, params.MainnetChainConfig},
		{"sepolia", SepoliaLightConfig, params.SepoliaChainConfig},
		{"hoodi", HoodiLightConfig, params.HoodiChainConfig},
	} {
		if tt.exec.AmsterdamTime == nil {
			t.Errorf("%s: amsterdam is not scheduled", tt.name)
			continue
		}
		epoch := (*tt.exec.AmsterdamTime - tt.light.GenesisTime) / (secondsPerSlot * EpochLength)
		fork := tt.light.ForkAtEpoch(epoch)
		if fork.Name != "GLOAS" || fork.Epoch != epoch {
			t.Errorf("%s: wrong fork at epoch %d: have %s (epoch %d), want GLOAS", tt.name, epoch, fork.Name, fork.Epoch)
		}
	}
}
