//go:build linux || darwin

package applet

import (
	"errors"
	"os"
	"syscall"
)

const (
	internalFlashReserve = 2621440 // 2.5 MiB hard floor
	usbStorageReserve    = 64 << 20
)

func checkSpace(dir string, size int) error {
	var s syscall.Statfs_t
	if err := syscall.Statfs(dir, &s); err != nil {
		return err
	}
	reserve := uint64(internalFlashReserve)
	if os.Getenv("RPKG_STORAGE_TIER") == "usb" {
		reserve = usbStorageReserve
	}
	if size < 0 {
		size = 0
	}
	block := uint64(s.Bsize)
	if block == 0 || uint64(s.Bavail)*block < reserve+uint64(size)+2*block {
		return errors.New("存储空间不足（需保留安全底线）")
	}
	return nil
}
