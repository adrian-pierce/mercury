package main

import (
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const FICLONE = 0x40049409

func cleanPayloadRelative(name string) (string, error) {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || strings.ContainsRune(name, '\x00') {
		return "", fmt.Errorf("path %q is not a safe relative path", name)
	}
	clean := path.Clean(name)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || clean != name || strings.HasSuffix(name, "/") {
		return "", fmt.Errorf("path %q is not normalized", name)
	}
	return clean, nil
}

// reflinkOpenFile creates dst exclusively beneath dstRoot. Existing destinations
// are never removed here; callers must explicitly establish ownership first.
func reflinkOpenFile(src *os.File, dstRoot *os.Root, dst string, mode os.FileMode) (err error) {
	dst, err = cleanPayloadRelative(dst)
	if err != nil {
		return err
	}
	sourceInfo, err := src.Stat()
	if err != nil {
		return fmt.Errorf("inspect reflink source: %w", err)
	}
	if !sourceInfo.Mode().IsRegular() {
		return fmt.Errorf("reflink source is not a regular file")
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := dstRoot.MkdirAll(path.Dir(dst), 0755); err != nil {
		return fmt.Errorf("create parent directory for %q: %w", dst, err)
	}
	dstF, err := dstRoot.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("create destination %q without replacing an existing path: %w", dst, err)
	}
	complete := false
	defer func() {
		if !complete {
			_ = dstF.Close()
			_ = dstRoot.Remove(dst)
		}
	}()

	_, _, errno := unix.Syscall(unix.SYS_IOCTL, dstF.Fd(), FICLONE, src.Fd())
	if errno != 0 {
		if errno == unix.EXDEV {
			return fmt.Errorf("reflink %q: source and destination are on different filesystems; both must be on the --root Btrfs filesystem", dst)
		}
		return fmt.Errorf("reflink %q: %w", dst, errno)
	}
	if err := dstF.Chmod(mode); err != nil {
		return fmt.Errorf("chmod destination %q: %w", dst, err)
	}
	if err := dstF.Close(); err != nil {
		return fmt.Errorf("close destination %q: %w", dst, err)
	}
	complete = true
	return nil
}

// Reflink is retained for callers that already established destination
// ownership. It deliberately does not remove an existing destination.
func Reflink(src, dst string, mode os.FileMode) error {
	srcF, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open source %q: %w", src, err)
	}
	defer srcF.Close()
	parentPath, err := resolvePathForCreation(filepath.Dir(dst))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(parentPath, 0755); err != nil {
		return err
	}
	parent, err := os.OpenRoot(parentPath)
	if err != nil {
		return err
	}
	defer parent.Close()
	return reflinkOpenFile(srcF, parent, filepath.Base(dst), mode)
}
