package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

type Store struct {
	Root string

	mu            sync.RWMutex
	root          *os.Root
	requireHandle bool
}

func NewStore(root string) *Store {
	if root == "" {
		root = "/mcx"
	}

	return &Store{Root: root}
}

// Open opens the store root for confined operations. It is safe to call Open
// more than once. Store operations also work without Open by temporarily
// opening the root for each operation.
func (store *Store) Open() error {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.root != nil {
		return nil
	}
	if store.requireHandle {
		return fmt.Errorf("manager store is not open; acquire the manager lock")
	}
	root, err := os.OpenRoot(store.Root)
	if err != nil {
		return err
	}
	store.root = root
	return nil
}

// adoptRoot transfers an already confined store handle to the Store.
func (store *Store) adoptRoot(root *os.Root) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	old := store.root
	if old != nil && old != root {
		if err := old.Close(); err != nil {
			return err
		}
	}
	store.root = root
	return nil
}

func (store *Store) Close() error {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.root == nil {
		return nil
	}
	root := store.root
	store.root = nil
	return root.Close()
}

func (store *Store) withRoot(operation func(*os.Root) error) error {
	store.mu.RLock()
	defer store.mu.RUnlock()
	if store.root != nil {
		return operation(store.root)
	}
	if store.requireHandle {
		return fmt.Errorf("manager store is not open; acquire the manager lock")
	}
	root, err := os.OpenRoot(store.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	return operation(root)
}

func (store *Store) PackagesDir() string {
	return filepath.Join(store.Root, "packages")
}

func (store *Store) InstalledDir() string {
	return filepath.Join(store.Root, "installed")
}

func (store *Store) PackageDir(full string) string {
	return filepath.Join(store.PackagesDir(), full)
}

func (store *Store) PayloadDir(full string) string {
	return filepath.Join(store.PackageDir(full), "payload")
}

func (store *Store) MetadataPath(full string) string {
	return filepath.Join(store.PackageDir(full), "metadata.toml")
}

// InstalledPath is for diagnostics only. Record I/O uses confined root-
// relative paths after validating name.
func (store *Store) InstalledPath(name string) string {
	return filepath.Join(store.InstalledDir(), name+".json")
}

type InstalledRecord struct {
	Name         string   `json:"name"`
	Version      string   `json:"version"`
	Release      int      `json:"release"`
	FullName     string   `json:"full_name"`
	Dependencies []string `json:"dependencies"`
	Files        []string `json:"files"`
	// Directories lists only directories actually created for this package.
	// It is optional when reading legacy records, which did not track them.
	Directories []string `json:"directories,omitempty"`
}

func installedRecordPath(name string) (string, error) {
	if !validRepositoryComponent(name) {
		return "", fmt.Errorf("invalid package name %q", name)
	}
	return path.Join("installed", name+".json"), nil
}

func validInstalledFilePath(name string) bool {
	if name == "" || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") || strings.Contains(name, "\\") || path.IsAbs(name) || filepath.IsAbs(name) || filepath.VolumeName(name) != "" || len(name) >= 2 && name[1] == ':' || path.Clean(name) != name {
		return false
	}
	for _, component := range strings.Split(name, "/") {
		if component == "" || component == "." || component == ".." {
			return false
		}
	}
	return true
}

func validateInstalledRecord(rec *InstalledRecord) error {
	if rec == nil {
		return fmt.Errorf("installed record is nil")
	}
	if !validRepositoryComponent(rec.Name) {
		return fmt.Errorf("invalid package name %q", rec.Name)
	}
	if !validRepositoryComponent(rec.Version) {
		return fmt.Errorf("invalid package version %q for %q", rec.Version, rec.Name)
	}
	if rec.Release < 1 {
		return fmt.Errorf("invalid release %d for %q", rec.Release, rec.Name)
	}
	fullName := rec.Name + "-" + escapeVersion(rec.Version) + "-" + strconv.Itoa(rec.Release)
	if rec.FullName != fullName {
		return fmt.Errorf("installed record %q has full_name %q, want %q", rec.Name, rec.FullName, fullName)
	}
	if rec.Dependencies == nil {
		return fmt.Errorf("installed record %q has null or missing dependencies", rec.Name)
	}
	if rec.Files == nil {
		return fmt.Errorf("installed record %q has null or missing files", rec.Name)
	}

	dependencies := make(map[string]struct{}, len(rec.Dependencies))
	for _, dependency := range rec.Dependencies {
		if !validRepositoryComponent(dependency) {
			return fmt.Errorf("installed record %q has invalid dependency %q", rec.Name, dependency)
		}
		if dependency == rec.Name {
			return fmt.Errorf("installed record %q depends on itself", rec.Name)
		}
		if _, exists := dependencies[dependency]; exists {
			return fmt.Errorf("installed record %q has duplicate dependency %q", rec.Name, dependency)
		}
		dependencies[dependency] = struct{}{}
	}

	files := make(map[string]struct{}, len(rec.Files))
	for _, name := range rec.Files {
		if !validInstalledFilePath(name) {
			return fmt.Errorf("installed record %q has invalid file path %q", rec.Name, name)
		}
		if _, exists := files[name]; exists {
			return fmt.Errorf("installed record %q has duplicate file path %q", rec.Name, name)
		}
		files[name] = struct{}{}
	}
	directories := make(map[string]struct{}, len(rec.Directories))
	for _, name := range rec.Directories {
		if !validInstalledFilePath(name) {
			return fmt.Errorf("installed record %q has invalid directory path %q", rec.Name, name)
		}
		if _, exists := files[name]; exists {
			return fmt.Errorf("installed record %q claims %q as both a file and directory", rec.Name, name)
		}
		if _, exists := directories[name]; exists {
			return fmt.Errorf("installed record %q has duplicate directory path %q", rec.Name, name)
		}
		directories[name] = struct{}{}
	}
	for name := range files {
		for ancestor := path.Dir(name); ancestor != "."; ancestor = path.Dir(ancestor) {
			if _, exists := files[ancestor]; exists {
				return fmt.Errorf("installed record %q has file path %q traversing non-directory %q", rec.Name, name, ancestor)
			}
		}
	}
	for name := range directories {
		for ancestor := path.Dir(name); ancestor != "."; ancestor = path.Dir(ancestor) {
			if _, exists := files[ancestor]; exists {
				return fmt.Errorf("installed record %q has directory path %q traversing non-directory %q", rec.Name, name, ancestor)
			}
		}
	}
	return nil
}

func decodeInstalledRecord(data []byte) (*InstalledRecord, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var rec InstalledRecord
	if err := decoder.Decode(&rec); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("multiple JSON values")
		}
		return nil, err
	}
	// Early metadata-only installations could encode an uninitialized file
	// slice as an explicit JSON null. Accept only that exact legacy shape;
	// a missing files field and every other null/malformed value remain invalid.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	if raw, exists := fields["files"]; exists && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		rec.Files = []string{}
	}
	if err := validateInstalledRecord(&rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func readInstalledFile(root *os.Root, name string) (*os.File, os.FileInfo, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, nil, fmt.Errorf("installed record %q is not a regular non-symlink file", name)
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, nil, err
	}
	openedInfo, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
		file.Close()
		return nil, nil, fmt.Errorf("installed record %q changed or is not regular while opening", name)
	}
	return file, openedInfo, nil
}

func loadInstalledRecord(root *os.Root, name, requestedName string) (*InstalledRecord, error) {
	file, _, err := readInstalledFile(root, name)
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(file)
	closeErr := file.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	rec, err := decodeInstalledRecord(data)
	if err != nil {
		return nil, fmt.Errorf("parse installed record %q: %w", name, err)
	}
	if path.Base(name) != rec.Name+".json" || (requestedName != "" && rec.Name != requestedName) {
		return nil, fmt.Errorf("installed record filename %q does not match package name %q", name, rec.Name)
	}
	return rec, nil
}

func (store *Store) SaveInstalled(rec *InstalledRecord) error {
	if err := validateInstalledRecord(rec); err != nil {
		return err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return store.withRoot(func(root *os.Root) error {
		if err := root.MkdirAll("installed", 0755); err != nil {
			return err
		}
		return writeRootFileAtomic(root, "installed", rec.Name+".json", data, 0644)
	})
}

func (store *Store) LoadInstalled(name string) (*InstalledRecord, error) {
	recordPath, err := installedRecordPath(name)
	if err != nil {
		return nil, err
	}
	var rec *InstalledRecord
	err = store.withRoot(func(root *os.Root) error {
		loaded, err := loadInstalledRecord(root, recordPath, name)
		if err != nil {
			return err
		}
		rec = loaded
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rec, nil
}

func (store *Store) RemoveInstalled(name string) error {
	recordPath, err := installedRecordPath(name)
	if err != nil {
		return err
	}
	return store.withRoot(func(root *os.Root) error {
		if err := root.Remove(recordPath); err != nil {
			return err
		}
		return syncRootDir(root, "installed")
	})
}

func (store *Store) ListInstalled() ([]*InstalledRecord, error) {
	var records []*InstalledRecord
	err := store.withRoot(func(root *os.Root) error {
		directory, err := root.Open("installed")
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		entries, readErr := directory.ReadDir(-1)
		closeErr := directory.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}

		unique := make(map[string]struct{})
		fullNames := make(map[string]string)
		for _, entry := range entries {
			filename := entry.Name()
			if !strings.HasSuffix(filename, ".json") {
				continue
			}
			rec, err := loadInstalledRecord(root, path.Join("installed", filename), "")
			if err != nil {
				return err
			}
			if _, exists := unique[rec.Name]; exists {
				return fmt.Errorf("duplicate installed package name %q", rec.Name)
			}
			if previous, exists := fullNames[rec.FullName]; exists {
				return fmt.Errorf("installed packages %q and %q have colliding full name %q", previous, rec.Name, rec.FullName)
			}
			unique[rec.Name] = struct{}{}
			fullNames[rec.FullName] = rec.Name
			records = append(records, rec)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(records, func(left, right int) bool {
		if records[left].Name == records[right].Name {
			return records[left].FullName < records[right].FullName
		}
		return records[left].Name < records[right].Name
	})
	return records, nil
}

// ReverseDeps returns the installed packages that directly depend on name.
// Any invalid record makes the result fail closed.
func (store *Store) ReverseDeps(name string) ([]string, error) {
	if !validRepositoryComponent(name) {
		return nil, fmt.Errorf("invalid package name %q", name)
	}
	records, err := store.ListInstalled()
	if err != nil {
		return nil, fmt.Errorf("cannot prove that %q has no installed dependents: %w", name, err)
	}

	var dependents []string
	for _, rec := range records {
		if rec.Name == name {
			continue
		}
		for _, dependency := range rec.Dependencies {
			if dependency == name {
				dependents = append(dependents, rec.Name)
				break
			}
		}
	}
	sort.Strings(dependents)
	return dependents, nil
}

func extractedPackages(root *os.Root) ([]string, error) {
	directory, err := root.Open("packages")
	if err != nil {
		return nil, err
	}
	entries, readErr := directory.ReadDir(-1)
	closeErr := directory.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}

	var packages []string
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		packages = append(packages, entry.Name())
	}
	sort.Strings(packages)
	return packages, nil
}

func (store *Store) ExtractedPackages() ([]string, error) {
	var packages []string
	err := store.withRoot(func(root *os.Root) error {
		loaded, err := extractedPackages(root)
		if err != nil {
			return err
		}
		packages = loaded
		return nil
	})
	return packages, err
}

func (store *Store) FindExtracted(name string) (string, error) {
	if !validRepositoryComponent(name) {
		return "", fmt.Errorf("invalid package name %q", name)
	}
	var match string
	err := store.withRoot(func(root *os.Root) error {
		packages, err := extractedPackages(root)
		if err != nil {
			return err
		}
		var matches []string
		for _, packageName := range packages {
			metadataPath := path.Join("packages", packageName, "metadata.toml")
			info, err := root.Lstat(metadataPath)
			if err != nil {
				return fmt.Errorf("read candidate metadata %q: %w", metadataPath, err)
			}
			if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("candidate metadata %q is not a regular non-symlink file", metadataPath)
			}
			file, err := root.Open(metadataPath)
			if err != nil {
				return fmt.Errorf("read candidate metadata %q: %w", metadataPath, err)
			}
			openedInfo, statErr := file.Stat()
			if statErr != nil || !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
				file.Close()
				if statErr == nil {
					statErr = fmt.Errorf("file changed or is not regular")
				}
				return fmt.Errorf("read candidate metadata %q: %w", metadataPath, statErr)
			}
			data, readErr := io.ReadAll(file)
			closeErr := file.Close()
			if readErr != nil {
				return fmt.Errorf("read candidate metadata %q: %w", metadataPath, readErr)
			}
			if closeErr != nil {
				return fmt.Errorf("read candidate metadata %q: %w", metadataPath, closeErr)
			}
			metadata, err := ParseMetadata(data)
			if err != nil {
				return fmt.Errorf("candidate %q: %w", packageName, err)
			}
			if metadata.Name == name {
				matches = append(matches, packageName)
			}
		}
		if len(matches) == 0 {
			return fmt.Errorf("package %q not found in store", name)
		}
		if len(matches) > 1 {
			return fmt.Errorf("package %q is ambiguous: matches %v", name, matches)
		}
		match = matches[0]
		return nil
	})
	if err != nil {
		return "", err
	}
	return match, nil
}
