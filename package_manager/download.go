package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

const (
	defaultDownloadConnections = 6
	maxDownloadConnections     = 16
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
		_, err = io.Copy(destination, response.Body)
		return err
	}

	response, err := repo.getRange(context.Background(), requestURL, downloadRange{start: 0, end: 0})
	if err != nil {
		return err
	}
	if response.StatusCode == http.StatusOK {
		defer response.Body.Close()
		_, err := io.Copy(destination, response.Body)
		return err
	}
	if response.StatusCode != http.StatusPartialContent {
		response.Body.Close()
		return fmt.Errorf("range probe returned unexpected HTTP status %s", response.Status)
	}

	probe, err := parseContentRange(response.Header.Get("Content-Range"))
	response.Body.Close()
	if err != nil {
		return fmt.Errorf("invalid range probe response: %w", err)
	}
	if probe.start != 0 || probe.end != 0 {
		return fmt.Errorf("invalid range probe response: got bytes %d-%d, want bytes 0-0", probe.start, probe.end)
	}
	return repo.downloadRanges(context.Background(), requestURL, destination, probe.total, connections)
}

func (repo *Repository) Download(pkg RepositoryPackage) (string, error) {
	if err := validateRepositoryPackage(pkg); err != nil {
		return "", err
	}
	pkg.SHA256 = strings.ToLower(pkg.SHA256)
	destination := filepath.Join(repo.CacheDir, pkg.AssetName())

	actual, err := hashFile(destination)
	if err == nil {
		if actual == pkg.SHA256 {
			return destination, nil
		}
		if err := os.Remove(destination); err != nil {
			return "", fmt.Errorf("remove invalid cached package: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}

	if err := os.MkdirAll(repo.CacheDir, 0755); err != nil {
		return "", err
	}
	temporary, err := os.CreateTemp(repo.CacheDir, ".download-*")
	if err != nil {
		return "", err
	}
	temporaryPath := temporary.Name()
	defer func() {
		temporary.Close()
		os.Remove(temporaryPath)
	}()

	assetURL := strings.TrimRight(repo.AssetBaseURL, "/") + "/" + url.PathEscape(pkg.AssetName())
	if err := repo.downloadToFile(assetURL, temporary); err != nil {
		return "", fmt.Errorf("download %s: %w", pkg.FullName(), err)
	}
	if err := temporary.Close(); err != nil {
		return "", fmt.Errorf("download %s: %w", pkg.FullName(), err)
	}
	actual, err = hashFile(temporaryPath)
	if err != nil {
		return "", fmt.Errorf("verify %s: %w", pkg.FullName(), err)
	}
	if actual != pkg.SHA256 {
		return "", fmt.Errorf("SHA-256 mismatch for %s: expected %s, got %s", pkg.AssetName(), pkg.SHA256, actual)
	}
	if err := os.Chmod(temporaryPath, 0644); err != nil {
		return "", err
	}
	if err := os.Rename(temporaryPath, destination); err != nil {
		return "", fmt.Errorf("cache %s: %w", pkg.AssetName(), err)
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
	client := repo.Client
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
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
	if total < 1 {
		return fmt.Errorf("invalid download size %d", total)
	}
	if err := destination.Truncate(total); err != nil {
		return fmt.Errorf("allocate download file: %w", err)
	}

	ranges := splitDownloadRanges(total, connections)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	errors := make(chan error, len(ranges))
	var workers sync.WaitGroup
	for _, byteRange := range ranges {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if err := repo.downloadRange(ctx, requestURL, destination, byteRange, total); err != nil {
				errors <- fmt.Errorf("download bytes %d-%d: %w", byteRange.start, byteRange.end, err)
				cancel()
			}
		}()
	}
	workers.Wait()
	close(errors)
	for err := range errors {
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
	written, copyErr := io.Copy(writer, io.LimitReader(response.Body, expected+1))
	if copyErr != nil {
		return copyErr
	}
	if written != expected {
		return fmt.Errorf("received %d bytes, want %d", written, expected)
	}
	return nil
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

	client := repo.Client
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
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
	if startErr != nil || endErr != nil || totalErr != nil || start < 0 || end < start || total <= end {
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
