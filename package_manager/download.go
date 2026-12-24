package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultDownloadConnections = 6
	maxDownloadConnections     = 16
	maxArchiveDownloadSize     = int64(8 << 30)
	defaultDownloadTimeout     = 30 * time.Minute
)

func (repo *Repository) downloadConnections() int {
	connections := repo.Connections
	if connections == 0 {
		connections = defaultDownloadConnections
	}
	if connections < 1 {
		return 1
	}
	if connections > maxDownloadConnections {
		return maxDownloadConnections
	}
	return connections
}

func (repo *Repository) httpClient() *http.Client {
	if repo.Client != nil {
		return repo.Client
	}
	return &http.Client{Timeout: defaultDownloadTimeout}
}

// copyResponseBody enforces both the declared and actual byte limits. When
// expected is nonnegative, the response body must contain exactly that many
// bytes; a known Content-Length must agree with it.
func copyResponseBody(response *http.Response, destination io.Writer, expected int64) (int64, error) {
	if response.ContentLength < -1 {
		return 0, fmt.Errorf("invalid Content-Length %d", response.ContentLength)
	}
	if response.ContentLength > maxArchiveDownloadSize {
		return 0, fmt.Errorf("Content-Length %d exceeds archive limit %d", response.ContentLength, maxArchiveDownloadSize)
	}
	if expected < 0 {
		expected = response.ContentLength
	}
	if expected > maxArchiveDownloadSize {
		return 0, fmt.Errorf("response size %d exceeds archive limit %d", expected, maxArchiveDownloadSize)
	}
	if expected >= 0 && response.ContentLength >= 0 && response.ContentLength != expected {
		return 0, fmt.Errorf("Content-Length %d does not match expected size %d", response.ContentLength, expected)
	}

	limit := maxArchiveDownloadSize + 1
	if expected >= 0 && expected < maxArchiveDownloadSize {
		limit = expected + 1
	}
	written, err := io.Copy(destination, io.LimitReader(response.Body, limit))
	if err != nil {
		return written, err
	}
	if written > maxArchiveDownloadSize {
		return written, fmt.Errorf("response exceeds archive limit %d", maxArchiveDownloadSize)
	}
	if expected >= 0 && written != expected {
		return written, fmt.Errorf("received %d bytes, want %d", written, expected)
	}
	if response.ContentLength >= 0 && written != response.ContentLength {
		return written, fmt.Errorf("received %d bytes, Content-Length declares %d", written, response.ContentLength)
	}
	return written, nil
}

// downloadToFile uses parallel HTTP ranges when the server supports them. A
// server that answers the range probe with 200 OK is already sending the whole
// file, so that response is consumed directly instead of downloaded again.
func (repo *Repository) downloadToFile(requestURL string, destination *os.File) error {
	connections := repo.downloadConnections()
	if connections == 1 {
		response, err := repo.get(requestURL)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		_, err = copyResponseBody(response, destination, response.ContentLength)
		return err
	}

	response, err := repo.getRange(context.Background(), requestURL, downloadRange{start: 0, end: 0})
	if err != nil {
		return err
	}
	if response.StatusCode == http.StatusOK {
		defer response.Body.Close()
		_, err := copyResponseBody(response, destination, response.ContentLength)
		return err
	}
	if response.StatusCode != http.StatusPartialContent {
		response.Body.Close()
		return fmt.Errorf("range probe returned unexpected HTTP status %s", response.Status)
	}

	probe, parseErr := parseContentRange(response.Header.Get("Content-Range"))
	if parseErr != nil {
		response.Body.Close()
		return fmt.Errorf("invalid range probe response: %w", parseErr)
	}
	if probe.start != 0 || probe.end != 0 {
		response.Body.Close()
		return fmt.Errorf("invalid range probe response: got bytes %d-%d, want bytes 0-0", probe.start, probe.end)
	}
	_, copyErr := copyResponseBody(response, io.Discard, 1)
	closeErr := response.Body.Close()
	if copyErr != nil {
		return fmt.Errorf("invalid range probe body: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close range probe body: %w", closeErr)
	}
	return repo.downloadRanges(context.Background(), requestURL, destination, probe.total, connections)
}

type cachedDownload struct {
	info os.FileInfo
	hash string
}

func hashRootRegularFile(root *os.Root, name string) (string, os.FileInfo, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return "", nil, fmt.Errorf("cache destination %q is not a regular non-symlink file", name)
	}
	file, err := root.Open(name)
	if err != nil {
		return "", nil, err
	}
	openedInfo, err := file.Stat()
	if err != nil {
		file.Close()
		return "", nil, err
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
		file.Close()
		return "", nil, fmt.Errorf("cache destination %q changed while opening", name)
	}
	digest, hashErr := hashOpenFile(file)
	closeErr := file.Close()
	if hashErr != nil {
		return "", nil, hashErr
	}
	if closeErr != nil {
		return "", nil, closeErr
	}
	return digest, openedInfo, nil
}

// linkNoReplace publishes tempName only if destinationName does not exist.
func linkNoReplace(root *os.Root, tempName, destinationName string) (bool, error) {
	err := root.Link(tempName, destinationName)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrExist) || errors.Is(err, syscall.EEXIST) {
		return false, nil
	}
	return false, err
}

// publishVerifiedDownload never renames over a destination. An originally
// mismatched cache file is removed only after its replacement has been fully
// downloaded, hashed, synced, and closed, and only if it is still the same file.
func publishVerifiedDownload(root *os.Root, tempName, destinationName, expectedHash string, previous *cachedDownload) error {
	for attempt := 0; attempt < 2; attempt++ {
		linked, err := linkNoReplace(root, tempName, destinationName)
		if err != nil {
			return err
		}
		if linked {
			if err := root.Remove(tempName); err != nil {
				return err
			}
			return syncRootDir(root, ".")
		}

		actualHash, currentInfo, err := hashRootRegularFile(root, destinationName)
		if os.IsNotExist(err) && attempt == 0 {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect concurrently created cache destination: %w", err)
		}
		if actualHash == expectedHash {
			return nil
		}

		canReplaceOriginal := attempt == 0 && previous != nil && previous.info != nil && previous.hash != expectedHash && previous.hash == actualHash && os.SameFile(previous.info, currentInfo)
		if !canReplaceOriginal {
			return fmt.Errorf("cache destination %q was created or changed concurrently; refusing to overwrite it", destinationName)
		}
		if err := root.Remove(destinationName); err != nil {
			return fmt.Errorf("remove verified stale cache destination: %w", err)
		}
	}
	return fmt.Errorf("cache destination %q changed concurrently during publication", destinationName)
}

// inspectDownloaded reopens the confined cache object and verifies its hash
// before parsing metadata. Callers must not inspect a downloaded archive through
// an unchecked host path, which could have been replaced after publication.
func (repo *Repository) inspectDownloaded(pkg RepositoryPackage) (*Metadata, error) {
	var metadata *Metadata
	err := repo.withCacheRoot(func(root *os.Root) error {
		name := pkg.AssetName()
		file, err := root.Open(name)
		if err != nil {
			return err
		}
		info, statErr := file.Stat()
		if statErr != nil {
			file.Close()
			return statErr
		}
		if !info.Mode().IsRegular() {
			file.Close()
			return fmt.Errorf("cached archive %q is not a regular file", name)
		}
		actual, hashErr := hashOpenFile(file)
		if hashErr == nil && actual != strings.ToLower(pkg.SHA256) {
			hashErr = fmt.Errorf("cached archive %q: SHA-256 mismatch", name)
		}
		var scan *scannedArchive
		if hashErr == nil {
			scan, hashErr = scanArchiveFile(file)
		}
		closeErr := file.Close()
		if hashErr != nil || closeErr != nil {
			return errorsJoin(hashErr, closeErr)
		}
		metadata = scan.metadata
		return nil
	})
	if err != nil {
		return nil, err
	}
	return metadata, nil
}

func (repo *Repository) Download(pkg RepositoryPackage) (string, error) {
	if err := validateRepositoryPackage(pkg); err != nil {
		return "", err
	}
	pkg.SHA256 = strings.ToLower(pkg.SHA256)
	destination := filepath.Join(repo.CacheDir, pkg.AssetName())
	var result string
	err := repo.withCacheRoot(func(root *os.Root) error {
		var err error
		result, err = repo.downloadInRoot(root, pkg, destination)
		return err
	})
	return result, err
}

func (repo *Repository) downloadInRoot(root *os.Root, pkg RepositoryPackage, destination string) (string, error) {
	destinationName := pkg.AssetName()
	actual, info, err := hashRootRegularFile(root, destinationName)
	var previous *cachedDownload
	if err == nil {
		if actual == pkg.SHA256 {
			return destination, nil
		}
		previous = &cachedDownload{info: info, hash: actual}
	} else if !os.IsNotExist(err) {
		return "", err
	}

	temporary, temporaryName, err := openRootTemp(root, ".", "download")
	if err != nil {
		return "", err
	}
	defer func() {
		temporary.Close()
		_ = root.Remove(temporaryName)
	}()

	assetURL := strings.TrimRight(repo.AssetBaseURL, "/") + "/" + url.PathEscape(pkg.AssetName())
	if err := repo.downloadToFile(assetURL, temporary); err != nil {
		return "", fmt.Errorf("download %q: %w", pkg.FullName(), err)
	}
	actual, err = hashOpenFile(temporary)
	if err != nil {
		return "", fmt.Errorf("verify %q: %w", pkg.FullName(), err)
	}
	if actual != pkg.SHA256 {
		return "", fmt.Errorf("archive %q: SHA-256 mismatch: expected %s, got %s", pkg.AssetName(), pkg.SHA256, actual)
	}
	if err := temporary.Chmod(0644); err != nil {
		return "", err
	}
	if err := temporary.Sync(); err != nil {
		return "", err
	}
	if err := temporary.Close(); err != nil {
		return "", fmt.Errorf("download %q: %w", pkg.FullName(), err)
	}
	if err := publishVerifiedDownload(root, temporaryName, destinationName, pkg.SHA256, previous); err != nil {
		return "", fmt.Errorf("cache %q: %w", pkg.AssetName(), err)
	}
	return destination, nil
}

func (repo *Repository) get(requestURL string) (*http.Response, error) {
	if requestURL == "" {
		return nil, fmt.Errorf("empty repository URL")
	}
	request, err := http.NewRequest(http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", "mcx")
	response, err := repo.httpClient().Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		response.Body.Close()
		return nil, fmt.Errorf("%s: unexpected HTTP status %s", requestURL, response.Status)
	}
	return response, nil
}

type downloadRange struct {
	start int64
	end   int64 // inclusive
}

func (repo *Repository) downloadRanges(ctx context.Context, requestURL string, destination *os.File, total int64, connections int) error {
	if total < 1 || total > maxArchiveDownloadSize {
		return fmt.Errorf("invalid download size %d", total)
	}
	if err := destination.Truncate(total); err != nil {
		return fmt.Errorf("allocate download file: %w", err)
	}

	ranges := splitDownloadRanges(total, connections)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	errorChannel := make(chan error, len(ranges))
	var workers sync.WaitGroup
	for _, byteRange := range ranges {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if err := repo.downloadRange(ctx, requestURL, destination, byteRange, total); err != nil {
				errorChannel <- fmt.Errorf("download bytes %d-%d: %w", byteRange.start, byteRange.end, err)
				cancel()
			}
		}()
	}
	workers.Wait()
	close(errorChannel)
	for err := range errorChannel {
		return err
	}
	return nil
}

func (repo *Repository) downloadRange(ctx context.Context, requestURL string, destination *os.File, byteRange downloadRange, total int64) error {
	response, err := repo.getRange(ctx, requestURL, byteRange)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("server returned %s instead of 206 Partial Content", response.Status)
	}

	actual, err := parseContentRange(response.Header.Get("Content-Range"))
	if err != nil {
		return err
	}
	if actual != (contentRange{start: byteRange.start, end: byteRange.end, total: total}) {
		return fmt.Errorf("unexpected Content-Range %q", response.Header.Get("Content-Range"))
	}

	expected := byteRange.end - byteRange.start + 1
	writer := &downloadOffsetWriter{file: destination, offset: byteRange.start}
	_, err = copyResponseBody(response, writer, expected)
	return err
}

func (repo *Repository) getRange(ctx context.Context, requestURL string, byteRange downloadRange) (*http.Response, error) {
	if requestURL == "" {
		return nil, fmt.Errorf("empty repository URL")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", "mcx")
	request.Header.Set("Accept-Encoding", "identity")
	request.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", byteRange.start, byteRange.end))

	response, err := repo.httpClient().Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusPartialContent {
		response.Body.Close()
		return nil, fmt.Errorf("%s: unexpected HTTP status %s", requestURL, response.Status)
	}
	return response, nil
}

type contentRange struct {
	start int64
	end   int64
	total int64
}

func parseContentRange(value string) (contentRange, error) {
	fields := strings.Fields(value)
	if len(fields) != 2 || !strings.EqualFold(fields[0], "bytes") {
		return contentRange{}, fmt.Errorf("invalid Content-Range %q", value)
	}
	bounds, totalValue, found := strings.Cut(fields[1], "/")
	if !found {
		return contentRange{}, fmt.Errorf("invalid Content-Range %q", value)
	}
	startValue, endValue, found := strings.Cut(bounds, "-")
	if !found {
		return contentRange{}, fmt.Errorf("invalid Content-Range %q", value)
	}

	start, startErr := strconv.ParseInt(startValue, 10, 64)
	end, endErr := strconv.ParseInt(endValue, 10, 64)
	total, totalErr := strconv.ParseInt(totalValue, 10, 64)
	if startErr != nil || endErr != nil || totalErr != nil || start < 0 || end < start || total <= end || total > maxArchiveDownloadSize {
		return contentRange{}, fmt.Errorf("invalid Content-Range %q", value)
	}
	return contentRange{start: start, end: end, total: total}, nil
}

func splitDownloadRanges(total int64, connections int) []downloadRange {
	if total < 1 {
		return nil
	}
	if connections < 1 {
		connections = 1
	}
	if int64(connections) > total {
		connections = int(total)
	}

	base := total / int64(connections)
	extra := total % int64(connections)
	ranges := make([]downloadRange, 0, connections)
	start := int64(0)
	for index := 0; index < connections; index++ {
		size := base
		if int64(index) < extra {
			size++
		}
		end := start + size - 1
		ranges = append(ranges, downloadRange{start: start, end: end})
		start = end + 1
	}
	return ranges
}

type downloadOffsetWriter struct {
	file   *os.File
	offset int64
}

func (writer *downloadOffsetWriter) Write(data []byte) (int, error) {
	written, err := writer.file.WriteAt(data, writer.offset)
	writer.offset += int64(written)
	return written, err
}
