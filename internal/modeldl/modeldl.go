package modeldl

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const maxModelDownloadBytes = 512 << 20

type ModelFile struct {
	URL      string
	DestPath string
	Label    string
	SHA256   string
	// HTTPClient is used by tests and private artifact registries. Production
	// callers normally leave it nil and use the bounded default client.
	HTTPClient *http.Client
}

// EnsureDownloaded verifies every existing artifact or downloads it over
// HTTPS and verifies it before atomic installation. Model and pickle files are
// executable input, so a missing digest is always an error.
func EnsureDownloaded(files []ModelFile) error {
	var failures []error
	for _, f := range files {
		if err := downloadIfMissing(f); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", f.Label, err))
		}
	}
	return errors.Join(failures...)
}

func downloadIfMissing(f ModelFile) error {
	expected, err := decodeDigest(f.SHA256)
	if err != nil {
		return err
	}
	if st, err := os.Stat(f.DestPath); err == nil {
		if st.IsDir() {
			return fmt.Errorf("model destination is a directory: %s", f.DestPath)
		}
		return verifyFile(f.DestPath, st.Size(), expected)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("failed to inspect model destination %s: %w", f.DestPath, err)
	}
	parsedURL, err := url.Parse(strings.TrimSpace(f.URL))
	if err != nil || parsedURL.Scheme != "https" || parsedURL.Host == "" || parsedURL.User != nil {
		return fmt.Errorf("model URL must be an absolute HTTPS URL: %q", f.URL)
	}

	dir := filepath.Dir(f.DestPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", dir, err)
	}

	client := f.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 120 * time.Second}
	} else {
		clone := *client
		client = &clone
		if client.Timeout <= 0 {
			client.Timeout = 120 * time.Second
		}
	}
	previousRedirect := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return errors.New("model download redirected away from HTTPS")
		}
		if len(via) >= 10 {
			return errors.New("too many model download redirects")
		}
		if previousRedirect != nil {
			return previousRedirect(req, via)
		}
		return nil
	}
	req, err := http.NewRequest("GET", f.URL, nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("User-Agent", "NetGoat/1.0")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to download: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	if resp.ContentLength > maxModelDownloadBytes {
		return fmt.Errorf("download too large: %d bytes", resp.ContentLength)
	}

	tmp, err := os.CreateTemp(dir, filepath.Base(f.DestPath)+".*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(resp.Body, maxModelDownloadBytes+1))
	if err != nil {
		_ = tmp.Close()
		return fmt.Errorf("download interrupted: %w", err)
	}
	if written > maxModelDownloadBytes {
		_ = tmp.Close()
		return fmt.Errorf("download exceeded %d bytes", maxModelDownloadBytes)
	}
	if subtle.ConstantTimeCompare(hasher.Sum(nil), expected) != 1 {
		_ = tmp.Close()
		return errors.New("download SHA-256 does not match configured digest")
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to close temp file: %w", err)
	}

	if err := os.Rename(tmpPath, f.DestPath); err != nil {
		return fmt.Errorf("failed to rename temp file: %w", err)
	}

	return nil
}

func decodeDigest(value string) ([]byte, error) {
	value = strings.TrimSpace(value)
	if len(value) != sha256.Size*2 {
		return nil, errors.New("an exact 64-character SHA-256 digest is required")
	}
	digest, err := hex.DecodeString(value)
	if err != nil {
		return nil, errors.New("SHA-256 digest is not valid hexadecimal")
	}
	return digest, nil
}

func verifyFile(path string, size int64, expected []byte) error {
	if size < 0 || size > maxModelDownloadBytes {
		return fmt.Errorf("existing artifact exceeds %d bytes", maxModelDownloadBytes)
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	hasher := sha256.New()
	written, err := io.Copy(hasher, io.LimitReader(file, maxModelDownloadBytes+1))
	if err != nil {
		return err
	}
	if written != size || written > maxModelDownloadBytes {
		return errors.New("artifact changed while it was being verified")
	}
	if subtle.ConstantTimeCompare(hasher.Sum(nil), expected) != 1 {
		return errors.New("existing artifact SHA-256 does not match configured digest")
	}
	return nil
}
