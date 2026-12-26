// Copyright 2023 The go-ethereum Authors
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

package utils

import (
	"bytes"
	"crypto/sha256"
	"io"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/internal/era"
	"github.com/ethereum/go-ethereum/internal/era/execdb"
	"github.com/ethereum/go-ethereum/internal/era/onedb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/triedb"
)

var (
	count uint64 = 128
	step  uint64 = 16
)

func TestHistoryImportAndExport(t *testing.T) {
	readFiles := func(t *testing.T, dir string) map[string]string {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		files := make(map[string]string)
		for _, entry := range entries {
			b, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			files[entry.Name()] = string(b)
		}
		return files
	}

	for _, tt := range []struct {
		name     string
		builder  func(io.Writer) era.Builder
		filename func(network string, epoch int, root common.Hash) string
		from     func(f era.ReadAtSeekCloser) (era.Era, error)
	}{
		{"era1", onedb.NewBuilder, onedb.Filename, onedb.From},
		{"ere", execdb.NewBuilder, execdb.Filename, execdb.From},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var (
				key, _  = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
				address = crypto.PubkeyToAddress(key.PublicKey)
				genesis = &core.Genesis{
					Config: params.TestChainConfig,
					Alloc:  types.GenesisAlloc{address: {Balance: big.NewInt(1000000000000000000)}},
				}
				signer = types.LatestSigner(genesis.Config)
			)

			// Generate chain.
			db, blocks, _ := core.GenerateChainWithGenesis(genesis, ethash.NewFaker(), int(count), func(i int, g *core.BlockGen) {
				if i == 0 {
					return
				}
				tx, err := types.SignNewTx(key, signer, &types.DynamicFeeTx{
					ChainID:    genesis.Config.ChainID,
					Nonce:      uint64(i - 1),
					GasTipCap:  common.Big0,
					GasFeeCap:  g.PrevBlock(0).BaseFee(),
					Gas:        50000,
					To:         &common.Address{0xaa},
					Value:      big.NewInt(int64(i)),
					Data:       nil,
					AccessList: nil,
				})
				if err != nil {
					t.Fatalf("error creating tx: %v", err)
				}
				g.AddTx(tx)
			})

			// Initialize BlockChain.
			chain, err := core.NewBlockChain(db, genesis, ethash.NewFaker(), nil)
			if err != nil {
				t.Fatalf("unable to initialize chain: %v", err)
			}
			if _, err := chain.InsertChain(blocks); err != nil {
				t.Fatalf("error inserting chain: %v", err)
			}

			// Make temp directory for era files.
			dir := t.TempDir()

			// Unrelated files do not prevent export and must be preserved.
			if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("keep me"), 0644); err != nil {
				t.Fatal(err)
			}

			// Export history to temp directory.
			if err := ExportHistory(chain, dir, 0, count, tt.builder, tt.filename); err != nil {
				t.Fatalf("error exporting history: %v", err)
			}

			if b, err := os.ReadFile(filepath.Join(dir, "notes.txt")); err != nil || string(b) != "keep me" {
				t.Fatalf("unrelated file changed: %q, %v", b, err)
			}

			for _, removeChecksums := range []bool{false, true} {
				name := "repeat-in-place"
				if removeChecksums {
					name = "repeat-without-checksums"
				}
				t.Run(name, func(t *testing.T) {
					dir := t.TempDir()
					if err := ExportHistory(chain, dir, 0, count/2, tt.builder, tt.filename); err != nil {
						t.Fatal(err)
					}
					if _, err := era.ReadDir(dir, "mainnet"); err != nil {
						t.Fatalf("first export cannot be read: %v", err)
					}
					if removeChecksums {
						if err := os.Remove(filepath.Join(dir, "checksums.txt")); err != nil {
							t.Fatal(err)
						}
					}
					before := readFiles(t, dir)
					if err := ExportHistory(chain, dir, 0, count, tt.builder, tt.filename); err == nil {
						t.Error("export into an existing archive directory succeeded")
					}
					if !maps.Equal(before, readFiles(t, dir)) {
						t.Fatal("failed export changed existing files or created new files")
					}
					if _, err := era.ReadDir(dir, "mainnet"); err != nil {
						t.Fatalf("original export can no longer be read: %v", err)
					}
				})
			}

			// Disjoint epochs and the other archive format are also unsafe:
			// exporting would replace the directory's checksum list.
			for _, name := range []string{
				"checksums.txt",
				onedb.Filename("mainnet", 1, common.Hash{1}),
				execdb.Filename("mainnet", 1, common.Hash{1}),
			} {
				t.Run(name, func(t *testing.T) {
					dir := t.TempDir()
					if err := os.WriteFile(filepath.Join(dir, name), []byte("keep me"), 0644); err != nil {
						t.Fatal(err)
					}
					before := readFiles(t, dir)
					if err := ExportHistory(chain, dir, 0, count, tt.builder, tt.filename); err == nil {
						t.Error("export with existing history files succeeded")
					} else if !strings.Contains(err.Error(), name) {
						t.Errorf("error %q does not identify existing file %q", err, name)
					}
					if !maps.Equal(before, readFiles(t, dir)) {
						t.Fatal("failed export changed existing files or created new files")
					}
				})
			}

			// Read checksums.
			checksumsFile := filepath.Join(dir, "checksums.txt")
			b, err := os.ReadFile(checksumsFile)
			if err != nil {
				t.Fatalf("failed to read checksums: %v", err)
			}

			// Add a trailing newline to ensure checksum handling is defensive.
			_ = os.WriteFile(checksumsFile, append(b, '\n'), 0644)
			checksums := strings.Split(string(b), "\n")

			// Verify each Era.
			entries, _ := era.ReadDir(dir, "mainnet")
			for i, filename := range entries {
				func() {
					f, err := os.Open(filepath.Join(dir, filename))
					if err != nil {
						t.Fatalf("error opening era file: %v", err)
					}
					var (
						h   = sha256.New()
						buf = bytes.NewBuffer(nil)
					)
					if _, err := io.Copy(h, f); err != nil {
						t.Fatalf("unable to recalculate checksum: %v", err)
					}
					if got, want := common.BytesToHash(h.Sum(buf.Bytes()[:])).Hex(), checksums[i]; got != want {
						t.Fatalf("checksum %d does not match: got %s, want %s", i, got, want)
					}
					e, err := tt.from(f)
					if err != nil {
						t.Fatalf("error opening era: %v", err)
					}
					defer e.Close()
					it, err := e.Iterator()
					if err != nil {
						t.Fatalf("error making era reader: %v", err)
					}
					for j := 0; it.Next(); j++ {
						n := i*int(step) + j
						if it.Error() != nil {
							t.Fatalf("error reading block entry %d: %v", n, it.Error())
						}
						block, receipts, err := it.BlockAndReceipts()
						if err != nil {
							t.Fatalf("error reading block entry %d: %v", n, err)
						}
						want := chain.GetBlockByNumber(uint64(n))
						if want, got := uint64(n), block.NumberU64(); want != got {
							t.Fatalf("blocks out of order: want %d, got %d", want, got)
						}
						if want.Hash() != block.Hash() {
							t.Fatalf("block hash mismatch %d: want %s, got %s", n, want.Hash().Hex(), block.Hash().Hex())
						}
						if got := types.DeriveSha(block.Transactions(), trie.NewStackTrie(nil)); got != want.TxHash() {
							t.Fatalf("tx hash %d mismatch: want %s, got %s", n, want.TxHash(), got)
						}
						if got := types.CalcUncleHash(block.Uncles()); got != want.UncleHash() {
							t.Fatalf("uncle hash %d mismatch: want %s, got %s", n, want.UncleHash(), got)
						}
						if got := types.DeriveSha(receipts, trie.NewStackTrie(nil)); got != want.ReceiptHash() {
							t.Fatalf("receipt root %d mismatch: want %s, got %s", n, want.ReceiptHash(), got)
						}
					}
				}()
			}

			// Now import Era.
			db2, err := rawdb.Open(rawdb.NewMemoryDatabase(), rawdb.OpenOptions{})
			if err != nil {
				panic(err)
			}
			t.Cleanup(func() {
				db2.Close()
			})

			genesis.MustCommit(db2, triedb.NewDatabase(db2, triedb.HashDefaults))
			imported, err := core.NewBlockChain(db2, genesis, ethash.NewFaker(), nil)
			if err != nil {
				t.Fatalf("unable to initialize chain: %v", err)
			}
			if err := ImportHistory(imported, dir, "mainnet", tt.from); err != nil {
				t.Fatalf("failed to import chain: %v", err)
			}
			if have, want := imported.CurrentHeader(), chain.CurrentHeader(); have.Hash() != want.Hash() {
				t.Fatalf("imported chain does not match expected, have (%d, %s) want (%d, %s)", have.Number, have.Hash(), want.Number, want.Hash())
			}
		})
	}
}
