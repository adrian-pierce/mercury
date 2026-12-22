package main

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const FICLONE = 0x40049409

func Reflink(src, dst string, mode os.FileMode) error {
	srcF, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("Opening source '%s' — %w", src, err)
	}
	defer srcF.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return fmt.Errorf("Creating directory '%s' — %w", filepath.Dir(dst), err)
	}

	if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("Remove existing '%s' — %w", dst, err)
	}

	dstF, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("Creating destination '%s': %w", dst, err)
	}

	_, _, errno := unix.Syscall(unix.SYS_IOCTL, dstF.Fd(), FICLONE, srcF.Fd())
	if errno != 0 {
		dstF.Close()
		os.Remove(dst)
		if errno == unix.EXDEV {
			return fmt.Errorf("Ficlone '%s' -> '%s' — source and destination are on different filesystems; both must be on the --root Btrfs filesystem", src, dst)
		}
		return fmt.Errorf("Ficlone '%s' -> '%s' — %w", src, dst, errno)
	}

	if err := dstF.Close(); err != nil {
		return err
	}

	return os.Chmod(dst, mode)
}
