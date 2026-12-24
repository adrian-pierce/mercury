package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	"golang.org/x/sys/unix"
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
	escapedVersion := strings.ReplaceAll(metadata.Version, "%", "%25")
	escapedVersion = strings.ReplaceAll(escapedVersion, "-", "%2D")
	return metadata.Name + "-" + escapedVersion + "-" + strconv.Itoa(metadata.Release)
}

var metadataFields = map[string]struct{}{
	"name":         {},
	"version":      {},
	"release":      {},
	"description":  {},
	"license":      {},
	"dependencies": {},
	"conflicts":    {},
	"pre-install":  {},
	"post-install": {},
	"pre-remove":   {},
	"post-remove":  {},
}

func ParseMetadata(data []byte) (*Metadata, error) {
	if len(data) > maxMetadataSize {
		return nil, fmt.Errorf("metadata exceeds %d bytes", maxMetadataSize)
	}
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("metadata is not valid UTF-8")
	}

	// Decode into a map first. BurntSushi/toml matches struct fields
	// case-insensitively, which would otherwise silently accept keys such as
	// NAME and VERSION.
	var fields map[string]any
	if _, err := toml.Decode(string(data), &fields); err != nil {
		return nil, fmt.Errorf("parse metadata: %w", err)
	}
	for key := range fields {
		if _, ok := metadataFields[key]; !ok {
			return nil, fmt.Errorf("metadata: unknown field %q", key)
		}
	}
	if err := validateMetadataTypes(fields); err != nil {
		return nil, err
	}

	var metadata Metadata
	decoded, err := toml.Decode(string(data), &metadata)
	if err != nil {
		return nil, fmt.Errorf("parse metadata: %w", err)
	}
	if undecoded := decoded.Undecoded(); len(undecoded) != 0 {
		return nil, fmt.Errorf("metadata: unknown field %q", undecoded[0].String())
	}
	if err := validateMetadata(&metadata); err != nil {
		return nil, err
	}
	return &metadata, nil
}

func validateMetadataTypes(fields map[string]any) error {
	for _, key := range []string{"name", "version", "description", "license", "pre-install", "post-install", "pre-remove", "post-remove"} {
		if value, ok := fields[key]; ok {
			if _, ok := value.(string); !ok {
				return fmt.Errorf("metadata: field %q must be a string", key)
			}
		}
	}
	if value, ok := fields["release"]; ok {
		if _, ok := value.(int64); !ok {
			return fmt.Errorf("metadata: field %q must be an integer", "release")
		}
	}
	for _, key := range []string{"dependencies", "conflicts"} {
		value, ok := fields[key]
		if !ok {
			continue
		}
		items, ok := value.([]any)
		if !ok {
			return fmt.Errorf("metadata: field %q must be an array of strings", key)
		}
		for _, item := range items {
			if _, ok := item.(string); !ok {
				return fmt.Errorf("metadata: field %q must be an array of strings", key)
			}
		}
	}
	return nil
}

func validateMetadata(metadata *Metadata) error {
	if err := validatePackageName(metadata.Name); err != nil {
		return fmt.Errorf("metadata: invalid name: %w", err)
	}
	if err := validateVersion(metadata.Version); err != nil {
		return fmt.Errorf("metadata: invalid version: %w", err)
	}
	if metadata.Release < 1 {
		return fmt.Errorf("metadata: release must be >= 1")
	}
	if err := validatePackageList(metadata.Name, "dependencies", metadata.Dependencies); err != nil {
		return err
	}
	if err := validatePackageList(metadata.Name, "conflicts", metadata.Conflicts); err != nil {
		return err
	}
	return nil
}

func validatePackageName(name string) error {
	if name == "" {
		return fmt.Errorf("must not be empty")
	}
	if !utf8.ValidString(name) {
		return fmt.Errorf("must be valid UTF-8")
	}
	if name == "." || name == ".." {
		return fmt.Errorf("must not be %q", name)
	}
	for _, r := range name {
		if r <= 0x20 || r == 0x7f || unicode.IsControl(r) || r == '/' || r == '\\' {
			return fmt.Errorf("must be a single path component without spaces, control characters, or slashes")
		}
	}
	return nil
}

func validateVersion(version string) error {
	if err := validatePackageName(version); err != nil {
		return err
	}
	for _, component := range strings.Split(version, ".") {
		if component == "" {
			return fmt.Errorf("must not contain empty dot-separated components")
		}
	}
	return nil
}

func validatePackageList(self, field string, packages []string) error {
	seen := make(map[string]struct{}, len(packages))
	for _, name := range packages {
		if err := validatePackageName(name); err != nil {
			return fmt.Errorf("metadata: invalid %s entry %q: %w", field, name, err)
		}
		if name == self {
			return fmt.Errorf("metadata: %s must not contain the package itself", field)
		}
		if _, ok := seen[name]; ok {
			return fmt.Errorf("metadata: duplicate %s entry %q", field, name)
		}
		seen[name] = struct{}{}
	}
	return nil
}

func ParseMetadataFile(path string) (*Metadata, error) {
	file, _, err := openRegularFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading metadata %q: %w", path, err)
	}
	data, readErr := readMetadataBytes(file)
	closeErr := file.Close()
	if readErr != nil || closeErr != nil {
		return nil, fmt.Errorf("reading metadata %q: %w", path, errors.Join(readErr, closeErr))
	}
	metadata, err := ParseMetadata(data)
	if err != nil {
		return nil, fmt.Errorf("metadata %q: %w", path, err)
	}
	return metadata, nil
}

// openRegularFile opens only the final component without following a symlink.
// O_NONBLOCK prevents a path swapped to a FIFO from blocking before fstat.
func openRegularFile(path string) (*os.File, os.FileInfo, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	if err != nil {
		return nil, nil, errors.Join(err, file.Close())
	}
	if !info.Mode().IsRegular() {
		return nil, nil, errors.Join(fmt.Errorf("not a regular file"), file.Close())
	}
	return file, info, nil
}
