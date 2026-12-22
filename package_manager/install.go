package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func (manager *Manager) installArchive(archivePath string, expected *Metadata) error {
	if err := os.MkdirAll(manager.Store.PackagesDir(), 0755); err != nil {
		return err
	}

	tmp, err := os.MkdirTemp(manager.Store.PackagesDir(), ".extracting-*")
	if err != nil {
		return err
	}
	defer func() { _ = removePrivateTree(tmp) }()

	meta, err := ExtractMCX(archivePath, tmp)
	if err != nil {
		return fmt.Errorf("Extraction — %w", err)
	}
	if expected != nil && meta.FullName() != expected.FullName() {
		return fmt.Errorf("Archive %q changed after dependency resolution", archivePath)
	}

	full := meta.FullName()
	finalDir := manager.Store.PackageDir(full)
	if _, err := os.Stat(finalDir); err == nil {
		if err := compareDirectories(tmp, finalDir); err != nil {
			return fmt.Errorf("cached extraction %q does not match verified archive %q: %w; repair or remove the cached extraction and retry", finalDir, archivePath, err)
		}
	} else if os.IsNotExist(err) {
		if err := os.Rename(tmp, finalDir); err != nil {
			return fmt.Errorf("Rename extraction — %w", err)
		}
	} else {
		return err
	}

	return manager.installStored(meta)
}

// validateExtractionCache checks a previously verified archive against its
// cached extraction without installing anything. Update uses it to prove that
// a rollback source is usable before changing the installed package.
func (manager *Manager) validateExtractionCache(archivePath string, expected *Metadata) error {
	if err := os.MkdirAll(manager.Store.PackagesDir(), 0755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(manager.Store.PackagesDir(), ".validate-*")
	if err != nil {
		return err
	}
	defer func() { _ = removePrivateTree(tmp) }()
	meta, err := ExtractMCX(archivePath, tmp)
	if err != nil {
		return err
	}
	if meta.FullName() != expected.FullName() {
		return fmt.Errorf("archive metadata %q does not match installed package %q", meta.FullName(), expected.FullName())
	}
	if err := compareDirectories(tmp, manager.Store.PackageDir(expected.FullName())); err != nil {
		return fmt.Errorf("cached extraction does not match rollback archive %q: %w", archivePath, err)
	}
	return nil
}

func (manager *Manager) installStored(meta *Metadata) (err error) {
	full := meta.FullName()
	if _, err := manager.Store.LoadInstalled(meta.Name); err == nil {
		return fmt.Errorf("'%s' is already installed", meta.Name)
	} else if !os.IsNotExist(err) {
		return err
	}

	for _, dep := range meta.Dependencies {
		if _, err := manager.Store.LoadInstalled(dep); err != nil {
			if !os.IsNotExist(err) {
				return err
			}
			return fmt.Errorf("'%s' — missing dependency %q", meta.Name, dep)
		}
	}

	for _, conflictName := range meta.Conflicts {
		if _, err := manager.Store.LoadInstalled(conflictName); err == nil {
			return fmt.Errorf("'%s' — conflict with installed package %q", meta.Name, conflictName)
		} else if !os.IsNotExist(err) {
			return err
		}
	}

	payloadDir := manager.Store.PayloadDir(full)
	planned, err := walkPayload(payloadDir)
	if err != nil {
		return err
	}

	if err := manager.checkOwnership(planned, meta.Name); err != nil {
		return err
	}

	if err := runHook(meta.PreInstall, "pre-install", meta, manager.Root); err != nil {
		return err
	}

	installed, err := manager.installPayload(full)
	if err != nil {
		return err
	}
	complete := false
	defer func() {
		if !complete {
			for _, rel := range installed {
				_ = os.Remove(filepath.Join(manager.Root, filepath.FromSlash(rel)))
			}
		}
	}()

	if err := runHook(meta.PostInstall, "post-install", meta, manager.Root); err != nil {
		return err
	}

	rec := &InstalledRecord{
		Name:         meta.Name,
		Version:      meta.Version,
		Release:      meta.Release,
		FullName:     full,
		Dependencies: append([]string{}, meta.Dependencies...),
		Files:        installed,
	}

	if err := manager.Store.SaveInstalled(rec); err != nil {
		return err
	}
	complete = true
	return nil
}

func walkPayload(payloadDir string) ([]string, error) {
	var files []string
	err := filepath.Walk(payloadDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		if path == payloadDir {
			return nil
		}

		rel, err := filepath.Rel(payloadDir, path)
		if err != nil {
			return err
		}

		if info.Mode()&os.ModeSymlink != 0 || info.Mode().IsRegular() {
			files = append(files, filepath.ToSlash(rel))
		}

		return nil
	})

	return files, err
}

func (manager *Manager) checkOwnership(files []string, self string) error {
	installed, err := manager.Store.ListInstalled()
	if err != nil {
		return err
	}

	owned := map[string]string{}
	for _, rec := range installed {
		if rec.Name == self {
			continue
		}

		for _, filePath := range rec.Files {
			owned[filePath] = rec.Name
		}
	}

	var conflicts []string
	for _, filePath := range files {
		if owner, ok := owned[filePath]; ok {
			conflicts = append(conflicts, fmt.Sprintf("%s (owned by %s)", filePath, owner))
		}
	}

	if len(conflicts) > 0 {
		return fmt.Errorf("Path conflicts:\n  %s", strings.Join(conflicts, "\n  "))
	}

	return nil
}

func (manager *Manager) installPayload(fullName string) (installed []string, err error) {
	payloadDir := manager.Store.PayloadDir(fullName)

	defer func() {
		if err != nil {
			for _, filePath := range installed {
				os.Remove(filepath.Join(manager.Root, filepath.FromSlash(filePath)))
			}
			installed = nil
		}
	}()

	err = filepath.Walk(payloadDir, func(path string, info os.FileInfo, wErr error) error {
		if wErr != nil {
			return wErr
		}

		if path == payloadDir {
			return nil
		}

		rel, err := filepath.Rel(payloadDir, path)
		if err != nil {
			return err
		}

		relSlash := filepath.ToSlash(rel)
		target := filepath.Join(manager.Root, rel)

		li, err := os.Lstat(path)
		if err != nil {
			return err
		}

		switch {
		case li.Mode()&os.ModeSymlink != 0:
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return err
			}

			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return err
			}

			os.Remove(target)
			if err := os.Symlink(linkTarget, target); err != nil {
				return err
			}

			installed = append(installed, relSlash)
		case info.IsDir():
			if _, err := os.Stat(target); os.IsNotExist(err) {
				if err := os.MkdirAll(target, 0755); err != nil {
					return err
				}

				if err := os.Chmod(target, info.Mode().Perm()); err != nil {
					return err
				}
			}
		case info.Mode().IsRegular():
			if err := Reflink(path, target, info.Mode().Perm()); err != nil {
				return err
			}

			installed = append(installed, relSlash)
		}

		return nil
	})

	return installed, err
}

// Install resolves the complete repository dependency graph before installing
// packages in dependency-first order.
func (manager *Manager) Install(request string) error {
	plan, err := manager.resolveDependencies(request)
	if err != nil {
		return err
	}

	for index, pkg := range plan {
		detail := fmt.Sprintf(" (%d/%d)", index+1, len(plan))
		line := manager.ui.beginPackageStatus(ansiYellow, "Installing", pkg.meta.Name, detail)
		if err := manager.installPlannedPackage(pkg); err != nil {
			line.Close()
			return fmt.Errorf("install %s: %w", pkg.meta.FullName(), err)
		}
		line.Finish(ansiGreen, "Installed", pkg.meta.Name, detail)
	}
	return nil
}

func (manager *Manager) installPlannedPackage(pkg *plannedPackage) error {
	if pkg.sha256 != "" {
		actual, err := hashFile(pkg.archivePath)
		if err != nil {
			return err
		}
		if actual != pkg.sha256 {
			return fmt.Errorf("SHA-256 mismatch for %s", pkg.archivePath)
		}
	}
	return manager.installArchive(pkg.archivePath, pkg.meta)
}
