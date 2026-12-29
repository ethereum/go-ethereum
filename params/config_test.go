// Copyright 2017 The go-ethereum Authors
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
	"math"
	"math/big"
	"reflect"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/params/forks"
	"github.com/stretchr/testify/require"
)

func TestCheckCompatible(t *testing.T) {
	type test struct {
		stored, new   *ChainConfig
		headBlock     uint64
		headTimestamp uint64
		wantErr       *ConfigCompatError
	}
	tests := []test{
		{stored: AllEthashProtocolChanges, new: AllEthashProtocolChanges, headBlock: 0, headTimestamp: 0, wantErr: nil},
		{stored: AllEthashProtocolChanges, new: AllEthashProtocolChanges, headBlock: 0, headTimestamp: uint64(time.Now().Unix()), wantErr: nil},
		{stored: AllEthashProtocolChanges, new: AllEthashProtocolChanges, headBlock: 100, wantErr: nil},
		{
			stored:    &ChainConfig{EIP150Block: big.NewInt(10)},
			new:       &ChainConfig{EIP150Block: big.NewInt(20)},
			headBlock: 9,
			wantErr:   nil,
		},
		{
			stored:    AllEthashProtocolChanges,
			new:       &ChainConfig{HomesteadBlock: nil},
			headBlock: 3,
			wantErr: &ConfigCompatError{
				What:          "Homestead fork block",
				StoredBlock:   big.NewInt(0),
				NewBlock:      nil,
				RewindToBlock: 0,
			},
		},
		{
			stored:    AllEthashProtocolChanges,
			new:       &ChainConfig{HomesteadBlock: big.NewInt(1)},
			headBlock: 3,
			wantErr: &ConfigCompatError{
				What:          "Homestead fork block",
				StoredBlock:   big.NewInt(0),
				NewBlock:      big.NewInt(1),
				RewindToBlock: 0,
			},
		},
		{
			stored:    &ChainConfig{HomesteadBlock: big.NewInt(30), EIP150Block: big.NewInt(10)},
			new:       &ChainConfig{HomesteadBlock: big.NewInt(25), EIP150Block: big.NewInt(20)},
			headBlock: 25,
			wantErr: &ConfigCompatError{
				What:          "EIP150 fork block",
				StoredBlock:   big.NewInt(10),
				NewBlock:      big.NewInt(20),
				RewindToBlock: 9,
			},
		},
		{
			stored:    &ChainConfig{ConstantinopleBlock: big.NewInt(30)},
			new:       &ChainConfig{ConstantinopleBlock: big.NewInt(30), PetersburgBlock: big.NewInt(30)},
			headBlock: 40,
			wantErr:   nil,
		},
		{
			stored:    &ChainConfig{ConstantinopleBlock: big.NewInt(30)},
			new:       &ChainConfig{ConstantinopleBlock: big.NewInt(30), PetersburgBlock: big.NewInt(31)},
			headBlock: 40,
			wantErr: &ConfigCompatError{
				What:          "Petersburg fork block",
				StoredBlock:   nil,
				NewBlock:      big.NewInt(31),
				RewindToBlock: 30,
			},
		},
		{
			stored:        &ChainConfig{ShanghaiTime: newUint64(10)},
			new:           &ChainConfig{ShanghaiTime: newUint64(20)},
			headTimestamp: 9,
			wantErr:       nil,
		},
		{
			stored:        &ChainConfig{ShanghaiTime: newUint64(10)},
			new:           &ChainConfig{ShanghaiTime: newUint64(20)},
			headTimestamp: 25,
			wantErr: &ConfigCompatError{
				What:         "Shanghai fork timestamp",
				StoredTime:   newUint64(10),
				NewTime:      newUint64(20),
				RewindToTime: 9,
			},
		},
		{
			// Rescheduling Bangkok at activation requires rewinding to the preceding second.
			stored:        &ChainConfig{BangkokTime: newUint64(10)},
			new:           &ChainConfig{BangkokTime: newUint64(20)},
			headTimestamp: 10,
			wantErr: &ConfigCompatError{
				What:         "Bangkok fork timestamp",
				StoredTime:   newUint64(10),
				NewTime:      newUint64(20),
				RewindToTime: 9,
			},
		},
		{
			// Configs persisted before eip170Block existed activate EIP-170
			// with EIP-158, so scheduling it explicitly at the same block is
			// not a change.
			stored:    &ChainConfig{EIP158Block: big.NewInt(10)},
			new:       &ChainConfig{EIP158Block: big.NewInt(10), EIP170Block: big.NewInt(10)},
			headBlock: 100,
			wantErr:   nil,
		},
		{
			stored:    &ChainConfig{EIP158Block: big.NewInt(10)},
			new:       &ChainConfig{EIP158Block: big.NewInt(10), EIP170Block: big.NewInt(20)},
			headBlock: 100,
			wantErr: &ConfigCompatError{
				What:          "EIP-170 fork block",
				StoredBlock:   big.NewInt(10),
				NewBlock:      big.NewInt(20),
				RewindToBlock: 9,
			},
		},
	}

	for _, test := range tests {
		err := test.stored.CheckCompatible(test.new, test.headBlock, test.headTimestamp)
		if !reflect.DeepEqual(err, test.wantErr) {
			t.Errorf("error mismatch:\nstored: %v\nnew: %v\nheadBlock: %v\nheadTimestamp: %v\nerr: %v\nwant: %v", test.stored, test.new, test.headBlock, test.headTimestamp, err, test.wantErr)
		}
	}
}

func TestConfigRules(t *testing.T) {
	c := &ChainConfig{
		LondonBlock:  new(big.Int),
		ShanghaiTime: newUint64(500),
	}
	var stamp uint64
	if r := c.Rules(big.NewInt(0), true, stamp); r.IsShanghai {
		t.Errorf("expected %v to not be shanghai", stamp)
	}
	stamp = 500
	if r := c.Rules(big.NewInt(0), true, stamp); !r.IsShanghai {
		t.Errorf("expected %v to be shanghai", stamp)
	}
	stamp = math.MaxInt64
	if r := c.Rules(big.NewInt(0), true, stamp); !r.IsShanghai {
		t.Errorf("expected %v to be shanghai", stamp)
	}
}

func TestBangkokActivation(t *testing.T) {
	var (
		config = *AllDevChainProtocolChanges
		num    = new(big.Int)
	)
	// Without a schedule, Bogota remains the latest fork.
	config.BangkokTime = nil
	require.Equal(t, forks.Bogota, config.LatestFork(math.MaxUint64))
	require.Nil(t, config.Timestamp(forks.Bangkok))

	// Bangkok activates at the configured timestamp and keeps Bogota active.
	config.BangkokTime = newUint64(10)
	require.Equal(t, config.BangkokTime, config.Timestamp(forks.Bangkok))
	require.Equal(t, forks.Bogota, config.LatestFork(9))
	require.False(t, config.Rules(num, true, 9).IsBangkok)
	require.Equal(t, forks.Bangkok, config.LatestFork(10))
	rules := config.Rules(num, true, 10)
	require.True(t, rules.IsBangkok)
	require.True(t, rules.IsBogota)

	// Pre-merge blocks cannot use Bangkok rules.
	require.False(t, config.Rules(num, false, 10).IsBangkok)
}

func TestTimestampCompatError(t *testing.T) {
	require.Equal(t, new(ConfigCompatError).Error(), "")

	errWhat := "Shanghai fork timestamp"
	require.Equal(t, newTimestampCompatError(errWhat, nil, newUint64(1681338455)).Error(),
		"mismatching Shanghai fork timestamp in database (have timestamp nil, want timestamp 1681338455, rewindto timestamp 1681338454)")

	require.Equal(t, newTimestampCompatError(errWhat, newUint64(1681338455), nil).Error(),
		"mismatching Shanghai fork timestamp in database (have timestamp 1681338455, want timestamp nil, rewindto timestamp 1681338454)")

	require.Equal(t, newTimestampCompatError(errWhat, newUint64(1681338455), newUint64(600624000)).Error(),
		"mismatching Shanghai fork timestamp in database (have timestamp 1681338455, want timestamp 600624000, rewindto timestamp 600623999)")

	require.Equal(t, newTimestampCompatError(errWhat, newUint64(0), newUint64(1681338455)).Error(),
		"mismatching Shanghai fork timestamp in database (have timestamp 0, want timestamp 1681338455, rewindto timestamp 0)")
}

func TestCheckConfigForkOrderBPO(t *testing.T) {
	tests := []struct {
		name                              string
		osaka, amsterdam, bogota, bangkok *uint64
		bpo1, bpo2                        *uint64
		wantErr                           bool
	}{
		{name: "bpo2 before amsterdam", osaka: newUint64(0), bpo1: newUint64(0), bpo2: newUint64(10), amsterdam: newUint64(20)},
		{
			// Bangkok can coincide with Bogota.
			name:      "bangkok with bogota",
			osaka:     newUint64(0),
			amsterdam: newUint64(0),
			bogota:    newUint64(100),
			bangkok:   newUint64(100),
		},
		{
			// Bangkok cannot precede Bogota.
			name:      "bangkok before bogota",
			osaka:     newUint64(0),
			amsterdam: newUint64(0),
			bogota:    newUint64(100),
			bangkok:   newUint64(99),
			wantErr:   true,
		},
		{name: "bpo before osaka", osaka: newUint64(10), bpo1: newUint64(5), wantErr: true},
		{
			// BPO2 cannot precede BPO1.
			name:    "bpo out of order",
			osaka:   newUint64(0),
			bpo1:    newUint64(20),
			bpo2:    newUint64(10),
			wantErr: true,
		},
		{name: "amsterdam before osaka", osaka: newUint64(10), amsterdam: newUint64(5), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := *MergedTestChainConfig
			config.OsakaTime = tt.osaka
			config.AmsterdamTime = tt.amsterdam
			config.BogotaTime = tt.bogota
			config.BangkokTime = tt.bangkok
			config.BPO1Time, config.BPO2Time = tt.bpo1, tt.bpo2
			config.BlobScheduleConfig = &BlobScheduleConfig{
				Cancun: DefaultCancunBlobConfig,
				Prague: DefaultPragueBlobConfig,
				BPO1:   DefaultBPO1BlobConfig,
				BPO2:   DefaultBPO2BlobConfig,
			}
			err := config.CheckConfigForkOrder()
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
