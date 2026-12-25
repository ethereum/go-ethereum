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

package speculative

import (
	"errors"
	"math/big"
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// TestRecorderStateDBMethods checks vm.StateDB's methods against the ones the
// recorder was written for. The recorder embeds a StateDB, so a method added to
// the interface would reach the state unrecorded.
func TestRecorderStateDBMethods(t *testing.T) {
	// The methods reading or writing state that other transactions share.
	recorded := []string{
		"AddBalance", "CreateAccount", "Empty", "Exist", "GetBalance",
		"GetCode", "GetCodeHash", "GetCodeSize", "GetNonce", "GetState",
		"GetStateAndCommittedState", "Prepare", "SelfDestruct", "SetCode",
		"SetNonce", "SetPendingDelegation", "SetState", "SubBalance",
	}
	// The methods left to the StateDB: they act within the transaction, only
	// load the account (Touch) or flag it (CreateContract), or write the code
	// that SetPendingDelegation recorded (ApplyPendingDelegations).
	embedded := []string{
		"AddAddressToAccessList", "AddLog", "AddPreimage", "AddRefund",
		"AddSlotToAccessList", "AddressInAccessList", "ApplyPendingDelegations",
		"CreateContract", "Finalise", "GetPendingDelegation", "GetRefund",
		"GetTransientState", "HasSelfDestructed", "IsNewContract",
		"RevertToSnapshot", "SetTransientState", "SetTxContext",
		"SlotInAccessList", "Snapshot", "SubRefund", "Touch", "Witness",
	}
	var (
		iface    = reflect.TypeFor[vm.StateDB]()
		promoted = reflect.TypeFor[Recorder]() // holds the embedded StateDB's methods only
		reviewed = make(map[string]bool)
	)
	for _, name := range recorded {
		reviewed[name] = true
		if _, ok := promoted.MethodByName(name); ok {
			t.Errorf("Recorder doesn't record %s", name)
		}
	}
	for _, name := range embedded {
		reviewed[name] = true
		if _, ok := promoted.MethodByName(name); !ok {
			t.Errorf("Recorder overrides %s, listed as left to the StateDB", name)
		}
	}
	for i := range iface.NumMethod() {
		name := iface.Method(i).Name
		if !reviewed[name] {
			t.Errorf("vm.StateDB has a method the recorder wasn't written for: %s", name)
		}
		delete(reviewed, name)
	}
	for name := range reviewed {
		t.Errorf("vm.StateDB no longer has %s", name)
	}
}

// TestRecorderPendingDelegation checks that the code an EIP-7851 delegation
// writes when the transaction applies it is in the execution's result.
func TestRecorderPendingDelegation(t *testing.T) {
	var (
		db     = state.NewDatabaseForTesting()
		addr   = common.Address{0xaa}
		target = common.Address{0xbb}
	)
	sdb, _ := state.New(types.EmptyRootHash, db)
	reader, _ := db.Reader(types.EmptyRootHash)
	rec := NewRecorder(sdb, reader, common.Address{})
	rec.SetPendingDelegation(addr, target)
	rec.ApplyPendingDelegations()
	sdb.Finalise(params.MergedTestChainConfig.Rules(common.Big0, true, 0))
	res, err := rec.Result()
	if err != nil {
		t.Fatal(err)
	}
	want := HashValue(crypto.Keccak256Hash(types.AddressToEIP7851Delegation(target)))
	if have := res.writes[Key{Addr: addr, Field: Code}]; have != want {
		t.Errorf("code: have %x, want %x", have, want)
	}
}

// TestUpfrontCost checks UpfrontCost against the balance the state
// transition's gas purchase requires: a sender with one wei less can't buy the
// gas, and one with UpfrontCost can.
func TestUpfrontCost(t *testing.T) {
	amsterdam := *params.MergedTestChainConfig
	amsterdam.AmsterdamTime = new(uint64)

	key, _ := crypto.GenerateKey()
	sender := crypto.PubkeyToAddress(key.PublicKey)
	to := common.Address{0xaa}
	for _, config := range []*params.ChainConfig{params.MergedTestChainConfig, &amsterdam} {
		signer := types.LatestSigner(config)
		for _, inner := range []types.TxData{
			&types.LegacyTx{
				Gas: 50_000, GasPrice: big.NewInt(3 * params.GWei), To: &to,
			},
			&types.DynamicFeeTx{
				ChainID: config.ChainID, Gas: 50_000, To: &to, Value: big.NewInt(params.Ether),
				GasFeeCap: big.NewInt(3 * params.GWei), GasTipCap: big.NewInt(params.GWei),
			},
			&types.BlobTx{
				ChainID: uint256.MustFromBig(config.ChainID), Gas: 50_000, To: to, Value: uint256.NewInt(params.GWei),
				GasFeeCap: uint256.NewInt(3 * params.GWei), GasTipCap: uint256.NewInt(params.GWei),
				BlobFeeCap: uint256.NewInt(5), BlobHashes: []common.Hash{{0x01}},
			},
		} {
			tx := types.MustSignNewTx(key, signer, inner)
			need := UpfrontCost(tx)
			for _, balance := range []*uint256.Int{new(uint256.Int).SubUint64(need, 1), need} {
				sdb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
				sdb.SetBalance(sender, balance, tracing.BalanceChangeUnspecified)
				sdb.SetBalance(to, uint256.NewInt(1), tracing.BalanceChangeUnspecified)
				blockCtx := vm.BlockContext{
					CanTransfer:      core.CanTransfer,
					Transfer:         core.Transfer,
					GetHash:          func(uint64) common.Hash { return common.Hash{} },
					BlockNumber:      common.Big1,
					Difficulty:       common.Big0,
					BaseFee:          big.NewInt(params.GWei),
					BlobBaseFee:      big.NewInt(1),
					GasLimit:         30_000_000,
					Random:           &common.Hash{},
					CostPerStateByte: params.CostPerStateByte,
				}
				msg, err := core.TransactionToMessage(tx, signer, blockCtx.BaseFee)
				if err != nil {
					t.Fatal(err)
				}
				evm := vm.NewEVM(blockCtx, sdb, config, vm.Config{})
				_, err = core.ApplyMessage(evm, msg, core.NewGasPool(blockCtx.GasLimit))
				if balance == need && err != nil {
					t.Errorf("type %d, amsterdam %v: balance UpfrontCost: %v", tx.Type(), config.AmsterdamTime != nil, err)
				}
				if balance != need && !errors.Is(err, core.ErrInsufficientFunds) {
					t.Errorf("type %d, amsterdam %v: balance UpfrontCost - 1: err %v, want %v", tx.Type(), config.AmsterdamTime != nil, err, core.ErrInsufficientFunds)
				}
			}
		}
	}
}
