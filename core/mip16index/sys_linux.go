//go:build linux

package mip16index

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

const (
	madvRandom     = syscall.MADV_RANDOM
	madvSequential = syscall.MADV_SEQUENTIAL
	madvWillNeed   = syscall.MADV_WILLNEED
	madvDontNeed   = syscall.MADV_DONTNEED
	fadvDontNeed   = 4
)

type dirLock struct {
	f *os.File
}

func acquireDirLock(path string) (*dirLock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("mip16index: index lock %s busy: %w", path, err)
	}
	return &dirLock{f: f}, nil
}

func (l *dirLock) Close() {
	if l != nil && l.f != nil {
		_ = l.f.Close()
		l.f = nil
	}
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func mmapRO(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	n := int(st.Size())
	if n == 0 {
		return nil, nil
	}
	b, err := syscall.Mmap(int(f.Fd()), 0, n, syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return nil, err
	}
	return b, nil
}

func munmapSlice(b []byte) {
	if len(b) > 0 {
		_ = syscall.Munmap(b)
	}
}

func osPageSize() uintptr {
	ps := os.Getpagesize()
	if ps < 4096 || (ps&(ps-1)) != 0 {
		return 4096
	}
	return uintptr(ps)
}

func adviseSlice(b []byte, advice int) {
	if len(b) == 0 {
		return
	}
	ps := osPageSize()
	addr := uintptr(unsafe.Pointer(&b[0]))
	aligned := addr &^ (ps - 1)
	length := (addr - aligned) + uintptr(len(b))
	_, _, _ = syscall.Syscall(syscall.SYS_MADVISE, aligned, length, uintptr(advice))
}

func adviseDontNeedSlice(b []byte) {
	ps := osPageSize()
	if uintptr(len(b)) < ps {
		return
	}
	mask := ^(ps - 1)
	base := uintptr(unsafe.Pointer(&b[0]))
	start := (base + (ps - 1)) & mask
	end := (base + uintptr(len(b))) & mask
	if end > start {
		_, _, _ = syscall.Syscall(syscall.SYS_MADVISE, start, end-start, uintptr(madvDontNeed))
	}
}

func isPageResident(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	ps := osPageSize()
	aligned := uintptr(unsafe.Pointer(&b[0])) &^ (ps - 1)
	var vec byte
	_, _, errno := syscall.Syscall(syscall.SYS_MINCORE, aligned, ps, uintptr(unsafe.Pointer(&vec)))
	return errno == 0 && (vec&1) != 0
}

func dropFileCache(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, _, errno := syscall.Syscall6(syscall.SYS_FADVISE64, f.Fd(), 0, 0, fadvDontNeed, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}
