package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

func readMetadataBytes(reader io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, maxMetadataSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxMetadataSize {
		return nil, fmt.Errorf("metadata exceeds %d bytes", maxMetadataSize)
	}
	return data, nil
}

func hashFile(path string) (string, error) {
	file, _, err := openRegularFile(path)
	if err != nil {
		return "", fmt.Errorf("opening %q: %w", path, err)
	}
	hash := sha256.New()
	_, copyErr := io.Copy(hash, file)
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil {
		return "", fmt.Errorf("hashing %q: %w", path, errors.Join(copyErr, closeErr))
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
