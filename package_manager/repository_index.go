package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
)

type repositoryPackageKey struct {
	name    string
	version string
	release int
}

type repositoryPackageOccurrence struct {
	key    repositoryPackageKey
	sha256 string
}

func ParseRepositoryIndex(data []byte) (map[string][]RepositoryPackage, error) {
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("parse repository index: index is not valid UTF-8")
	}

	// Inspect the raw entry keys before decoding into RepositoryPackage. The
	// TOML decoder's struct matching must not make case-variant keys valid.
	var raw map[string][]map[string]interface{}
	if _, err := toml.Decode(string(data), &raw); err != nil {
		return nil, fmt.Errorf("parse repository index: %w", err)
	}
	allowedKeys := map[string]bool{"version": true, "release": true, "sha256": true}
	for name, entries := range raw {
		for _, entry := range entries {
			for key := range entry {
				if !allowedKeys[key] {
					return nil, fmt.Errorf("parse repository index: package %q: unknown key %q", name, key)
				}
			}
		}
	}

	var packages map[string][]RepositoryPackage
	if _, err := toml.Decode(string(data), &packages); err != nil {
		return nil, fmt.Errorf("parse repository index: %w", err)
	}

	// Full names are global identifiers, not merely identifiers within one
	// package's version list. Check them across the complete index.
	seen := make(map[string]repositoryPackageOccurrence)
	names := make([]string, 0, len(packages))
	for name := range packages {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		versions := packages[name]
		if !validRepositoryComponent(name) {
			return nil, fmt.Errorf("parse repository index: invalid package name %q", name)
		}
		for versionIndex := range versions {
			pkg := &versions[versionIndex]
			pkg.Name = name
			if err := validateRepositoryPackage(*pkg); err != nil {
				return nil, fmt.Errorf("parse repository index: package %q: %w", name, err)
			}
			pkg.SHA256 = strings.ToLower(pkg.SHA256)
			key := repositoryPackageKey{name: pkg.Name, version: pkg.Version, release: pkg.Release}
			fullName := pkg.FullName()
			if previous, ok := seen[fullName]; ok {
				if previous.key != key {
					return nil, fmt.Errorf("parse repository index: FullName collision %q between different package identities", fullName)
				}
				if previous.sha256 != pkg.SHA256 {
					return nil, fmt.Errorf("parse repository index: conflicting repository entries for %q", fullName)
				}
			}
			seen[fullName] = repositoryPackageOccurrence{key: key, sha256: pkg.SHA256}
		}
		packages[name] = versions
	}

	return packages, nil
}

func validateRepositoryPackage(pkg RepositoryPackage) error {
	if !validRepositoryComponent(pkg.Name) {
		return fmt.Errorf("invalid package name %q", pkg.Name)
	}
	if !validRepositoryComponent(pkg.Version) {
		return fmt.Errorf("invalid package version %q", pkg.Version)
	}
	for _, component := range strings.Split(pkg.Version, ".") {
		if component == "" {
			return fmt.Errorf("invalid package version %q: empty dot component", pkg.Version)
		}
	}
	if pkg.Release < 1 {
		return fmt.Errorf("release must be >= 1")
	}
	sum, err := hex.DecodeString(pkg.SHA256)
	if err != nil || len(sum) != sha256.Size {
		return fmt.Errorf("invalid SHA-256 %q", pkg.SHA256)
	}
	return nil
}

func validRepositoryComponent(value string) bool {
	if value == "" || value == "." || value == ".." || !utf8.ValidString(value) {
		return false
	}
	for _, runeValue := range value {
		if runeValue <= 0x20 || runeValue == 0x7f || unicode.IsControl(runeValue) || runeValue == '/' || runeValue == '\\' {
			return false
		}
	}
	return true
}

func (repo *Repository) LoadIndex() (map[string][]RepositoryPackage, error) {
	response, err := repo.get(repo.IndexURL)
	if err != nil {
		return nil, fmt.Errorf("download repository index: %w", err)
	}
	defer response.Body.Close()

	data, err := io.ReadAll(io.LimitReader(response.Body, maxRepositoryIndexSize+1))
	if err != nil {
		return nil, fmt.Errorf("read repository index: %w", err)
	}
	if len(data) > maxRepositoryIndexSize {
		return nil, fmt.Errorf("repository index exceeds %d bytes", maxRepositoryIndexSize)
	}
	packages, err := ParseRepositoryIndex(data)
	if err != nil {
		return nil, err
	}
	if repo.CacheDir != "" {
		if err := repo.withCacheRoot(func(root *os.Root) error {
			return writeRootFileAtomic(root, ".", "repository.toml", data, 0644)
		}); err != nil {
			return nil, fmt.Errorf("cache repository index: %w", err)
		}
	}
	return packages, nil
}

// Search returns the newest repository entry for each case-insensitive name
// match. The repository index has no descriptions, so results stay concise.
func (manager *Manager) Search(query string) ([]RepositoryPackage, error) {
	repo := *manager.Repository
	repo.CacheDir = ""
	packages, err := repo.LoadIndex()
	if err != nil {
		return nil, err
	}
	query = foldSimpleUnicode(query)
	var matches []RepositoryPackage
	for name, versions := range packages {
		if !strings.Contains(foldSimpleUnicode(name), query) {
			continue
		}
		selected, err := selectRepositoryPackage(versions)
		if err != nil {
			return nil, fmt.Errorf("repository package %q: %w", name, err)
		}
		matches = append(matches, selected)
	}
	sort.Slice(matches, func(left, right int) bool {
		return matches[left].Name < matches[right].Name
	})
	return matches, nil
}

// foldSimpleUnicode canonicalizes each rune to the smallest member of its
// Unicode simple-fold cycle. Unlike ToLower, this treats all sigma forms (and
// other simple-fold cycles) as equivalent without multi-rune expansions.
func foldSimpleUnicode(value string) string {
	return strings.Map(func(r rune) rune {
		smallest := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			if next < smallest {
				smallest = next
			}
		}
		return smallest
	}, value)
}

func selectRepositoryPackage(versions []RepositoryPackage) (RepositoryPackage, error) {
	if len(versions) == 0 {
		return RepositoryPackage{}, fmt.Errorf("package has no versions")
	}
	seen := make(map[string]repositoryPackageOccurrence, len(versions))
	for _, candidate := range versions {
		fullName := candidate.FullName()
		key := repositoryPackageKey{name: candidate.Name, version: candidate.Version, release: candidate.Release}
		sum := strings.ToLower(candidate.SHA256)
		if previous, ok := seen[fullName]; ok {
			if previous.key != key {
				return RepositoryPackage{}, fmt.Errorf("FullName collision %q between different package identities", fullName)
			}
			if previous.sha256 != sum {
				return RepositoryPackage{}, fmt.Errorf("conflicting repository entries for %q", fullName)
			}
		}
		seen[fullName] = repositoryPackageOccurrence{key: key, sha256: sum}
	}

	selected := versions[0]
	for _, candidate := range versions[1:] {
		if compareRepositoryPackagePreference(candidate, selected) > 0 {
			selected = candidate
		}
	}
	return selected, nil
}

// compareRepositoryPackagePreference supplies a deterministic winner even
// when compareVersions considers two spellings equivalent (for example 1 and
// 1.0). The final Name comparison makes the ordering total for manually
// constructed values as well as parsed repository entries.
func compareRepositoryPackagePreference(left, right RepositoryPackage) int {
	if comparison := compareVersions(left.Version, right.Version); comparison != 0 {
		return comparison
	}
	if left.Release < right.Release {
		return -1
	}
	if left.Release > right.Release {
		return 1
	}
	if comparison := strings.Compare(left.Version, right.Version); comparison != 0 {
		return comparison
	}
	if comparison := strings.Compare(left.FullName(), right.FullName()); comparison != 0 {
		return comparison
	}
	if comparison := strings.Compare(left.SHA256, right.SHA256); comparison != 0 {
		return comparison
	}
	return strings.Compare(left.Name, right.Name)
}

// compareVersions compares dot components lexicographically, with missing
// components treated as numeric zero. Numeric components are arbitrary
// precision decimal strings; numeric components sort before nonnumeric ones.
// Leading zeroes and trailing zero components therefore compare equivalent,
// while selection uses the exact tuple as a deterministic tie-break.
func compareVersions(left, right string) int {
	leftParts := strings.Split(left, ".")
	rightParts := strings.Split(right, ".")
	count := len(leftParts)
	if len(rightParts) > count {
		count = len(rightParts)
	}
	for partIndex := 0; partIndex < count; partIndex++ {
		leftPart, rightPart := "0", "0"
		if partIndex < len(leftParts) {
			leftPart = leftParts[partIndex]
		}
		if partIndex < len(rightParts) {
			rightPart = rightParts[partIndex]
		}

		leftNumber, leftNumeric := normalizedDecimalComponent(leftPart)
		rightNumber, rightNumeric := normalizedDecimalComponent(rightPart)
		switch {
		case leftNumeric && rightNumeric:
			if len(leftNumber) < len(rightNumber) {
				return -1
			}
			if len(leftNumber) > len(rightNumber) {
				return 1
			}
			if comparison := strings.Compare(leftNumber, rightNumber); comparison != 0 {
				return comparison
			}
			continue
		case leftNumeric:
			return -1
		case rightNumeric:
			return 1
		default:
			if comparison := strings.Compare(leftPart, rightPart); comparison != 0 {
				return comparison
			}
		}
	}
	return 0
}

func normalizedDecimalComponent(component string) (string, bool) {
	if component == "" {
		return "", false
	}
	for index := 0; index < len(component); index++ {
		if component[index] < '0' || component[index] > '9' {
			return "", false
		}
	}
	normalized := strings.TrimLeft(component, "0")
	if normalized == "" {
		return "0", true
	}
	return normalized, true
}
