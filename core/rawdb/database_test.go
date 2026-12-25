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

package rawdb

import (
	"bytes"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/ethdb/memorydb"
)

func TestInspectDatabasePrefix(t *testing.T) {
	kv := memorydb.New()
	WriteDatabaseVersion(kv, 9)
	db, err := Open(kv, OpenOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for _, tc := range []struct {
		prefix, start, count string
	}{
		{"Database", "", "1"},
		{"DatabaseVersion", "", "1"},
		{"DatabaseVersion", "1", "0"},
	} {
		var out bytes.Buffer
		if err := inspectDatabase(db, []byte(tc.prefix), []byte(tc.start), &out); err != nil {
			t.Fatal(err)
		}
		var count string
		for line := range strings.SplitSeq(out.String(), "\n") {
			fields := strings.Split(line, "|")
			if len(fields) == 6 && strings.TrimSpace(fields[2]) == "Singleton metadata" {
				count = strings.TrimSpace(fields[4])
			}
		}
		if count != tc.count {
			t.Errorf("prefix %q, start %q: got %q metadata items, want %q", tc.prefix, tc.start, count, tc.count)
		}
	}
}
