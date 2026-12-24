package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

type payloadEntry struct {
	name     string
	mode     os.FileMode
	hardlink string
	device   uint64
	inode    uint64
	nlink    uint32 // members of this inode group within payload, not global st.nlink
}

type trackedPayloadPath struct {
	name string
	info os.FileInfo
}

type preparedPackage struct {
	plan     *plannedPackage
	meta     *Metadata
	fullName string
	tempRel  string
	tempPath string
	entries  []payloadEntry
}

func randomSuffix() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(value[:]), nil
}

func (manager *Manager) newExtractionTemp(prefix string) (string, string, error) {
	if err := manager.ensureFS(); err != nil {
		return "", "", err
	}
	if err := manager.Store.root.MkdirAll("packages", 0755); err != nil {
		return "", "", err
	}
	for attempts := 0; attempts < 100; attempts++ {
		suffix, err := randomSuffix()
		if err != nil {
			return "", "", err
		}
		rel := path.Join("packages", prefix+suffix)
		err = manager.Store.root.Mkdir(rel, 0700)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		return rel, filepath.Join(manager.Store.Root, filepath.FromSlash(rel)), nil
	}
	return "", "", fmt.Errorf("could not allocate a unique extraction directory")
}

func removeRootTree(root *os.Root, name string) error {
	var paths []string
	err := fs.WalkDir(root.FS(), name, func(current string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		paths = append(paths, current)
		return nil
	})
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	sort.Slice(paths, func(left, right int) bool { return len(paths[left]) > len(paths[right]) })
	var errs []error
	for _, current := range paths {
		if current == "." {
			continue
		}
		if err := root.Remove(current); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (manager *Manager) cleanupPrepared(prepared *preparedPackage) error {
	if prepared == nil || prepared.tempRel == "" {
		return nil
	}
	err := removeRootTree(manager.Store.root, prepared.tempRel)
	prepared.tempRel = ""
	return err
}

func sameMetadata(left, right *Metadata) bool {
	return left != nil && right != nil && left.Name == right.Name && left.Version == right.Version && left.Release == right.Release && left.FullName() == right.FullName()
}

// preparePackage hashes, inspects, and extracts one archive from the same open
// file. A second hash after extraction detects modification between the passes.
func (manager *Manager) preparePackage(pkg *plannedPackage) (_ *preparedPackage, err error) {
	if err := manager.ensureFS(); err != nil {
		return nil, err
	}
	cacheRel, err := manager.cacheRelative()
	if err != nil {
		return nil, err
	}
	archiveRel, err := filepath.Rel(manager.cacheDir(), pkg.archivePath)
	if err != nil || archiveRel == "." || archiveRel == ".." || strings.HasPrefix(archiveRel, ".."+string(os.PathSeparator)) || filepath.IsAbs(archiveRel) {
		return nil, fmt.Errorf("archive %q is outside the repository cache", pkg.archivePath)
	}
	archive, err := manager.Store.root.Open(path.Join(cacheRel, filepath.ToSlash(archiveRel)))
	if err != nil {
		return nil, err
	}
	defer archive.Close()
	info, err := archive.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("archive %q is not a regular file", pkg.archivePath)
	}
	scan, actualHash, err := scanArchiveFileWithHash(archive, pkg.sha256)
	if err != nil {
		return nil, fmt.Errorf("inspect archive %q: %w", pkg.archivePath, err)
	}
	if pkg.meta != nil && !sameMetadata(scan.metadata, pkg.meta) {
		return nil, fmt.Errorf("archive %q changed after dependency resolution", pkg.archivePath)
	}

	prepared := &preparedPackage{plan: pkg, meta: scan.metadata, fullName: scan.metadata.FullName()}
	defer func() {
		if err != nil {
			_ = manager.cleanupPrepared(prepared)
		}
	}()
	prepared.tempRel, prepared.tempPath, err = manager.newExtractionTemp(".extracting-")
	if err != nil {
		return nil, err
	}
	tempRoot, err := manager.Store.root.OpenRoot(prepared.tempRel)
	if err != nil {
		return nil, err
	}
	extractErr := extractScannedArchiveVerified(archive, tempRoot, scan, actualHash)
	closeErr := tempRoot.Close()
	if extractErr != nil || closeErr != nil {
		return nil, fmt.Errorf("extract archive %q: %w", pkg.archivePath, errorsJoin(extractErr, closeErr))
	}
	payload, err := manager.Store.root.OpenRoot(path.Join(prepared.tempRel, "payload"))
	if err != nil {
		return nil, fmt.Errorf("open extracted payload: %w", err)
	}
	prepared.entries, err = walkPayloadRoot(payload)
	closeErr = payload.Close()
	if err != nil || closeErr != nil {
		return nil, errorsJoin(err, closeErr)
	}
	return prepared, nil
}

func walkPayloadRoot(payload *os.Root) ([]payloadEntry, error) {
	var entries []payloadEntry
	seen := make(map[string]bool)
	err := fs.WalkDir(payload.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		name = path.Clean(name)
		if _, err := cleanPayloadRelative(name); err != nil {
			return err
		}
		if seen[name] {
			return fmt.Errorf("duplicate payload path %q", name)
		}
		seen[name] = true
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("unsupported payload file type at %q", name)
		}
		item := payloadEntry{name: name, mode: info.Mode()}
		if info.Mode().IsRegular() {
			stats, ok := info.Sys().(*syscall.Stat_t)
			if !ok {
				return fmt.Errorf("payload file %q has no inode information", name)
			}
			item.device = uint64(stats.Dev)
			item.inode = stats.Ino
		}
		entries = append(entries, item)
		return nil
	})
	if err != nil {
		return nil, err
	}
	// st.nlink counts links outside payload too, notably metadata.toml. The
	// installation and verification topology is instead the complete group of
	// pathnames within this payload root. Archive/cache comparison retains and
	// checks the raw global counts separately in directoryEntryState.
	groups := make(map[[2]uint64][]int)
	for index := range entries {
		item := &entries[index]
		if !item.mode.IsRegular() {
			continue
		}
		key := [2]uint64{item.device, item.inode}
		groups[key] = append(groups[key], index)
	}
	for _, indices := range groups {
		sort.Slice(indices, func(left, right int) bool {
			return entries[indices[left]].name < entries[indices[right]].name
		})
		canonical := entries[indices[0]].name
		for position, index := range indices {
			entries[index].nlink = uint32(len(indices))
			if position > 0 {
				entries[index].hardlink = canonical
			}
		}
	}
	return entries, nil
}

func walkPayload(payloadDir string) ([]string, error) {
	root, err := os.OpenRoot(payloadDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	entries, err := walkPayloadRoot(root)
	if err != nil {
		return nil, err
	}
	files := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.mode.IsRegular() || entry.mode&os.ModeSymlink != 0 {
			files = append(files, entry.name)
		}
	}
	return files, nil
}

// publishPrepared verifies any existing extraction and atomically publishes a
// new private extraction under its structured package identity.
func (manager *Manager) publishPrepared(prepared *preparedPackage) error {
	finalRel := path.Join("packages", prepared.fullName)
	finalRoot, err := manager.Store.root.OpenRoot(finalRel)
	if err == nil {
		tempRoot, openErr := manager.Store.root.OpenRoot(prepared.tempRel)
		if openErr != nil {
			finalRoot.Close()
			return openErr
		}
		compareErr := compareDirectoryRoots(tempRoot, finalRoot)
		tempRoot.Close()
		finalRoot.Close()
		if compareErr != nil {
			return fmt.Errorf("cached extraction %q does not match verified archive: %w", prepared.fullName, compareErr)
		}
		return manager.cleanupPrepared(prepared)
	}
	if !os.IsNotExist(err) {
		return err
	}
	parent, err := manager.Store.root.Open("packages")
	if err != nil {
		return err
	}
	renameErr := unix.Renameat2(
		int(parent.Fd()), path.Base(prepared.tempRel),
		int(parent.Fd()), prepared.fullName,
		unix.RENAME_NOREPLACE,
	)
	closeErr := parent.Close()
	if renameErr != nil || closeErr != nil {
		return fmt.Errorf("publish extraction %q without replacing an existing path: %w", prepared.fullName, errorsJoin(renameErr, closeErr))
	}
	prepared.tempRel = ""
	prepared.tempPath = manager.Store.PackageDir(prepared.fullName)
	return nil
}

func (manager *Manager) validatePayloadPath(name string, mode os.FileMode) error {
	clean, err := cleanPayloadRelative(name)
	if err != nil {
		return err
	}
	storeRel, err := manager.storeRelative()
	if err != nil {
		return err
	}
	storeRel = path.Clean(filepath.ToSlash(storeRel))
	if clean == storeRel || strings.HasPrefix(clean, storeRel+"/") {
		return fmt.Errorf("payload path %q overlaps the package store %q", clean, storeRel)
	}
	if !mode.IsDir() && strings.HasPrefix(storeRel, clean+"/") {
		return fmt.Errorf("payload path %q is a non-directory ancestor of the package store %q", clean, storeRel)
	}
	return nil
}

func pathAncestors(name string) []string {
	var ancestors []string
	for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
		ancestors = append(ancestors, parent)
	}
	return ancestors
}

// preflightPayloads checks the complete batch, including file/parent conflicts,
// both directions of installed ownership, and existing unowned destinations.
func (manager *Manager) preflightPayloads(prepared []*preparedPackage, replacing map[string]*InstalledRecord) error {
	planned := make(map[string]payloadEntry)
	owners := make(map[string]string)
	for _, pkg := range prepared {
		if previous, exists := owners[pkg.meta.Name]; exists && previous != pkg.fullName {
			return fmt.Errorf("package %q occurs more than once in the installation plan", pkg.meta.Name)
		}
		owners[pkg.meta.Name] = pkg.fullName
		for _, entry := range pkg.entries {
			isDir := entry.mode.IsDir()
			if previous, exists := planned[entry.name]; exists {
				if !isDir || !previous.mode.IsDir() {
					return fmt.Errorf("path conflict at %q within the installation plan", entry.name)
				}
				continue
			}
			planned[entry.name] = entry
		}
	}
	for name, entry := range planned {
		for _, ancestor := range pathAncestors(name) {
			if parent, exists := planned[ancestor]; exists && !parent.mode.IsDir() {
				return fmt.Errorf("path conflict: %q traverses non-directory %q", name, ancestor)
			}
		}
		if !entry.mode.IsDir() {
			prefix := name + "/"
			for other := range planned {
				if strings.HasPrefix(other, prefix) {
					return fmt.Errorf("path conflict: non-directory %q has descendant %q", name, other)
				}
			}
		}
	}

	records, err := manager.Store.ListInstalled()
	if err != nil {
		return err
	}
	owned := make(map[string]string)
	ownedDirectories := make(map[string]string)
	for _, rec := range records {
		if replacing[rec.Name] != nil {
			continue
		}
		for _, name := range rec.Files {
			owned[name] = rec.Name
		}
		for _, name := range rec.Directories {
			ownedDirectories[name] = rec.Name
		}
	}
	for name, entry := range planned {
		if err := manager.validatePayloadPath(name, entry.mode); err != nil {
			return err
		}
		if owner, exists := owned[name]; exists {
			return fmt.Errorf("path %q is already owned by package %q", name, owner)
		}
		for _, ancestor := range pathAncestors(name) {
			if owner, exists := owned[ancestor]; exists {
				return fmt.Errorf("path %q traverses file %q owned by package %q", name, ancestor, owner)
			}
		}
		if !entry.mode.IsDir() {
			prefix := name + "/"
			for ownedName, owner := range owned {
				if strings.HasPrefix(ownedName, prefix) {
					return fmt.Errorf("path %q would block file %q owned by package %q", name, ownedName, owner)
				}
			}
			if owner, exists := ownedDirectories[name]; exists {
				return fmt.Errorf("path %q would replace directory owned by package %q", name, owner)
			}
			for directory, owner := range ownedDirectories {
				if strings.HasPrefix(directory, prefix) {
					return fmt.Errorf("path %q would block directory %q owned by package %q", name, directory, owner)
				}
			}
		}
	}

	for name, entry := range planned {
		for _, ancestor := range pathAncestors(name) {
			info, err := manager.payloadRoot.Lstat(ancestor)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return fmt.Errorf("refusing to traverse existing non-directory or symlink parent %q", ancestor)
			}
		}
		info, err := manager.payloadRoot.Lstat(name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if entry.mode.IsDir() {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return fmt.Errorf("payload directory %q is blocked by an existing non-directory or symlink", name)
			}
			continue
		}
		allowed := false
		for _, rec := range replacing {
			for _, oldName := range rec.Files {
				if oldName == name {
					allowed = true
					break
				}
			}
		}
		if !allowed {
			return fmt.Errorf("refusing to overwrite existing unowned path %q", name)
		}
	}
	return nil
}

func (manager *Manager) installPrepared(prepared *preparedPackage) (rec *InstalledRecord, err error) {
	payload, err := manager.Store.root.OpenRoot(path.Join("packages", prepared.fullName, "payload"))
	if err != nil {
		return nil, err
	}
	payloadClosed := false
	defer func() {
		if !payloadClosed {
			err = errorsJoin(err, payload.Close())
		}
	}()
	if err := manager.runHook(prepared.meta.PreInstall, "pre-install", prepared.meta); err != nil {
		return nil, err
	}

	installed := make([]trackedPayloadPath, 0)
	createdDirs := make([]trackedPayloadPath, 0)
	complete := false
	defer func() {
		if complete {
			return
		}
		var cleanupErrors []error
		preservePayload := false
		if rec != nil {
			current, loadErr := manager.Store.LoadInstalled(rec.Name)
			switch {
			case loadErr == nil && current.FullName != rec.FullName:
				preservePayload = true
				cleanupErrors = append(cleanupErrors, fmt.Errorf("installed record %q changed to %q during rollback; preserving payload", rec.Name, current.FullName))
			case loadErr == nil:
				if removeErr := manager.Store.RemoveInstalled(rec.Name); removeErr != nil {
					cleanupErrors = append(cleanupErrors, fmt.Errorf("remove possibly committed record %q: %w", rec.Name, removeErr))
					// RemoveInstalled can fail after unlinking the record (for
					// example during directory sync). Clean payload only when a
					// second read proves that no record still references it.
					remaining, inspectErr := manager.Store.LoadInstalled(rec.Name)
					switch {
					case inspectErr == nil:
						preservePayload = true
						cleanupErrors = append(cleanupErrors, fmt.Errorf("installed record %q remains at %q; preserving payload", rec.Name, remaining.FullName))
					case !os.IsNotExist(inspectErr):
						preservePayload = true
						cleanupErrors = append(cleanupErrors, fmt.Errorf("inspect possibly committed record %q: %w", rec.Name, inspectErr))
					}
				}
			case !os.IsNotExist(loadErr):
				preservePayload = true
				cleanupErrors = append(cleanupErrors, fmt.Errorf("inspect possibly committed record %q: %w", rec.Name, loadErr))
			}
		}
		cleanupPaths := func(paths []trackedPayloadPath) {
			for index := len(paths) - 1; index >= 0; index-- {
				item := paths[index]
				current, statErr := manager.payloadRoot.Lstat(item.name)
				if os.IsNotExist(statErr) {
					continue
				}
				if statErr != nil {
					cleanupErrors = append(cleanupErrors, statErr)
					continue
				}
				if item.info == nil || !os.SameFile(item.info, current) {
					cleanupErrors = append(cleanupErrors, fmt.Errorf("rollback %q: path changed; preserving it", item.name))
					continue
				}
				if removeErr := manager.payloadRoot.Remove(item.name); removeErr != nil && !os.IsNotExist(removeErr) {
					cleanupErrors = append(cleanupErrors, fmt.Errorf("rollback %q: %w", item.name, removeErr))
				}
			}
		}
		if !preservePayload {
			cleanupPaths(installed)
			cleanupPaths(createdDirs)
		}
		if len(cleanupErrors) > 0 {
			err = errorsJoin(err, fmt.Errorf("installation rollback failed: %w", errors.Join(cleanupErrors...)))
		}
	}()
	track := func(paths *[]trackedPayloadPath, name string) error {
		info, statErr := manager.payloadRoot.Lstat(name)
		*paths = append(*paths, trackedPayloadPath{name: name, info: info})
		return statErr
	}

	for _, entry := range prepared.entries {
		name := entry.name
		if err := manager.validatePayloadPath(name, entry.mode); err != nil {
			return nil, err
		}
		switch {
		case entry.mode.IsDir():
			info, err := manager.payloadRoot.Lstat(name)
			if os.IsNotExist(err) {
				if err := manager.payloadRoot.MkdirAll(name, 0755); err != nil {
					return nil, err
				}
				if err := track(&createdDirs, name); err != nil {
					return nil, err
				}
				handle, err := manager.payloadRoot.Open(name)
				if err != nil {
					return nil, err
				}
				chmodErr := handle.Chmod(entry.mode & modeMask)
				closeErr := handle.Close()
				if chmodErr != nil || closeErr != nil {
					return nil, errorsJoin(chmodErr, closeErr)
				}
			} else if err != nil {
				return nil, err
			} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return nil, fmt.Errorf("payload directory %q changed before installation", name)
			}
		case entry.mode&os.ModeSymlink != 0:
			target, err := payload.Readlink(name)
			if err != nil {
				return nil, err
			}
			if err := manager.payloadRoot.MkdirAll(path.Dir(name), 0755); err != nil {
				return nil, err
			}
			if err := manager.payloadRoot.Symlink(target, name); err != nil {
				return nil, fmt.Errorf("install symlink %q without replacing an existing path: %w", name, err)
			}
			if err := track(&installed, name); err != nil {
				return nil, err
			}
		case entry.mode.IsRegular():
			if entry.hardlink != "" {
				if err := manager.payloadRoot.MkdirAll(path.Dir(name), 0755); err != nil {
					return nil, err
				}
				if err := manager.payloadRoot.Link(entry.hardlink, name); err != nil {
					return nil, fmt.Errorf("install hardlink %q: %w", name, err)
				}
				if err := track(&installed, name); err != nil {
					return nil, err
				}
				continue
			}
			source, err := payload.Open(name)
			if err != nil {
				return nil, err
			}
			reflinkErr := reflinkOpenFile(source, manager.payloadRoot, name, entry.mode&modeMask)
			if reflinkErr == nil {
				if trackErr := track(&installed, name); trackErr != nil {
					source.Close()
					return nil, trackErr
				}
			}
			closeErr := source.Close()
			if reflinkErr != nil || closeErr != nil {
				return nil, errorsJoin(reflinkErr, closeErr)
			}
		default:
			return nil, fmt.Errorf("unsupported payload entry %q", name)
		}
	}
	if err := manager.runHook(prepared.meta.PostInstall, "post-install", prepared.meta); err != nil {
		return nil, err
	}
	if err := payload.Close(); err != nil {
		payloadClosed = true
		return nil, err
	}
	payloadClosed = true
	fileNames := make([]string, 0, len(installed))
	for _, item := range installed {
		fileNames = append(fileNames, item.name)
	}
	directoryNames := make([]string, 0, len(createdDirs))
	for _, item := range createdDirs {
		directoryNames = append(directoryNames, item.name)
	}
	sort.Strings(fileNames)
	sort.Strings(directoryNames)
	rec = &InstalledRecord{
		Name:         prepared.meta.Name,
		Version:      prepared.meta.Version,
		Release:      prepared.meta.Release,
		FullName:     prepared.fullName,
		Dependencies: append([]string{}, prepared.meta.Dependencies...),
		Files:        fileNames,
		Directories:  directoryNames,
	}
	if saveErr := manager.Store.SaveInstalled(rec); saveErr != nil {
		err = fmt.Errorf("save installed record %q: %w", rec.Name, saveErr)
		return
	}
	complete = true
	return rec, nil
}

func (manager *Manager) rollbackInstalls(records []*InstalledRecord) error {
	var errs []error
	for index := len(records) - 1; index >= 0; index-- {
		if err := manager.removeRecordFiles(records[index]); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Install resolves and preflights the complete graph before changing any package.
func (manager *Manager) Install(requests ...string) (err error) {
	if err := manager.ensureFS(); err != nil {
		return err
	}
	plan, err := manager.resolveDependencies(requests...)
	if err != nil {
		return err
	}
	if err := manager.validateFinalDependencyGraph(plan); err != nil {
		return err
	}
	prepared := make([]*preparedPackage, 0, len(plan))
	defer func() {
		var cleanupErrors []error
		for _, pkg := range prepared {
			if cleanupErr := manager.cleanupPrepared(pkg); cleanupErr != nil {
				cleanupErrors = append(cleanupErrors, cleanupErr)
			}
		}
		if len(cleanupErrors) > 0 {
			err = errorsJoin(err, errors.Join(cleanupErrors...))
		}
	}()
	for _, pkg := range plan {
		item, err := manager.preparePackage(pkg)
		if err != nil {
			return err
		}
		prepared = append(prepared, item)
	}
	if err := manager.preflightPayloads(prepared, nil); err != nil {
		return err
	}
	for _, pkg := range prepared {
		if err := manager.publishPrepared(pkg); err != nil {
			return err
		}
	}

	var installedRecords []*InstalledRecord
	for index, pkg := range prepared {
		detail := fmt.Sprintf(" %s-%d (%d/%d)", pkg.meta.Version, pkg.meta.Release, index+1, len(prepared))
		line := manager.ui.beginPackageStatus(ansiYellow, "Installing", pkg.meta.Name, detail)
		rec, installErr := manager.installPrepared(pkg)
		if installErr != nil {
			line.Close()
			rollbackErr := manager.rollbackInstalls(installedRecords)
			installErr = fmt.Errorf("install %q: %w", pkg.meta.FullName(), installErr)
			if rollbackErr != nil {
				return errorsJoin(installErr, fmt.Errorf("rollback of earlier packages failed: %w", rollbackErr))
			}
			return fmt.Errorf("%w; filesystem changes were rolled back (hook side effects may remain)", installErr)
		}
		installedRecords = append(installedRecords, rec)
		line.Finish(ansiGreen, "Installed", pkg.meta.Name, detail)
	}
	return nil
}

func (manager *Manager) installPlannedPackage(pkg *plannedPackage) error {
	prepared, err := manager.preparePackage(pkg)
	if err != nil {
		return err
	}
	defer manager.cleanupPrepared(prepared)
	if err := manager.preflightPayloads([]*preparedPackage{prepared}, nil); err != nil {
		return err
	}
	if err := manager.publishPrepared(prepared); err != nil {
		return err
	}
	_, err = manager.installPrepared(prepared)
	return err
}

func (manager *Manager) hashStoredArchive(archivePath string) (string, error) {
	if err := manager.ensureFS(); err != nil {
		return "", err
	}
	cacheRel, err := manager.cacheRelative()
	if err != nil {
		return "", err
	}
	archiveRel, err := filepath.Rel(manager.cacheDir(), archivePath)
	if err != nil || archiveRel == "." || archiveRel == ".." || strings.HasPrefix(archiveRel, ".."+string(os.PathSeparator)) || filepath.IsAbs(archiveRel) {
		return "", fmt.Errorf("archive %q is outside the repository cache", archivePath)
	}
	file, err := manager.Store.root.Open(path.Join(cacheRel, filepath.ToSlash(archiveRel)))
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("archive %q is not a regular file", archivePath)
	}
	return hashOpenFile(file)
}

func (manager *Manager) installArchive(archivePath string, expected *Metadata) error {
	pkg := &plannedPackage{meta: expected, archivePath: archivePath}
	if expected != nil {
		sum, err := manager.hashStoredArchive(archivePath)
		if err != nil {
			return err
		}
		pkg.sha256 = sum
	}
	return manager.installPlannedPackage(pkg)
}

// installStored installs an already verified preserved extraction. Update uses
// verified archives for rollback; this helper remains for internal compatibility.
func (manager *Manager) installStored(meta *Metadata) error {
	if err := manager.ensureFS(); err != nil {
		return err
	}
	pkg := &preparedPackage{meta: meta, fullName: meta.FullName(), tempPath: manager.Store.PackageDir(meta.FullName())}
	payload, err := manager.Store.root.OpenRoot(path.Join("packages", pkg.fullName, "payload"))
	if err != nil {
		return err
	}
	pkg.entries, err = walkPayloadRoot(payload)
	payload.Close()
	if err != nil {
		return err
	}
	if err := manager.preflightPayloads([]*preparedPackage{pkg}, nil); err != nil {
		return err
	}
	_, err = manager.installPrepared(pkg)
	return err
}

func (manager *Manager) validateExtractionCache(archivePath string, expected *Metadata) error {
	sum, err := manager.hashStoredArchive(archivePath)
	if err != nil {
		return err
	}
	return manager.validateExtractionCacheSHA(archivePath, expected, sum)
}

func (manager *Manager) validateExtractionCacheSHA(archivePath string, expected *Metadata, sum string) (returnErr error) {
	pkg := &plannedPackage{meta: expected, archivePath: archivePath, sha256: sum}
	prepared, err := manager.preparePackage(pkg)
	if err != nil {
		return err
	}
	defer func() {
		returnErr = errorsJoin(returnErr, manager.cleanupPrepared(prepared))
	}()
	cached, err := manager.Store.root.OpenRoot(path.Join("packages", expected.FullName()))
	if err != nil {
		return err
	}
	defer cached.Close()
	fresh, err := manager.Store.root.OpenRoot(prepared.tempRel)
	if err != nil {
		return err
	}
	defer fresh.Close()
	return compareDirectoryRoots(fresh, cached)
}
