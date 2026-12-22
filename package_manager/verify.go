package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Verify checks every owned path and restores it from the extracted payload
// when possible. Issues that cannot be repaired are returned together.
func (manager *Manager) Verify(name string) error {
	rec, err := manager.Store.LoadInstalled(name)
	if os.IsNotExist(err) {
		return fmt.Errorf("'%s' is not installed", name)
	}
	if err != nil {
		return err
	}

	var issues []string
	for _, rel := range rec.Files {
		if err := manager.verifyFile(rec.FullName, rel); err != nil {
			issues = append(issues, fmt.Sprintf("%s: %v", rel, err))
		}
	}

	if len(issues) > 0 {
		return fmt.Errorf("Verify '%s'\n  %s", name, strings.Join(issues, "\n  "))
	}
	return nil
}

func (manager *Manager) verifyFile(fullName, rel string) error {
	source, target, err := manager.verifyPaths(fullName, rel)
	if err != nil {
		return err
	}

	sourceInfo, err := os.Lstat(source)
	if err != nil {
		return fmt.Errorf("source unavailable: %w", err)
	}
	if sourceInfo.Mode()&os.ModeSymlink != 0 {
		return repairSymlink(source, target)
	}
	if !sourceInfo.Mode().IsRegular() {
		return fmt.Errorf("source is not a regular file or symlink")
	}

	targetInfo, err := os.Lstat(target)
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("inspect target: %w", err)
		}
		return restoreRegularFile(source, target, sourceInfo.Mode().Perm())
	}
	if !targetInfo.Mode().IsRegular() {
		return restoreRegularFile(source, target, sourceInfo.Mode().Perm())
	}

	sourceHash, err := hashFile(source)
	if err != nil {
		return fmt.Errorf("hash source: %w", err)
	}
	targetHash, err := hashFile(target)
	if err != nil {
		return fmt.Errorf("hash target: %w", err)
	}
	if sourceHash != targetHash {
		return restoreRegularFile(source, target, sourceInfo.Mode().Perm())
	}
	if sourceInfo.Mode().Perm() != targetInfo.Mode().Perm() {
		if err := os.Chmod(target, sourceInfo.Mode().Perm()); err != nil {
			return fmt.Errorf("restore mode: %w", err)
		}
	}
	return nil
}

func restoreRegularFile(source, target string, mode os.FileMode) error {
	if err := removeEmptyPath(target); err != nil {
		return fmt.Errorf("replace target: %w", err)
	}
	return Reflink(source, target, mode)
}

func repairSymlink(source, target string) error {
	desired, err := os.Readlink(source)
	if err != nil {
		return fmt.Errorf("read source symlink: %w", err)
	}

	targetInfo, err := os.Lstat(target)
	if err == nil && targetInfo.Mode()&os.ModeSymlink != 0 {
		current, readErr := os.Readlink(target)
		if readErr != nil {
			return fmt.Errorf("read target symlink: %w", readErr)
		}
		if current == desired {
			return nil
		}
	} else if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("inspect target: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return fmt.Errorf("create parent directory: %w", err)
	}
	if err := removeEmptyPath(target); err != nil {
		return fmt.Errorf("replace target: %w", err)
	}
	if err := os.Symlink(desired, target); err != nil {
		return fmt.Errorf("restore symlink: %w", err)
	}
	return nil
}

func (manager *Manager) verifyPaths(fullName, rel string) (string, string, error) {
	payloadDir := manager.Store.PayloadDir(fullName)
	source, err := recordedPath(payloadDir, rel)
	if err != nil {
		return "", "", fmt.Errorf("invalid source path: %w", err)
	}
	target, err := recordedPath(manager.Root, rel)
	if err != nil {
		return "", "", fmt.Errorf("invalid target path: %w", err)
	}
	if err := parentWithinRoot(payloadDir, source); err != nil {
		return "", "", fmt.Errorf("unsafe source path: %w", err)
	}
	if err := parentWithinRoot(manager.Root, target); err != nil {
		return "", "", fmt.Errorf("unsafe target path: %w", err)
	}
	return source, target, nil
}

func recordedPath(root, rel string) (string, error) {
	if rel == "" || strings.HasPrefix(rel, "/") {
		return "", fmt.Errorf("path %q is not relative", rel)
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) || filepath.ToSlash(clean) != rel {
		return "", fmt.Errorf("path %q is not normalized", rel)
	}
	result := filepath.Join(root, clean)
	if !pathWithinRoot(root, result) {
		return "", fmt.Errorf("path %q escapes %q", rel, root)
	}
	return result, nil
}

func parentWithinRoot(root, path string) error {
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	resolvedParent, err := resolvePathForCreation(filepath.Dir(path))
	if err != nil {
		return err
	}
	if !pathWithinRoot(absoluteRoot, resolvedParent) {
		return fmt.Errorf("parent of %q resolves outside %q", path, root)
	}
	return nil
}
