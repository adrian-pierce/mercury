package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

type Manager struct {
	Store         *Store
	Root          string
	Repository    *Repository
	ConfineToRoot bool
	ui            *userInterface

	rootFS      *os.Root
	payloadRoot *os.Root
	storeFS     *os.Root
	storeRel    string
	lockFile    *os.File
}

func NewManager(root, storeRoot string) *Manager {
	if root == "" {
		root = "/"
	}
	store := NewStore(storeRoot)
	// Manager-owned stores must use the retained, validated handle installed by
	// Lock. Standalone Stores retain their path-based compatibility behavior.
	store.requireHandle = true
	repository := NewRepository(store.Root)
	repository.store = store
	return &Manager{
		Store:      store,
		Root:       root,
		Repository: repository,
		ui:         newUserInterface(io.Discard, io.Discard),
	}
}

// Lock serializes every local operation across mcx processes and retains the
// payload/store directory handles used for confined filesystem operations.
// ValidateRootFilesystem may prepare these handles earlier; Lock never reopens
// a validated alternate root by its mutable pathname.
func (manager *Manager) Lock() (returnErr error) {
	if manager.lockFile != nil {
		return nil
	}
	defer func() {
		if returnErr != nil {
			returnErr = errorsJoin(returnErr, manager.Unlock())
		}
	}()

	if manager.rootFS == nil {
		root, err := os.OpenRoot(manager.Root)
		if err != nil {
			return fmt.Errorf("open install root %q: %w", manager.Root, err)
		}
		manager.rootFS = root
		manager.payloadRoot = root
	}
	root := manager.rootFS

	storeRelative, err := filepath.Rel(manager.Root, manager.Store.Root)
	if err != nil || storeRelative == ".." || len(storeRelative) >= 3 && storeRelative[:3] == ".."+string(os.PathSeparator) || filepath.IsAbs(storeRelative) {
		return fmt.Errorf("store %q is outside install root %q", manager.Store.Root, manager.Root)
	}
	if storeRelative == "." {
		return fmt.Errorf("store and install root must be different directories")
	}
	manager.storeRel = filepath.ToSlash(storeRelative)

	if manager.storeFS == nil {
		if err := root.MkdirAll(filepath.FromSlash(storeRelative), 0755); err != nil {
			return fmt.Errorf("create store %q: %w", manager.Store.Root, err)
		}
		storeRoot, err := root.OpenRoot(filepath.FromSlash(storeRelative))
		if err != nil {
			return fmt.Errorf("open store %q: %w", manager.Store.Root, err)
		}
		manager.storeFS = storeRoot
	}
	storeRoot := manager.storeFS

	lockFile, err := storeRoot.OpenFile(".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open manager lock: %w", err)
	}
	manager.lockFile = lockFile
	if err := unix.Flock(int(lockFile.Fd()), unix.LOCK_EX); err != nil {
		return fmt.Errorf("acquire manager lock: %w", err)
	}
	if err := validateStoreChildrenHandle(storeRoot); err != nil {
		return err
	}
	if err := manager.Store.adoptRoot(storeRoot); err != nil {
		return fmt.Errorf("adopt store handle: %w", err)
	}
	manager.storeFS = nil
	return nil
}

func (manager *Manager) Unlock() error {
	var errs []error
	if manager.lockFile != nil {
		if err := unix.Flock(int(manager.lockFile.Fd()), unix.LOCK_UN); err != nil {
			errs = append(errs, err)
		}
		if err := manager.lockFile.Close(); err != nil {
			errs = append(errs, err)
		}
		manager.lockFile = nil
	}
	if err := manager.Store.Close(); err != nil {
		errs = append(errs, err)
	}
	if manager.storeFS != nil {
		if err := manager.storeFS.Close(); err != nil {
			errs = append(errs, err)
		}
		manager.storeFS = nil
	}
	if manager.rootFS != nil {
		if err := manager.rootFS.Close(); err != nil {
			errs = append(errs, err)
		}
		manager.rootFS = nil
		manager.payloadRoot = nil
	}
	manager.storeRel = ""
	return errorsJoin(errs...)
}

func (manager *Manager) ensureFS() error {
	if manager.payloadRoot != nil && manager.Store.root != nil && manager.lockFile != nil {
		return nil
	}
	return manager.Lock()
}

func (manager *Manager) rootRelative(absolute string) (string, error) {
	relative, err := filepath.Rel(manager.Root, absolute)
	if err != nil {
		return "", err
	}
	if relative == ".." || len(relative) >= 3 && relative[:3] == ".."+string(os.PathSeparator) || filepath.IsAbs(relative) {
		return "", fmt.Errorf("path %q escapes install root %q", absolute, manager.Root)
	}
	return relative, nil
}

func (manager *Manager) storeRelative() (string, error) {
	if manager.storeRel != "" {
		return manager.storeRel, nil
	}
	relative, err := manager.rootRelative(manager.Store.Root)
	if err != nil {
		return "", err
	}
	if relative == "." {
		return "", fmt.Errorf("store and install root must be different directories")
	}
	return filepath.ToSlash(relative), nil
}
