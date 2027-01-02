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

package parallel

import (
	"cmp"
	"maps"
	"slices"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/speculative"
)

const storeShards = 64

// store holds the values the executions of a build wrote, as versions by the
// position of the task that wrote them. Keys are spread over shards with locks
// of their own, so that a worker publishing rarely holds up the others.
//
// Publication and withdrawal are atomic per key, not per task: a read returns
// a whole value, the newest below the reader's position, but a reader may see
// some of a task's writes and not others, or keep a value withdrawn after it
// read it. The check by value catches both. Code is immutable and keyed by
// hash.
type store struct {
	shards [storeShards]shard
	codeMu sync.RWMutex
	codes  map[common.Hash][]byte
}

type shard struct {
	mu       sync.RWMutex
	versions map[speculative.Key][]version // by position, ascending
}

type version struct {
	pos int
	val speculative.Value
}

func newStore() *store {
	s := &store{codes: make(map[common.Hash][]byte)}
	for i := range s.shards {
		s.shards[i].versions = make(map[speculative.Key][]version)
	}
	return s
}

func (s *store) shardOf(k speculative.Key) *shard {
	return &s.shards[(k.Addr[19]^k.Slot[31])%storeShards]
}

func byPosition(v version, pos int) int {
	return cmp.Compare(v.pos, pos)
}

// read returns the newest version of k written below pos, and its position.
func (s *store) read(k speculative.Key, pos int) (speculative.Value, int, bool) {
	sh := s.shardOf(k)
	sh.mu.RLock()
	defer sh.mu.RUnlock()

	vs := sh.versions[k]
	i, _ := slices.BinarySearchFunc(vs, pos, byPosition)
	if i == 0 {
		return speculative.Value{}, 0, false
	}
	return vs[i-1].val, vs[i-1].pos, true
}

// publish records the writes of the task at pos, replacing those it published
// before. The code goes in first, so that a reader finding a code hash finds
// its code too.
func (s *store) publish(pos int, writes map[speculative.Key]speculative.Value, codes map[common.Hash][]byte) {
	if len(codes) > 0 {
		s.codeMu.Lock()
		maps.Copy(s.codes, codes)
		s.codeMu.Unlock()
	}
	for k, v := range writes {
		sh := s.shardOf(k)
		sh.mu.Lock()
		vs := sh.versions[k]
		if i, found := slices.BinarySearchFunc(vs, pos, byPosition); found {
			vs[i].val = v
		} else {
			sh.versions[k] = slices.Insert(vs, i, version{pos: pos, val: v})
		}
		sh.mu.Unlock()
	}
}

// unpublish withdraws the versions the task at pos published for the keys of
// writes. Code stays: it is found by its hash only.
func (s *store) unpublish(pos int, writes map[speculative.Key]speculative.Value) {
	for k := range writes {
		sh := s.shardOf(k)
		sh.mu.Lock()
		vs := slices.DeleteFunc(sh.versions[k], func(v version) bool { return v.pos == pos })
		if len(vs) == 0 {
			delete(sh.versions, k)
		} else {
			sh.versions[k] = vs
		}
		sh.mu.Unlock()
	}
}

// code returns the code published under hash.
func (s *store) code(hash common.Hash) ([]byte, bool) {
	s.codeMu.RLock()
	defer s.codeMu.RUnlock()

	c, ok := s.codes[hash]
	return c, ok
}
