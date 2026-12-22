package main
import (
	"os"
	"fmt"

	"github.com/BurntSushi/toml"
)

type Metadata struct {
	Name    string `toml:"name"`
	Version string `toml:"version"`
	Release int    `toml:"release"`
}

func (m *Metadata) FullName() string {
	return fmt.Sprintf("%s-%s-%d", m.Name, m.Version, m.Release)
}

func ParseMetadataFile(path string) (*Metadata, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	
	var m Metadata
	if _, err := toml.Decode(string(data), &m); err != nil {
		return nil, fmt.Errorf("[mcx-build ERROR]: Parsing '%s' — %w", path, err)
	}
	
	if m.Name == "" {
		return nil, fmt.Errorf("[mcx-build ERROR]: '%s' — missing name", path)
	}
	
	if m.Version == "" {
		return nil, fmt.Errorf("[mcx-build ERROR]: '%s' — missing version", path)
	}
	
	if m.Release < 1 {
		return nil, fmt.Errorf("[mcx-build ERROR]: '%s' — 'release' field must be >= 1", path)
	}
	
	return &m, nil
}
