package media

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"new_project/internal/models"
)

// Folder is where an upload is filed. A project adds its own folders here.
type Folder string

// The upload folders.
const (
	FolderMisc    Folder = "misc"
	FolderAvatars Folder = "avatars"
)

// ParseFolder returns the folder named by a request; empty means FolderMisc, anything unknown is a
// validation error.
func ParseFolder(raw string) (Folder, error) {
	switch Folder(strings.TrimSpace(raw)) {
	case "", FolderMisc:
		return FolderMisc, nil
	case FolderAvatars:
		return FolderAvatars, nil
	}
	return "", models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidInput, "field 'folder' must be one of [misc avatars]")
}

// MaxUploadBytes is the largest accepted file.
const MaxUploadBytes = 5 << 20

// sniffLen is how many bytes the content type is detected from.
const sniffLen = 512

// allowedImageTypes maps each accepted content type (detected from the bytes, never trusted from
// the client) to the extension the stored file gets.
var allowedImageTypes = map[string]string{
	"image/jpeg": ".jpg",
	"image/png":  ".png",
	"image/webp": ".webp",
	"image/gif":  ".gif",
}

// UploadInput is one file to store. The handler fills it from the request; the service never sees
// an HTTP type.
type UploadInput struct {
	Filename string
	Size     int64
	Content  io.Reader
	Folder   Folder
}

// Service stores uploads.
type Service interface {
	Upload(ctx context.Context, in UploadInput) (url string, err error)
}

type service struct {
	storage Storage
}

// NewService returns the upload service over storage.
//
// @inject
func NewService(storage Storage) Service {
	return &service{storage: storage}
}

// Upload checks the size and the real content type (only images), names the file with a random
// id and the extension of its detected type, and stores it in its folder.
func (s *service) Upload(ctx context.Context, in UploadInput) (string, error) {
	if in.Size <= 0 || in.Size > MaxUploadBytes {
		return "", models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidInput, "file must be between 1 byte and 5 MB")
	}
	reader := bufio.NewReaderSize(io.LimitReader(in.Content, MaxUploadBytes+1), sniffLen)
	head, err := reader.Peek(sniffLen)
	if err != nil && err != io.EOF && err != bufio.ErrBufferFull {
		return "", models.NewAppErrorWrap(models.ErrorTypeValidation, models.ErrCodeInvalidInput, "file could not be read", err)
	}
	ext, ok := allowedImageTypes[http.DetectContentType(head)]
	if !ok {
		return "", models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidInput, "only JPEG, PNG, WebP and GIF images are accepted")
	}
	relPath := filepath.ToSlash(filepath.Join(string(in.Folder), uuid.NewString()+ext))
	url, err := s.storage.Save(ctx, relPath, reader)
	if err != nil {
		return "", models.NewAppErrorWrap(models.ErrorTypeInternal, models.ErrCodeInternalError, "file could not be stored", err)
	}
	return url, nil
}
