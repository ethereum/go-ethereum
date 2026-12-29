//go:build unix && !linux

package mip16index

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

const (
	madvRandom     = 1
	madvSequential = 2
	madvWillNeed   = 3
	madvDontNeed   = 4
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
	if err := d.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) {
		return err
	}
	return nil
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

func adviseSlice([]byte, int)     {}
func adviseDontNeedSlice([]byte)  {}
func isPageResident([]byte) bool  { return true }
func dropFileCache(string) error  { return nil }
