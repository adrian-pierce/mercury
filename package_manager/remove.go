package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func (manager *Manager) Remove(name string, force bool) error {
	rec, err := manager.Store.LoadInstalled(name)
	if os.IsNotExist(err) {
		return fmt.Errorf("%s is not installed", name)
	}
	if err != nil {
		return err
	}
	dependents, err := manager.Store.ReverseDeps(rec.Name)
	if err != nil {
		return err
	}
	if len(dependents) > 0 {
		return fmt.Errorf("cannot remove %q: required by %s", rec.Name, strings.Join(dependents, ", "))
	}
	line := manager.ui.beginPackageStatus(ansiBlue, "Removing", rec.Name, "")
	defer line.Close()
	if err := manager.removeRecord(rec, force); err != nil {
		return err
	}
	line.Finish(ansiGreen, "Removed", rec.Name, "")
	return nil
}

func (manager *Manager) installedMetadata(rec *InstalledRecord) (*Metadata, error) {
	data, err := os.ReadFile(manager.Store.MetadataPath(rec.FullName))
	if err != nil {
		return nil, err
	}
	meta, err := ParseMetadata(data)
	if err != nil {
		return nil, err
	}
	if meta.Name != rec.Name || meta.FullName() != rec.FullName {
		return nil, fmt.Errorf("stored metadata for %q does not match its installed record", rec.Name)
	}
	return meta, nil
}

// removeRecord removes one installed version without checking reverse deps.
// Update uses this only while replacing that same package; ordinary removal
// always goes through Remove's safety check.
func (manager *Manager) removeRecord(rec *InstalledRecord, force bool) error {
	if force {
		return manager.removeRecordFiles(rec)
	}
	meta, err := manager.installedMetadata(rec)
	if err != nil {
		return err
	}
	if err := runHook(meta.PreRemove, "pre-remove", meta, manager.Root); err != nil {
		return err
	}
	if err := manager.removeRecordPayload(rec); err != nil {
		return err
	}
	if err := runHook(meta.PostRemove, "post-remove", meta, manager.Root); err != nil {
		return err
	}
	return manager.Store.RemoveInstalled(rec.Name)
}

func (manager *Manager) removeRecordPayload(rec *InstalledRecord) error {
	files := append([]string{}, rec.Files...)
	sort.Slice(files, func(leftIndex, rightIndex int) bool { return len(files[leftIndex]) > len(files[rightIndex]) })
	var errs []error
	for _, rel := range files {
		target := filepath.Join(manager.Root, filepath.FromSlash(rel))
		if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("remove %q: %w", target, err))
		}
	}

	dirSet := map[string]bool{}
	for _, rel := range rec.Files {
		dir := filepath.Dir(filepath.Join(manager.Root, filepath.FromSlash(rel)))
		for dir != manager.Root && dir != "/" && dir != "." {
			dirSet[dir] = true
			dir = filepath.Dir(dir)
		}
	}
	dirs := make([]string, 0, len(dirSet))
	for directoryPath := range dirSet {
		dirs = append(dirs, directoryPath)
	}
	sort.Slice(dirs, func(leftIndex, rightIndex int) bool { return len(dirs[leftIndex]) > len(dirs[rightIndex]) })
	for _, directoryPath := range dirs {
		_ = os.Remove(directoryPath) // Only empty directories are removed.
	}
	return errors.Join(errs...)
}

// removeRecordFiles is the non-hook removal primitive used by update rollback.
func (manager *Manager) removeRecordFiles(rec *InstalledRecord) error {
	if err := manager.removeRecordPayload(rec); err != nil {
		return err
	}
	return manager.Store.RemoveInstalled(rec.Name)
}

type purgeCandidate struct {
	name   string
	path   string
	record *InstalledRecord
}

func (manager *Manager) cacheDir() string {
	if manager.Repository != nil {
		return manager.Repository.CacheDir
	}
	return filepath.Join(manager.Store.Root, "cache")
}

// Purge removes extracted packages and cached archives that are not referenced
// by an installed record. Installed versions are always preserved.
func (manager *Manager) Purge() error {
	records, err := manager.Store.ListInstalled()
	if err != nil {
		return err
	}
	installed := make(map[string]bool, len(records))
	for _, rec := range records {
		if rec.FullName == "" {
			return fmt.Errorf("installed package %q has no full name; refusing to purge", rec.Name)
		}
		installed[rec.FullName] = true
	}

	var candidates []purgeCandidate
	packages, err := os.ReadDir(manager.Store.PackagesDir())
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, entry := range packages {
		if installed[entry.Name()] {
			continue
		}
		candidates = append(candidates, purgeCandidate{
			name: entry.Name(),
			path: filepath.Join(manager.Store.PackagesDir(), entry.Name()),
		})
	}

	cache, err := os.ReadDir(manager.cacheDir())
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, entry := range cache {
		fullName := strings.TrimSuffix(entry.Name(), ".mcx")
		if filepath.Ext(entry.Name()) == ".mcx" && installed[fullName] {
			continue
		}
		if filepath.Ext(entry.Name()) != ".mcx" && !strings.HasPrefix(entry.Name(), ".download-") {
			continue
		}
		candidates = append(candidates, purgeCandidate{
			name: entry.Name(),
			path: filepath.Join(manager.cacheDir(), entry.Name()),
		})
	}
	return manager.purgeCandidates(candidates)
}

// purgeVersions removes only superseded versions left by Update.
func (manager *Manager) purgeVersions(oldRecords []*InstalledRecord) error {
	installedRecords, err := manager.Store.ListInstalled()
	if err != nil {
		return err
	}
	installed := make(map[string]bool, len(installedRecords))
	for _, rec := range installedRecords {
		installed[rec.FullName] = true
	}

	var candidates []purgeCandidate
	for _, oldRecord := range oldRecords {
		fullName := oldRecord.FullName
		if !validRepositoryComponent(fullName) {
			return fmt.Errorf("invalid installed package full name %q; refusing to purge", fullName)
		}
		if installed[fullName] {
			continue
		}
		for _, candidate := range []purgeCandidate{
			{name: fullName, path: manager.Store.PackageDir(fullName), record: oldRecord},
			{name: fullName + ".mcx", path: filepath.Join(manager.cacheDir(), fullName+".mcx")},
		} {
			if _, err := os.Lstat(candidate.path); err == nil {
				candidates = append(candidates, candidate)
			} else if !os.IsNotExist(err) {
				return err
			}
		}
	}
	return manager.purgeCandidates(candidates)
}

func (manager *Manager) purgeCandidates(candidates []purgeCandidate) error {
	sort.Slice(candidates, func(leftIndex, rightIndex int) bool {
		if candidates[leftIndex].name == candidates[rightIndex].name {
			return candidates[leftIndex].path < candidates[rightIndex].path
		}
		return candidates[leftIndex].name < candidates[rightIndex].name
	})
	for _, candidate := range candidates {
		line := manager.ui.beginPackageStatus(ansiBlue, "Purging", candidate.name, "")
		if err := manager.removePurgeCandidate(candidate); err != nil {
			line.Close()
			return fmt.Errorf("purge %s: %w", candidate.name, err)
		}
		line.Finish(ansiGreen, "Purged", candidate.name, "")
	}
	return nil
}

func (manager *Manager) removePurgeCandidate(candidate purgeCandidate) error {
	info, err := os.Lstat(candidate.path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return os.Remove(candidate.path)
	}
	entries, err := os.ReadDir(candidate.path)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return os.Remove(candidate.path)
	}

	archivePath := filepath.Join(manager.cacheDir(), candidate.name+".mcx")
	if _, err := os.Stat(archivePath); err != nil {
		if candidate.record != nil && os.IsNotExist(err) {
			return removeRecordedExtraction(candidate.path, candidate.record)
		}
		return fmt.Errorf("refusing to purge non-empty directory %q without cached archive %q; inspect and move it manually", candidate.path, archivePath)
	}
	tmp, err := os.MkdirTemp(manager.Store.PackagesDir(), ".purge-*")
	if err != nil {
		return err
	}
	defer func() { _ = removePrivateTree(tmp) }()
	if _, err := ExtractMCX(archivePath, tmp); err != nil {
		return fmt.Errorf("extract cached archive for safety check: %w", err)
	}
	if err := removeVerifiedDirectory(candidate.path, tmp); err != nil {
		return fmt.Errorf("refusing to remove contents that do not match %q: %w; inspect and move the directory manually", archivePath, err)
	}
	return nil
}

// removeRecordedExtraction is the no-archive fallback for versions replaced by
// Update. It rejects unexpected files before removing anything, then removes
// only recorded files and empty directories.
func removeRecordedExtraction(root string, rec *InstalledRecord) error {
	expected := map[string]bool{"metadata.toml": true}
	payloadRoot := filepath.Join(root, "payload")
	for _, rel := range rec.Files {
		path, err := recordedPath(payloadRoot, rel)
		if err != nil {
			return fmt.Errorf("invalid recorded payload path %q: %w", rel, err)
		}
		relRoot, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		expected[filepath.ToSlash(relRoot)] = true
	}

	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !expected[rel] {
			return fmt.Errorf("unexpected cached path %q", rel)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("refusing to purge recorded extraction %q: %w", root, err)
	}

	files := make([]string, 0, len(expected))
	for name := range expected {
		files = append(files, name)
	}
	sort.Slice(files, func(left, right int) bool { return len(files[left]) > len(files[right]) })
	for _, name := range files {
		if err := os.Remove(filepath.Join(root, filepath.FromSlash(name))); err != nil && !os.IsNotExist(err) {
			return err
		}
	}

	var dirs []string
	if err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			dirs = append(dirs, path)
		}
		return nil
	}); err != nil {
		return err
	}
	sort.Slice(dirs, func(left, right int) bool { return len(dirs[left]) > len(dirs[right]) })
	for _, dir := range dirs {
		_ = os.Remove(dir) // Non-empty directories and their contents remain.
	}
	if _, err := os.Lstat(root); err == nil {
		return fmt.Errorf("preserved unexpected content in old extraction %q", root)
	} else if !os.IsNotExist(err) {
		return err
	}
	return nil
}
