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
	"encoding/json"
	"math"
	"math/big"
	"reflect"
	"testing"
	"time"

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

func TestEIP8355Rules(t *testing.T) {
	for _, test := range []struct {
		name      string
		time      uint64
		merge     bool
		configure func(*ChainConfig)
		want      bool
	}{
		{name: "before", time: 199, merge: true},
		{name: "at activation", time: 200, merge: true, want: true},
		{name: "after", time: 201, merge: true, want: true},
		{name: "not merged", time: 200},
		{name: "unset", time: 200, merge: true, configure: func(c *ChainConfig) { c.EIP8355Time = nil }},
		{name: "without Osaka", time: 200, merge: true, configure: func(c *ChainConfig) { c.OsakaTime = nil }},
		{name: "before Osaka", time: 200, merge: true, configure: func(c *ChainConfig) { c.OsakaTime = newUint64(300) }},
		{name: "without London", time: 200, merge: true, configure: func(c *ChainConfig) { c.LondonBlock = nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := ChainConfig{LondonBlock: new(big.Int), OsakaTime: newUint64(100), EIP8355Time: newUint64(200)}
			if test.configure != nil {
				test.configure(&config)
			}
			require.Equal(t, test.want, config.Rules(big.NewInt(0), test.merge, test.time).IsEIP8355)
		})
	}
}

func TestEIP8355Compatible(t *testing.T) {
	for _, test := range []struct {
		name        string
		stored, new *uint64
		head        uint64
		conflict    bool
	}{
		{name: "unset", head: 300},
		{name: "unchanged", stored: newUint64(200), new: newUint64(200), head: 300},
		{name: "reschedule future", stored: newUint64(200), new: newUint64(300), head: 199},
		{name: "reschedule active", stored: newUint64(200), new: newUint64(300), head: 200, conflict: true},
		{name: "disable active", stored: newUint64(200), head: 300, conflict: true},
		{name: "enable in past", new: newUint64(200), head: 300, conflict: true},
		{name: "schedule future", new: newUint64(300), head: 200},
	} {
		t.Run(test.name, func(t *testing.T) {
			stored, next := ChainConfig{EIP8355Time: test.stored}, ChainConfig{EIP8355Time: test.new}
			err := stored.CheckCompatible(&next, 0, test.head)
			if !test.conflict {
				require.Nil(t, err)
				return
			}
			require.NotNil(t, err)
			require.Equal(t, "EIP-8355 fork timestamp", err.What)
			require.Equal(t, uint64(199), err.RewindToTime)
		})
	}
}

func TestEIP8355ForkOrder(t *testing.T) {
	for _, test := range []struct {
		name        string
		osaka, time *uint64
		wantErr     bool
	}{
		{name: "disabled", osaka: newUint64(100)},
		{name: "missing Osaka", time: newUint64(200), wantErr: true},
		{name: "before Osaka", osaka: newUint64(100), time: newUint64(99), wantErr: true},
		{name: "with Osaka", osaka: newUint64(100), time: newUint64(100)},
		{name: "after Osaka", osaka: newUint64(100), time: newUint64(200)},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := *MergedTestChainConfig
			config.OsakaTime, config.EIP8355Time = test.osaka, test.time
			if test.wantErr {
				require.Error(t, config.CheckConfigForkOrder())
			} else {
				require.NoError(t, config.CheckConfigForkOrder())
			}
		})
	}
}

func TestEIP8355Config(t *testing.T) {
	for name, config := range map[string]*ChainConfig{
		"mainnet":  MainnetChainConfig,
		"sepolia":  SepoliaChainConfig,
		"hoodi":    HoodiChainConfig,
		"bloatnet": BloatnetChainConfig,
	} {
		t.Run(name, func(t *testing.T) {
			require.Nil(t, config.EIP8355Time)
			require.False(t, config.Rules(big.NewInt(math.MaxInt64), true, math.MaxUint64).IsEIP8355)
		})
	}
	config := ChainConfig{LondonBlock: new(big.Int), OsakaTime: newUint64(100), EIP8355Time: newUint64(200)}
	encoded, err := json.Marshal(&config)
	require.NoError(t, err)
	var restored ChainConfig
	require.NoError(t, json.Unmarshal(encoded, &restored))
	require.Equal(t, config.EIP8355Time, restored.EIP8355Time)
	require.True(t, restored.Rules(big.NewInt(0), true, 200).IsEIP8355)

	// The experimental extension does not change Engine API's named-fork selection.
	without := config
	without.EIP8355Time = nil
	require.Equal(t, without.LatestFork(200), config.LatestFork(200))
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
		name                     string
		osaka, amsterdam, bogota *uint64
		bpo1, bpo2, bpo3, bpo4   *uint64
		wantErr                  bool
	}{
		{name: "bpo3 before amsterdam", osaka: newUint64(0), bpo1: newUint64(0), bpo2: newUint64(0), bpo3: newUint64(10), amsterdam: newUint64(20), wantErr: true},
		{name: "bpo2 before amsterdam", osaka: newUint64(0), bpo1: newUint64(0), bpo2: newUint64(10), amsterdam: newUint64(20)},
		{name: "bpo after amsterdam", osaka: newUint64(0), bpo1: newUint64(0), bpo2: newUint64(0), amsterdam: newUint64(0), bpo3: newUint64(15000)},
		{name: "bpo transition after amsterdam", osaka: newUint64(0), amsterdam: newUint64(0), bpo3: newUint64(0), bpo4: newUint64(15000)},
		{name: "bpo with bogota", osaka: newUint64(0), bpo1: newUint64(0), bpo2: newUint64(0), amsterdam: newUint64(0), bogota: newUint64(100), bpo3: newUint64(100)},
		{name: "bpo before osaka", osaka: newUint64(10), bpo1: newUint64(5), wantErr: true},
		{name: "bpo out of order", osaka: newUint64(0), bpo3: newUint64(20), bpo4: newUint64(10), wantErr: true},
		{name: "amsterdam before osaka", osaka: newUint64(10), amsterdam: newUint64(5), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := *MergedTestChainConfig
			config.OsakaTime = tt.osaka
			config.AmsterdamTime = tt.amsterdam
			config.BogotaTime = tt.bogota
			config.BPO1Time, config.BPO2Time, config.BPO3Time, config.BPO4Time = tt.bpo1, tt.bpo2, tt.bpo3, tt.bpo4
			config.BlobScheduleConfig = &BlobScheduleConfig{
				Cancun: DefaultCancunBlobConfig,
				Prague: DefaultPragueBlobConfig,
				BPO1:   DefaultBPO1BlobConfig,
				BPO2:   DefaultBPO2BlobConfig,
				BPO3:   DefaultBPO3BlobConfig,
				BPO4:   DefaultBPO4BlobConfig,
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
