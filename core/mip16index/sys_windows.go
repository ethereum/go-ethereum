//go:build windows

package mip16index

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

const (
	madvRandom     = 1
	madvSequential = 2
	madvWillNeed   = 3
	madvDontNeed   = 4
)

type dirLock struct {
	h syscall.Handle
}

func acquireDirLock(path string) (*dirLock, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(
		p,
		syscall.GENERIC_READ|syscall.GENERIC_WRITE,
		0, // exclusive: no sharing allowed
		nil,
		syscall.OPEN_ALWAYS,
		syscall.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return nil, fmt.Errorf("mip16index: index lock %s busy: %w", path, err)
	}
	return &dirLock{h: h}, nil
}

func (l *dirLock) Close() {
	if l != nil && l.h != 0 && l.h != syscall.InvalidHandle {
		_ = syscall.CloseHandle(l.h)
		l.h = 0
	}
}

func syncDir(string) error { return nil }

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
	size := st.Size()
	if size == 0 {
		return nil, nil
	}
	sizeHi := uint32(uint64(size) >> 32)
	sizeLo := uint32(uint64(size))
	mh, err := syscall.CreateFileMapping(syscall.Handle(f.Fd()), nil, syscall.PAGE_READONLY, sizeHi, sizeLo, nil)
	if err != nil {
		return nil, err
	}
	defer syscall.CloseHandle(mh)
	addr, err := syscall.MapViewOfFile(mh, syscall.FILE_MAP_READ, 0, 0, uintptr(size))
	if err != nil {
		return nil, err
	}
	return unsafe.Slice((*byte)(unsafe.Pointer(addr)), int(size)), nil
}

func munmapSlice(b []byte) {
	if len(b) > 0 {
		_ = syscall.UnmapViewOfFile(uintptr(unsafe.Pointer(&b[0])))
	}
}

func adviseSlice([]byte, int)    {}
func adviseDontNeedSlice([]byte) {}
func isPageResident([]byte) bool { return true }
func dropFileCache(string) error { return nil }
