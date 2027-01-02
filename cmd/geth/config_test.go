// Copyright 2026 The go-ethereum Authors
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
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/eth/ethconfig"
)

// Tests that a config file leaves the legacy pool's delayed announcement on
// unless it turns it off, also with a txpool table written before the setting
// existed, which decodes into a zero pool config.
func TestLoadConfigDelayAnnounce(t *testing.T) {
	for _, tt := range []struct {
		name, file string
		off        bool
	}{
		{"no txpool table", "[Eth]\nSyncMode = \"snap\"\n", false},
		{"a table without the setting", "[Eth.TxPool]\nPriceBump = 10\n", false},
		{"turned off", "[Eth.TxPool]\nNoDelayAnnounce = true\n", true},
	} {
		file := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(file, []byte(tt.file), 0600); err != nil {
			t.Fatal(err)
		}
		cfg := gethConfig{Eth: ethconfig.Defaults}
		if err := loadConfig(file, &cfg); err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if have := cfg.Eth.TxPool.NoDelayAnnounce; have != tt.off {
			t.Errorf("%s: NoDelayAnnounce %v, want %v", tt.name, have, tt.off)
		}
	}
}
