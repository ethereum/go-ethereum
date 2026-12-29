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

//go:build freebsd || openbsd

package memlimit

import (
	"encoding/binary"

	"golang.org/x/sys/unix"
)

// totalSystemMemory returns the total physical memory in bytes.
func totalSystemMemory() (uint64, bool) {
	// hw.physmem is a u_long on FreeBSD and an int64 on OpenBSD, so its
	// width depends on the platform.
	buf, err := unix.SysctlRaw("hw.physmem")
	if err != nil {
		return 0, false
	}
	switch len(buf) {
	case 8:
		return binary.NativeEndian.Uint64(buf), true
	case 4:
		return uint64(binary.NativeEndian.Uint32(buf)), true
	default:
		return 0, false
	}
}
