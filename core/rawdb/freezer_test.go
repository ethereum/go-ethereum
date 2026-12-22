// Copyright 2021 The go-ethereum Authors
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

package rawdb

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"math/rand"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/core/rawdb/ancienttest"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/stretchr/testify/require"
)

var freezerTestTableDef = map[string]freezerTableConfig{"test": {noSnappy: true}}

func TestFreezerModify(t *testing.T) {
	t.Parallel()

	// Create test data.
	var valuesRaw [][]byte
	var valuesRLP []*big.Int
	for x := 0; x < 100; x++ {
		v := getChunk(256, x)
		valuesRaw = append(valuesRaw, v)
		iv := big.NewInt(int64(x))
		iv = iv.Exp(iv, iv, nil)
		valuesRLP = append(valuesRLP, iv)
	}

	tables := map[string]freezerTableConfig{"raw": {noSnappy: true}, "rlp": {noSnappy: false}}
	f, _ := newFreezerForTesting(t, tables)
	defer f.Close()

	// Commit test data.
	_, err := f.ModifyAncients(func(op ethdb.AncientWriteOp) error {
		for i := range valuesRaw {
			if err := op.AppendRaw("raw", uint64(i), valuesRaw[i]); err != nil {
				return err
			}
			if err := op.Append("rlp", uint64(i), valuesRLP[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal("ModifyAncients failed:", err)
	}

	// Dump indexes.
	for _, table := range f.tables {
		t.Log(table.name, "index:", table.dumpIndexString(0, int64(len(valuesRaw))))
	}

	// Read back test data.
	checkAncientCount(t, f, "raw", uint64(len(valuesRaw)))
	checkAncientCount(t, f, "rlp", uint64(len(valuesRLP)))
	for i := range valuesRaw {
		v, _ := f.Ancient("raw", uint64(i))
		if !bytes.Equal(v, valuesRaw[i]) {
			t.Fatalf("wrong raw value at %d: %x", i, v)
		}
		ivEnc, _ := f.Ancient("rlp", uint64(i))
		want, _ := rlp.EncodeToBytes(valuesRLP[i])
		if !bytes.Equal(ivEnc, want) {
			t.Fatalf("wrong RLP value at %d: %x", i, ivEnc)
		}
	}
}

// This checks that ModifyAncients rolls back freezer updates
// when the function passed to it returns an error.
func TestFreezerModifyRollback(t *testing.T) {
	t.Parallel()

	f, dir := newFreezerForTesting(t, freezerTestTableDef)

	theError := errors.New("oops")
	_, err := f.ModifyAncients(func(op ethdb.AncientWriteOp) error {
		// Append three items. This creates two files immediately,
		// because the table size limit of the test freezer is 2048.
		require.NoError(t, op.AppendRaw("test", 0, make([]byte, 2048)))
		require.NoError(t, op.AppendRaw("test", 1, make([]byte, 2048)))
		require.NoError(t, op.AppendRaw("test", 2, make([]byte, 2048)))
		return theError
	})
	if err != theError {
		t.Errorf("ModifyAncients returned wrong error %q", err)
	}
	checkAncientCount(t, f, "test", 0)
	f.Close()

	// Reopen and check that the rolled-back data doesn't reappear.
	tables := map[string]freezerTableConfig{"test": {noSnappy: true}}
	f2, err := NewFreezer(dir, "", false, 2049, tables)
	if err != nil {
		t.Fatalf("can't reopen freezer after failed ModifyAncients: %v", err)
	}
	defer f2.Close()
	checkAncientCount(t, f2, "test", 0)
}

// This test runs ModifyAncients and Ancient concurrently with each other.
func TestFreezerConcurrentModifyRetrieve(t *testing.T) {
	t.Parallel()

	f, _ := newFreezerForTesting(t, freezerTestTableDef)
	defer f.Close()

	var (
		numReaders     = 5
		writeBatchSize = uint64(50)
		written        = make(chan uint64, numReaders*6)
		wg             sync.WaitGroup
	)
	wg.Add(numReaders + 1)

	// Launch the writer. It appends 10000 items in batches.
	go func() {
		defer wg.Done()
		defer close(written)
		for item := uint64(0); item < 10000; item += writeBatchSize {
			_, err := f.ModifyAncients(func(op ethdb.AncientWriteOp) error {
				for i := uint64(0); i < writeBatchSize; i++ {
					item := item + i
					value := getChunk(32, int(item))
					if err := op.AppendRaw("test", item, value); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				panic(err)
			}
			for i := 0; i < numReaders; i++ {
				written <- item + writeBatchSize
			}
		}
	}()

	// Launch the readers. They read random items from the freezer up to the
	// current frozen item count.
	for i := 0; i < numReaders; i++ {
		go func() {
			defer wg.Done()
			for frozen := range written {
				for rc := 0; rc < 80; rc++ {
					num := uint64(rand.Intn(int(frozen)))
					value, err := f.Ancient("test", num)
					if err != nil {
						panic(fmt.Errorf("error reading %d (frozen %d): %v", num, frozen, err))
					}
					if !bytes.Equal(value, getChunk(32, int(num))) {
						panic(fmt.Errorf("wrong value at %d", num))
					}
				}
			}
		}()
	}

	wg.Wait()
}

// This test runs ModifyAncients and TruncateHead concurrently with each other.
func TestFreezerConcurrentModifyTruncate(t *testing.T) {
	f, _ := newFreezerForTesting(t, freezerTestTableDef)
	defer f.Close()

	var item = make([]byte, 256)

	for i := 0; i < 10; i++ {
		// First reset and write 100 items.
		if _, err := f.TruncateHead(0); err != nil {
			t.Fatal("truncate failed:", err)
		}
		_, err := f.ModifyAncients(func(op ethdb.AncientWriteOp) error {
			for i := uint64(0); i < 100; i++ {
				if err := op.AppendRaw("test", i, item); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal("modify failed:", err)
		}
		checkAncientCount(t, f, "test", 100)

		// Now append 100 more items and truncate concurrently.
		var (
			wg          sync.WaitGroup
			truncateErr error
			modifyErr   error
		)
		wg.Add(3)
		go func() {
			_, modifyErr = f.ModifyAncients(func(op ethdb.AncientWriteOp) error {
				for i := uint64(100); i < 200; i++ {
					if err := op.AppendRaw("test", i, item); err != nil {
						return err
					}
				}
				return nil
			})
			wg.Done()
		}()
		go func() {
			_, truncateErr = f.TruncateHead(10)
			wg.Done()
		}()
		go func() {
			f.AncientSize("test")
			wg.Done()
		}()
		wg.Wait()

		// Now check the outcome. If the truncate operation went through first, the append
		// fails, otherwise it succeeds. In either case, the freezer should be positioned
		// at 10 after both operations are done.
		if truncateErr != nil {
			t.Fatal("concurrent truncate failed:", truncateErr)
		}
		if !(errors.Is(modifyErr, nil) || errors.Is(modifyErr, errOutOrderInsertion)) {
			t.Fatal("wrong error from concurrent modify:", modifyErr)
		}
		checkAncientCount(t, f, "test", 10)
	}
}

func TestFreezerReadonlyValidate(t *testing.T) {
	tables := map[string]freezerTableConfig{"a": {noSnappy: true}, "b": {noSnappy: true}}
	dir := t.TempDir()
	// Open non-readonly freezer and fill individual tables
	// with different amount of data.
	f, err := NewFreezer(dir, "", false, 2049, tables)
	if err != nil {
		t.Fatal("can't open freezer", err)
	}
	var item = make([]byte, 1024)
	aBatch := f.tables["a"].newBatch()
	require.NoError(t, aBatch.AppendRaw(0, item))
	require.NoError(t, aBatch.AppendRaw(1, item))
	require.NoError(t, aBatch.AppendRaw(2, item))
	require.NoError(t, aBatch.commit())
	bBatch := f.tables["b"].newBatch()
	require.NoError(t, bBatch.AppendRaw(0, item))
	require.NoError(t, bBatch.commit())
	if f.tables["a"].items.Load() != 3 {
		t.Fatalf("unexpected number of items in table")
	}
	if f.tables["b"].items.Load() != 1 {
		t.Fatalf("unexpected number of items in table")
	}
	require.NoError(t, f.Close())

	// Re-opening as readonly should fail when validating
	// table lengths.
	_, err = NewFreezer(dir, "", true, 2049, tables)
	if err == nil {
		t.Fatal("readonly freezer should fail with differing table lengths")
	}
}

func TestFreezerConcurrentReadonly(t *testing.T) {
	t.Parallel()

	tables := map[string]freezerTableConfig{"a": {noSnappy: true}}
	dir := t.TempDir()

	f, err := NewFreezer(dir, "", false, 2049, tables)
	if err != nil {
		t.Fatal("can't open freezer", err)
	}
	var item = make([]byte, 1024)
	batch := f.tables["a"].newBatch()
	items := uint64(10)
	for i := uint64(0); i < items; i++ {
		require.NoError(t, batch.AppendRaw(i, item))
	}
	require.NoError(t, batch.commit())
	if loaded := f.tables["a"].items.Load(); loaded != items {
		t.Fatalf("unexpected number of items in table, want: %d, have: %d", items, loaded)
	}
	require.NoError(t, f.Close())

	var (
		wg   sync.WaitGroup
		fs   = make([]*Freezer, 5)
		errs = make([]error, 5)
	)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()

			f, err := NewFreezer(dir, "", true, 2049, tables)
			if err == nil {
				fs[i] = f
			} else {
				errs[i] = err
			}
		}(i)
	}

	wg.Wait()

	for i := range fs {
		if err := errs[i]; err != nil {
			t.Fatal("failed to open freezer", err)
		}
		require.NoError(t, fs[i].Close())
	}
}

// A freshly created freezer may have no items when geth db inspect opens it read-only.
func TestInspectEmptyFreezer(t *testing.T) {
	t.Parallel()

	f, dir := newFreezerForTesting(t, chainFreezerTableConfigs)
	require.NoError(t, f.Close())

	f, err := NewFreezer(dir, "", true, 2049, chainFreezerTableConfigs)
	require.NoError(t, err)
	defer f.Close()

	info, err := inspect(ChainFreezerName, chainFreezerTableConfigs, f)
	require.NoError(t, err)
	require.Len(t, info.tables, len(chainFreezerTableConfigs))
	for _, table := range info.tables {
		require.Zero(t, table.count, table.name)
	}
}

func newFreezerForTesting(t *testing.T, tables map[string]freezerTableConfig) (*Freezer, string) {
	t.Helper()

	dir := t.TempDir()
	// note: using low max table size here to ensure the tests actually
	// switch between multiple files.
	f, err := NewFreezer(dir, "", false, 2049, tables)
	if err != nil {
		t.Fatal("can't open freezer", err)
	}
	return f, dir
}

// checkAncientCount verifies that the freezer contains n items.
func checkAncientCount(t *testing.T, f *Freezer, kind string, n uint64) {
	t.Helper()

	if frozen, _ := f.Ancients(); frozen != n {
		t.Fatalf("Ancients() returned %d, want %d", frozen, n)
	}

	// Check at index n-1.
	if n > 0 {
		index := n - 1
		if _, err := f.Ancient(kind, index); err != nil {
			t.Errorf("Ancient(%q, %d) returned unexpected error %q", kind, index, err)
		}
	}

	// Check at index n.
	index := n
	if _, err := f.Ancient(kind, index); err == nil {
		t.Errorf("Ancient(%q, %d) didn't return expected error", kind, index)
	} else if err != errOutOfBounds {
		t.Errorf("Ancient(%q, %d) returned unexpected error %q", kind, index, err)
	}
}

// TestChainFreezerBALAlignment exercises the new-table alignment path: a chain
// freezer is first opened with the legacy table set (no BAL), populated with a
// few blocks and closed. It is then re-opened with the full chain freezer
// table set (which includes the BAL column). The expectation is that the BAL
// table is fast-forwarded to the existing head without disturbing the body /
// receipt tables, and that subsequent writes append cleanly across all tables.
func TestChainFreezerBALAlignment(t *testing.T) {
	dir := t.TempDir()

	// Build a "legacy" subset of the chain freezer table set, omitting BAL.
	legacyTables := make(map[string]freezerTableConfig)
	for name, cfg := range chainFreezerTableConfigs {
		if name == ChainFreezerBALTable {
			continue
		}
		legacyTables[name] = cfg
	}

	// First open: legacy config. Fill in `items` blocks of dummy data.
	const items = uint64(10)
	payload := bytes.Repeat([]byte{0xab}, 64)

	f, err := NewFreezer(dir, "", false, 2049, legacyTables)
	if err != nil {
		t.Fatalf("can't open legacy freezer: %v", err)
	}
	if _, err := f.ModifyAncients(func(op ethdb.AncientWriteOp) error {
		for i := uint64(0); i < items; i++ {
			if err := op.AppendRaw(ChainFreezerHashTable, i, payload); err != nil {
				return err
			}
			if err := op.AppendRaw(ChainFreezerHeaderTable, i, payload); err != nil {
				return err
			}
			if err := op.AppendRaw(ChainFreezerBodiesTable, i, payload); err != nil {
				return err
			}
			if err := op.AppendRaw(ChainFreezerReceiptTable, i, payload); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("legacy write failed: %v", err)
	}
	if got, _ := f.Ancients(); got != items {
		t.Fatalf("legacy head: got %d, want %d", got, items)
	}
	require.NoError(t, f.Close())

	// Re-open with the full chain freezer table set, which now includes BAL.
	// repair() should detect the empty BAL table and fast-forward it to the
	// existing head rather than truncating everyone down to zero.
	f, err = NewFreezer(dir, "", false, 2049, chainFreezerTableConfigs)
	if err != nil {
		t.Fatalf("can't re-open freezer with BAL added: %v", err)
	}
	defer f.Close()

	// The head must be preserved.
	if got, _ := f.Ancients(); got != items {
		t.Fatalf("head after re-open: got %d, want %d", got, items)
	}
	// Existing data must still be readable in full.
	for i := uint64(0); i < items; i++ {
		for _, kind := range []string{
			ChainFreezerHashTable, ChainFreezerHeaderTable,
			ChainFreezerBodiesTable, ChainFreezerReceiptTable,
		} {
			got, err := f.Ancient(kind, i)
			if err != nil {
				t.Fatalf("read %s[%d]: %v", kind, i, err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("read %s[%d]: payload mismatch", kind, i)
			}
		}
	}
	// The block-data tail must be unchanged (no spurious tail bump).
	if tail, err := f.Tail(ChainFreezerBlockDataGroup); err != nil || tail != 0 {
		t.Fatalf("blockdata tail: got %d (err %v), want 0", tail, err)
	}
	// The BAL tail should equal the head — the table is empty but aligned.
	if tail, err := f.Tail(ChainFreezerBALGroup); err != nil || tail != items {
		t.Fatalf("BAL tail: got %d (err %v), want %d", tail, err, items)
	}
	// Reads to BAL for any pre-alignment block must report out-of-bounds.
	for i := uint64(0); i < items; i++ {
		if _, err := f.Ancient(ChainFreezerBALTable, i); err == nil {
			t.Fatalf("reading BAL[%d] succeeded; want error (out of bounds)", i)
		}
	}
	// A subsequent batch must append uniformly to every table, BAL included.
	balPayload := []byte("real-bal")
	if _, err := f.ModifyAncients(func(op ethdb.AncientWriteOp) error {
		i := items
		if err := op.AppendRaw(ChainFreezerHashTable, i, payload); err != nil {
			return err
		}
		if err := op.AppendRaw(ChainFreezerHeaderTable, i, payload); err != nil {
			return err
		}
		if err := op.AppendRaw(ChainFreezerBodiesTable, i, payload); err != nil {
			return err
		}
		if err := op.AppendRaw(ChainFreezerReceiptTable, i, payload); err != nil {
			return err
		}
		if err := op.AppendRaw(ChainFreezerBALTable, i, balPayload); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("post-alignment write failed: %v", err)
	}
	if got, _ := f.Ancients(); got != items+1 {
		t.Fatalf("head after post-alignment write: got %d, want %d", got, items+1)
	}
	got, err := f.Ancient(ChainFreezerBALTable, items)
	if err != nil {
		t.Fatalf("BAL[%d]: %v", items, err)
	}
	if !bytes.Equal(got, balPayload) {
		t.Fatalf("BAL[%d]: got %x, want %x", items, got, balPayload)
	}
}

func TestFreezerCloseSync(t *testing.T) {
	t.Parallel()
	f, _ := newFreezerForTesting(t, map[string]freezerTableConfig{"a": {noSnappy: true}, "b": {noSnappy: true}})
	defer f.Close()

	// Now, close and sync. This mimics the behaviour if the node is shut down,
	// just as the chain freezer is writing.
	// 1: thread-1: chain treezer writes, via freezeRange (holds lock)
	// 2: thread-2: Close called, waits for write to finish
	// 3: thread-1: finishes writing, releases lock
	// 4: thread-2: obtains lock, completes Close()
	// 5: thread-1: calls f.Sync()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.SyncAncient(); err == nil {
		t.Fatalf("want error, have nil")
	} else if have, want := err.Error(), "[closed closed]"; have != want {
		t.Fatalf("want %v, have %v", want, have)
	}
}

func TestFreezerSuite(t *testing.T) {
	ancienttest.TestAncientSuite(t, func(kinds []string) ethdb.AncientStore {
		tables := make(map[string]freezerTableConfig)
		for _, kind := range kinds {
			tables[kind] = freezerTableConfig{
				noSnappy:  true,
				tailGroup: ancienttest.TailGroup,
			}
		}
		f, _ := newFreezerForTesting(t, tables)
		return f
	})
	ancienttest.TestResettableAncientSuite(t, func(kinds []string) ethdb.ResettableAncientStore {
		tables := make(map[string]freezerTableConfig)
		for _, kind := range kinds {
			tables[kind] = freezerTableConfig{
				noSnappy:  true,
				tailGroup: ancienttest.TailGroup,
			}
		}
		f, _ := newResettableFreezer(t.TempDir(), "", false, 2048, tables)
		return f
	})
}

// TestTruncateHeadBelowGroupTail covers rolling the head back past the tail of
// one tail group but not another. The BAL table is pruned independently of the
// block-data tables and therefore commonly sits at a higher tail, so a deep
// enough head truncation lands below it. The table it applies to has nothing
// left to keep and must end up empty at the new head, with the rest of the
// freezer truncated consistently rather than left half-applied.
func TestTruncateHeadBelowGroupTail(t *testing.T) {
	var (
		dir     = t.TempDir()
		payload = bytes.Repeat([]byte{0xab}, 32)
		tables  = []string{
			ChainFreezerHashTable, ChainFreezerHeaderTable,
			ChainFreezerBodiesTable, ChainFreezerReceiptTable, ChainFreezerBALTable,
		}
	)
	f, err := NewFreezer(dir, "", false, 2049, chainFreezerTableConfigs)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { f.Close() }()

	const items = uint64(100)
	if _, err := f.ModifyAncients(func(op ethdb.AncientWriteOp) error {
		for i := uint64(0); i < items; i++ {
			for _, tbl := range tables {
				if err := op.AppendRaw(tbl, i, payload); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Prune the BAL group far harder than the block-data group.
	if _, err := f.TruncateTail(ChainFreezerBlockDataGroup, 10); err != nil {
		t.Fatalf("truncating block data tail: %v", err)
	}
	if _, err := f.TruncateTail(ChainFreezerBALGroup, 80); err != nil {
		t.Fatalf("truncating BAL tail: %v", err)
	}
	// Cutting below every group's tail would discard data that no group had
	// pruned, so it must be refused, and refused without touching anything.
	if _, err := f.TruncateHead(5); err == nil {
		t.Fatal("truncating head below every group tail succeeded, want refusal")
	}
	if head, _ := f.Ancients(); head != items {
		t.Fatalf("head after refused truncation = %d, want %d", head, items)
	}
	for _, name := range tables {
		if got := f.tables[name].items.Load(); got != items {
			t.Fatalf("table %s touched by a refused truncation: items = %d, want %d", name, got, items)
		}
	}
	// Roll the head back below the BAL tail, but above the block-data tail.
	if _, err := f.TruncateHead(50); err != nil {
		t.Fatalf("truncating head below the BAL tail: %v", err)
	}
	if head, _ := f.Ancients(); head != 50 {
		t.Fatalf("head = %d, want 50", head)
	}
	// The BAL group follows the head down; the block-data group is untouched.
	if tail, _ := f.Tail(ChainFreezerBALGroup); tail != 50 {
		t.Fatalf("BAL tail = %d, want 50", tail)
	}
	if tail, _ := f.Tail(ChainFreezerBlockDataGroup); tail != 10 {
		t.Fatalf("block data tail = %d, want 10", tail)
	}
	// Every table agrees on the head, so nothing was left half-truncated.
	for _, name := range tables {
		if got := f.tables[name].items.Load(); got != 50 {
			t.Fatalf("table %s: items = %d, want 50", name, got)
		}
	}
	// Block data below the new head is still readable, BAL is empty.
	if _, err := f.Ancient(ChainFreezerBodiesTable, 49); err != nil {
		t.Fatalf("reading body 49: %v", err)
	}
	if _, err := f.Ancient(ChainFreezerBALTable, 49); err == nil {
		t.Fatal("reading BAL 49 succeeded, want out of bounds")
	}
	// Writing must resume cleanly across every table from the new head.
	balPayload := []byte("post-truncate-bal")
	if _, err := f.ModifyAncients(func(op ethdb.AncientWriteOp) error {
		for _, tbl := range tables {
			data := payload
			if tbl == ChainFreezerBALTable {
				data = balPayload
			}
			if err := op.AppendRaw(tbl, 50, data); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("appending after truncation: %v", err)
	}
	got, err := f.Ancient(ChainFreezerBALTable, 50)
	if err != nil {
		t.Fatalf("reading BAL 50: %v", err)
	}
	if !bytes.Equal(got, balPayload) {
		t.Fatalf("BAL 50 = %x, want %x", got, balPayload)
	}
	// The layout has to survive a reopen.
	if err := f.Close(); err != nil {
		t.Fatalf("closing freezer: %v", err)
	}
	f, err = NewFreezer(dir, "", false, 2049, chainFreezerTableConfigs)
	if err != nil {
		t.Fatalf("reopening freezer: %v", err)
	}
	if head, _ := f.Ancients(); head != 51 {
		t.Fatalf("head after reopen = %d, want 51", head)
	}
	if tail, _ := f.Tail(ChainFreezerBALGroup); tail != 50 {
		t.Fatalf("BAL tail after reopen = %d, want 50", tail)
	}
	if tail, _ := f.Tail(ChainFreezerBlockDataGroup); tail != 10 {
		t.Fatalf("block data tail after reopen = %d, want 10", tail)
	}
}
