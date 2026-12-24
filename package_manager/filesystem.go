package main

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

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
func (manager *Manager) ValidateRootFilesystem() (returnErr error) {
	if manager.lockFile != nil {
		return fmt.Errorf("cannot validate a root while the manager is locked")
	}
	if err := manager.Unlock(); err != nil {
		return err
	}
	defer func() {
		if returnErr != nil {
			returnErr = errorsJoin(returnErr, manager.Unlock())
		}
	}()

	root, store, err := validateRootFilesystem(manager.Root, manager.Store.Root, defaultFilesystemOps())
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(root, store)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) || filepath.IsAbs(relative) {
		return fmt.Errorf("store %q must be a proper descendant of install root %q", store, root)
	}

	// Retain the exact directories whose filesystems are checked below. Lock
	// reuses these handles rather than resolving either pathname again.
	rootHandle, err := os.OpenRoot(root)
	if err != nil {
		return fmt.Errorf("open validated install root %q: %w", root, err)
	}
	manager.rootFS = rootHandle
	manager.payloadRoot = rootHandle
	rootDescriptor, err := rootHandle.Open(".")
	if err != nil {
		return err
	}
	rootFSErr := requireBtrfsDescriptor(rootDescriptor)
	rootDevice, rootDeviceErr := filesystemDeviceDescriptor(rootDescriptor)
	rootCloseErr := rootDescriptor.Close()
	if err := errorsJoin(rootFSErr, rootDeviceErr, rootCloseErr); err != nil {
		return err
	}

	storeHandle, err := rootHandle.OpenRoot(filepath.FromSlash(relative))
	if err != nil {
		return fmt.Errorf("open validated store %q: %w", store, err)
	}
	manager.storeFS = storeHandle
	manager.storeRel = filepath.ToSlash(relative)
	storeDescriptor, err := storeHandle.Open(".")
	if err != nil {
		return err
	}
	storeFSErr := requireBtrfsDescriptor(storeDescriptor)
	storeDevice, storeDeviceErr := filesystemDeviceDescriptor(storeDescriptor)
	storeCloseErr := storeDescriptor.Close()
	if err := errorsJoin(storeFSErr, storeDeviceErr, storeCloseErr); err != nil {
		return err
	}
	if rootDevice != storeDevice {
		return fmt.Errorf("store %q and --root %q are on different filesystem devices; the store must be on the target --root Btrfs filesystem", store, root)
	}

	manager.Root = filepath.Clean(root)
	manager.Store.Root = filepath.Clean(store)
	if manager.Repository != nil {
		manager.Repository.CacheDir = filepath.Join(manager.Store.Root, "cache")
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
	if filepath.Clean(storeRoot) == filepath.Clean(root) {
		return "", "", fmt.Errorf("store and install root must be different directories")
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

func (manager *Manager) validateStoreChildren() error {
	if manager.storeFS != nil {
		return validateStoreChildrenHandle(manager.storeFS)
	}
	root, err := os.OpenRoot(manager.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	relative, err := manager.rootRelative(manager.Store.Root)
	if err != nil {
		return err
	}
	store, err := root.OpenRoot(relative)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer store.Close()
	return validateStoreChildrenHandle(store)
}

func validateStoreChildrenHandle(store *os.Root) error {
	for _, name := range []string{"packages", "installed", "cache"} {
		info, err := store.Lstat(name)
		if os.IsNotExist(err) {
			if err := store.Mkdir(name, 0755); err != nil {
				return fmt.Errorf("create store directory %q: %w", name, err)
			}
		} else if err != nil {
			return err
		} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("store path %q must be a real directory, not a symlink or file", name)
		}
		child, err := store.OpenRoot(name)
		if err != nil {
			return fmt.Errorf("confine store directory %q: %w", name, err)
		}
		if err := child.Close(); err != nil {
			return err
		}
	}
	return nil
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

func requireBtrfsDescriptor(file *os.File) error {
	var stats unix.Statfs_t
	if err := unix.Fstatfs(int(file.Fd()), &stats); err != nil {
		return fmt.Errorf("inspect opened root filesystem: %w", err)
	}
	if stats.Type != btrfsSuperMagic {
		return fmt.Errorf("--root requires a Btrfs filesystem; opened root has filesystem type %#x", stats.Type)
	}
	return nil
}

func filesystemDeviceDescriptor(file *os.File) (uint64, error) {
	info, err := file.Stat()
	if err != nil {
		return 0, fmt.Errorf("inspect opened root device: %w", err)
	}
	stats, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("inspect opened root device: filesystem statistics are unavailable")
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
