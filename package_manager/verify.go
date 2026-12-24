package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"syscall"

	"golang.org/x/sys/unix"
)

type verifyAction struct {
	entry         payloadEntry
	sourceInfo    os.FileInfo
	targetInfo    os.FileInfo
	source        *os.File
	sourceHash    string
	replace       bool
	chmod         bool
	symlinkTarget string
	installed     bool
	installedInfo os.FileInfo
	backedUp      bool
	backup        string
	chmodDone     bool
	originalMode  os.FileMode
}

func openRegularAtRoot(root *os.Root, name string) (*os.File, os.FileInfo, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%q is not a regular file", name)
	}
	file, err := root.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	openedInfo, err := file.Stat()
	if err != nil || !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
		file.Close()
		if err == nil {
			err = fmt.Errorf("file changed while opening")
		}
		return nil, nil, err
	}
	return file, openedInfo, nil
}

func preflightVerificationParents(root *os.Root, name string) error {
	for _, ancestor := range pathAncestors(name) {
		info, err := root.Lstat(ancestor)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("parent %q is a symlink or non-directory", ancestor)
		}
	}
	return nil
}

// Verify checks every owned path and restores it from the extracted payload.
// All sources and targets are preflighted before the first repair, and applied
// repairs are rolled back if a later operation fails.
func (manager *Manager) Verify(name string) (returnErr error) {
	if err := manager.ensureFS(); err != nil {
		return err
	}
	rec, err := manager.Store.LoadInstalled(name)
	if os.IsNotExist(err) {
		return fmt.Errorf("package %q is not installed", name)
	}
	if err != nil {
		return err
	}
	meta, err := manager.installedMetadata(rec)
	if err != nil {
		return fmt.Errorf("verify package %q: %w", name, err)
	}
	archivePath := filepath.Join(manager.cacheDir(), rec.FullName+".mcx")
	if err := manager.validateExtractionCache(archivePath, meta); err != nil {
		return fmt.Errorf("verify package %q: cached extraction does not match its archived payload: %w", name, err)
	}
	payload, err := manager.Store.root.OpenRoot(path.Join("packages", rec.FullName, "payload"))
	if err != nil {
		return err
	}
	defer payload.Close()
	entries, err := walkPayloadRoot(payload)
	if err != nil {
		return err
	}
	entryByName := make(map[string]payloadEntry, len(entries))
	for _, entry := range entries {
		entryByName[entry.name] = entry
	}

	var allActions []*verifyAction
	defer func() {
		for _, action := range allActions {
			if action.source != nil {
				if err := action.source.Close(); returnErr == nil && err != nil {
					returnErr = err
				}
				action.source = nil
			}
		}
	}()
	actionsByEntry := make(map[string]*verifyAction, len(rec.Files))
	for _, recorded := range rec.Files {
		rel, err := cleanPayloadRelative(recorded)
		if err != nil {
			return err
		}
		entry, exists := entryByName[rel]
		if !exists {
			return fmt.Errorf("verify package %q: recorded source %q is missing", name, rel)
		}
		if err := manager.validatePayloadPath(rel, entry.mode); err != nil {
			return fmt.Errorf("verify package %q: %w", name, err)
		}
		if err := preflightVerificationParents(payload, rel); err != nil {
			return fmt.Errorf("unsafe source %q: %w", rel, err)
		}
		if err := preflightVerificationParents(manager.payloadRoot, rel); err != nil {
			return fmt.Errorf("unsafe target %q: %w", rel, err)
		}
		action := &verifyAction{entry: entry, originalMode: 0}
		action.sourceInfo, err = payload.Lstat(rel)
		if err != nil {
			return fmt.Errorf("source unavailable for %q: %w", rel, err)
		}
		action.targetInfo, err = manager.payloadRoot.Lstat(rel)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("inspect target %q: %w", rel, err)
		}
		if err == nil && action.targetInfo.IsDir() {
			entries, readErr := fs.ReadDir(manager.payloadRoot.FS(), rel)
			if readErr != nil {
				return readErr
			}
			if len(entries) != 0 {
				return fmt.Errorf("target %q is a non-empty directory; refusing recursive replacement", rel)
			}
		}

		switch {
		case action.sourceInfo.Mode()&os.ModeSymlink != 0:
			action.symlinkTarget, err = payload.Readlink(rel)
			if err != nil {
				return err
			}
			if action.targetInfo == nil || action.targetInfo.Mode()&os.ModeSymlink == 0 {
				action.replace = true
			} else {
				current, readErr := manager.payloadRoot.Readlink(rel)
				if readErr != nil {
					return readErr
				}
				action.replace = current != action.symlinkTarget
			}
		case action.sourceInfo.Mode().IsRegular():
			action.source, action.sourceInfo, err = openRegularAtRoot(payload, rel)
			if err != nil {
				return fmt.Errorf("open source %q: %w", rel, err)
			}
			action.sourceHash, err = hashOpenFile(action.source)
			if err != nil {
				return fmt.Errorf("hash source %q: %w", rel, err)
			}
			if action.targetInfo == nil || !action.targetInfo.Mode().IsRegular() {
				action.replace = true
			} else {
				target, _, openErr := openRegularAtRoot(manager.payloadRoot, rel)
				if openErr != nil {
					return fmt.Errorf("open target %q: %w", rel, openErr)
				}
				targetHash, hashErr := hashOpenFile(target)
				closeErr := target.Close()
				if hashErr != nil || closeErr != nil {
					return errorsJoin(hashErr, closeErr)
				}
				action.replace = targetHash != action.sourceHash
				stats, ok := action.targetInfo.Sys().(*syscall.Stat_t)
				if !ok {
					return fmt.Errorf("target %q has no link-count information", rel)
				}
				if entry.nlink == 0 {
					return fmt.Errorf("source %q has no link-count information", rel)
				}
				if uint32(stats.Nlink) != entry.nlink {
					action.replace = true
				}
				action.chmod = !action.replace && fileMode(action.sourceInfo) != fileMode(action.targetInfo)
				action.originalMode = fileMode(action.targetInfo)
			}
		default:
			return fmt.Errorf("source %q is not a regular file or symlink", rel)
		}
		actionsByEntry[rel] = action
		allActions = append(allActions, action)
	}
	for _, entry := range entries {
		if !entry.mode.IsDir() && actionsByEntry[entry.name] == nil {
			return fmt.Errorf("verify package %q: cached payload path %q is not present in its installed record", name, entry.name)
		}
	}

	// Repair a complete hardlink group whenever any member is missing, changed,
	// or no longer linked to the other installed members. Repairing only the
	// changed pathname would silently flatten the remaining hardlinks.
	actionByName := make(map[string]*verifyAction)
	var actions []*verifyAction
	for _, action := range allActions {
		if action.replace || action.chmod {
			actionByName[action.entry.name] = action
			actions = append(actions, action)
		}
	}
	groups := make(map[[2]uint64][]*verifyAction)
	for _, entry := range entries {
		if !entry.mode.IsRegular() || entry.nlink < 2 {
			continue
		}
		action := actionsByEntry[entry.name]
		if action == nil {
			return fmt.Errorf("verify package %q: hardlink member %q is not recorded", name, entry.name)
		}
		key := [2]uint64{entry.device, entry.inode}
		groups[key] = append(groups[key], action)
	}
	groupKeys := make([][2]uint64, 0, len(groups))
	for key := range groups {
		groupKeys = append(groupKeys, key)
	}
	sort.Slice(groupKeys, func(left, right int) bool {
		return groups[groupKeys[left]][0].entry.name < groups[groupKeys[right]][0].entry.name
	})
	for _, key := range groupKeys {
		group := groups[key]
		expectedLinks := group[0].entry.nlink
		if expectedLinks < 2 || uint32(len(group)) != expectedLinks {
			return fmt.Errorf("verify package %q: hardlink group at %q has %d recorded members, want %d", name, group[0].entry.name, len(group), expectedLinks)
		}
		needsRepair := false
		var firstTarget os.FileInfo
		for _, action := range group {
			if action.entry.nlink != expectedLinks || action.replace || action.chmod || action.targetInfo == nil || !action.targetInfo.Mode().IsRegular() {
				needsRepair = true
			}
			if action.targetInfo != nil && action.targetInfo.Mode().IsRegular() {
				stats, ok := action.targetInfo.Sys().(*syscall.Stat_t)
				if !ok || uint32(stats.Nlink) != expectedLinks {
					needsRepair = true
				}
				if firstTarget == nil {
					firstTarget = action.targetInfo
				} else if !os.SameFile(firstTarget, action.targetInfo) {
					needsRepair = true
				}
			}
		}
		if !needsRepair {
			continue
		}
		for _, action := range group {
			action.replace = true
			action.chmod = false
			if actionByName[action.entry.name] == nil {
				actionByName[action.entry.name] = action
				actions = append(actions, action)
			}
		}
	}
	if len(actions) == 0 {
		return nil
	}
	sort.Slice(actions, func(left, right int) bool { return actions[left].entry.name < actions[right].entry.name })
	actionSet := make(map[string]*verifyAction, len(actions))
	for _, action := range actions {
		actionSet[action.entry.name] = action
	}
	ordered := make([]*verifyAction, 0, len(actions))
	visitState := make(map[*verifyAction]uint8)
	var addAction func(*verifyAction) error
	addAction = func(action *verifyAction) error {
		switch visitState[action] {
		case 1:
			return fmt.Errorf("hardlink repair cycle at %q", action.entry.name)
		case 2:
			return nil
		}
		visitState[action] = 1
		if parent := actionSet[action.entry.hardlink]; parent != nil {
			if err := addAction(parent); err != nil {
				return err
			}
		}
		visitState[action] = 2
		ordered = append(ordered, action)
		return nil
	}
	for _, action := range actions {
		if err := addAction(action); err != nil {
			return err
		}
	}
	actions = ordered
	for _, action := range actions {
		if action.entry.hardlink != "" {
			found := false
			for _, possibleParent := range actions {
				if possibleParent.entry.name == action.entry.hardlink {
					found = true
					break
				}
			}
			if !found {
				// The canonical target may already be correct and therefore have no
				// action; it is still a valid link source.
				if _, err := manager.payloadRoot.Lstat(action.entry.hardlink); err != nil {
					return fmt.Errorf("hardlink parent %q is unavailable", action.entry.hardlink)
				}
			}
		}
	}

	storeRel, err := manager.storeRelative()
	if err != nil {
		return err
	}
	suffix, err := randomSuffix()
	if err != nil {
		return err
	}
	transactionRel := path.Join(filepath.ToSlash(storeRel), "transactions", "verify-"+suffix)
	if err := manager.rootFS.MkdirAll(transactionRel, 0700); err != nil {
		return err
	}
	committed := false
	defer func() {
		if returnErr != nil && !committed {
			if rollbackErr := manager.rollbackVerification(actions); rollbackErr != nil {
				returnErr = fmt.Errorf("%w; verify rollback also failed; backups preserved at %q: %v", returnErr, transactionRel, rollbackErr)
				return
			}
			returnErr = fmt.Errorf("%w; all repairs were rolled back", returnErr)
		}
		if committed || returnErr != nil {
			if cleanupErr := removeRootTree(manager.rootFS, transactionRel); cleanupErr != nil {
				returnErr = errorsJoin(returnErr, fmt.Errorf("verification backup cleanup failed; remaining data is preserved at %q: %w", transactionRel, cleanupErr))
			}
		}
	}()

	for index, action := range actions {
		rel := action.entry.name
		currentInfo, err := manager.payloadRoot.Lstat(rel)
		if action.targetInfo == nil {
			if !os.IsNotExist(err) {
				if err == nil {
					err = fmt.Errorf("target appeared during verification")
				}
				return err
			}
		} else {
			if err != nil || !os.SameFile(action.targetInfo, currentInfo) {
				if err == nil {
					err = fmt.Errorf("target changed during verification")
				}
				return fmt.Errorf("target %q: %w", rel, err)
			}
		}
		if action.replace {
			if action.targetInfo != nil {
				action.backup = path.Join(transactionRel, "files", fmt.Sprintf("%d", index))
				if err := manager.rootFS.MkdirAll(path.Dir(action.backup), 0700); err != nil {
					return err
				}
				if err := manager.rootFS.Rename(rel, action.backup); err != nil {
					return err
				}
				action.backedUp = true
			}
			var createErr error
			switch {
			case action.entry.mode&os.ModeSymlink != 0:
				if err := manager.payloadRoot.MkdirAll(path.Dir(rel), 0755); err != nil {
					return err
				}
				createErr = manager.payloadRoot.Symlink(action.symlinkTarget, rel)
			case action.entry.hardlink != "":
				if err := manager.payloadRoot.MkdirAll(path.Dir(rel), 0755); err != nil {
					return err
				}
				createErr = manager.payloadRoot.Link(action.entry.hardlink, rel)
			default:
				actualHash, err := hashOpenFile(action.source)
				if err != nil {
					return err
				}
				if actualHash != action.sourceHash {
					return fmt.Errorf("source %q changed during verification", rel)
				}
				createErr = reflinkOpenFile(action.source, manager.payloadRoot, rel, fileMode(action.sourceInfo))
			}
			if createErr != nil {
				return createErr
			}
			action.installed = true
			action.installedInfo, err = manager.payloadRoot.Lstat(rel)
			if err != nil {
				return fmt.Errorf("inspect repaired path %q: %w", rel, err)
			}
		} else if action.chmod {
			target, info, err := openRegularAtRoot(manager.payloadRoot, rel)
			if err != nil {
				return err
			}
			if !os.SameFile(info, action.targetInfo) {
				target.Close()
				return fmt.Errorf("target %q changed before chmod", rel)
			}
			action.chmodDone = true
			chmodErr := target.Chmod(fileMode(action.sourceInfo))
			closeErr := target.Close()
			if chmodErr != nil || closeErr != nil {
				return errorsJoin(chmodErr, closeErr)
			}
		}
	}
	committed = true
	return nil
}

func (manager *Manager) rollbackVerification(actions []*verifyAction) error {
	var errs []error
	for index := len(actions) - 1; index >= 0; index-- {
		action := actions[index]
		rel := action.entry.name
		if action.replace {
			if !action.installed && !action.backedUp {
				continue
			}
			currentInfo, err := manager.payloadRoot.Lstat(rel)
			switch {
			case err == nil && action.installed:
				if action.installedInfo == nil || !os.SameFile(action.installedInfo, currentInfo) {
					errs = append(errs, fmt.Errorf("rollback %q: repaired path changed; preserving it and its backup", rel))
					continue
				}
				if err := manager.payloadRoot.Remove(rel); err != nil {
					errs = append(errs, fmt.Errorf("rollback %q: %w", rel, err))
					continue
				}
			case err == nil:
				// A backup exists but creation did not complete. An unexpected
				// destination must not be deleted to make rollback look successful.
				errs = append(errs, fmt.Errorf("rollback %q: destination appeared after a failed repair; preserving it and its backup", rel))
				continue
			case !os.IsNotExist(err):
				errs = append(errs, fmt.Errorf("rollback %q: %w", rel, err))
				continue
			}
			if action.backedUp {
				if err := manager.rootFS.MkdirAll(path.Dir(rel), 0755); err != nil {
					errs = append(errs, err)
					continue
				}
				if err := manager.rootFS.Rename(action.backup, rel); err != nil {
					errs = append(errs, fmt.Errorf("restore %q: %w", rel, err))
				}
			}
		} else if action.chmodDone {
			target, _, err := openRegularAtRoot(manager.payloadRoot, rel)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			chmodErr := target.Chmod(action.originalMode)
			closeErr := target.Close()
			if chmodErr != nil || closeErr != nil {
				errs = append(errs, errorsJoin(chmodErr, closeErr))
			}
		}
	}
	return errors.Join(errs...)
}

// recordedPath remains as a lexical validation helper for diagnostics and
// compatibility. Filesystem operations use os.Root handles instead.
func recordedPath(root, rel string) (string, error) {
	clean, err := cleanPayloadRelative(rel)
	if err != nil {
		return "", err
	}
	result := filepath.Join(root, filepath.FromSlash(clean))
	if !pathWithinRoot(root, result) {
		return "", fmt.Errorf("path %q escapes %q", rel, root)
	}
	return result, nil
}

func parentWithinRoot(root, name string) error {
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	resolvedParent, err := resolvePathForCreation(filepath.Dir(name))
	if err != nil {
		return err
	}
	if !pathWithinRoot(absoluteRoot, resolvedParent) {
		return fmt.Errorf("parent of %q resolves outside %q", name, root)
	}
	return nil
}
