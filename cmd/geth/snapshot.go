// Copyright 2021 The go-ethereum Authors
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

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/cmd/utils"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/urfave/cli/v2"
)

var (
	snapshotCommand = &cli.Command{
		Name:        "snapshot",
		Usage:       "A set of commands based on the snapshot",
		Description: "",
		Subcommands: []*cli.Command{
			{
				Name:      "verify-state",
				Usage:     "Recalculate state hash based on the snapshot for verification",
				ArgsUsage: "<root>",
				Action:    verifyState,
				Flags:     slices.Concat(utils.NetworkFlags, utils.DatabaseFlags),
				Description: `
geth snapshot verify-state <state-root>
will traverse the whole accounts and storages set based on the specified
snapshot and recalculate the root hash of state for verification.
In other words, this command does the snapshot to trie conversion.
`,
			},
			{
				Name:      "generate-trie",
				Usage:     "Benchmark trie generation on an imported flat-state database",
				ArgsUsage: "[<root>]",
				Action:    benchGenerateTrie,
				Flags: slices.Concat(utils.NetworkFlags, utils.DatabaseFlags, []cli.Flag{
					&cli.StringFlag{
						Name:    "output",
						Aliases: []string{"checkpoint"},
						Usage:   "New directory for the benchmark database (default: a temporary directory next to chaindata)",
					},
					&cli.BoolFlag{
						Name:  "keep",
						Usage: "Keep the benchmark database after the run",
					},
					&cli.BoolFlag{
						Name:  "ingest",
						Usage: "Use SST ingestion for trie generation",
						Value: true,
					},
					&cli.BoolFlag{
						Name:  "pprof",
						Usage: "Serve pprof profiles on localhost:6060 (block + mutex profiles enabled)",
					},
				}),
				Description: `
geth snapshot generate-trie [<root>]

Imports flat accounts and storage from read-only chaindata into a fresh
Pebble v2 database, then benchmarks trie generation in place. Import and
generation are timed separately. The output is removed on exit unless
--keep is set. Defaults to the snapshot root if <root> is not given.
Use --ingest=false to benchmark ordinary batch writes for trie generation.
`,
			},
			{
				Name:   "check-dangling-storage",
				Usage:  "Check for dangling storage in the persistent snapshot",
				Action: checkDanglingStorage,
				Flags:  slices.Concat(utils.NetworkFlags, utils.DatabaseFlags),
				Description: `
geth snapshot check-dangling-storage verifies that all storage in the persistent
snapshot has a corresponding account.
`,
			},
			{
				Name:      "inspect-account",
				Usage:     "Inspect an account in the persistent snapshot",
				ArgsUsage: "<address | hash>",
				Action:    checkAccount,
				Flags:     slices.Concat(utils.NetworkFlags, utils.DatabaseFlags),
				Description: `
geth snapshot inspect-account <address | hash> displays the account and storage
from the persistent snapshot.
`,
			},
			{
				Name:      "traverse-state",
				Usage:     "Traverse the state with given root hash and perform quick verification",
				ArgsUsage: "<root>",
				Action:    traverseState,
				Flags: slices.Concat([]cli.Flag{
					utils.AccountFlag,
				}, utils.NetworkFlags, utils.DatabaseFlags),
				Description: `
geth snapshot traverse-state <state-root>
will traverse the whole state from the given state root and will abort if any
referenced trie node or contract code is missing. This command can be used for
state integrity verification. The default checking target is the HEAD state.

If --account is specified, only the storage trie of that account is traversed.
`,
			},
			{
				Name:      "traverse-rawstate",
				Usage:     "Traverse the state with given root hash and perform detailed verification",
				ArgsUsage: "<root>",
				Action:    traverseRawState,
				Flags: slices.Concat([]cli.Flag{
					utils.AccountFlag,
				}, utils.NetworkFlags, utils.DatabaseFlags),
				Description: `
geth snapshot traverse-rawstate <state-root>
will traverse the whole state from the given root and will abort if any referenced
trie node or contract code is missing. This command can be used for state integrity
verification. The default checking target is the HEAD state. It's basically identical
to traverse-state, but the check granularity is smaller.

If --account is specified, only the storage trie of that account is traversed.
`,
			},
			{
				Name:      "dump",
				Usage:     "Dump a specific block from storage (same as 'geth dump' but using snapshots)",
				ArgsUsage: "[? <blockHash> | <blockNum>]",
				Action:    dumpState,
				Flags: slices.Concat([]cli.Flag{
					utils.ExcludeCodeFlag,
					utils.ExcludeStorageFlag,
					utils.StartKeyFlag,
					utils.DumpLimitFlag,
				}, utils.NetworkFlags, utils.DatabaseFlags),
				Description: `
This command is semantically equivalent to 'geth dump', but uses the snapshots
as the backend data source, making this command a lot faster.

The argument is interpreted as block number or hash. If none is provided, the latest
block is used.
`,
			},
			{
				Action:    snapshotExportPreimages,
				Name:      "export-preimages",
				Usage:     "Export the preimage in snapshot enumeration order",
				ArgsUsage: "<dumpfile> [<root>]",
				Flags:     utils.DatabaseFlags,
				Description: `
The export-preimages command exports hash preimages to a flat file, in exactly
the expected order for the overlay tree migration.
`,
			},
		},
	}
)

func verifyState(ctx *cli.Context) error {
	stack, _ := makeConfigNode(ctx)
	defer stack.Close()

	chaindb := utils.MakeChainDatabase(ctx, stack, true)
	defer chaindb.Close()

	headBlock := rawdb.ReadHeadBlock(chaindb)
	if headBlock == nil {
		log.Error("Failed to load head block")
		return errors.New("no head block")
	}
	triedb := utils.MakeTrieDatabase(ctx, stack, chaindb, false, true, false)
	defer triedb.Close()

	var (
		err  error
		root = headBlock.Root()
	)
	if ctx.NArg() == 1 {
		root, err = parseRoot(ctx.Args().First())
		if err != nil {
			log.Error("Failed to resolve state root", "err", err)
			return err
		}
	}
	if err := triedb.VerifyState(root); err != nil {
		log.Error("Failed to verify state", "root", root, "err", err)
		return err
	}
	log.Info("Verified the state", "root", root)
	return nil
}

// benchGenerateTrie imports flat state, then times generation in the new database.
func benchGenerateTrie(ctx *cli.Context) error {
	stack, _ := makeConfigNode(ctx)
	defer stack.Close()

	if ctx.Bool("pprof") {
		runtime.SetBlockProfileRate(1)
		runtime.SetMutexProfileFraction(1)
		go func() {
			log.Info("pprof listening", "addr", ":6060")
			if err := http.ListenAndServe(":6060", nil); err != nil {
				log.Warn("pprof server stopped", "err", err)
			}
		}()
	}

	// Resolve source chaindata path (handles network-specific subdirs).
	srcDir := stack.ResolvePath("chaindata")
	if fi, err := os.Stat(srcDir); err != nil {
		return fmt.Errorf("chaindata not found at %s: %w", srcDir, err)
	} else if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", srcDir)
	}

	source := utils.MakeChainDatabase(ctx, stack, true)
	defer func() {
		if source != nil {
			source.Close()
		}
	}()

	if _, err := rawdb.ParseStateScheme(ctx.String(utils.StateSchemeFlag.Name), source); err != nil {
		return err
	}

	// The snapshot root identifies the flat state. Use the head as a fallback.
	var (
		root common.Hash
		err  error
	)
	if ctx.NArg() == 1 {
		root, err = parseRoot(ctx.Args().First())
		if err != nil {
			return err
		}
	} else if root = rawdb.ReadSnapshotRoot(source); root != (common.Hash{}) {
		log.Info("using snapshot root", "root", root)
	} else if head := rawdb.ReadHeadBlock(source); head != nil {
		root = head.Root()
		log.Info("using head block root", "number", head.Number(), "root", root)
	} else {
		return errors.New("no snapshot or head block found; pass <root> explicitly")
	}
	runCtx, stop := signal.NotifyContext(ctx.Context, os.Interrupt, syscall.SIGTERM)
	defer stop()

	outDir := ctx.String("output")
	if outDir == "" {
		outDir, err = os.MkdirTemp(filepath.Dir(srcDir), ".gentrie-bench-*")
	} else {
		err = os.Mkdir(outDir, 0700)
	}
	if err != nil {
		return fmt.Errorf("create fresh benchmark output: %w", err)
	}
	defer func() {
		if ctx.Bool("keep") {
			log.Info("keeping benchmark database", "path", outDir)
		} else if err := os.RemoveAll(outDir); err != nil {
			log.Error("failed to remove benchmark database", "path", outDir, "err", err)
		}
	}()
	disk, err := pebble.New(outDir, 4096, 1024, "gentrie-bench/", false)
	if err != nil {
		return fmt.Errorf("open benchmark database: %w", err)
	}
	db := rawdb.NewDatabase(disk)
	defer db.Close()

	log.Info("Importing benchmark flat state", "src", srcDir, "dst", outDir)
	importStart := time.Now()
	imported, err := importBenchmarkFlatState(runCtx, source, disk)
	importElapsed := time.Since(importStart)
	if err != nil {
		return fmt.Errorf("import flat state after %s: %w", importElapsed, err)
	}
	if err := source.Close(); err != nil {
		return fmt.Errorf("close source database: %w", err)
	}
	source = nil

	// Match the SNAP2 reset so ingest sees the same pending range
	// tombstones, even when the output has no existing trie nodes.
	batch := db.NewBatch()
	defer batch.Close()

	for _, prefix := range [][]byte{rawdb.TrieNodeAccountPrefix, rawdb.TrieNodeStoragePrefix} {
		if err := batch.DeleteRange(prefix, []byte{prefix[0] + 1}); err != nil {
			return fmt.Errorf("queue trie node reset for prefix %q: %w", prefix, err)
		}
	}
	if err := batch.Write(); err != nil {
		return fmt.Errorf("reset benchmark trie nodes: %w", err)
	}

	writer := "ingest"
	if !ctx.Bool("ingest") {
		writer = "batch"
		// Expose only the standard database methods to the generator.
		db = struct {
			ethdb.Database
		}{
			Database: db,
		}
	}
	log.Info("running GenerateTrie", "src", srcDir, "dst", outDir, "writer", writer, "root", root, "import-elapsed", common.PrettyDuration(importElapsed))

	before := readTrieBenchmarkMetrics(disk)
	runStart := time.Now()
	stats, err := triedb.GenerateTrie(db, root, runCtx.Done())
	if err == nil && writer == "batch" {
		if syncErr := db.SyncKeyValue(); syncErr != nil {
			err = fmt.Errorf("sync generated trie: %w", syncErr)
		}
	}
	elapsed := time.Since(runStart)
	after := readTrieBenchmarkMetrics(disk)

	status := "root matched"
	if err != nil {
		status = fmt.Sprintf("failed (%s)", err)
		log.Error("GenerateTrie failed", "elapsed", elapsed, "err", err)
	}

	fmt.Println("\n=== generate-trie benchmark ===")
	fmt.Printf("source:      %s\n", srcDir)
	fmt.Printf("output:      %s\n", outDir)
	fmt.Printf("writer:      %s\n", writer)
	fmt.Printf("root:        %s\n", root.Hex())
	fmt.Printf("status:      %s\n", status)
	fmt.Printf("flat import: %d accounts, %d slots, %d logical bytes\n", imported.Accounts, imported.Slots, imported.Bytes)
	fmt.Printf("import time: %s\n", importElapsed)
	fmt.Printf("accounts:    %d (%d updated)\n", stats.Scanned, stats.Updated)
	fmt.Printf("wall time:   %s\n", elapsed)
	reportTrieBenchmarkMetrics(before, after)
	return err
}

// checkDanglingStorage iterates the snap storage data, and verifies that all
// storage also has corresponding account data.
func checkDanglingStorage(ctx *cli.Context) error {
	stack, _ := makeConfigNode(ctx)
	defer stack.Close()

	db := utils.MakeChainDatabase(ctx, stack, true)
	defer db.Close()

	if _, err := rawdb.ParseStateScheme(ctx.String(utils.StateSchemeFlag.Name), db); err != nil {
		return err
	}
	var (
		start      = time.Now()
		lastReport = start
		lastKey    []byte
		prefix     = rawdb.SnapshotStoragePrefix
		it         = rawdb.NewKeyLengthIterator(db.NewIterator(prefix, nil), len(prefix)+2*common.HashLength)
	)
	defer it.Release()

	log.Info("Checking dangling snapshot disk storage")
	for it.Next() {
		key := it.Key()[len(prefix) : len(prefix)+common.HashLength]
		if bytes.Equal(key, lastKey) {
			continue
		}
		lastKey = append(lastKey[:0], key...)
		if time.Since(lastReport) > time.Second*8 {
			log.Info("Iterating snap storage", "at", common.BytesToHash(key), "elapsed", common.PrettyDuration(time.Since(start)))
			lastReport = time.Now()
		}
		if len(rawdb.ReadAccountSnapshot(db, common.BytesToHash(key))) == 0 {
			return fmt.Errorf("dangling snapshot storage account %#x", key)
		}
	}
	if err := it.Error(); err != nil {
		return err
	}
	log.Info("Verified the snapshot disk storage", "time", common.PrettyDuration(time.Since(start)))
	return nil
}

// parseAccount parses the account flag value as either an address (20 bytes)
// or an account hash (32 bytes) and returns the hashed account key.
func parseAccount(input string) (common.Hash, error) {
	switch len(input) {
	case 40, 42: // address
		return crypto.Keccak256Hash(common.HexToAddress(input).Bytes()), nil
	case 64, 66: // hash
		return common.HexToHash(input), nil
	default:
		return common.Hash{}, errors.New("malformed account address or hash")
	}
}

// lookupAccount resolves the account from the state trie using the given
// account hash.
func lookupAccount(accountHash common.Hash, tr *trie.Trie) (*types.StateAccount, error) {
	accData, err := tr.Get(accountHash.Bytes())
	if err != nil {
		return nil, fmt.Errorf("failed to get account %s: %w", accountHash, err)
	}
	if accData == nil {
		return nil, fmt.Errorf("account not found: %s", accountHash)
	}
	var acc types.StateAccount
	if err := rlp.DecodeBytes(accData, &acc); err != nil {
		return nil, fmt.Errorf("invalid account data %s: %w", accountHash, err)
	}
	return &acc, nil
}

func traverseStorage(id *trie.ID, db *triedb.Database, report bool, detail bool) (int, error) {
	tr, err := trie.NewStateTrie(id, db)
	if err != nil {
		log.Error("Failed to open storage trie", "account", id.Owner, "root", id.Root, "err", err)
		return 0, err
	}
	var (
		slots      int
		nodes      int
		lastReport time.Time
		start      = time.Now()
	)
	it, err := tr.NodeIterator(nil)
	if err != nil {
		log.Error("Failed to open storage iterator", "account", id.Owner, "root", id.Root, "err", err)
		return 0, err
	}
	logger := log.Debug
	if report {
		logger = log.Info
	}
	logger("Start traversing storage trie", "account", id.Owner, "storageRoot", id.Root)

	if !detail {
		iter := trie.NewIterator(it)
		for iter.Next() {
			slots += 1
			if time.Since(lastReport) > time.Second*8 {
				logger("Traversing storage", "account", id.Owner, "slots", slots, "elapsed", common.PrettyDuration(time.Since(start)))
				lastReport = time.Now()
			}
		}
		if iter.Err != nil {
			log.Error("Failed to traverse storage trie", "root", id.Root, "err", iter.Err)
			return 0, iter.Err
		}
		logger("Storage is complete", "account", id.Owner, "slots", slots, "elapsed", common.PrettyDuration(time.Since(start)))
	} else {
		reader, err := db.NodeReader(id.StateRoot)
		if err != nil {
			log.Error("Failed to open state reader", "err", err)
			return 0, err
		}
		var (
			buffer = make([]byte, 32)
			hasher = crypto.NewKeccakState()
		)
		for it.Next(true) {
			nodes += 1
			node := it.Hash()

			// Check the presence for non-empty hash node(embedded node doesn't
			// have their own hash).
			if node != (common.Hash{}) {
				blob, _ := reader.Node(id.Owner, it.Path(), node)
				if len(blob) == 0 {
					log.Error("Missing trie node(storage)", "hash", node)
					return 0, errors.New("missing storage")
				}
				hasher.Reset()
				hasher.Write(blob)
				hasher.Read(buffer)
				if !bytes.Equal(buffer, node.Bytes()) {
					log.Error("Invalid trie node(storage)", "hash", node.Hex(), "value", blob)
					return 0, errors.New("invalid storage node")
				}
			}
			if it.Leaf() {
				slots += 1
			}
			if time.Since(lastReport) > time.Second*8 {
				logger("Traversing storage", "account", id.Owner, "nodes", nodes, "slots", slots, "elapsed", common.PrettyDuration(time.Since(start)))
				lastReport = time.Now()
			}
		}
		if err := it.Error(); err != nil {
			log.Error("Failed to traverse storage trie", "root", id.Root, "err", err)
			return 0, err
		}
		logger("Storage is complete", "account", id.Owner, "nodes", nodes, "slots", slots, "elapsed", common.PrettyDuration(time.Since(start)))
	}
	return slots, nil
}

// traverseState is a helper function used for pruning verification.
// Basically it just iterates the trie, ensure all nodes and associated
// contract codes are present.
func traverseState(ctx *cli.Context) error {
	stack, _ := makeConfigNode(ctx)
	defer stack.Close()

	chaindb := utils.MakeChainDatabase(ctx, stack, true)
	defer chaindb.Close()

	triedb := utils.MakeTrieDatabase(ctx, stack, chaindb, false, true, false)
	defer triedb.Close()

	headBlock := rawdb.ReadHeadBlock(chaindb)
	if headBlock == nil {
		log.Error("Failed to load head block")
		return errors.New("no head block")
	}
	if ctx.NArg() > 1 {
		log.Error("Too many arguments given")
		return errors.New("too many arguments")
	}
	var (
		root common.Hash
		err  error
	)
	if ctx.NArg() == 1 {
		root, err = parseRoot(ctx.Args().First())
		if err != nil {
			log.Error("Failed to resolve state root", "err", err)
			return err
		}
		log.Info("Start traversing the state", "root", root)
	} else {
		root = headBlock.Root()
		log.Info("Start traversing the state", "root", root, "number", headBlock.NumberU64())
	}
	// If --account is specified, only traverse the storage trie of that account.
	if accountStr := ctx.String(utils.AccountFlag.Name); accountStr != "" {
		accountHash, err := parseAccount(accountStr)
		if err != nil {
			log.Error("Failed to parse account", "err", err)
			return err
		}
		// Use raw trie since the account key is already hashed.
		t, err := trie.New(trie.StateTrieID(root), triedb)
		if err != nil {
			log.Error("Failed to open state trie", "root", root, "err", err)
			return err
		}
		acc, err := lookupAccount(accountHash, t)
		if err != nil {
			log.Error("Failed to look up account", "hash", accountHash, "err", err)
			return err
		}
		if acc.Root == types.EmptyRootHash {
			log.Info("Account has no storage", "hash", accountHash)
			return nil
		}
		_, err = traverseStorage(trie.StorageTrieID(root, accountHash, acc.Root), triedb, true, false)
		return err
	}
	t, err := trie.NewStateTrie(trie.StateTrieID(root), triedb)
	if err != nil {
		log.Error("Failed to open trie", "root", root, "err", err)
		return err
	}
	var (
		accounts   int
		slots      int
		codes      int
		lastReport time.Time
		start      = time.Now()
	)
	acctIt, err := t.NodeIterator(nil)
	if err != nil {
		log.Error("Failed to open iterator", "root", root, "err", err)
		return err
	}
	accIter := trie.NewIterator(acctIt)
	for accIter.Next() {
		accounts += 1
		var acc types.StateAccount
		if err := rlp.DecodeBytes(accIter.Value, &acc); err != nil {
			log.Error("Invalid account encountered during traversal", "err", err)
			return err
		}
		if acc.Root != types.EmptyRootHash {
			nSlots, err := traverseStorage(trie.StorageTrieID(root, common.BytesToHash(accIter.Key), acc.Root), triedb, false, false)
			if err != nil {
				return err
			}
			slots += nSlots
		}
		if !bytes.Equal(acc.CodeHash, types.EmptyCodeHash.Bytes()) {
			if !rawdb.HasCode(chaindb, common.BytesToHash(acc.CodeHash)) {
				log.Error("Code is missing", "hash", common.BytesToHash(acc.CodeHash))
				return errors.New("missing code")
			}
			codes += 1
		}
		if time.Since(lastReport) > time.Second*8 {
			log.Info("Traversing state", "accounts", accounts, "slots", slots, "codes", codes, "elapsed", common.PrettyDuration(time.Since(start)))
			lastReport = time.Now()
		}
	}
	if accIter.Err != nil {
		log.Error("Failed to traverse state trie", "root", root, "err", accIter.Err)
		return accIter.Err
	}
	log.Info("State is complete", "accounts", accounts, "slots", slots, "codes", codes, "elapsed", common.PrettyDuration(time.Since(start)))
	return nil
}

// traverseRawState is a helper function used for pruning verification.
// Basically it just iterates the trie, ensure all nodes and associated
// contract codes are present. It's basically identical to traverseState
// but it will check each trie node.
func traverseRawState(ctx *cli.Context) error {
	stack, _ := makeConfigNode(ctx)
	defer stack.Close()

	chaindb := utils.MakeChainDatabase(ctx, stack, true)
	defer chaindb.Close()

	triedb := utils.MakeTrieDatabase(ctx, stack, chaindb, false, true, false)
	defer triedb.Close()

	headBlock := rawdb.ReadHeadBlock(chaindb)
	if headBlock == nil {
		log.Error("Failed to load head block")
		return errors.New("no head block")
	}
	if ctx.NArg() > 1 {
		log.Error("Too many arguments given")
		return errors.New("too many arguments")
	}
	var (
		root common.Hash
		err  error
	)
	if ctx.NArg() == 1 {
		root, err = parseRoot(ctx.Args().First())
		if err != nil {
			log.Error("Failed to resolve state root", "err", err)
			return err
		}
		log.Info("Start traversing the state", "root", root)
	} else {
		root = headBlock.Root()
		log.Info("Start traversing the state", "root", root, "number", headBlock.NumberU64())
	}
	// If --account is specified, only traverse the storage trie of that account.
	if accountStr := ctx.String(utils.AccountFlag.Name); accountStr != "" {
		accountHash, err := parseAccount(accountStr)
		if err != nil {
			log.Error("Failed to parse account", "err", err)
			return err
		}
		// Use raw trie since the account key is already hashed.
		t, err := trie.New(trie.StateTrieID(root), triedb)
		if err != nil {
			log.Error("Failed to open state trie", "root", root, "err", err)
			return err
		}
		acc, err := lookupAccount(accountHash, t)
		if err != nil {
			log.Error("Failed to look up account", "hash", accountHash, "err", err)
			return err
		}
		if acc.Root == types.EmptyRootHash {
			log.Info("Account has no storage", "hash", accountHash)
			return nil
		}
		_, err = traverseStorage(trie.StorageTrieID(root, accountHash, acc.Root), triedb, true, true)
		return err
	}
	t, err := trie.NewStateTrie(trie.StateTrieID(root), triedb)
	if err != nil {
		log.Error("Failed to open trie", "root", root, "err", err)
		return err
	}
	var (
		nodes      int
		accounts   int
		slots      int
		codes      int
		lastReport time.Time
		start      = time.Now()
		hasher     = crypto.NewKeccakState()
		got        = make([]byte, 32)
	)
	accIter, err := t.NodeIterator(nil)
	if err != nil {
		log.Error("Failed to open iterator", "root", root, "err", err)
		return err
	}
	reader, err := triedb.NodeReader(root)
	if err != nil {
		log.Error("State is non-existent", "root", root)
		return nil
	}
	for accIter.Next(true) {
		nodes += 1
		node := accIter.Hash()

		// Check the present for non-empty hash node(embedded node doesn't
		// have their own hash).
		if node != (common.Hash{}) {
			blob, _ := reader.Node(common.Hash{}, accIter.Path(), node)
			if len(blob) == 0 {
				log.Error("Missing trie node(account)", "hash", node)
				return errors.New("missing account")
			}
			hasher.Reset()
			hasher.Write(blob)
			hasher.Read(got)
			if !bytes.Equal(got, node.Bytes()) {
				log.Error("Invalid trie node(account)", "hash", node.Hex(), "value", blob)
				return errors.New("invalid account node")
			}
		}
		// If it's a leaf node, yes we are touching an account,
		// dig into the storage trie further.
		if accIter.Leaf() {
			accounts += 1
			var acc types.StateAccount
			if err := rlp.DecodeBytes(accIter.LeafBlob(), &acc); err != nil {
				log.Error("Invalid account encountered during traversal", "err", err)
				return errors.New("invalid account")
			}
			if acc.Root != types.EmptyRootHash {
				nSlots, err := traverseStorage(trie.StorageTrieID(root, common.BytesToHash(accIter.LeafKey()), acc.Root), triedb, false, true)
				if err != nil {
					return err
				}
				slots += nSlots
			}
			if !bytes.Equal(acc.CodeHash, types.EmptyCodeHash.Bytes()) {
				if !rawdb.HasCode(chaindb, common.BytesToHash(acc.CodeHash)) {
					log.Error("Code is missing", "account", common.BytesToHash(accIter.LeafKey()))
					return errors.New("missing code")
				}
				codes += 1
			}
			if time.Since(lastReport) > time.Second*8 {
				log.Info("Traversing state", "nodes", nodes, "accounts", accounts, "slots", slots, "codes", codes, "elapsed", common.PrettyDuration(time.Since(start)))
				lastReport = time.Now()
			}
		}
	}
	if accIter.Error() != nil {
		log.Error("Failed to traverse state trie", "root", root, "err", accIter.Error())
		return accIter.Error()
	}
	log.Info("State is complete", "nodes", nodes, "accounts", accounts, "slots", slots, "codes", codes, "elapsed", common.PrettyDuration(time.Since(start)))
	return nil
}

func parseRoot(input string) (common.Hash, error) {
	var h common.Hash
	if err := h.UnmarshalText([]byte(input)); err != nil {
		return h, err
	}
	return h, nil
}

func dumpState(ctx *cli.Context) error {
	stack, _ := makeConfigNode(ctx)
	defer stack.Close()

	db := utils.MakeChainDatabase(ctx, stack, true)
	defer db.Close()

	conf, root, err := parseDumpConfig(ctx, db)
	if err != nil {
		return err
	}
	triedb := utils.MakeTrieDatabase(ctx, stack, db, false, true, false)
	defer triedb.Close()

	accIt, err := triedb.AccountIterator(root, common.BytesToHash(conf.Start))
	if err != nil {
		return err
	}
	defer accIt.Release()

	log.Info("Snapshot dumping started", "root", root)
	var (
		start    = time.Now()
		logged   = time.Now()
		accounts uint64
	)
	enc := json.NewEncoder(os.Stdout)
	enc.Encode(struct {
		Root common.Hash `json:"root"`
	}{root})
	for accIt.Next() {
		account, err := types.FullAccount(accIt.Account())
		if err != nil {
			return err
		}
		da := &state.DumpAccount{
			Balance:     account.Balance.String(),
			Nonce:       account.Nonce,
			Root:        account.Root.Bytes(),
			CodeHash:    account.CodeHash,
			AddressHash: accIt.Hash().Bytes(),
		}
		if !conf.SkipCode && !bytes.Equal(account.CodeHash, types.EmptyCodeHash.Bytes()) {
			da.Code = rawdb.ReadCode(db, common.BytesToHash(account.CodeHash))
		}
		if !conf.SkipStorage {
			da.Storage = make(map[common.Hash]string)

			stIt, err := triedb.StorageIterator(root, accIt.Hash(), common.Hash{})
			if err != nil {
				return err
			}
			for stIt.Next() {
				da.Storage[stIt.Hash()] = common.Bytes2Hex(stIt.Slot())
			}
			stIt.Release()
		}
		enc.Encode(da)
		accounts++
		if time.Since(logged) > 8*time.Second {
			log.Info("Snapshot dumping in progress", "at", accIt.Hash(), "accounts", accounts,
				"elapsed", common.PrettyDuration(time.Since(start)))
			logged = time.Now()
		}
		if conf.Max > 0 && accounts >= conf.Max {
			break
		}
	}
	log.Info("Snapshot dumping complete", "accounts", accounts,
		"elapsed", common.PrettyDuration(time.Since(start)))
	return nil
}

// snapshotExportPreimages dumps the preimage data to a flat file.
func snapshotExportPreimages(ctx *cli.Context) error {
	if ctx.NArg() < 1 {
		utils.Fatalf("This command requires an argument.")
	}
	stack, _ := makeConfigNode(ctx)
	defer stack.Close()

	chaindb := utils.MakeChainDatabase(ctx, stack, true)
	defer chaindb.Close()

	triedb := utils.MakeTrieDatabase(ctx, stack, chaindb, false, true, false)
	defer triedb.Close()

	var root common.Hash
	if ctx.NArg() > 1 {
		hash := ctx.Args().Get(1)
		if !common.IsHexHash(hash) {
			return fmt.Errorf("invalid hash: %s", ctx.Args().Get(1))
		}
		root = common.HexToHash(hash)
	} else {
		headBlock := rawdb.ReadHeadBlock(chaindb)
		if headBlock == nil {
			log.Error("Failed to load head block")
			return errors.New("no head block")
		}
		root = headBlock.Root()
	}
	return utils.ExportSnapshotPreimages(chaindb, triedb, ctx.Args().First(), root)
}

// checkAccount prints the account and its storage in the persistent snapshot.
func checkAccount(ctx *cli.Context) error {
	if ctx.NArg() != 1 {
		return errors.New("need <address|hash> arg")
	}
	hash, err := parseAccount(ctx.Args().First())
	if err != nil {
		return err
	}
	stack, _ := makeConfigNode(ctx)
	defer stack.Close()

	db := utils.MakeChainDatabase(ctx, stack, true)
	defer db.Close()

	if _, err := rawdb.ParseStateScheme(ctx.String(utils.StateSchemeFlag.Name), db); err != nil {
		return err
	}
	fmt.Printf("Disklayer: Root: %x\n", rawdb.ReadSnapshotRoot(db))
	if data := rawdb.ReadAccountSnapshot(db, hash); data != nil {
		account, err := types.FullAccount(data)
		if err != nil {
			return err
		}
		fmt.Printf("\taccount.nonce: %d\n", account.Nonce)
		fmt.Printf("\taccount.balance: %x\n", account.Balance)
		fmt.Printf("\taccount.root: %x\n", account.Root)
		fmt.Printf("\taccount.codehash: %x\n", account.CodeHash)
	}
	it := rawdb.IterateStorageSnapshots(db, hash)
	defer it.Release()

	fmt.Printf("\tStorage:\n")
	for it.Next() {
		slot := it.Key()[len(rawdb.SnapshotStoragePrefix)+common.HashLength:]
		fmt.Printf("\t\t%x: %x\n", slot, it.Value())
	}
	return it.Error()
}
