package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"syscall"
)

const modeMask = os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky

func fileMode(info os.FileInfo) os.FileMode {
	return info.Mode() & modeMask
}

// hashOpenFile hashes the complete open file and restores its original offset.
func hashOpenFile(file *os.File) (digest string, returnErr error) {
	offset, err := file.Seek(0, io.SeekCurrent)
	if err != nil {
		return "", err
	}
	defer func() {
		_, err := file.Seek(offset, io.SeekStart)
		if returnErr == nil && err != nil {
			digest = ""
			returnErr = err
		}
	}()
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}

	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func hashFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()

	return hashOpenFile(file)
}

// openRootTemp creates a randomly named regular file beneath root. os.Root
// deliberately has no CreateTemp method, so names come from crypto/rand and
// are opened with O_EXCL.
func openRootTemp(root *os.Root, directory, prefix string) (*os.File, string, error) {
	if directory == "" {
		directory = "."
	}
	for attempt := 0; attempt < 128; attempt++ {
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return nil, "", fmt.Errorf("generate temporary name: %w", err)
		}
		name := path.Join(directory, "."+prefix+"-"+hex.EncodeToString(random[:]))
		file, err := root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		if err == nil {
			return file, name, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, "", err
		}
	}
	return nil, "", fmt.Errorf("cannot allocate a unique temporary file in %q", directory)
}

// syncRootDir syncs a directory where the filesystem supports directory sync.
func syncRootDir(root *os.Root, name string) error {
	if name == "" {
		name = "."
	}
	directory, err := root.Open(name)
	if err != nil {
		return err
	}
	syncErr := directory.Sync()
	closeErr := directory.Close()
	if errors.Is(syncErr, syscall.EINVAL) || errors.Is(syncErr, syscall.ENOTSUP) || errors.Is(syncErr, syscall.ENOTTY) {
		syncErr = nil
	}
	return errors.Join(syncErr, closeErr)
}

// writeRootFileAtomic writes and syncs a temporary regular file before
// atomically renaming it to name. Both paths are relative to root.
func writeRootFileAtomic(root *os.Root, directory, name string, data []byte, mode os.FileMode) (returnErr error) {
	temporary, temporaryName, err := openRootTemp(root, directory, "tmp")
	if err != nil {
		return err
	}
	defer func() {
		temporary.Close()
		if err := root.Remove(temporaryName); err != nil && !os.IsNotExist(err) && returnErr == nil {
			returnErr = err
		}
	}()

	if _, err := temporary.Write(data); err != nil {
		return err
	}
	if err := temporary.Chmod(mode); err != nil {
		return err
	}
	if err := temporary.Sync(); err != nil {
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := root.Rename(temporaryName, path.Join(directory, name)); err != nil {
		return err
	}
	return syncRootDir(root, directory)
}

// removeEmptyPath removes a file, symlink, or empty directory. It never
// recursively deletes a directory containing unexpected or user-added files.
func removeEmptyPath(path string) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		if len(entries) != 0 {
			return fmt.Errorf("directory is not empty; refusing to remove unexpected files")
		}
	}
	return os.Remove(path)
}

// removePrivateTree cleans only randomly named temporary directories created
// by mcx. Shared target and store directories must use removeEmptyPath or
// removeVerifiedDirectory instead.
func removePrivateTree(root string) error {
	var paths []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		paths = append(paths, path)
		return nil
	})
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	sort.Slice(paths, func(left, right int) bool {
		return len(paths[left]) > len(paths[right])
	})
	var errs []error
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func writeRepositoryFileAtomic(filePath string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(filePath), 0755); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(filePath), ".repository-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer func() {
		temporary.Close()
		os.Remove(temporaryPath)
	}()
	if _, err := temporary.Write(data); err != nil {
		return err
	}
	if err := temporary.Chmod(0644); err != nil {
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporaryPath, filePath)
}
