package media

import (
	"errors"
	"io/fs"
	"log"
	"math"
	"mime/multipart"
	"net/http"
	"strconv"
	"time"

	"github.com/labstack/echo/v4"
	echomw "github.com/labstack/echo/v4/middleware"

	"new_project/internal/core/utils"
	"new_project/internal/models"
)

// The upload bounds of one process: how many uploads are read and handled at once, and how long one
// more waits for a place.
const (
	MaxConcurrentUploads = 8
	UploadWait           = 10 * time.Second
)

// uploadMemory is how much file content one upload keeps in memory; a larger file goes to a temporary
// file.
const uploadMemory = 1 << 20

// LimitUploads bounds the memory of an upload route: at most places requests are read and handled at
// once. One more waits at most wait, before its body is read, then gets a 503 with Retry-After; a
// cancelled request stops waiting. It parses the form for the handler (uploadMemory in memory, the rest
// in temporary files) and always removes the files and gives the place back, also after an error or a
// panic. Mount it last, after the authentication and the per-user limit.
func LimitUploads(places int, wait time.Duration) echo.MiddlewareFunc {
	taken := make(chan struct{}, places)
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			// The files belong to THIS request: net/http cleans up only its own request object, which an
			// earlier WithContext has already replaced, and the handler may replace it again.
			req := c.Request()
			timer := time.NewTimer(wait)
			defer timer.Stop()
			select {
			case taken <- struct{}{}:
			case <-req.Context().Done():
				// The client is gone: no 5xx, so no error log line and no alert.
				return echo.NewHTTPError(echomw.StatusCodeContextCanceled, "client closed request").SetInternal(req.Context().Err())
			case <-timer.C:
				c.Response().Header().Set(utils.HeaderRetryAfter, strconv.Itoa(max(1, int(math.Ceil(wait.Seconds())))))
				return models.NewAppError(models.ErrorTypeServiceUnavailable, models.ErrCodeServiceUnavailable,
					"too many uploads at the moment, retry later")
			}
			defer func() { <-taken }()
			defer removeFormFiles(req)

			if err := parseUploadForm(req); err != nil {
				return err
			}
			return next(c)
		}
	}
}

// parseUploadForm parses the form of req. A body over the limit keeps its 413, and a temporary file that
// cannot be written is a 500. Any other failure (not multipart, a broken or cut body) leaves an empty
// form: the handler answers it as a form without a file, and never parses the half-read body again.
func parseUploadForm(req *http.Request) error {
	err := req.ParseMultipartForm(uploadMemory)
	if req.MultipartForm != nil {
		return nil // parsed; err can only be a malformed query string, which the handler ignores
	}
	var httpErr *echo.HTTPError
	if errors.As(err, &httpErr) && httpErr.Code == http.StatusRequestEntityTooLarge {
		return httpErr
	}
	var fileErr *fs.PathError
	if errors.As(err, &fileErr) {
		return models.NewAppErrorWrap(models.ErrorTypeInternal, models.ErrCodeInternalError, "file could not be stored", err)
	}
	req.MultipartForm = &multipart.Form{}
	return nil
}

// removeFormFiles deletes the temporary files of req's form.
func removeFormFiles(req *http.Request) {
	if req.MultipartForm == nil {
		return
	}
	if err := req.MultipartForm.RemoveAll(); err != nil {
		log.Printf("media: temporary upload files not removed: %v", err)
	}
}
