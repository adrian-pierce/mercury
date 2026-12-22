package main

import (
	"fmt"
	"os"
	"strconv"

	"github.com/BurntSushi/toml"
)

type Metadata struct {
	Name         string   `toml:"name"`
	Version      string   `toml:"version"`
	Release      int      `toml:"release"`
	Description  string   `toml:"description"`
	License      string   `toml:"license"`
	Dependencies []string `toml:"dependencies"`
	Conflicts    []string `toml:"conflicts"`
	PreInstall   string   `toml:"pre-install"`
	PostInstall  string   `toml:"post-install"`
	PreRemove    string   `toml:"pre-remove"`
	PostRemove   string   `toml:"post-remove"`
}

func (metadata *Metadata) FullName() string {
	return fmt.Sprintf("%s-%s-%s", metadata.Name, metadata.Version, strconv.Itoa(metadata.Release))
}

func ParseMetadata(data []byte) (*Metadata, error) {
	var metadata Metadata
	if _, err := toml.Decode(string(data), &metadata); err != nil {
		return nil, fmt.Errorf("Parse metadata — %w", err)
	}

	if metadata.Name == "" {
		return nil, fmt.Errorf("metadata — Missing package name")
	}

	if metadata.Version == "" {
		return nil, fmt.Errorf("metadata — Missing package version")
	}

	if metadata.Release < 1 {
		return nil, fmt.Errorf("metadata — Release must be >= 1")
	}

	return &metadata, nil
}

// InstalledInfo returns metadata only for an installed package. Repository
// archives and arbitrary local files are deliberately not accepted.
func (manager *Manager) InstalledInfo(name string) (*Metadata, error) {
	rec, err := manager.Store.LoadInstalled(name)
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("'%s' is not installed", name)
	}
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(manager.Store.MetadataPath(rec.FullName))
	if err != nil {
		return nil, fmt.Errorf("read installed metadata for %q: %w", name, err)
	}
	meta, err := ParseMetadata(data)
	if err != nil {
		return nil, err
	}
	if meta.Name != rec.Name || meta.Version != rec.Version || meta.Release != rec.Release || meta.FullName() != rec.FullName {
		return nil, fmt.Errorf("installed metadata for %q does not match its installed record", name)
	}
	return meta, nil
}
