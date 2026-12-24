package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

const (
	maxArchiveMetadataSize = 1 << 20
	maxArchiveEntries      = 1_000_000
	maxArchiveExpandedSize = int64(8 << 30)
	maxArchiveFileSize     = int64(4 << 30)
	maxArchiveTarOverhead  = int64(64 << 20)
	maxArchiveStreamSize   = maxArchiveExpandedSize + maxArchiveTarOverhead
)

// tarFileMode converts a tar Header's mode bits into an os.FileMode that
// preserves setuid/setgid/sticky in addition to the permission bits.
func tarFileMode(hdr *tar.Header) os.FileMode {
	return hdr.FileInfo().Mode() & modeMask
}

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
			return nil, nil, fmt.Errorf("initialize xz reader: %w", err)
		}
		return reader, func() {}, nil
	}
	if bytesRead >= 4 && bytes.Equal(magic[:4], []byte{0x28, 0xb5, 0x2f, 0xfd}) {
		reader, err := zstd.NewReader(file)
		if err != nil {
			return nil, nil, fmt.Errorf("initialize zstd reader: %w", err)
		}
		return reader, reader.Close, nil
	}
	return nil, nil, fmt.Errorf("unsupported archive compression: expected xz or zstd")
}

type scannedArchiveEntry struct {
	name     string
	typeflag byte
	linkname string
	size     int64
	mode     os.FileMode
}

type scannedArchive struct {
	metadata     *Metadata
	metadataData []byte
	entries      []scannedArchiveEntry
	byName       map[string]scannedArchiveEntry
}

// archiveStreamLimit accounts for raw tar bytes, including headers, padding,
// PAX records, and GNU long-name records consumed internally by archive/tar.
type archiveStreamLimit struct {
	reader    io.Reader
	remaining int64
}

func (reader *archiveStreamLimit) Read(buffer []byte) (int, error) {
	if reader.remaining <= 0 {
		return 0, fmt.Errorf("archive stream exceeds %d bytes including tar overhead", maxArchiveStreamSize)
	}
	if int64(len(buffer)) > reader.remaining+1 {
		buffer = buffer[:reader.remaining+1]
	}
	count, err := reader.reader.Read(buffer)
	reader.remaining -= int64(count)
	if reader.remaining < 0 {
		return count, fmt.Errorf("archive stream exceeds %d bytes including tar overhead", maxArchiveStreamSize)
	}
	return count, err
}

func cleanArchivePath(name string, typeflag byte) (string, error) {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || strings.ContainsRune(name, '\x00') {
		return "", fmt.Errorf("unsafe path in archive: %q", name)
	}
	name = strings.TrimPrefix(name, "./")
	if strings.HasPrefix(name, "/") || path.IsAbs(name) {
		return "", fmt.Errorf("unsafe path in archive: %q", name)
	}
	if typeflag == tar.TypeDir {
		name = strings.TrimSuffix(name, "/")
	}
	if name == "" || name == "." {
		return ".", nil
	}
	if path.Clean(name) != name || name == ".." || strings.HasPrefix(name, "../") || strings.HasSuffix(name, "/") {
		return "", fmt.Errorf("unsafe path in archive: %q", name)
	}
	return name, nil
}

// scanArchive validates the complete archive before any extraction side effect.
// It also records implicit directories so file/directory and symlink-parent
// aliases cannot make two archive names refer to the same destination.
func scanArchive(reader io.Reader) (*scannedArchive, error) {
	tr := tar.NewReader(reader)
	scan := &scannedArchive{byName: make(map[string]scannedArchiveEntry)}
	implicitDirs := make(map[string]bool)
	var expanded int64

	for count := 0; ; count++ {
		if count >= maxArchiveEntries {
			return nil, fmt.Errorf("archive exceeds %d entries", maxArchiveEntries)
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read archive: %w", err)
		}
		name, err := cleanArchivePath(hdr.Name, hdr.Typeflag)
		if err != nil {
			return nil, err
		}
		if name == "." {
			if hdr.Typeflag != tar.TypeDir {
				return nil, fmt.Errorf("archive root entry %q is not a directory", hdr.Name)
			}
			continue
		}
		if _, exists := scan.byName[name]; exists {
			return nil, fmt.Errorf("duplicate archive path %q", name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir, tar.TypeSymlink:
			if hdr.Size != 0 {
				return nil, fmt.Errorf("archive entry %q has an invalid size", name)
			}
		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 || hdr.Size > maxArchiveFileSize {
				return nil, fmt.Errorf("archive file %q has invalid size %d", name, hdr.Size)
			}
			expanded += hdr.Size
			if expanded < 0 || expanded > maxArchiveExpandedSize {
				return nil, fmt.Errorf("archive expands beyond %d bytes", maxArchiveExpandedSize)
			}
		case tar.TypeLink:
			if hdr.Size != 0 {
				return nil, fmt.Errorf("hardlink %q has an invalid size", name)
			}
		default:
			return nil, fmt.Errorf("unsupported archive entry type %d at %q", hdr.Typeflag, name)
		}

		if implicitDirs[name] && hdr.Typeflag != tar.TypeDir {
			return nil, fmt.Errorf("archive path %q is both a directory and a non-directory", name)
		}
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if previous, exists := scan.byName[parent]; exists && previous.typeflag != tar.TypeDir {
				return nil, fmt.Errorf("archive path %q traverses non-directory %q", name, parent)
			}
			implicitDirs[parent] = true
		}

		entry := scannedArchiveEntry{name: name, typeflag: hdr.Typeflag, linkname: hdr.Linkname, size: hdr.Size, mode: tarFileMode(hdr)}
		if hdr.Typeflag == tar.TypeSymlink {
			if entry.linkname == "" || strings.ContainsRune(entry.linkname, '\x00') {
				return nil, fmt.Errorf("symlink %q has an invalid target", name)
			}
		}
		if hdr.Typeflag == tar.TypeLink {
			entry.linkname, err = cleanArchivePath(hdr.Linkname, tar.TypeReg)
			if err != nil || entry.linkname == "." {
				return nil, fmt.Errorf("hardlink %q has unsafe target %q", name, hdr.Linkname)
			}
		}
		if name == "metadata.toml" {
			if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
				return nil, fmt.Errorf("archive metadata.toml is not a regular file")
			}
			if hdr.Size > maxArchiveMetadataSize {
				return nil, fmt.Errorf("archive metadata exceeds %d bytes", maxArchiveMetadataSize)
			}
			data, err := io.ReadAll(io.LimitReader(tr, maxArchiveMetadataSize+1))
			if err != nil {
				return nil, fmt.Errorf("read archive metadata: %w", err)
			}
			if len(data) > maxArchiveMetadataSize || int64(len(data)) != hdr.Size {
				return nil, fmt.Errorf("archive metadata size does not match its header")
			}
			meta, err := ParseMetadata(data)
			if err != nil {
				return nil, err
			}
			if scan.metadata != nil {
				return nil, fmt.Errorf("duplicate archive metadata.toml")
			}
			scan.metadata = meta
			scan.metadataData = append([]byte(nil), data...)
		} else if hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA {
			if _, err := io.Copy(io.Discard, tr); err != nil {
				return nil, fmt.Errorf("read archive file %q: %w", name, err)
			}
		}
		scan.entries = append(scan.entries, entry)
		scan.byName[name] = entry
	}

	if scan.metadata == nil {
		return nil, fmt.Errorf("archive has no metadata.toml")
	}
	if _, exists := scan.byName["payload"]; !exists {
		return nil, fmt.Errorf("archive has no payload directory")
	} else if scan.byName["payload"].typeflag != tar.TypeDir {
		return nil, fmt.Errorf("archive payload is not a directory")
	}
	for _, entry := range scan.entries {
		if entry.typeflag != tar.TypeLink {
			continue
		}
		target, exists := scan.byName[entry.linkname]
		if !exists || (target.typeflag != tar.TypeReg && target.typeflag != tar.TypeRegA) {
			return nil, fmt.Errorf("hardlink %q does not reference a regular archive file", entry.name)
		}
	}
	return scan, nil
}

func scanArchiveFile(file *os.File) (*scannedArchive, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	reader, closeReader, err := newArchiveReader(file)
	if err != nil {
		return nil, err
	}
	defer closeReader()
	limited := &archiveStreamLimit{reader: reader, remaining: maxArchiveStreamSize}
	scan, err := scanArchive(limited)
	if err != nil {
		return nil, err
	}
	if limited.remaining <= 0 {
		return nil, fmt.Errorf("archive stream exceeds %d bytes including tar overhead", maxArchiveStreamSize)
	}
	_, err = file.Seek(0, io.SeekStart)
	return scan, err
}

// scanArchiveFileWithHash binds inspection to a digest of the same open file.
// The digest is required even when the caller has no expected SHA-256 so the
// extraction pass can prove that the archive did not change.
func scanArchiveFileWithHash(file *os.File, expectedSHA string) (*scannedArchive, string, error) {
	digest, err := hashOpenFile(file)
	if err != nil {
		return nil, "", err
	}
	if expectedSHA != "" && digest != strings.ToLower(expectedSHA) {
		return nil, "", fmt.Errorf("archive SHA-256 mismatch")
	}
	scan, err := scanArchiveFile(file)
	if err != nil {
		return nil, "", err
	}
	return scan, digest, nil
}

// extractScannedArchiveVerified extracts the scanned entries and then rehashes
// the complete open archive. Header comparisons alone cannot detect same-size
// payload substitutions between the scan and extraction passes.
func extractScannedArchiveVerified(file *os.File, destination *os.Root, scan *scannedArchive, digest string) error {
	extractErr := extractScannedArchive(file, destination, scan)
	finalDigest, hashErr := hashOpenFile(file)
	if err := errorsJoin(extractErr, hashErr); err != nil {
		return err
	}
	if finalDigest != digest {
		return fmt.Errorf("archive changed during extraction")
	}
	return nil
}

func extractScannedArchive(file *os.File, destination *os.Root, scan *scannedArchive) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	reader, closeReader, err := newArchiveReader(file)
	if err != nil {
		return err
	}
	defer closeReader()
	limited := &archiveStreamLimit{reader: reader, remaining: maxArchiveStreamSize}
	tr := tar.NewReader(limited)

	type directoryMode struct {
		name string
		mode os.FileMode
	}
	var directories []directoryMode
	var hardlinks []scannedArchiveEntry
	entryIndex := 0
	var expanded int64
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read archive: %w", err)
		}
		name, err := cleanArchivePath(hdr.Name, hdr.Typeflag)
		if err != nil {
			return err
		}
		if name == "." {
			continue
		}
		if entryIndex >= len(scan.entries) {
			return fmt.Errorf("archive changed while being extracted")
		}
		expected := scan.entries[entryIndex]
		entryIndex++
		actualLinkname := hdr.Linkname
		if hdr.Typeflag == tar.TypeLink {
			actualLinkname, err = cleanArchivePath(hdr.Linkname, tar.TypeReg)
			if err != nil {
				return fmt.Errorf("hardlink %q has unsafe target %q", name, hdr.Linkname)
			}
		}
		if expected.name != name || expected.typeflag != hdr.Typeflag || expected.linkname != actualLinkname || expected.size != hdr.Size || expected.mode != tarFileMode(hdr) {
			return fmt.Errorf("archive entry %q changed while being extracted", name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := destination.MkdirAll(name, 0700); err != nil {
				return fmt.Errorf("create directory %q: %w", name, err)
			}
			directories = append(directories, directoryMode{name: name, mode: tarFileMode(hdr)})
		case tar.TypeReg, tar.TypeRegA:
			expanded += hdr.Size
			if expanded > maxArchiveExpandedSize {
				return fmt.Errorf("archive expands beyond %d bytes", maxArchiveExpandedSize)
			}
			if err := destination.MkdirAll(path.Dir(name), 0700); err != nil {
				return fmt.Errorf("create parent for %q: %w", name, err)
			}
			out, err := destination.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return fmt.Errorf("create file %q: %w", name, err)
			}
			_, copyErr := io.CopyN(out, tr, hdr.Size)
			if copyErr == nil {
				copyErr = out.Chmod(tarFileMode(hdr))
			}
			closeErr := out.Close()
			if copyErr != nil || closeErr != nil {
				_ = destination.Remove(name)
				return fmt.Errorf("extract file %q: %w", name, errorsJoin(copyErr, closeErr))
			}
			if name == "metadata.toml" {
				data, err := destination.ReadFile(name)
				if err != nil {
					return err
				}
				if !bytes.Equal(data, scan.metadataData) {
					return fmt.Errorf("archive metadata changed while being extracted")
				}
			}
		case tar.TypeSymlink:
			if err := destination.MkdirAll(path.Dir(name), 0700); err != nil {
				return err
			}
			if err := destination.Symlink(hdr.Linkname, name); err != nil {
				return fmt.Errorf("create symlink %q: %w", name, err)
			}
		case tar.TypeLink:
			hardlinks = append(hardlinks, expected)
		default:
			return fmt.Errorf("unsupported archive entry type %d at %q", hdr.Typeflag, name)
		}
	}
	if entryIndex != len(scan.entries) {
		return fmt.Errorf("archive ended while being extracted")
	}
	for _, link := range hardlinks {
		if err := destination.MkdirAll(path.Dir(link.name), 0700); err != nil {
			return err
		}
		if err := destination.Link(link.linkname, link.name); err != nil {
			return fmt.Errorf("create hardlink %q: %w", link.name, err)
		}
	}
	sort.Slice(directories, func(left, right int) bool { return len(directories[left].name) > len(directories[right].name) })
	for _, directory := range directories {
		handle, err := destination.Open(directory.name)
		if err != nil {
			return err
		}
		chmodErr := handle.Chmod(directory.mode)
		closeErr := handle.Close()
		if chmodErr != nil || closeErr != nil {
			return fmt.Errorf("chmod directory %q: %w", directory.name, errorsJoin(chmodErr, closeErr))
		}
	}
	if limited.remaining <= 0 {
		return fmt.Errorf("archive stream exceeds %d bytes including tar overhead", maxArchiveStreamSize)
	}
	return nil
}

func errorsJoin(errs ...error) error {
	return errors.Join(errs...)
}

func ExtractMCX(archivePath string, destDir string) (*Metadata, error) {
	file, err := os.Open(archivePath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	scan, digest, err := scanArchiveFileWithHash(file, "")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(destDir, 0700); err != nil {
		return nil, err
	}
	destination, err := os.OpenRoot(destDir)
	if err != nil {
		return nil, err
	}
	defer destination.Close()
	if err := extractScannedArchiveVerified(file, destination, scan, digest); err != nil {
		return nil, err
	}
	return scan.metadata, nil
}

func InspectMCX(archivePath string) (*Metadata, error) {
	file, err := os.Open(archivePath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	scan, err := scanArchiveFile(file)
	if err != nil {
		return nil, err
	}
	return scan.metadata, nil
}

type directoryEntryState struct {
	mode     os.FileMode
	hash     string
	link     string
	hardlink string
	device   uint64
	inode    uint64
	nlink    uint32
}

func snapshotDirectory(rootPath string) (map[string]directoryEntryState, error) {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return snapshotDirectoryRoot(root)
}

func snapshotDirectoryRoot(root *os.Root) (map[string]directoryEntryState, error) {
	entries := make(map[string]directoryEntryState)
	err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if name == "." {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		state := directoryEntryState{mode: info.Mode()}
		if stats, ok := info.Sys().(*syscall.Stat_t); ok {
			state.device = uint64(stats.Dev)
			state.inode = stats.Ino
			state.nlink = uint32(stats.Nlink)
		}
		switch {
		case info.Mode().IsRegular():
			file, err := root.Open(name)
			if err != nil {
				return err
			}
			state.hash, err = hashOpenFile(file)
			closeErr := file.Close()
			if err != nil || closeErr != nil {
				return errorsJoin(err, closeErr)
			}
		case info.Mode()&os.ModeSymlink != 0:
			state.link, err = root.Readlink(name)
			if err != nil {
				return err
			}
		case !info.IsDir():
			return fmt.Errorf("unsupported cached file type at %q", name)
		}
		entries[path.Clean(name)] = state
		return nil
	})
	if err != nil {
		return nil, err
	}
	firstHardlink := make(map[[2]uint64]string)
	for _, name := range sortedEntryNames(entries) {
		state := entries[name]
		if !state.mode.IsRegular() || state.nlink < 2 {
			continue
		}
		key := [2]uint64{state.device, state.inode}
		if first, ok := firstHardlink[key]; ok {
			state.hardlink = first
			entries[name] = state
		} else {
			firstHardlink[key] = name
		}
	}
	return entries, nil
}

func sortedEntryNames(entries map[string]directoryEntryState) []string {
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// compareDirectories proves that a cached extraction exactly matches a fresh
// extraction of the verified archive, including hardlink groups and extras.
func compareDirectories(expectedRoot, actualRoot string) error {
	expectedHandle, err := os.OpenRoot(expectedRoot)
	if err != nil {
		return err
	}
	defer expectedHandle.Close()
	actualHandle, err := os.OpenRoot(actualRoot)
	if err != nil {
		return err
	}
	defer actualHandle.Close()
	return compareDirectoryRoots(expectedHandle, actualHandle)
}

func compareDirectoryRoots(expectedRoot, actualRoot *os.Root) error {
	expected, err := snapshotDirectoryRoot(expectedRoot)
	if err != nil {
		return err
	}
	actual, err := snapshotDirectoryRoot(actualRoot)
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
	for _, name := range sortedEntryNames(directoryEntryStateMap(names)) {
		want, wantOK := expected[name]
		got, gotOK := actual[name]
		if !wantOK {
			return fmt.Errorf("unexpected cached path %q", name)
		}
		if !gotOK {
			return fmt.Errorf("cached path %q is missing", name)
		}
		if want.mode.Type() != got.mode.Type() || want.mode&modeMask != got.mode&modeMask {
			return fmt.Errorf("cached path %q has the wrong type or mode", name)
		}
		if want.hash != got.hash {
			return fmt.Errorf("cached file %q has different contents", name)
		}
		if want.mode.IsRegular() && want.nlink != got.nlink {
			return fmt.Errorf("cached file %q has link count %d, want %d", name, got.nlink, want.nlink)
		}
		if want.link != got.link {
			return fmt.Errorf("cached symlink %q has a different target", name)
		}
		if (want.hardlink == "") != (got.hardlink == "") || (want.hardlink != "" && want.hardlink != got.hardlink) {
			return fmt.Errorf("cached file %q has different hardlink relationships", name)
		}
	}
	return nil
}

func directoryEntryStateMap(names map[string]bool) map[string]directoryEntryState {
	out := make(map[string]directoryEntryState, len(names))
	for name := range names {
		out[name] = directoryEntryState{}
	}
	return out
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
	names := sortedEntryNames(expected)
	sort.Slice(names, func(left, right int) bool { return len(names[left]) > len(names[right]) })
	parent, err := os.OpenRoot(filepath.Dir(actualRoot))
	if err != nil {
		return err
	}
	defer parent.Close()
	actual, err := parent.OpenRoot(filepath.Base(actualRoot))
	if err != nil {
		return err
	}
	defer actual.Close()
	for _, name := range names {
		if err := actual.Remove(name); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return parent.Remove(filepath.Base(actualRoot))
}
