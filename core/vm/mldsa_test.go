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

package vm

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/cloudflare/circl/sign"
	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// Sizes and gas values are deliberately independent of the implementation:
// EIP-8355 at ethereum/EIPs@542e62eb129517130b7facc52bbb9a1f333c711e.
var mldsaTestParameters = []struct {
	set                    uint
	address                common.Address
	keySize, signatureSize int
	baseGas                uint64
	scheme                 sign.Scheme
}{
	{44, common.HexToAddress("12"), 1312, 2420, 6500, mldsa44.Scheme()},
	{65, common.HexToAddress("13"), 1952, 3309, 9000, mldsa65.Scheme()},
	{87, common.HexToAddress("14"), 2592, 4627, 13500, mldsa87.Scheme()},
}

func loadMLDSAVectors(tb testing.TB) []precompiledTest {
	tb.Helper()
	data, err := os.ReadFile("testdata/precompiles/mldsa_eip8355.json")
	if err != nil {
		tb.Fatal(err)
	}
	// Keep the copied upstream asset identifiable, including its original bytes.
	const sourceHash = "ca3bdf2cf5e576e1787d881162c88e3192c19e352eb487644a1453148fcdff5b"
	if got := fmt.Sprintf("%x", sha256.Sum256(data)); got != sourceHash {
		tb.Fatalf("EIP-8355 vector asset SHA256: have %s, want %s", got, sourceHash)
	}
	var vectors []precompiledTest
	if err := json.Unmarshal(data, &vectors); err != nil {
		tb.Fatal(err)
	}
	if len(vectors) != 60 {
		tb.Fatalf("EIP-8355 vector count: have %d, want 60", len(vectors))
	}
	return vectors
}

func TestPrecompiledMLDSAVectors(t *testing.T) {
	var counts [3]int
	for _, vector := range loadMLDSAVectors(t) {
		index := 0 // The asset's final short-input case is for ML-DSA-44.
		switch {
		case strings.HasPrefix(vector.Name, "wycheproof/mldsa_44_"):
			counts[0]++
		case strings.HasPrefix(vector.Name, "wycheproof/mldsa_65_"):
			index = 1
			counts[1]++
		case strings.HasPrefix(vector.Name, "wycheproof/mldsa_87_"):
			index = 2
			counts[2]++
		case vector.Name != "input shorter than PK_LEN + SIG_LEN":
			t.Fatalf("unrecognized EIP-8355 vector %q", vector.Name)
		}
		address := mldsaTestParameters[index].address.Hex()
		testPrecompiled(address, vector, t)
		testPrecompiledOOG(address, vector, t)
	}
	if counts != [3]int{19, 19, 21} {
		t.Fatalf("parameter-set vector counts: have %v, want [19 19 21]", counts)
	}
}

func mldsaTestInput(tb testing.TB, scheme sign.Scheme, message []byte, context string) []byte {
	tb.Helper()
	// Deterministic keys and signatures make failures reproducible.
	seed := make([]byte, scheme.SeedSize())
	publicKey, privateKey := scheme.DeriveKey(seed)
	key, err := publicKey.MarshalBinary()
	if err != nil {
		tb.Fatal(err)
	}
	signature := scheme.Sign(privateKey, message, &sign.SignatureOpts{Context: context})
	input := make([]byte, 0, len(key)+len(signature)+len(message))
	input = append(input, key...)
	input = append(input, signature...)
	return append(input, message...)
}

func TestPrecompiledMLDSAGas(t *testing.T) {
	for _, parameter := range mldsaTestParameters {
		t.Run(fmt.Sprint(parameter.set), func(t *testing.T) {
			p := &mldsaVerify{parameterSet: parameter.set}
			for _, test := range []struct {
				messageLen int
				wordGas    uint64
			}{{0, 0}, {1, 6}, {31, 6}, {32, 6}, {33, 12}, {1024, 192}} {
				t.Run(fmt.Sprint(test.messageLen), func(t *testing.T) {
					input := mldsaTestInput(t, parameter.scheme, make([]byte, test.messageLen), "")
					wantGas := parameter.baseGas + test.wordGas
					if got := p.RequiredGas(input); got != wantGas {
						t.Fatalf("gas: have %d, want %d", got, wantGas)
					}
					before := bytes.Clone(input)
					output, remaining, err := RunPrecompiledContract(nil, p, parameter.address, input, NewGasBudget(wantGas, 0), nil, params.Rules{}, nil)
					if err != nil || !bytes.Equal(output, common.LeftPadBytes([]byte{1}, 32)) {
						t.Fatalf("exact gas: output %x, error %v", output, err)
					}
					if remaining.ExecutionGas != 0 || remaining.UsedExecutionGas != wantGas || remaining.StateGas != 0 || remaining.UsedStateGas != 0 {
						t.Fatalf("incorrect exact-gas accounting: %v", remaining)
					}
					if _, _, err := RunPrecompiledContract(nil, p, parameter.address, input, NewGasBudget(wantGas-1, 0), nil, params.Rules{}, nil); err != ErrOutOfGas {
						t.Fatalf("one gas short: have %v, want %v", err, ErrOutOfGas)
					}
					if !bytes.Equal(input, before) {
						t.Fatal("precompile modified its input")
					}
				})
			}
		})
	}
}

func TestPrecompiledMLDSAInvalidInputs(t *testing.T) {
	for _, parameter := range mldsaTestParameters {
		t.Run(fmt.Sprint(parameter.set), func(t *testing.T) {
			p := &mldsaVerify{parameterSet: parameter.set}
			for _, size := range []int{0, parameter.keySize - 1, parameter.keySize + parameter.signatureSize - 1} {
				input := make([]byte, size)
				if got := p.RequiredGas(input); got != parameter.baseGas {
					t.Fatalf("short input gas: have %d, want %d", got, parameter.baseGas)
				}
				output, remaining, err := RunPrecompiledContract(nil, p, parameter.address, input, NewGasBudget(parameter.baseGas, 0), nil, params.Rules{}, nil)
				if err != nil || !bytes.Equal(output, make([]byte, 32)) || remaining.ExecutionGas != 0 {
					t.Fatalf("short input (%d bytes): output %x, remaining %v, error %v", size, output, remaining, err)
				}
			}
			message := []byte("EIP-8355 empty-context verification")
			for name, input := range map[string][]byte{
				"nonempty context": mldsaTestInput(t, parameter.scheme, message, "application context"),
				"appended message": append(mldsaTestInput(t, parameter.scheme, nil, ""), 1),
			} {
				t.Run(name, func(t *testing.T) {
					output, err := p.Run(input)
					if err != nil || !bytes.Equal(output, make([]byte, 32)) {
						t.Fatalf("output %x, error %v", output, err)
					}
				})
			}
		})
	}
}

func TestMLDSAEVMActivation(t *testing.T) {
	for _, fork := range []string{"osaka", "amsterdam", "bogota"} {
		for _, parameter := range mldsaTestParameters {
			t.Run(fmt.Sprintf("%s/%d", fork, parameter.set), func(t *testing.T) {
				config := *params.MergedTestChainConfig
				activation := uint64(100)
				config.EIP8355Time = &activation
				if fork == "amsterdam" || fork == "bogota" {
					config.AmsterdamTime = new(uint64)
				}
				if fork == "bogota" {
					config.BogotaTime = new(uint64)
				}
				input := mldsaTestInput(t, parameter.scheme, []byte("real EVM dispatch"), "")
				for _, timestamp := range []uint64{99, 100, 101} {
					t.Run(fmt.Sprint(timestamp), func(t *testing.T) {
						statedb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
						if err != nil {
							t.Fatal(err)
						}
						ctx := BlockContext{BlockNumber: big.NewInt(0), Time: timestamp, Random: new(common.Hash)}
						evm := NewEVM(ctx, statedb, &config, Config{})
						rules := config.Rules(ctx.BlockNumber, true, timestamp)
						active := timestamp >= activation
						if _, present := ActivePrecompiledContracts(rules)[parameter.address]; present != active {
							t.Fatalf("public precompile map: have %v, want %v", present, active)
						}
						warm := false
						for _, address := range ActivePrecompiles(rules) {
							warm = warm || address == parameter.address
						}
						if warm != active {
							t.Fatalf("precompile warm list: have %v, want %v", warm, active)
						}
						// Exercise NewEVM's private registry through an actual contract's
						// STATICCALL, not only the exported registry helper.
						wrapper := common.HexToAddress("1000")
						outputOffset := uint16(len(input))
						code := []byte{
							byte(CALLDATASIZE), byte(PUSH0), byte(PUSH0), byte(CALLDATACOPY),
							byte(PUSH1), 32, byte(PUSH2), byte(outputOffset >> 8), byte(outputOffset),
							byte(CALLDATASIZE), byte(PUSH0), byte(PUSH1), parameter.address[19],
							byte(PUSH3), 1, 0x86, 0xa0, byte(STATICCALL), byte(POP),
							byte(PUSH1), 32, byte(PUSH2), byte(outputOffset >> 8), byte(outputOffset), byte(RETURN),
						}
						statedb.CreateAccount(wrapper)
						statedb.SetCode(wrapper, code, tracing.CodeChangeUnspecified)
						statedb.Prepare(rules, common.Address{}, common.Address{}, &wrapper, ActivePrecompiles(rules), nil)
						output, _, err := evm.StaticCall(common.Address{}, wrapper, input, NewGasBudget(1_000_000, 0))
						want := make([]byte, 32)
						if active {
							want[31] = 1
						}
						if err != nil || !bytes.Equal(output, want) {
							t.Fatalf("contract STATICCALL output %x, want %x, error %v", output, want, err)
						}
						if active {
							invalid := bytes.Clone(input)
							invalid[parameter.keySize] ^= 1
							output, _, err := evm.StaticCall(common.Address{}, wrapper, invalid, NewGasBudget(1_000_000, 0))
							if err != nil || !bytes.Equal(output, make([]byte, 32)) {
								t.Fatalf("invalid signature must return false without reverting: output %x, error %v", output, err)
							}
						}
					})
				}
			})
		}
	}
}

func TestMLDSARegistryIsolation(t *testing.T) {
	baseline := params.Rules{IsMerge: true, IsOsaka: true}
	enabled := baseline
	enabled.IsEIP8355 = true
	registry := activePrecompiledContracts(enabled)
	if registry == activePrecompiledContracts(baseline) {
		t.Fatal("experimental and Osaka precompiles share a cache identity")
	}
	if registry != activePrecompiledContracts(enabled) {
		t.Fatal("experimental precompile cache identity is unstable")
	}
	for _, parameter := range mldsaTestParameters {
		if _, present := (*activePrecompiledContracts(baseline))[parameter.address]; present {
			t.Fatalf("experimental address %v leaked into Osaka", parameter.address)
		}
		if _, present := (*registry)[parameter.address]; !present {
			t.Fatalf("experimental address %v missing from private registry", parameter.address)
		}
		public := ActivePrecompiledContracts(enabled)
		delete(public, parameter.address)
		if _, present := (*registry)[parameter.address]; !present {
			t.Fatalf("mutating public registry changed private address %v", parameter.address)
		}
	}
}

func BenchmarkPrecompiledMLDSAVerify(b *testing.B) {
	for _, parameter := range mldsaTestParameters {
		for _, messageLen := range []int{0, 32, 1024, 16384} {
			for _, valid := range []bool{true, false} {
				b.Run(fmt.Sprintf("%d/%d/valid=%v", parameter.set, messageLen, valid), func(b *testing.B) {
					input := mldsaTestInput(b, parameter.scheme, make([]byte, messageLen), "")
					want := make([]byte, 32)
					if valid {
						want[31] = 1
					} else {
						// A challenge mismatch reaches the matrix/NTT verification work.
						input[parameter.keySize] ^= 1
					}
					p := &mldsaVerify{parameterSet: parameter.set}
					gas := p.RequiredGas(input)
					b.ReportAllocs()
					for b.Loop() {
						output, _, err := RunPrecompiledContract(nil, p, parameter.address, input, NewGasBudget(gas, 0), nil, params.Rules{}, nil)
						if err != nil || !bytes.Equal(output, want) {
							b.Fatalf("output %x, want %x, error %v", output, want, err)
						}
					}
					b.ReportMetric(float64(gas), "gas/op")
				})
			}
		}
	}
}

func FuzzPrecompiledMLDSA(f *testing.F) {
	for i, parameter := range mldsaTestParameters {
		f.Add(uint8(i), []byte{})
		f.Add(uint8(i), mldsaTestInput(f, parameter.scheme, []byte("fuzz seed"), ""))
	}
	f.Fuzz(func(t *testing.T, index uint8, input []byte) {
		parameter := mldsaTestParameters[int(index)%len(mldsaTestParameters)]
		before := bytes.Clone(input)
		output, err := (&mldsaVerify{parameterSet: parameter.set}).Run(input)
		if err != nil || len(output) != 32 || (!bytes.Equal(output, make([]byte, 32)) && !bytes.Equal(output, common.LeftPadBytes([]byte{1}, 32))) {
			t.Fatalf("unexpected output %x, error %v", output, err)
		}
		if !bytes.Equal(input, before) {
			t.Fatal("precompile modified its input")
		}
	})
}
