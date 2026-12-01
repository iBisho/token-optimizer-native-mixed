//go:build windows

package main

// pt_quality_fstat_windows.go: os.fstat(handle.fileno()) as CPython 3.12+
// reports it on Windows (Python/fileutils.c _Py_fstat_noraise and
// _Py_attribute_data_to_stat), for quality_checkpoint.save / restore /
// status_telemetry (skills/token-optimizer/scripts/_measure/
// quality_checkpoint.py): st_dev is FILE_ID_INFO.VolumeSerialNumber (64 bits)
// and st_ino the 128-bit FILE_ID_INFO.FileId (high << 64 | low), falling back
// to the 32-bit volume serial and the 64-bit file index when FileIdInfo is
// not available, exactly like CPython.

import (
	"encoding/binary"
	"math/big"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// FILE_BASIC_INFO and FILE_ID_INFO (8-byte aligned, as the API requires).
type ptQFileBasicInfo struct {
	CreationTime, LastAccessTime, LastWriteTime, ChangeTime int64
	FileAttributes                                          uint32
	_                                                       uint32
}

type ptQFileIDInfo struct {
	VolumeSerialNumber uint64
	FileID             [16]byte
}

// ptQFstat returns (st_dev, st_ino, st_size) of an open file; ok=false where
// os.fstat raises OSError.
func ptQFstat(f *os.File) (dev, ino *big.Int, size int64, ok bool) {
	h := windows.Handle(f.Fd())
	typ, err := windows.GetFileType(h)
	if err != nil || typ != windows.FILE_TYPE_DISK {
		// A non-disk handle is st_dev = st_ino = st_size = 0 in CPython; a
		// transcript never is one, so this port does not model it.
		ptQFail("fstat of a non-disk handle")
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return nil, nil, 0, false
	}
	var basic ptQFileBasicInfo
	if err := windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))); err != nil {
		return nil, nil, 0, false
	}
	size = int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow)
	var id ptQFileIDInfo
	if err := windows.GetFileInformationByHandleEx(h, windows.FileIdInfo, (*byte)(unsafe.Pointer(&id)), uint32(unsafe.Sizeof(id))); err == nil {
		dev = new(big.Int).SetUint64(id.VolumeSerialNumber)
		lo := binary.LittleEndian.Uint64(id.FileID[0:8])
		hi := binary.LittleEndian.Uint64(id.FileID[8:16])
		if lo != 0 || hi != 0 {
			ino = new(big.Int).SetUint64(hi)
			ino.Lsh(ino, 64)
			ino.Or(ino, new(big.Int).SetUint64(lo))
			return dev, ino, size, true
		}
	} else {
		dev = new(big.Int).SetUint64(uint64(info.VolumeSerialNumber))
	}
	ino = new(big.Int).SetUint64(uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow))
	return dev, ino, size, true
}
