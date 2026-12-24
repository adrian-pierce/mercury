package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const (
	defaultRepositoryIndexURL = "https://raw.githubusercontent.com/adrian-pierce/mcxpkgs/main/repository.toml"
	defaultRepositoryAssetURL = "https://github.com/adrian-pierce/mcxpkgs/releases/download/x86_64-core"
	maxRepositoryIndexSize    = 16 << 20
)

type RepositoryPackage struct {
	Name    string `toml:"-"`
	Version string `toml:"version"`
	Release int    `toml:"release"`
	SHA256  string `toml:"sha256"`
}

func (pkg RepositoryPackage) FullName() string {
	return pkg.Name + "-" + escapeVersion(pkg.Version) + "-" + strconv.Itoa(pkg.Release)
}

func (pkg RepositoryPackage) AssetName() string {
	return pkg.FullName() + ".mcx"
}

type Repository struct {
	IndexURL     string
	AssetBaseURL string
	CacheDir     string
	Client       *http.Client
	Connections  int

	store *Store
}

func NewRepository(storeRoot string) *Repository {
	connections := defaultDownloadConnections
	if configured := os.Getenv("MCX_DOWNLOAD_CONNECTIONS"); configured != "" {
		if parsed, err := strconv.Atoi(configured); err == nil {
			connections = parsed
		}
	}

	return &Repository{
		IndexURL:     defaultRepositoryIndexURL,
		AssetBaseURL: defaultRepositoryAssetURL,
		CacheDir:     filepath.Join(storeRoot, "cache"),
		Client:       &http.Client{Timeout: 30 * time.Minute},
		Connections:  connections,
	}
}

// withCacheRoot confines repository writes to the manager's opened store when
// available. Standalone repositories retain their explicit cache-directory
// behavior, with all descendants still confined to the opened cache root.
func (repo *Repository) withCacheRoot(operation func(*os.Root) error) error {
	if repo.store == nil {
		if err := os.MkdirAll(repo.CacheDir, 0755); err != nil {
			return err
		}
		root, err := os.OpenRoot(repo.CacheDir)
		if err != nil {
			return err
		}
		defer root.Close()
		return operation(root)
	}
	return repo.store.withRoot(func(storeRoot *os.Root) error {
		relative, err := filepath.Rel(repo.store.Root, repo.CacheDir)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		if relative == "." || relative == ".." || len(relative) >= 3 && relative[:3] == "../" || filepath.IsAbs(relative) {
			return fmt.Errorf("cache %q is outside the store", repo.CacheDir)
		}
		if err := storeRoot.MkdirAll(relative, 0755); err != nil {
			return err
		}
		root, err := storeRoot.OpenRoot(relative)
		if err != nil {
			return err
		}
		defer root.Close()
		return operation(root)
	})
}
