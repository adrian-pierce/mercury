package main

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const btrfsSuperMagic = 0x9123683e

type filesystemOps struct {
	statfs func(string, *unix.Statfs_t) error
	stat   func(string, *unix.Stat_t) error
}

func defaultFilesystemOps() filesystemOps {
	return filesystemOps{statfs: unix.Statfs, stat: unix.Stat}
}

// ValidateRootFilesystem places a --root operation and its store on the
// target Btrfs filesystem. The target may be a different disk from the host.
// Resolution is done before creating the store so a symlink cannot redirect
// downloads or extracted packages away from that target.
func (manager *Manager) ValidateRootFilesystem() error {
	root, store, err := validateRootFilesystem(manager.Root, manager.Store.Root, defaultFilesystemOps())
	if err != nil {
		return err
	}

	manager.Root = root
	manager.Store.Root = store
	if manager.Repository != nil {
		manager.Repository.CacheDir = filepath.Join(store, "cache")
	}
	return nil
}

func validateRootFilesystem(root, storeRoot string, ops filesystemOps) (string, string, error) {
	root, err := resolvePathForCreation(root)
	if err != nil {
		return "", "", fmt.Errorf("resolve --root: %w", err)
	}
	if err := os.MkdirAll(root, 0755); err != nil {
		return "", "", fmt.Errorf("create --root %q: %w", root, err)
	}
	if err := requireBtrfs(root, ops); err != nil {
		return "", "", err
	}

	storeRoot, err = resolvePathForCreation(storeRoot)
	if err != nil {
		return "", "", fmt.Errorf("resolve store: %w", err)
	}
	if !pathWithinRoot(root, storeRoot) {
		return "", "", fmt.Errorf("store %q resolves outside --root %q", storeRoot, root)
	}
	if err := os.MkdirAll(storeRoot, 0755); err != nil {
		return "", "", fmt.Errorf("create store %q: %w", storeRoot, err)
	}
	if err := requireBtrfs(storeRoot, ops); err != nil {
		return "", "", err
	}

	rootDevice, err := filesystemDevice(root, ops)
	if err != nil {
		return "", "", err
	}
	storeDevice, err := filesystemDevice(storeRoot, ops)
	if err != nil {
		return "", "", err
	}
	if rootDevice != storeDevice {
		return "", "", fmt.Errorf("store %q and --root %q are on different filesystem devices; the store must be on the target --root Btrfs filesystem", storeRoot, root)
	}

	return root, storeRoot, nil
}

func requireBtrfs(path string, ops filesystemOps) error {
	var stats unix.Statfs_t
	if err := ops.statfs(path, &stats); err != nil {
		return fmt.Errorf("inspect filesystem for %q: %w", path, err)
	}
	if stats.Type != btrfsSuperMagic {
		return fmt.Errorf("--root requires a Btrfs filesystem; %q has filesystem type %#x", path, stats.Type)
	}
	return nil
}

func filesystemDevice(path string, ops filesystemOps) (uint64, error) {
	var stats unix.Stat_t
	if err := ops.stat(path, &stats); err != nil {
		return 0, fmt.Errorf("inspect filesystem device for %q: %w", path, err)
	}
	return stats.Dev, nil
}

// resolvePathForCreation resolves the existing portion of path and appends
// the not-yet-created components. Unlike EvalSymlinks(path), it also works
// when the final directory does not exist yet.
func resolvePathForCreation(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	absolute = filepath.Clean(absolute)

	current := absolute
	var missing []string
	for {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			for missingIndex := len(missing) - 1; missingIndex >= 0; missingIndex-- {
				resolved = filepath.Join(resolved, missing[missingIndex])
			}
			return filepath.Clean(resolved), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}

		parent := filepath.Dir(current)
		if parent == current {
			return "", err
		}
		missing = append(missing, filepath.Base(current))
		current = parent
	}
}

func rootedPath(root, name string) string {
	return filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(path.Clean(name), "/")))
}

func pathWithinRoot(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return relative != ".." && !strings.HasPrefix(relative, ".."+string(os.PathSeparator))
}
