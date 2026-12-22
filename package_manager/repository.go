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
	return fmt.Sprintf("%s-%s-%d", pkg.Name, pkg.Version, pkg.Release)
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
