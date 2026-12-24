package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

func (manager *Manager) Remove(name string, force bool) error {
	return manager.RemoveMany([]string{name}, force)
}

// RemoveMany validates the complete batch before removing packages. Requested
// dependents are removed before the packages they depend on; dependents outside
// the batch still block removal, including when force is set.
func (manager *Manager) RemoveMany(names []string, force bool) error {
	if err := manager.ensureFS(); err != nil {
		return err
	}
	if len(names) == 0 {
		return fmt.Errorf("at least one package name is required")
	}
	records := make([]*InstalledRecord, 0, len(names))
	recordByName := make(map[string]*InstalledRecord, len(names))
	for _, name := range names {
		rec, err := manager.Store.LoadInstalled(name)
		if os.IsNotExist(err) {
			return fmt.Errorf("package %q is not installed", name)
		}
		if err != nil {
			return err
		}
		if recordByName[rec.Name] != nil {
			continue
		}
		recordByName[rec.Name] = rec
		records = append(records, rec)
	}
	for _, rec := range records {
		requiredBy, err := manager.Store.ReverseDeps(rec.Name)
		if err != nil {
			return err
		}
		var external []string
		for _, dependent := range requiredBy {
			if recordByName[dependent] == nil {
				external = append(external, dependent)
			}
		}
		if len(external) > 0 {
			return fmt.Errorf("cannot remove package %q: required by %s", rec.Name, strings.Join(external, ", "))
		}
		if !force {
			if _, err := manager.installedMetadata(rec); err != nil {
				return fmt.Errorf("remove %q: %w", rec.Name, err)
			}
		}
	}
	ordered, err := removalOrder(records)
	if err != nil {
		return err
	}
	preflight, err := manager.preflightRemoval(ordered)
	if err != nil {
		return err
	}
	return manager.removeRecordsTransactional(ordered, force, preflight)
}

// removalOrder uses Kahn's algorithm rather than recursive graph traversal, so
// corrupt deep graphs return an error instead of exhausting the goroutine stack.
func removalOrder(records []*InstalledRecord) ([]*InstalledRecord, error) {
	byName := make(map[string]*InstalledRecord, len(records))
	pendingDependents := make(map[string]int, len(records))
	for _, rec := range records {
		byName[rec.Name] = rec
	}
	for _, rec := range records {
		for _, dependency := range rec.Dependencies {
			if byName[dependency] != nil {
				pendingDependents[dependency]++
			}
		}
	}
	queue := make([]string, 0, len(records))
	for _, rec := range records {
		if pendingDependents[rec.Name] == 0 {
			queue = append(queue, rec.Name)
		}
	}
	sort.Strings(queue)
	ordered := make([]*InstalledRecord, 0, len(records))
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		rec := byName[name]
		ordered = append(ordered, rec)
		for _, dependency := range rec.Dependencies {
			if byName[dependency] == nil {
				continue
			}
			pendingDependents[dependency]--
			if pendingDependents[dependency] == 0 {
				queue = append(queue, dependency)
				sort.Strings(queue)
			}
		}
	}
	if len(ordered) != len(records) {
		return nil, fmt.Errorf("cannot remove packages with a dependency cycle")
	}
	return ordered, nil
}

func (manager *Manager) installedMetadata(rec *InstalledRecord) (*Metadata, error) {
	if err := manager.ensureFS(); err != nil {
		return nil, err
	}
	if rec == nil || rec.FullName != rec.Name+"-"+escapeVersion(rec.Version)+"-"+strconv.Itoa(rec.Release) {
		return nil, fmt.Errorf("installed record for %q has an inconsistent identity", rec.Name)
	}
	data, err := manager.Store.root.ReadFile(path.Join("packages", rec.FullName, "metadata.toml"))
	if err != nil {
		return nil, err
	}
	meta, err := ParseMetadata(data)
	if err != nil {
		return nil, err
	}
	if !sameMetadata(meta, &Metadata{Name: rec.Name, Version: rec.Version, Release: rec.Release}) || meta.FullName() != rec.FullName {
		return nil, fmt.Errorf("stored metadata for %q does not match its installed record", rec.Name)
	}
	if !equalStrings(meta.Dependencies, rec.Dependencies) {
		return nil, fmt.Errorf("stored dependencies for %q do not match its installed record", rec.Name)
	}
	return meta, nil
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

type removalPreflight struct {
	files       map[string]os.FileInfo
	directories map[string]os.FileInfo
	parents     map[string]os.FileInfo
}

func sameRemovalIdentity(expected os.FileInfo, current os.FileInfo, err error) bool {
	if expected == nil {
		return os.IsNotExist(err)
	}
	return err == nil && os.SameFile(expected, current)
}

func (manager *Manager) preflightRemoval(records []*InstalledRecord) (*removalPreflight, error) {
	preflight := &removalPreflight{
		files:       make(map[string]os.FileInfo),
		directories: make(map[string]os.FileInfo),
		parents:     make(map[string]os.FileInfo),
	}
	all, err := manager.Store.ListInstalled()
	if err != nil {
		return nil, err
	}
	owners := make(map[string]string)
	for _, rec := range all {
		for _, name := range rec.Files {
			clean, err := cleanPayloadRelative(name)
			if err != nil {
				return nil, fmt.Errorf("installed record %q: %w", rec.Name, err)
			}
			if owner, exists := owners[clean]; exists && owner != rec.Name {
				return nil, fmt.Errorf("path %q is claimed by both %q and %q", clean, owner, rec.Name)
			}
			owners[clean] = rec.Name
		}
	}
	inspect := func(name string, directory bool) (os.FileInfo, error) {
		info, err := manager.payloadRoot.Lstat(name)
		if os.IsNotExist(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if directory {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return nil, fmt.Errorf("recorded directory %q changed type; refusing to remove it", name)
			}
		} else if info.IsDir() {
			return nil, fmt.Errorf("recorded payload path %q is a directory; refusing recursive removal", name)
		}
		return info, nil
	}
	for _, rec := range records {
		for _, name := range rec.Files {
			clean, err := cleanPayloadRelative(name)
			if err != nil {
				return nil, fmt.Errorf("installed record %q: %w", rec.Name, err)
			}
			if err := manager.validatePayloadPath(clean, 0); err != nil {
				return nil, fmt.Errorf("installed record %q: %w", rec.Name, err)
			}
			for _, ancestor := range pathAncestors(clean) {
				if _, checked := preflight.parents[ancestor]; checked {
					continue
				}
				info, err := inspect(ancestor, true)
				if err != nil {
					return nil, fmt.Errorf("refusing to remove through non-directory or symlink parent %q: %w", ancestor, err)
				}
				preflight.parents[ancestor] = info
			}
			info, err := inspect(clean, false)
			if err != nil {
				return nil, err
			}
			preflight.files[clean] = info
		}
		for _, name := range rec.Directories {
			clean, err := cleanPayloadRelative(name)
			if err != nil {
				return nil, fmt.Errorf("installed record %q: %w", rec.Name, err)
			}
			if err := manager.validatePayloadPath(clean, os.ModeDir); err != nil {
				return nil, fmt.Errorf("installed record %q: %w", rec.Name, err)
			}
			for _, ancestor := range pathAncestors(clean) {
				if _, checked := preflight.parents[ancestor]; checked {
					continue
				}
				info, err := inspect(ancestor, true)
				if err != nil {
					return nil, fmt.Errorf("refusing to remove through non-directory or symlink parent %q: %w", ancestor, err)
				}
				preflight.parents[ancestor] = info
			}
			info, err := inspect(clean, true)
			if err != nil {
				return nil, err
			}
			preflight.directories[clean] = info
		}
	}
	return preflight, nil
}

type stagedFile struct {
	source string
	staged string
}

type removalEntry struct {
	rec           *InstalledRecord
	files         []stagedFile
	recordRemoved bool
}

type removalTransaction struct {
	manager   *Manager
	rootRel   string
	preflight *removalPreflight
	entries   []*removalEntry
	committed bool
}

func (manager *Manager) newRemovalTransaction(preflight *removalPreflight) (*removalTransaction, error) {
	if preflight == nil {
		return nil, fmt.Errorf("removal preflight is required")
	}
	suffix, err := randomSuffix()
	if err != nil {
		return nil, err
	}
	storeRel, err := manager.storeRelative()
	if err != nil {
		return nil, err
	}
	rootRel := path.Join(filepath.ToSlash(storeRel), "transactions", "remove-"+suffix)
	if err := manager.rootFS.MkdirAll(rootRel, 0700); err != nil {
		return nil, err
	}
	return &removalTransaction{manager: manager, rootRel: rootRel, preflight: preflight}, nil
}

func (transaction *removalTransaction) rollback() error {
	var errs []error
	for index := len(transaction.entries) - 1; index >= 0; index-- {
		entry := transaction.entries[index]
		filesRestored := true
		for fileIndex := len(entry.files) - 1; fileIndex >= 0; fileIndex-- {
			file := entry.files[fileIndex]
			if _, err := transaction.manager.rootFS.Lstat(file.source); err == nil {
				errs = append(errs, fmt.Errorf("restore %q: destination reappeared; staged file preserved at %q", file.source, file.staged))
				filesRestored = false
				continue
			} else if !os.IsNotExist(err) {
				errs = append(errs, err)
				filesRestored = false
				continue
			}
			if err := transaction.manager.rootFS.MkdirAll(path.Dir(file.source), 0755); err != nil {
				errs = append(errs, err)
				filesRestored = false
				continue
			}
			if err := transaction.manager.rootFS.Rename(file.staged, file.source); err != nil {
				errs = append(errs, fmt.Errorf("restore %q: %w", file.source, err))
				filesRestored = false
			}
		}
		// Do not recreate a record until all of its files are back, and do
		// not rewrite records for entries whose removal never committed.
		if entry.recordRemoved && filesRestored {
			current, loadErr := transaction.manager.Store.LoadInstalled(entry.rec.Name)
			switch {
			case os.IsNotExist(loadErr):
				if err := transaction.manager.Store.SaveInstalled(entry.rec); err != nil {
					errs = append(errs, fmt.Errorf("restore record %q: %w", entry.rec.Name, err))
				}
			case loadErr != nil:
				errs = append(errs, fmt.Errorf("inspect record %q during rollback: %w", entry.rec.Name, loadErr))
			case !reflect.DeepEqual(current, entry.rec):
				errs = append(errs, fmt.Errorf("restore record %q: a different record is present; preserving it", entry.rec.Name))
			}
		}
	}
	return errors.Join(errs...)
}

func (transaction *removalTransaction) checkIdentity(rel string, expected os.FileInfo) error {
	current, err := transaction.manager.payloadRoot.Lstat(rel)
	if sameRemovalIdentity(expected, current, err) {
		return nil
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if expected == nil {
		return fmt.Errorf("path %q appeared after removal preflight; preserving it", rel)
	}
	if os.IsNotExist(err) {
		return fmt.Errorf("path %q disappeared after removal preflight", rel)
	}
	return fmt.Errorf("path %q changed identity after removal preflight; preserving it", rel)
}

func (transaction *removalTransaction) checkParents(rel string) error {
	for _, ancestor := range pathAncestors(rel) {
		expected, exists := transaction.preflight.parents[ancestor]
		if !exists {
			return fmt.Errorf("path %q was not included in removal preflight", ancestor)
		}
		if err := transaction.checkIdentity(ancestor, expected); err != nil {
			return err
		}
	}
	return nil
}

func (transaction *removalTransaction) remove(records []*InstalledRecord, force bool) (err error) {
	defer func() {
		if err == nil || transaction.committed {
			return
		}
		rollbackErr := transaction.rollback()
		if rollbackErr != nil {
			err = errorsJoin(err, fmt.Errorf("removal rollback failed; recovery data preserved at %q: %w", transaction.rootRel, rollbackErr))
			return
		}
		if cleanupErr := removeRootTree(transaction.manager.rootFS, transaction.rootRel); cleanupErr != nil {
			err = errorsJoin(err, fmt.Errorf("removal was restored but transaction cleanup failed: %w", cleanupErr))
			return
		}
		err = fmt.Errorf("%w; all filesystem and record changes were rolled back (hook side effects may remain)", err)
	}()
	for index, rec := range records {
		entry := &removalEntry{rec: rec}
		transaction.entries = append(transaction.entries, entry)
		var meta *Metadata
		if !force {
			var err error
			meta, err = transaction.manager.installedMetadata(rec)
			if err != nil {
				return err
			}
			if err := transaction.manager.runHook(meta.PreRemove, "pre-remove", meta); err != nil {
				return err
			}
		}
		for _, name := range rec.Files {
			clean, err := cleanPayloadRelative(name)
			if err != nil {
				return err
			}
			expected, exists := transaction.preflight.files[clean]
			if !exists {
				return fmt.Errorf("path %q was not included in removal preflight", clean)
			}
			if err := transaction.checkParents(clean); err != nil {
				return err
			}
			if err := transaction.checkIdentity(clean, expected); err != nil {
				return err
			}
			if expected == nil {
				continue
			}
			staged := path.Join(transaction.rootRel, "files", strconv.Itoa(index), clean)
			if err := transaction.manager.rootFS.MkdirAll(path.Dir(staged), 0700); err != nil {
				return err
			}
			if err := transaction.manager.rootFS.Rename(clean, staged); err != nil {
				return fmt.Errorf("stage %q: %w", clean, err)
			}
			entry.files = append(entry.files, stagedFile{source: clean, staged: staged})
		}
		if !force {
			if err := transaction.manager.runHook(meta.PostRemove, "post-remove", meta); err != nil {
				return err
			}
		}
		// RemoveInstalled may report a directory-sync error after the unlink
		// has committed. Mark the record as possibly removed before calling it
		// so rollback always reconciles that ambiguity.
		entry.recordRemoved = true
		if err := transaction.manager.Store.RemoveInstalled(rec.Name); err != nil {
			return err
		}
	}
	transaction.committed = true
	return nil
}

func (transaction *removalTransaction) finish() error {
	remaining, err := transaction.manager.Store.ListInstalled()
	if err != nil {
		return fmt.Errorf("inspect remaining packages before directory cleanup: %w", err)
	}
	needed := make(map[string]bool)
	for _, rec := range remaining {
		for _, name := range rec.Files {
			for directory := path.Dir(name); directory != "."; directory = path.Dir(directory) {
				needed[directory] = true
			}
		}
		for _, name := range rec.Directories {
			needed[name] = true
			for directory := path.Dir(name); directory != "."; directory = path.Dir(directory) {
				needed[directory] = true
			}
		}
	}
	dirSet := make(map[string]bool)
	for _, entry := range transaction.entries {
		for _, directory := range entry.rec.Directories {
			if !needed[directory] {
				dirSet[directory] = true
			}
		}
	}
	dirs := make([]string, 0, len(dirSet))
	for directory := range dirSet {
		dirs = append(dirs, directory)
	}
	sort.Slice(dirs, func(left, right int) bool { return len(dirs[left]) > len(dirs[right]) })
	var errs []error
	for _, directory := range dirs {
		if err := transaction.manager.validatePayloadPath(directory, os.ModeDir); err != nil {
			errs = append(errs, err)
			continue
		}
		expected, exists := transaction.preflight.directories[directory]
		if !exists {
			errs = append(errs, fmt.Errorf("directory %q was not included in removal preflight", directory))
			continue
		}
		if err := transaction.checkParents(directory); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := transaction.checkIdentity(directory, expected); err != nil {
			errs = append(errs, err)
			continue
		}
		// Only directories created by the removed package are candidates.
		// Non-empty directories, including those with user additions, remain.
		if err := transaction.manager.payloadRoot.Remove(directory); err != nil && !os.IsNotExist(err) && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
			errs = append(errs, fmt.Errorf("remove owned directory %q: %w", directory, err))
		}
	}
	return errorsJoin(errors.Join(errs...), removeRootTree(transaction.manager.rootFS, transaction.rootRel))
}

func (manager *Manager) removeRecordsTransactional(records []*InstalledRecord, force bool, preflight *removalPreflight) error {
	transaction, err := manager.newRemovalTransaction(preflight)
	if err != nil {
		return err
	}
	if err := transaction.remove(records, force); err != nil {
		return err
	}
	for index, rec := range records {
		line := manager.ui.beginPackageStatus(ansiBlue, "Removing", rec.Name, "")
		_ = index
		line.Finish(ansiGreen, "Removed", rec.Name, "")
	}
	if err := transaction.finish(); err != nil {
		return fmt.Errorf("packages were removed, but transaction cleanup failed: %w", err)
	}
	return nil
}

// removeRecord removes one installed version without checking reverse deps.
func (manager *Manager) removeRecord(rec *InstalledRecord, force bool) error {
	if err := manager.ensureFS(); err != nil {
		return err
	}
	preflight, err := manager.preflightRemoval([]*InstalledRecord{rec})
	if err != nil {
		return err
	}
	return manager.removeRecordsTransactional([]*InstalledRecord{rec}, force, preflight)
}

// removeRecordFiles is the non-hook transactional removal primitive used by
// installation and update rollback.
func (manager *Manager) removeRecordFiles(rec *InstalledRecord) error {
	return manager.removeRecord(rec, true)
}

type purgeCandidateKind uint8

const (
	purgeExtraction purgeCandidateKind = iota + 1
	purgeCacheFile
)

type purgeCandidate struct {
	name   string
	path   string
	rel    string
	kind   purgeCandidateKind
	record *InstalledRecord
	info   os.FileInfo
}

func (manager *Manager) cacheDir() string {
	if manager.Repository != nil {
		return manager.Repository.CacheDir
	}
	return filepath.Join(manager.Store.Root, "cache")
}

func (manager *Manager) cacheRelative() (string, error) {
	relative, err := filepath.Rel(manager.Store.Root, manager.cacheDir())
	if err != nil {
		return "", err
	}
	relative = filepath.ToSlash(relative)
	if relative == "." || relative == ".." || strings.HasPrefix(relative, "../") || path.IsAbs(relative) {
		return "", fmt.Errorf("cache %q is outside the store", manager.cacheDir())
	}
	return path.Clean(relative), nil
}

// Purge removes extracted packages and cached archives that are not referenced
// by an installed record. Installed versions are always preserved.
func (manager *Manager) Purge() error {
	if err := manager.ensureFS(); err != nil {
		return err
	}
	records, err := manager.Store.ListInstalled()
	if err != nil {
		return err
	}
	installed := make(map[string]bool, len(records))
	for _, rec := range records {
		installed[rec.FullName] = true
	}
	cacheRel, err := manager.cacheRelative()
	if err != nil {
		return err
	}
	var candidates []purgeCandidate
	packages, err := fs.ReadDir(manager.Store.root.FS(), "packages")
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, entry := range packages {
		if strings.HasPrefix(entry.Name(), ".") || installed[entry.Name()] {
			continue
		}
		if !entry.IsDir() {
			return fmt.Errorf("unexpected non-directory entry in package store %q; refusing to purge it", entry.Name())
		}
		candidates = append(candidates, purgeCandidate{name: entry.Name(), path: manager.Store.PackageDir(entry.Name()), rel: path.Join("packages", entry.Name()), kind: purgeExtraction})
	}
	cache, err := fs.ReadDir(manager.Store.root.FS(), cacheRel)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, entry := range cache {
		fullName := strings.TrimSuffix(entry.Name(), ".mcx")
		isArchive := path.Ext(entry.Name()) == ".mcx"
		isDownload := strings.HasPrefix(entry.Name(), ".download-")
		if isArchive && installed[fullName] || !isArchive && !isDownload {
			continue
		}
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("unexpected cache entry %q; refusing to purge it", entry.Name())
		}
		candidates = append(candidates, purgeCandidate{name: entry.Name(), path: filepath.Join(manager.cacheDir(), entry.Name()), rel: path.Join(cacheRel, entry.Name()), kind: purgeCacheFile})
	}
	return manager.purgeCandidates(candidates)
}

// purgeVersions removes only superseded versions left by Update.
func (manager *Manager) purgeVersions(oldRecords []*InstalledRecord) error {
	if err := manager.ensureFS(); err != nil {
		return err
	}
	installedRecords, err := manager.Store.ListInstalled()
	if err != nil {
		return err
	}
	installed := make(map[string]bool, len(installedRecords))
	for _, rec := range installedRecords {
		installed[rec.FullName] = true
	}
	cacheRel, err := manager.cacheRelative()
	if err != nil {
		return err
	}
	var candidates []purgeCandidate
	for _, oldRecord := range oldRecords {
		fullName := oldRecord.FullName
		if installed[fullName] {
			continue
		}
		for _, candidate := range []purgeCandidate{
			{name: fullName, path: manager.Store.PackageDir(fullName), rel: path.Join("packages", fullName), kind: purgeExtraction, record: oldRecord},
			{name: fullName + ".mcx", path: filepath.Join(manager.cacheDir(), fullName+".mcx"), rel: path.Join(cacheRel, fullName+".mcx"), kind: purgeCacheFile},
		} {
			if _, err := manager.Store.root.Lstat(candidate.rel); err == nil {
				candidates = append(candidates, candidate)
			} else if !os.IsNotExist(err) {
				return err
			}
		}
	}
	return manager.purgeCandidates(candidates)
}

func (manager *Manager) validatePurgeCandidate(candidate *purgeCandidate) error {
	info, err := manager.Store.root.Lstat(candidate.rel)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	switch candidate.kind {
	case purgeCacheFile:
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("refusing to purge non-regular cache path %q", candidate.path)
		}
	case purgeExtraction:
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("refusing to purge non-directory extraction path %q", candidate.path)
		}
	default:
		return fmt.Errorf("refusing to purge path %q with unknown candidate type", candidate.path)
	}
	candidate.info = info
	if candidate.kind == purgeCacheFile {
		return nil
	}
	entries, err := fs.ReadDir(manager.Store.root.FS(), candidate.rel)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	cacheRel, err := manager.cacheRelative()
	if err != nil {
		return err
	}
	archiveRel := path.Join(cacheRel, candidate.name+".mcx")
	archive, err := manager.Store.root.Open(archiveRel)
	if err != nil {
		return fmt.Errorf("refusing to purge non-empty directory %q without verified cached archive %q; inspect and move it manually: %w", candidate.path, archiveRel, err)
	}
	defer archive.Close()
	scan, digest, err := scanArchiveFileWithHash(archive, "")
	if err != nil {
		return fmt.Errorf("extract cached archive for safety check: %w", err)
	}
	tmpRel, _, err := manager.newExtractionTemp(".purge-")
	if err != nil {
		return err
	}
	defer func() { _ = removeRootTree(manager.Store.root, tmpRel) }()
	tmp, err := manager.Store.root.OpenRoot(tmpRel)
	if err != nil {
		return err
	}
	extractErr := extractScannedArchiveVerified(archive, tmp, scan, digest)
	closeErr := tmp.Close()
	if extractErr != nil || closeErr != nil {
		return errorsJoin(extractErr, closeErr)
	}
	actual, err := manager.Store.root.OpenRoot(candidate.rel)
	if err != nil {
		return err
	}
	defer actual.Close()
	fresh, err := manager.Store.root.OpenRoot(tmpRel)
	if err != nil {
		return err
	}
	defer fresh.Close()
	if err := compareDirectoryRoots(fresh, actual); err != nil {
		return fmt.Errorf("refusing to remove contents that do not match %q: %w", archiveRel, err)
	}
	return nil
}

func sameDirectoryEntry(state directoryEntryState, info os.FileInfo) bool {
	stats, ok := info.Sys().(*syscall.Stat_t)
	return ok && state.device == uint64(stats.Dev) && state.inode == stats.Ino
}

// removeStagedPurgeCandidate revalidates a staged extraction and removes only
// entries present in a fresh extraction of its verified archive. Unexpected
// additions and changed identities are preserved and returned as errors.
func (manager *Manager) removeStagedPurgeCandidate(candidate purgeCandidate, stagedRel, archiveRel string) error {
	info, err := manager.Store.root.Lstat(stagedRel)
	if err != nil {
		return err
	}
	if candidate.info == nil || !os.SameFile(candidate.info, info) {
		return fmt.Errorf("staged path %q changed identity; preserving it", candidate.path)
	}
	switch candidate.kind {
	case purgeCacheFile:
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("refusing to purge non-regular cache path %q", candidate.path)
		}
		current, err := manager.Store.root.Lstat(stagedRel)
		if err != nil {
			return err
		}
		if !os.SameFile(candidate.info, current) {
			return fmt.Errorf("staged cache path %q changed identity; preserving it", candidate.path)
		}
		return manager.Store.root.Remove(stagedRel)
	case purgeExtraction:
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("refusing to purge non-directory extraction path %q", candidate.path)
		}
	default:
		return fmt.Errorf("refusing to purge path %q with unknown candidate type", candidate.path)
	}
	entries, err := fs.ReadDir(manager.Store.root.FS(), stagedRel)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		// Remove is intentionally non-recursive: an addition after this check
		// makes it fail and leaves the staged directory in place.
		current, err := manager.Store.root.Lstat(stagedRel)
		if err != nil {
			return err
		}
		if !os.SameFile(candidate.info, current) {
			return fmt.Errorf("staged extraction %q changed identity; preserving it", candidate.path)
		}
		return manager.Store.root.Remove(stagedRel)
	}
	archive, err := manager.Store.root.Open(archiveRel)
	if err != nil {
		return err
	}
	defer archive.Close()
	scan, digest, err := scanArchiveFileWithHash(archive, "")
	if err != nil {
		return err
	}
	tmpRel, _, err := manager.newExtractionTemp(".purge-clean-")
	if err != nil {
		return err
	}
	defer func() { _ = removeRootTree(manager.Store.root, tmpRel) }()
	tmp, err := manager.Store.root.OpenRoot(tmpRel)
	if err != nil {
		return err
	}
	extractErr := extractScannedArchiveVerified(archive, tmp, scan, digest)
	closeErr := tmp.Close()
	if extractErr != nil || closeErr != nil {
		return errorsJoin(extractErr, closeErr)
	}
	actual, err := manager.Store.root.OpenRoot(stagedRel)
	if err != nil {
		return err
	}
	defer actual.Close()
	fresh, err := manager.Store.root.OpenRoot(tmpRel)
	if err != nil {
		return err
	}
	defer fresh.Close()
	if err := compareDirectoryRoots(fresh, actual); err != nil {
		return fmt.Errorf("staged extraction changed before cleanup: %w", err)
	}
	expected, err := snapshotDirectoryRoot(fresh)
	if err != nil {
		return err
	}
	actualStates, err := snapshotDirectoryRoot(actual)
	if err != nil {
		return err
	}
	names := sortedEntryNames(expected)
	sort.Slice(names, func(left, right int) bool { return len(names[left]) > len(names[right]) })
	for _, name := range names {
		current, err := actual.Lstat(name)
		if err != nil {
			return fmt.Errorf("inspect staged path %q: %w", name, err)
		}
		if !sameDirectoryEntry(actualStates[name], current) {
			return fmt.Errorf("staged path %q changed identity; preserving it", name)
		}
		if err := actual.Remove(name); err != nil {
			return fmt.Errorf("remove verified staged path %q: %w", name, err)
		}
	}
	// This removes the candidate directory only if it is empty. An addition
	// made after comparison therefore remains rather than being recursively deleted.
	current, err := manager.Store.root.Lstat(stagedRel)
	if err != nil {
		return err
	}
	if !os.SameFile(candidate.info, current) {
		return fmt.Errorf("staged extraction %q changed identity; preserving it", candidate.path)
	}
	return manager.Store.root.Remove(stagedRel)
}

func (manager *Manager) purgeCandidates(candidates []purgeCandidate) (returnErr error) {
	sort.Slice(candidates, func(left, right int) bool {
		if candidates[left].name == candidates[right].name {
			return candidates[left].rel < candidates[right].rel
		}
		return candidates[left].name < candidates[right].name
	})
	// Validate every candidate before the first rename, so a bad later archive
	// cannot leave an otherwise avoidable partially purged batch.
	for index := range candidates {
		candidate := &candidates[index]
		if err := manager.validatePurgeCandidate(candidate); err != nil {
			return fmt.Errorf("purge %q: %w", candidate.name, err)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	suffix, err := randomSuffix()
	if err != nil {
		return err
	}
	transactionRel := path.Join("transactions", "purge-"+suffix)
	if err := manager.Store.root.MkdirAll(transactionRel, 0700); err != nil {
		return err
	}
	type stagedCandidate struct {
		candidate purgeCandidate
		oldRel    string
		newRel    string
	}
	var staged []stagedCandidate
	committed := false
	defer func() {
		if committed {
			return
		}
		var restoreErrors []error
		for index := len(staged) - 1; index >= 0; index-- {
			item := staged[index]
			if _, err := manager.Store.root.Lstat(item.oldRel); err == nil {
				restoreErrors = append(restoreErrors, fmt.Errorf("restore %q: destination reappeared", item.oldRel))
				continue
			} else if !os.IsNotExist(err) {
				restoreErrors = append(restoreErrors, err)
				continue
			}
			if err := manager.Store.root.Rename(item.newRel, item.oldRel); err != nil {
				restoreErrors = append(restoreErrors, fmt.Errorf("restore %q: %w", item.oldRel, err))
			}
		}
		if len(restoreErrors) > 0 {
			returnErr = errorsJoin(returnErr, fmt.Errorf("purge rollback failed; staged data preserved at %q: %w", transactionRel, errors.Join(restoreErrors...)))
			return
		}
		if err := removeRootTree(manager.Store.root, transactionRel); err != nil {
			returnErr = errorsJoin(returnErr, fmt.Errorf("purge was restored but transaction cleanup failed: %w", err))
		}
	}()
	for index, candidate := range candidates {
		line := manager.ui.beginPackageStatus(ansiBlue, "Purging", candidate.name, "")
		current, err := manager.Store.root.Lstat(candidate.rel)
		if os.IsNotExist(err) {
			line.Close()
			continue
		} else if err != nil {
			line.Close()
			return err
		}
		if candidate.info == nil || !os.SameFile(candidate.info, current) {
			line.Close()
			return fmt.Errorf("purge %q changed identity after validation; preserving it", candidate.path)
		}
		newRel := path.Join(transactionRel, strconv.Itoa(index))
		if err := manager.Store.root.Rename(candidate.rel, newRel); err != nil {
			line.Close()
			return fmt.Errorf("purge %q: %w", candidate.name, err)
		}
		staged = append(staged, stagedCandidate{candidate: candidate, oldRel: candidate.rel, newRel: newRel})
		line.Finish(ansiGreen, "Purged", candidate.name, "")
	}
	committed = true
	stagedPaths := make(map[string]string, len(staged))
	for _, item := range staged {
		stagedPaths[item.oldRel] = item.newRel
	}
	cacheRel, err := manager.cacheRelative()
	if err != nil {
		return err
	}
	for _, item := range staged {
		archiveRel := path.Join(cacheRel, item.candidate.name+".mcx")
		if stagedArchive, ok := stagedPaths[archiveRel]; ok {
			archiveRel = stagedArchive
		}
		if err := manager.removeStagedPurgeCandidate(item.candidate, item.newRel, archiveRel); err != nil {
			return fmt.Errorf("candidates were staged, but verified cleanup failed; remaining data is preserved at %q: %w", transactionRel, err)
		}
	}
	if err := manager.Store.root.Remove(transactionRel); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("candidates were purged, but private transaction cleanup failed: %w", err)
	}
	return nil
}

func validateRecordedExtractionRoot(root *os.Root, rec *InstalledRecord) error {
	expectedFiles := map[string]bool{"metadata.toml": true}
	expectedDirs := map[string]bool{"payload": true}
	for _, rel := range rec.Files {
		clean, err := cleanPayloadRelative(rel)
		if err != nil {
			return fmt.Errorf("invalid recorded payload path %q: %w", rel, err)
		}
		name := path.Join("payload", clean)
		expectedFiles[name] = true
		for directory := path.Dir(name); directory != "."; directory = path.Dir(directory) {
			expectedDirs[directory] = true
		}
	}
	err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		name = path.Clean(name)
		if entry.IsDir() {
			if !expectedDirs[name] {
				return fmt.Errorf("unexpected cached directory %q", name)
			}
		} else if !expectedFiles[name] {
			return fmt.Errorf("unexpected cached path %q", name)
		}
		return nil
	})
	return err
}

func removeRecordedExtraction(rootPath string, rec *InstalledRecord) error {
	parent, err := os.OpenRoot(filepath.Dir(rootPath))
	if err != nil {
		return err
	}
	defer parent.Close()
	root, err := parent.OpenRoot(filepath.Base(rootPath))
	if err != nil {
		return err
	}
	defer root.Close()
	if err := validateRecordedExtractionRoot(root, rec); err != nil {
		return fmt.Errorf("refusing to purge recorded extraction %q: %w", rootPath, err)
	}
	var files, dirs []string
	_ = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if entry.IsDir() {
			dirs = append(dirs, path.Clean(name))
		} else {
			files = append(files, path.Clean(name))
		}
		return nil
	})
	sort.Slice(files, func(left, right int) bool { return len(files[left]) > len(files[right]) })
	sort.Slice(dirs, func(left, right int) bool { return len(dirs[left]) > len(dirs[right]) })
	for _, name := range files {
		if err := root.Remove(name); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	for _, name := range dirs {
		if err := root.Remove(name); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return parent.Remove(filepath.Base(rootPath))
}
