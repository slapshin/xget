// Package transfer moves one file entry's bytes from a single source onto disk
// and verifies them, including every attempt (see GLOSSARY.md).
//
// Callers never see the staging files: bytes land in <dest>.partial, with
// <dest>.partial.segments tracking segmented progress, and only reach dest
// once their SHA256 matches.
package transfer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"xget/src/backoff"
	"xget/src/output"
	"xget/src/storage"
	"xget/src/verified"
)

// maxRetryDelay caps the exponential backoff between attempts.
const maxRetryDelay = 5 * time.Minute

// Request is one transfer: bytes for one file entry from one source.
type Request struct {
	// NewSource is called once per attempt, so state cached by a source
	// (e.g. a failed range probe) never carries over to the next attempt.
	NewSource func(ctx context.Context) (storage.Source, error)
	Dest      string
	SHA256    string
	// Label prefixes progress bars for this transfer.
	Label string
	// Origin is a redacted description of the source, for messages.
	Origin string
}

// Options come from settings; the caller maps config.Settings onto them.
type Options struct {
	// AttemptLimit counts the first try; values below 1 mean one attempt.
	AttemptLimit int
	// RetryDelay doubles per attempt, capped at 5m.
	RetryDelay time.Duration
	// Segments is the number of byte ranges fetched in parallel; <= 1 means
	// single stream.
	Segments       int
	SegmentMinSize int64
}

// Run moves the bytes to req.Dest and verifies them.
//
// On nil: Dest holds the verified content (and its sidecar), no .partial or
// .segments remain.
// On error: .partial/.segments are kept so a later Run (from this or any source
// with the same content hash) resumes, except after a checksum mismatch, which
// discards them. A checksum mismatch, a storage.ErrPermanent error or ctx
// cancellation ends the transfer at once; every other error is retried up to
// AttemptLimit. Errors wrap verified.ErrChecksumMismatch,
// storage.ErrPermanent or ctx.Err() where applicable.
func Run(ctx context.Context, req Request, opts Options, reporter output.Reporter) error {
	attemptLimit := max(opts.AttemptLimit, 1)

	var lastErr error

	for attempt := 1; attempt <= attemptLimit; attempt++ {
		err := runAttempt(ctx, req, opts, reporter)
		if err == nil {
			return nil
		}

		lastErr = err

		if ctx.Err() != nil {
			return fmt.Errorf("transferring %s: %w", req.Dest, ctx.Err())
		}

		// The staging files are gone and the source served the wrong bytes:
		// another attempt would download everything again for the same result.
		if errors.Is(err, verified.ErrChecksumMismatch) {
			return err
		}

		// The source gave an answer another attempt would repeat (404, 403,
		// unknown alias): staging is kept, but no attempt follows.
		if errors.Is(err, storage.ErrPermanent) {
			return fmt.Errorf("transferring %s from %s: %w", req.Dest, req.Origin, err)
		}

		if attempt == attemptLimit {
			break
		}

		delay := backoff.Delay(opts.RetryDelay, attempt, maxRetryDelay)
		reporter.Errorf("attempt %d/%d for %s from %s: %v, retrying in %s...",
			attempt, attemptLimit, req.Dest, req.Origin, err, delay)

		sleepErr := backoff.Sleep(ctx, delay)
		if sleepErr != nil {
			return fmt.Errorf("transferring %s after %w: %w", req.Dest, lastErr, sleepErr)
		}
	}

	return fmt.Errorf("all %d attempts: %w", attemptLimit, lastErr)
}
