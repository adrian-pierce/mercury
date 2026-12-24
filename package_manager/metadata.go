package main

import (
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
)

const maxMetadataSize = 1 << 20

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
	return metadata.Name + "-" + escapeVersion(metadata.Version) + "-" + strconv.Itoa(metadata.Release)
}

func escapeVersion(version string) string {
	version = strings.ReplaceAll(version, "%", "%25")
	return strings.ReplaceAll(version, "-", "%2D")
}

func ParseMetadata(data []byte) (*Metadata, error) {
	if len(data) > maxMetadataSize {
		return nil, fmt.Errorf("metadata exceeds %d bytes", maxMetadataSize)
	}
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("metadata is not valid UTF-8")
	}

	// Decode into a raw map first so that TOML's case-insensitive struct
	// matching cannot turn an unknown or case-variant key into a known field.
	var raw map[string]interface{}
	if _, err := toml.Decode(string(data), &raw); err != nil {
		return nil, fmt.Errorf("parse metadata: %w", err)
	}
	allowedKeys := map[string]bool{
		"name": true, "version": true, "release": true,
		"description": true, "license": true,
		"dependencies": true, "conflicts": true,
		"pre-install": true, "post-install": true,
		"pre-remove": true, "post-remove": true,
	}
	for key := range raw {
		if !allowedKeys[key] {
			return nil, fmt.Errorf("metadata: unknown key %q", key)
		}
	}

	var metadata Metadata
	if _, err := toml.Decode(string(data), &metadata); err != nil {
		return nil, fmt.Errorf("parse metadata: %w", err)
	}

	if metadata.Name == "" {
		return nil, fmt.Errorf("metadata: missing package name")
	}
	if metadata.Version == "" {
		return nil, fmt.Errorf("metadata: missing package version")
	}
	if !validRepositoryComponent(metadata.Name) {
		return nil, fmt.Errorf("metadata: invalid package name %q", metadata.Name)
	}
	if !validRepositoryComponent(metadata.Version) {
		return nil, fmt.Errorf("metadata: invalid package version %q", metadata.Version)
	}
	for _, component := range strings.Split(metadata.Version, ".") {
		if component == "" {
			return nil, fmt.Errorf("metadata: version contains an empty dot component")
		}
	}
	if metadata.Release < 1 {
		return nil, fmt.Errorf("metadata: release must be >= 1")
	}
	if err := validateMetadataNames(metadata.Name, metadata.Dependencies, "dependency"); err != nil {
		return nil, fmt.Errorf("metadata: %w", err)
	}
	if err := validateMetadataNames(metadata.Name, metadata.Conflicts, "conflict"); err != nil {
		return nil, fmt.Errorf("metadata: %w", err)
	}

	return &metadata, nil
}

func validateMetadataNames(packageName string, names []string, kind string) error {
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if !validRepositoryComponent(name) {
			return fmt.Errorf("invalid %s name %q", kind, name)
		}
		if name == packageName {
			return fmt.Errorf("package %q cannot declare itself as a %s", packageName, kind)
		}
		if seen[name] {
			return fmt.Errorf("duplicate %s %q", kind, name)
		}
		seen[name] = true
	}
	return nil
}

// InstalledInfo returns metadata only for an installed package. Repository
// archives and arbitrary local files are deliberately not accepted.
func (manager *Manager) InstalledInfo(name string) (*Metadata, error) {
	rec, err := manager.Store.LoadInstalled(name)
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("package %q is not installed", name)
	}
	if err != nil {
		return nil, err
	}
	var meta *Metadata
	err = manager.Store.withRoot(func(root *os.Root) error {
		data, err := root.ReadFile(path.Join("packages", rec.FullName, "metadata.toml"))
		if err != nil {
			return fmt.Errorf("read installed metadata for %q: %w", name, err)
		}
		parsed, err := ParseMetadata(data)
		if err != nil {
			return err
		}
		if parsed.Name != rec.Name || parsed.Version != rec.Version || parsed.Release != rec.Release || parsed.FullName() != rec.FullName || !equalStrings(parsed.Dependencies, rec.Dependencies) {
			return fmt.Errorf("installed metadata for %q does not match its installed record", name)
		}
		meta = parsed
		return nil
	})
	return meta, err
}
