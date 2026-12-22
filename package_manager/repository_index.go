package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

func ParseRepositoryIndex(data []byte) (map[string][]RepositoryPackage, error) {
	var packages map[string][]RepositoryPackage
	if _, err := toml.Decode(string(data), &packages); err != nil {
		return nil, fmt.Errorf("parse repository index: %w", err)
	}

	for name, versions := range packages {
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
	if value == "" || value == "." || value == ".." {
		return false
	}
	for _, runeValue := range value {
		if runeValue <= 0x20 || runeValue == 0x7f || runeValue == '/' || runeValue == '\\' {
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
		if err := writeRepositoryFileAtomic(filepath.Join(repo.CacheDir, "repository.toml"), data); err != nil {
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
	query = strings.ToLower(query)
	var matches []RepositoryPackage
	for name, versions := range packages {
		if !strings.Contains(strings.ToLower(name), query) {
			continue
		}
		selected, err := selectRepositoryPackage(versions)
		if err != nil {
			return nil, fmt.Errorf("Repository package %q — %w", name, err)
		}
		matches = append(matches, selected)
	}
	sort.Slice(matches, func(left, right int) bool {
		return matches[left].Name < matches[right].Name
	})
	return matches, nil
}

func selectRepositoryPackage(versions []RepositoryPackage) (RepositoryPackage, error) {
	if len(versions) == 0 {
		return RepositoryPackage{}, fmt.Errorf("package has no versions")
	}
	seen := make(map[string]string, len(versions))
	for _, candidate := range versions {
		fullName := candidate.FullName()
		if sum, ok := seen[fullName]; ok && sum != candidate.SHA256 {
			return RepositoryPackage{}, fmt.Errorf("conflicting repository entries for %s", fullName)
		}
		seen[fullName] = candidate.SHA256
	}

	selected := versions[0]
	for _, candidate := range versions[1:] {
		comparison := compareVersions(candidate.Version, selected.Version)
		if comparison > 0 || (comparison == 0 && candidate.Release > selected.Release) {
			selected = candidate
		}
	}
	return selected, nil
}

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
		if leftPart == rightPart {
			continue
		}
		leftNumber, leftErr := strconv.ParseUint(leftPart, 10, 64)
		rightNumber, rightErr := strconv.ParseUint(rightPart, 10, 64)
		if leftErr == nil && rightErr == nil {
			if leftNumber < rightNumber {
				return -1
			}
			if leftNumber > rightNumber {
				return 1
			}
			continue
		}
		return strings.Compare(leftPart, rightPart)
	}
	return 0
}
