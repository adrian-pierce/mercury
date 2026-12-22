package main
import (
	"io"
	"os"
	"encoding/hex"
	"crypto/sha256"
)

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	
	if err != nil {
		return "", err
	}
	defer f.Close()
	
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	
	return hex.EncodeToString(h.Sum(nil)), nil
}
