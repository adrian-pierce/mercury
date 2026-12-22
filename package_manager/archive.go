package main

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

func newArchiveReader(file *os.File) (io.Reader, func(), error) {
	var magic [6]byte
	bytesRead, err := io.ReadFull(file, magic[:])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, nil, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, nil, err
	}

	if bytesRead == len(magic) && bytes.Equal(magic[:], []byte{0xfd, '7', 'z', 'X', 'Z', 0x00}) {
		reader, err := xz.NewReader(file)
		if err != nil {
			return nil, nil, fmt.Errorf("xz — %w", err)
		}
		return reader, func() {}, nil
	}

	if bytesRead >= 4 && bytes.Equal(magic[:4], []byte{0x28, 0xb5, 0x2f, 0xfd}) {
		reader, err := zstd.NewReader(file)
		if err != nil {
			return nil, nil, fmt.Errorf("zstd — %w", err)
		}
		return reader, reader.Close, nil
	}

	return nil, nil, fmt.Errorf("Unsupported archive compression (want xz or zstd)")
}

func ExtractMCX(archivePath string, destDir string) (*Metadata, error) {
	file, err := os.Open(archivePath)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	archiveReader, closeArchive, err := newArchiveReader(file)
	if err != nil {
		return nil, err
	}
	defer closeArchive()

	tr := tar.NewReader(archiveReader)
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return nil, err
	}

	var metadata *Metadata
	type dirMode struct {
		path string
		mode os.FileMode
	}

	var dirs []dirMode
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}

		if err != nil {
			return nil, err
		}

		name := strings.TrimPrefix(hdr.Name, "./")
		name = strings.TrimPrefix(name, "/")
		if name == "" || name == "." {
			continue
		}

		if strings.HasPrefix(name, "..") || strings.Contains(name, "/../") {
			return nil, fmt.Errorf("Unsafe path in archive — %q", hdr.Name)
		}

		destPath := filepath.Join(destDir, filepath.FromSlash(name))
		if name == "metadata.toml" {
			data, err := io.ReadAll(tr)
			if err != nil {
				return nil, err
			}

			metadata, err = ParseMetadata(data)
			if err != nil {
				return nil, err
			}

			if err := os.WriteFile(destPath, data, 0644); err != nil {
				return nil, err
			}

			continue
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(destPath, 0755); err != nil {
				return nil, err
			}
			dirs = append(dirs, dirMode{destPath, os.FileMode(hdr.Mode) & 0777})
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
				return nil, err
			}
			out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
			if err != nil {
				return nil, err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return nil, err
			}
			if err := out.Close(); err != nil {
				return nil, err
			}
			if err := os.Chmod(destPath, os.FileMode(hdr.Mode)&0777); err != nil {
				return nil, err
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
				return nil, err
			}
			os.Remove(destPath)
			if err := os.Symlink(hdr.Linkname, destPath); err != nil {
				return nil, err
			}
		default:

		}
	}

	sort.Slice(dirs, func(leftIndex, rightIndex int) bool { return len(dirs[leftIndex].path) > len(dirs[rightIndex].path) })

	for _, directoryMode := range dirs {
		if err := os.Chmod(directoryMode.path, directoryMode.mode); err != nil {
			return nil, fmt.Errorf("chmod %s — %w", directoryMode.path, err)
		}
	}

	if metadata == nil {
		return nil, fmt.Errorf("Archive has no metadata.toml")
	}

	return metadata, nil
}

type directoryEntryState struct {
	mode os.FileMode
	hash string
	link string
}

func snapshotDirectory(root string) (map[string]directoryEntryState, error) {
	entries := make(map[string]directoryEntryState)
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		state := directoryEntryState{mode: info.Mode()}
		switch {
		case info.Mode().IsRegular():
			state.hash, err = hashFile(path)
		case info.Mode()&os.ModeSymlink != 0:
			state.link, err = os.Readlink(path)
		}
		if err != nil {
			return err
		}
		entries[filepath.ToSlash(rel)] = state
		return nil
	})
	return entries, err
}

// compareDirectories proves that a cached extraction exactly matches a fresh
// extraction of the verified archive, including file contents and extra files.
func compareDirectories(expectedRoot, actualRoot string) error {
	expected, err := snapshotDirectory(expectedRoot)
	if err != nil {
		return err
	}
	actual, err := snapshotDirectory(actualRoot)
	if err != nil {
		return err
	}
	names := make(map[string]bool, len(expected)+len(actual))
	for name := range expected {
		names[name] = true
	}
	for name := range actual {
		names[name] = true
	}
	ordered := make([]string, 0, len(names))
	for name := range names {
		ordered = append(ordered, name)
	}
	sort.Strings(ordered)
	for _, name := range ordered {
		want, wantOK := expected[name]
		got, gotOK := actual[name]
		if !wantOK {
			return fmt.Errorf("unexpected cached path %q", name)
		}
		if !gotOK {
			return fmt.Errorf("cached path %q is missing", name)
		}
		if want.mode.Type() != got.mode.Type() || want.mode.Perm() != got.mode.Perm() {
			return fmt.Errorf("cached path %q has the wrong type or mode", name)
		}
		if want.hash != got.hash {
			return fmt.Errorf("cached file %q has different contents", name)
		}
		if want.link != got.link {
			return fmt.Errorf("cached symlink %q has a different target", name)
		}
	}
	return nil
}

// removeVerifiedDirectory removes only paths present in a matching fresh
// extraction. Non-empty directories and unexpected additions are never
// recursively removed.
func removeVerifiedDirectory(actualRoot, expectedRoot string) error {
	if err := compareDirectories(expectedRoot, actualRoot); err != nil {
		return err
	}
	expected, err := snapshotDirectory(expectedRoot)
	if err != nil {
		return err
	}
	paths := make([]string, 0, len(expected))
	for name := range expected {
		paths = append(paths, name)
	}
	sort.Slice(paths, func(left, right int) bool {
		return len(paths[left]) > len(paths[right])
	})
	for _, name := range paths {
		if err := os.Remove(filepath.Join(actualRoot, filepath.FromSlash(name))); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return os.Remove(actualRoot)
}

func InspectMCX(archivePath string) (*Metadata, error) {
	file, err := os.Open(archivePath)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	archiveReader, closeArchive, err := newArchiveReader(file)
	if err != nil {
		return nil, err
	}
	defer closeArchive()

	tr := tar.NewReader(archiveReader)

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}

		if err != nil {
			return nil, err
		}

		name := strings.TrimPrefix(hdr.Name, "./")
		name = strings.TrimPrefix(name, "/")
		if name == "metadata.toml" {
			data, err := io.ReadAll(tr)
			if err != nil {
				return nil, err
			}

			return ParseMetadata(data)
		}
	}

	return nil, fmt.Errorf("Archive has no metadata.toml")
}
