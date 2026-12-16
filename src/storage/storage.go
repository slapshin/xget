package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"xget/src/config"
	"xget/src/redact"
)

// ErrRangeNotSatisfiable reports that a resume offset lies past the end of
// the file, so staging cannot be resumed and must start again from 0.
var ErrRangeNotSatisfiable = errors.New("requested range not satisfiable")

// ErrPermanent marks a failure that another attempt cannot fix, such as a
// 404, a 403 or an unknown alias: the transfer ends without further attempts
// (docs/adr/0002). It is joined with the cause, so errors.As still reaches
// the underlying error.
var ErrPermanent = errors.New("permanent error")

// Source represents a download source that can provide file content.
type Source interface {
	// Download retrieves the file content starting from the given offset.
	// Returns the reader, total file size, and any error.
	//
	// The body starts exactly at offset whatever the server does with the
	// Range request: a full 200 reply (Cloudflare on a cold cache miss) has
	// its prefix skipped, and a 206 starting elsewhere is an error. An offset
	// equal to the file size yields an empty body; one past it, or a 416 the
	// source cannot place, wraps ErrRangeNotSatisfiable.
	Download(ctx context.Context, offset int64) (io.ReadCloser, int64, error)

	// GetSize returns the total size of the file.
	GetSize(ctx context.Context) (int64, error)
}

// RangeSource is implemented by sources that support byte-range requests.
type RangeSource interface {
	Source

	// DownloadRange downloads bytes [start, end] inclusive.
	DownloadRange(ctx context.Context, start, end int64) (io.ReadCloser, error)

	// AcceptsRanges reports whether the server accepts Range requests.
	AcceptsRanges(ctx context.Context) (bool, error)
}

// NewSource creates a Source based on the URL scheme.
func NewSource(url string, aliases map[string]config.Alias, timeout time.Duration) (Source, error) {
	switch {
	case strings.HasPrefix(url, "s3://"):
		return newS3Source(url, aliases)
	case strings.HasPrefix(url, "http://"), strings.HasPrefix(url, "https://"):
		return NewHTTPSource(url, timeout), nil
	default:
		return nil, fmt.Errorf("%w: unsupported URL scheme: %s", ErrPermanent, redact.URL(url))
	}
}

// isPermanentStatus reports whether an HTTP status means another attempt
// would get the same answer: every 4xx except 408 (request timeout), 416
// (handled as ErrRangeNotSatisfiable) and 429 (too many requests). 5xx are
// always worth another attempt.
func isPermanentStatus(code int) bool {
	if code < http.StatusBadRequest || code >= http.StatusInternalServerError {
		return false
	}

	switch code {
	case http.StatusRequestTimeout, http.StatusRequestedRangeNotSatisfiable, http.StatusTooManyRequests:
		return false
	default:
		return true
	}
}

// markPermanent joins ErrPermanent to err when status is permanent.
func markPermanent(err error, status int) error {
	if !isPermanentStatus(status) {
		return err
	}

	return fmt.Errorf("%w: %w", ErrPermanent, err)
}
