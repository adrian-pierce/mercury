package main

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

var volatilePaths = map[string]bool{
	"usr/share/info/dir":     true,
	"usr/share/info/dir.old": true,
	"etc/ld.so.cache":        true,
	"var/log/lastlog":        true,
	"etc/.pwd.lock":          true,
	"etc/gshadow-":           true,
	"etc/group-":             true,
	"etc/shadow-":            true,
	"etc/passwd-":            true,
}

type archiveMetadata struct {
	data []byte
	info os.FileInfo
}

type archiveEntry struct {
	path string
	info os.FileInfo
}

type archiveFileID struct {
	device uint64
	inode  uint64
}

// BuildArchive retains the original entry point with no-clobber behavior for
// callers outside the CLI. The CLI uses buildArchive directly so it can return the hash of the
// open temporary output and honor --force.
func BuildArchive(pkgdir, outPath string) (returnErr error) {
	absolutePkgdir, err := filepath.Abs(pkgdir)
	if err != nil {
		return fmt.Errorf("resolving PKGDIR %q: %w", pkgdir, err)
	}
	root, err := os.OpenRoot(absolutePkgdir)
	if err != nil {
		return fmt.Errorf("opening PKGDIR %q: %w", absolutePkgdir, err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("closing PKGDIR: %w", err))
		}
	}()

	metadata, err := readArchiveMetadata(root)
	if err != nil {
		return err
	}
	if _, err := ParseMetadata(metadata.data); err != nil {
		return err
	}
	_, err = buildArchive(context.Background(), root, outPath, metadata, false, os.Stderr)
	return err
}

func readArchiveMetadata(root *os.Root) (*archiveMetadata, error) {
	info, err := root.Lstat("metadata.toml")
	if err != nil {
		return nil, fmt.Errorf("reading metadata.toml: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("metadata.toml is not a regular file")
	}
	file, openedInfo, err := openRootRegular(root, "metadata.toml", info)
	if err != nil {
		return nil, fmt.Errorf("reading metadata.toml: %w", err)
	}
	data, readErr := readMetadataBytes(file)
	closeErr := file.Close()
	if readErr != nil || closeErr != nil {
		return nil, fmt.Errorf("reading metadata.toml: %w", errors.Join(readErr, closeErr))
	}
	return &archiveMetadata{data: data, info: openedInfo}, nil
}

// openRootRegular confines parent traversal to root and verifies that the
// opened descriptor still refers to the directory entry that was inspected.
func openRootRegular(root *os.Root, path string, expected os.FileInfo) (*os.File, os.FileInfo, error) {
	file, err := root.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, nil, errors.Join(err, file.Close())
	}
	if !info.Mode().IsRegular() {
		return nil, nil, errors.Join(fmt.Errorf("not a regular file"), file.Close())
	}
	if expected != nil && !os.SameFile(expected, info) {
		return nil, nil, errors.Join(fmt.Errorf("file changed while being opened"), file.Close())
	}
	return file, info, nil
}

func buildArchive(ctx context.Context, root *os.Root, outPath string, metadata *archiveMetadata, force bool, stderr io.Writer) (returnHash string, returnErr error) {
	absoluteOut, err := filepath.Abs(outPath)
	if err != nil {
		return "", fmt.Errorf("resolving output %q: %w", outPath, err)
	}
	outputDir := filepath.Dir(absoluteOut)
	outputName := filepath.Base(absoluteOut)
	if outputName == "." || outputName == ".." || outputName == string(filepath.Separator) || strings.ContainsRune(outputName, filepath.Separator) {
		return "", fmt.Errorf("invalid output path %q", outPath)
	}
	if err := rejectOutputInPackage(root.Name(), absoluteOut); err != nil {
		return "", err
	}

	entries, err := collectArchiveEntries(root, stderr)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return "", fmt.Errorf("creating output directory %q: %w", outputDir, err)
	}
	if err := rejectOutputInPackage(root.Name(), absoluteOut); err != nil {
		return "", err
	}

	resolvedPkgdir, err := filepath.EvalSymlinks(root.Name())
	if err != nil {
		return "", fmt.Errorf("resolving PKGDIR %q: %w", root.Name(), err)
	}
	resolvedOutputDir, err := filepath.EvalSymlinks(outputDir)
	if err != nil {
		return "", fmt.Errorf("resolving output directory %q: %w", outputDir, err)
	}
	if pathWithin(resolvedPkgdir, filepath.Join(resolvedOutputDir, outputName)) {
		return "", fmt.Errorf("output %q must not be equal to or beneath PKGDIR %q", outPath, root.Name())
	}

	parentFD, err := unix.Open(resolvedOutputDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", fmt.Errorf("opening output directory %q: %w", outputDir, err)
	}
	parent := os.NewFile(uintptr(parentFD), resolvedOutputDir)
	defer func() {
		if err := parent.Close(); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("closing output directory: %w", err))
			if returnHash != "" {
				returnHash = ""
			}
		}
	}()
	openedParentInfo, err := parent.Stat()
	if err != nil {
		return "", err
	}
	resolvedParentInfo, err := os.Stat(resolvedOutputDir)
	if err != nil {
		return "", err
	}
	if !os.SameFile(openedParentInfo, resolvedParentInfo) {
		return "", fmt.Errorf("output directory changed while being opened")
	}

	tmp, temporaryName, err := createOutputTemp(parent)
	if err != nil {
		return "", fmt.Errorf("creating temporary output in %q: %w", outputDir, err)
	}
	tmpClosed := false
	published := false
	defer func() {
		if !tmpClosed {
			if err := tmp.Close(); err != nil {
				returnErr = errors.Join(returnErr, fmt.Errorf("closing temporary output: %w", err))
				returnHash = ""
			}
		}
		if !published {
			if err := unix.Unlinkat(int(parent.Fd()), temporaryName, 0); err != nil && !errors.Is(err, unix.ENOENT) {
				returnErr = errors.Join(returnErr, fmt.Errorf("removing temporary output %q: %w", temporaryName, err))
				returnHash = ""
			}
		}
	}()

	hash := sha256.New()
	xzContext, cancel := context.WithCancel(ctx)
	defer cancel()
	xz := exec.CommandContext(xzContext, "xz", "-9e", "-T0", "-c")
	xz.Stdout = io.MultiWriter(tmp, hash)
	xz.Stderr = stderr
	xzIn, err := xz.StdinPipe()
	if err != nil {
		return "", fmt.Errorf("creating xz stdin pipe: %w", err)
	}
	if err := xz.Start(); err != nil {
		return "", errors.Join(fmt.Errorf("starting xz: %w", err), xzIn.Close())
	}

	tw := tar.NewWriter(xzIn)
	writeErr := writeArchiveEntries(ctx, tw, root, metadata, entries)
	if writeErr != nil {
		// Stop xz before closing the tar writer so a local error can never
		// leave us waiting forever for a compressor that is still running.
		cancel()
	}
	closeErr := tw.Close()
	pipeErr := xzIn.Close()
	waitErr := xz.Wait()
	if err := errors.Join(
		wrapArchiveError(writeErr, "writing tar archive"),
		wrapArchiveError(closeErr, "closing tar writer"),
		wrapArchiveError(pipeErr, "closing xz stdin"),
		wrapArchiveError(waitErr, "waiting for xz"),
	); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := tmp.Chmod(0644); err != nil {
		return "", fmt.Errorf("setting output permissions: %w", err)
	}
	if err := tmp.Close(); err != nil {
		tmpClosed = true
		return "", fmt.Errorf("closing temporary output %q: %w", temporaryName, err)
	}
	tmpClosed = true

	var renameFlags uint
	if !force {
		renameFlags = unix.RENAME_NOREPLACE
	}
	if err := unix.Renameat2(int(parent.Fd()), temporaryName, int(parent.Fd()), outputName, renameFlags); err != nil {
		if !force && errors.Is(err, unix.EEXIST) {
			return "", fmt.Errorf("output %q already exists (use --force to replace it): %w", outPath, err)
		}
		return "", fmt.Errorf("publishing output %q: %w", outPath, err)
	}
	published = true
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func wrapArchiveError(err error, message string) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", message, err)
}

func createOutputTemp(parent *os.File) (*os.File, string, error) {
	for range 100 {
		var random [12]byte
		if _, err := rand.Read(random[:]); err != nil {
			return nil, "", err
		}
		name := ".mcx-build-" + hex.EncodeToString(random[:])
		fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		return os.NewFile(uintptr(fd), name), name, nil
	}
	return nil, "", fmt.Errorf("could not allocate a unique temporary output")
}

func rejectOutputInPackage(pkgdir, outPath string) error {
	absolutePkgdir, err := filepath.Abs(pkgdir)
	if err != nil {
		return err
	}
	absoluteOut, err := filepath.Abs(outPath)
	if err != nil {
		return err
	}
	if pathWithin(absolutePkgdir, absoluteOut) {
		return fmt.Errorf("output %q must not be equal to or beneath PKGDIR %q", outPath, pkgdir)
	}
	return nil
}

func pathWithin(parent, path string) bool {
	relative, err := filepath.Rel(parent, path)
	if err != nil {
		return false
	}
	return relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative))
}

func collectArchiveEntries(root *os.Root, stderr io.Writer) ([]archiveEntry, error) {
	var entries []archiveEntry
	err := fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == "." {
			return nil
		}
		if path == "metadata.toml" {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if strings.Contains(path, "\\") || strings.ContainsRune(path, '\x00') || strings.HasPrefix(path, "/") {
			return fmt.Errorf("payload path %q is not accepted by the package manager", path)
		}
		if volatile, ok := matchVolatilePath(path); ok {
			if _, err := fmt.Fprintf(stderr, "mcx-build: info: skipping volatile path %q\n", volatile); err != nil {
				return fmt.Errorf("writing diagnostic: %w", err)
			}
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		info, err := root.Lstat(path)
		if err != nil {
			return err
		}
		mode := info.Mode()
		switch {
		case mode.IsDir(), mode.IsRegular(), mode&os.ModeSymlink != 0:
			entries = append(entries, archiveEntry{path: path, info: info})
			return nil
		default:
			return fmt.Errorf("unsupported special file %q (mode %s)", path, mode)
		}
	})
	if err != nil {
		return nil, fmt.Errorf("walking package directory %q: %w", root.Name(), err)
	}
	return entries, nil
}

func matchVolatilePath(path string) (string, bool) {
	for volatile := range volatilePaths {
		if path == volatile || strings.HasPrefix(path, volatile+"/") {
			return volatile, true
		}
	}
	return "", false
}

func writeArchiveEntries(ctx context.Context, tw *tar.Writer, root *os.Root, metadata *archiveMetadata, entries []archiveEntry) error {
	metadataHeader, err := tar.FileInfoHeader(metadata.info, "")
	if err != nil {
		return fmt.Errorf("creating metadata header: %w", err)
	}
	metadataHeader.Name = "metadata.toml"
	metadataHeader.Size = int64(len(metadata.data))
	clearHeaderOwnership(metadataHeader)
	if err := tw.WriteHeader(metadataHeader); err != nil {
		return fmt.Errorf("writing metadata header: %w", err)
	}
	if _, err := tw.Write(metadata.data); err != nil {
		return fmt.Errorf("writing metadata bytes: %w", err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "payload/", Typeflag: tar.TypeDir, Mode: 0755}); err != nil {
		return fmt.Errorf("writing payload root: %w", err)
	}

	hardlinks := make(map[archiveFileID]string)
	if identity, ok := identifyFile(metadata.info); ok {
		hardlinks[identity] = "metadata.toml"
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		currentInfo, err := root.Lstat(entry.path)
		if err != nil {
			return fmt.Errorf("reading file info for %q: %w", entry.path, err)
		}
		if !os.SameFile(entry.info, currentInfo) || entry.info.Mode().Type() != currentInfo.Mode().Type() {
			return fmt.Errorf("file %q changed while building the archive", entry.path)
		}
		archiveName := "payload/" + filepath.ToSlash(entry.path)
		if err := writePayloadEntry(ctx, tw, root, entry.path, archiveName, currentInfo, hardlinks); err != nil {
			return err
		}
	}
	return nil
}

func writePayloadEntry(ctx context.Context, tw *tar.Writer, root *os.Root, path, archiveName string, info os.FileInfo, hardlinks map[archiveFileID]string) error {
	mode := info.Mode()
	if mode.IsDir() || mode&os.ModeSymlink != 0 {
		link := ""
		if mode&os.ModeSymlink != 0 {
			var err error
			link, err = root.Readlink(path)
			if err != nil {
				return fmt.Errorf("reading symbolic link %q: %w", path, err)
			}
		}
		header, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return fmt.Errorf("creating archive header for %q: %w", path, err)
		}
		header.Name = archiveName
		clearHeaderOwnership(header)
		if err := tw.WriteHeader(header); err != nil {
			return fmt.Errorf("writing archive header %q: %w", archiveName, err)
		}
		return nil
	}
	if !mode.IsRegular() {
		return fmt.Errorf("unsupported special file %q (mode %s)", path, mode)
	}

	file, openedInfo, err := openRootRegular(root, path, info)
	if err != nil {
		return fmt.Errorf("opening %q: %w", path, err)
	}
	identity, ok := identifyFile(openedInfo)
	if !ok {
		return errors.Join(fmt.Errorf("cannot determine file identity for %q", path), file.Close())
	}
	if target, ok := hardlinks[identity]; ok {
		header, headerErr := tar.FileInfoHeader(openedInfo, "")
		closeErr := file.Close()
		if headerErr != nil || closeErr != nil {
			return errors.Join(headerErr, closeErr)
		}
		header.Name = archiveName
		header.Typeflag = tar.TypeLink
		header.Linkname = target
		header.Size = 0
		clearHeaderOwnership(header)
		if err := tw.WriteHeader(header); err != nil {
			return fmt.Errorf("writing hardlink header %q: %w", archiveName, err)
		}
		return nil
	}

	header, err := tar.FileInfoHeader(openedInfo, "")
	if err != nil {
		return errors.Join(fmt.Errorf("creating archive header for %q: %w", path, err), file.Close())
	}
	header.Name = archiveName
	clearHeaderOwnership(header)
	if err := tw.WriteHeader(header); err != nil {
		return errors.Join(fmt.Errorf("writing archive header %q: %w", archiveName, err), file.Close())
	}
	_, copyErr := io.Copy(tw, file)
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil {
		return fmt.Errorf("copying %q to archive: %w", path, errors.Join(copyErr, closeErr))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	hardlinks[identity] = archiveName
	return nil
}

func identifyFile(info os.FileInfo) (archiveFileID, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return archiveFileID{}, false
	}
	return archiveFileID{device: uint64(stat.Dev), inode: stat.Ino}, true
}

func clearHeaderOwnership(header *tar.Header) {
	header.Uid = 0
	header.Gid = 0
	header.Uname = ""
	header.Gname = ""
}

// writeTarEntry retains the original package-local helper. Archive building
// uses writePayloadEntry directly so hardlink state is shared across entries.
func writeTarEntry(tw *tar.Writer, path, archiveName string, info os.FileInfo) (returnErr error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() {
		if err := root.Close(); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("closing containing directory: %w", err))
		}
	}()
	name := filepath.Base(path)
	currentInfo, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !os.SameFile(info, currentInfo) || info.Mode().Type() != currentInfo.Mode().Type() {
		return fmt.Errorf("file %q changed while being opened", path)
	}
	return writePayloadEntry(context.Background(), tw, root, name, archiveName, currentInfo, make(map[archiveFileID]string))
}

// writeArchive is kept as a small compatibility wrapper for package-local
// callers. New code supplies metadata read through the same open root.
func writeArchive(tw *tar.Writer, pkgdir string) (returnErr error) {
	root, err := os.OpenRoot(pkgdir)
	if err != nil {
		return err
	}
	defer func() {
		if err := root.Close(); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("closing PKGDIR: %w", err))
		}
	}()
	metadata, err := readArchiveMetadata(root)
	if err != nil {
		return err
	}
	entries, err := collectArchiveEntries(root, os.Stderr)
	if err != nil {
		return err
	}
	return writeArchiveEntries(context.Background(), tw, root, metadata, entries)
}
