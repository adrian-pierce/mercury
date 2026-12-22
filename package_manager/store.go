package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type Store struct {
	Root string
}

func NewStore(root string) *Store {
	if root == "" {
		root = "/mcx"
	}

	return &Store{Root: root}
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
}

func (store *Store) SaveInstalled(rec *InstalledRecord) error {
	if err := os.MkdirAll(store.InstalledDir(), 0755); err != nil {
		return err
	}

	record := *rec
	if record.Dependencies == nil {
		record.Dependencies = []string{}
	}
	data, err := json.MarshalIndent(&record, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(store.InstalledPath(rec.Name), data, 0644)
}

func (store *Store) LoadInstalled(name string) (*InstalledRecord, error) {
	path := store.InstalledPath(name)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var rec InstalledRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("parse installed record %q: %w; fix the JSON or delete this corrupt record, then retry", path, err)
	}

	return &rec, nil
}

func (store *Store) RemoveInstalled(name string) error {
	return os.Remove(store.InstalledPath(name))
}

func (store *Store) ListInstalled() ([]*InstalledRecord, error) {
	entries, err := os.ReadDir(store.InstalledDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}

		return nil, err
	}

	var out []*InstalledRecord
	for _, directoryEntry := range entries {
		if !strings.HasSuffix(directoryEntry.Name(), ".json") {
			continue
		}

		path := filepath.Join(store.InstalledDir(), directoryEntry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read installed record %q: %w; restore its permissions or move it out of the installed directory, then retry", path, err)
		}

		var rec InstalledRecord
		if err := json.Unmarshal(data, &rec); err != nil {
			return nil, fmt.Errorf("parse installed record %q: %w; fix the JSON or delete this corrupt record, then retry", path, err)
		}

		out = append(out, &rec)
	}

	return out, nil
}

// ReverseDeps returns the installed packages that directly depend on name.
// A missing dependency list indicates a legacy record, so removal fails closed
// instead of risking an unchecked reverse dependency.
func (store *Store) ReverseDeps(name string) ([]string, error) {
	records, err := store.ListInstalled()
	if err != nil {
		return nil, fmt.Errorf("cannot prove that %q has no installed dependents: %w", name, err)
	}

	var dependents []string
	for _, rec := range records {
		if rec.Name == name {
			continue
		}
		if rec.Dependencies == nil {
			return nil, fmt.Errorf("installed record %q has no recorded dependencies; reinstall %q or restore its dependencies field before removing packages", store.InstalledPath(rec.Name), rec.Name)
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

func (store *Store) ExtractedPackages() ([]string, error) {
	entries, err := os.ReadDir(store.PackagesDir())
	if err != nil {
		return nil, err
	}

	var out []string
	for _, directoryEntry := range entries {
		if !directoryEntry.IsDir() || strings.HasPrefix(directoryEntry.Name(), ".") {
			continue
		}
		out = append(out, directoryEntry.Name())
	}

	return out, nil
}

func (store *Store) FindExtracted(name string) (string, error) {
	pkgs, err := store.ExtractedPackages()
	if err != nil {
		return "", err
	}

	for _, packageName := range pkgs {
		if packageName == name {
			return packageName, nil
		}
	}

	prefix := name + "-"
	var matches []string
	for _, packageName := range pkgs {
		if strings.HasPrefix(packageName, prefix) {
			matches = append(matches, packageName)
		}
	}

	if len(matches) == 0 {
		return "", fmt.Errorf("Package '%q' not found in store", name)
	}

	if len(matches) > 1 {
		return "", fmt.Errorf("Ambiguous package '%q' — '%v'", name, matches)
	}

	return matches[0], nil
}
