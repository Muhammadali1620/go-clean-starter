package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"new_project/internal/core/config"
)

// URLPrefix is the URL path the stored files are served under.
const URLPrefix = "/uploads"

// Storage stores uploaded content under a relative path (folder/name) and returns its public URL.
type Storage interface {
	Save(ctx context.Context, relPath string, content io.Reader) (url string, err error)
}

type localDiskStorage struct {
	root string
}

// NewStorage returns the storage that writes under UPLOAD_DIR.
//
// @inject
func NewStorage(cfg *config.Config) Storage {
	return &localDiskStorage{root: cfg.UploadDir}
}

func (s *localDiskStorage) Save(_ context.Context, relPath string, content io.Reader) (string, error) {
	target := filepath.Join(s.root, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
		return "", fmt.Errorf("create upload directory: %w", err)
	}
	dst, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return "", fmt.Errorf("create upload file: %w", err)
	}
	if _, err := io.Copy(dst, content); err != nil {
		return "", fmt.Errorf("write upload file: %w", errors.Join(err, dst.Close(), os.Remove(target)))
	}
	if err := dst.Close(); err != nil {
		return "", fmt.Errorf("close upload file: %w", errors.Join(err, os.Remove(target)))
	}
	return URLPrefix + "/" + relPath, nil
}
