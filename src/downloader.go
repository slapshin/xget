package main

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"xget/src/config"
	"xget/src/output"
	"xget/src/redact"
	"xget/src/storage"
	"xget/src/transfer"
	"xget/src/verified"
)

// DownloadResult represents the result of a single file download.
type DownloadResult struct {
	File  config.FileEntry
	Error error
}

// cacheLabelPrefix marks progress and debug output for transfers served by the
// cache rather than by the origin URL.
const cacheLabelPrefix = "[cache] "

// Downloader manages parallel file downloads.
type Downloader struct {
	cfg      *config.Config
	cache    *Cache
	reporter output.Reporter
}

// NewDownloader creates a new Downloader.
func NewDownloader(cfg *config.Config, cache *Cache, reporter output.Reporter) *Downloader {
	return &Downloader{
		cfg:      cfg,
		cache:    cache,
		reporter: reporter,
	}
}

// Download downloads all files from the config.
func (downloader *Downloader) Download(ctx context.Context) []DownloadResult {
	results := make([]DownloadResult, len(downloader.cfg.Files))
	resultCh := make(chan struct {
		index  int
		result DownloadResult
	}, len(downloader.cfg.Files))

	// Create worker pool.
	var wg sync.WaitGroup

	semaphore := make(chan struct{}, downloader.cfg.Settings.Parallel)

	for i, file := range downloader.cfg.Files {
		wg.Add(1)

		go func(index int, file config.FileEntry) {
			defer wg.Done()

			semaphore <- struct{}{}

			defer func() { <-semaphore }()

			err := downloader.downloadFile(ctx, file)

			resultCh <- struct {
				index  int
				result DownloadResult
			}{
				index:  index,
				result: DownloadResult{File: file, Error: err},
			}
		}(i, file)
	}

	// Wait for all downloads to complete.
	go func() {
		wg.Wait()
		close(resultCh)
	}()

	// Collect results.
	for r := range resultCh {
		results[r.index] = r.result
	}

	downloader.reporter.Wait()

	return results
}

func (downloader *Downloader) downloadFile(ctx context.Context, file config.FileEntry) error {
	downloader.reporter.Debugf("queued %s from %s (sha256 %s)", file.Dest, redact.URL(file.URL), file.SHA256)

	// Check if destination file already exists with correct hash.
	exists, err := downloader.checkExistingFile(ctx, file)
	if err != nil {
		return fmt.Errorf("checking existing file: %w", err)
	}

	if exists {
		downloader.reporter.Logf("skipping %s (already exists with correct hash)", file.Dest)

		return nil
	}

	return downloader.fetch(ctx, file)
}

// candidate is one source a fetch may transfer from. transfer.Request stays
// unaware of the cache; only the fetch needs to know.
type candidate struct {
	request   transfer.Request
	fromCache bool
}

// fetch tries the candidate sources in order until one transfer succeeds.
// Every candidate delivers identical bytes, so each resumes from whatever
// staging the previous one left (a checksum mismatch has discarded it).
func (downloader *Downloader) fetch(ctx context.Context, file config.FileEntry) error {
	var (
		lastErr       error
		cacheMismatch bool
	)

	for _, next := range downloader.candidates(ctx, file) {
		err := transfer.Run(ctx, next.request, downloader.transferOptions(), downloader.reporter)
		if err == nil {
			downloader.finishFetch(ctx, file, next, cacheMismatch)

			return nil
		}

		lastErr = err

		if ctx.Err() != nil {
			return err
		}

		if next.fromCache {
			cacheMismatch = errors.Is(err, verified.ErrChecksumMismatch)
			downloader.reportCacheFailure(file, err)
		}
	}

	return lastErr
}

// candidates returns the transfers to try for file: the cache first when it is
// enabled and holds the hash, then the origin.
func (downloader *Downloader) candidates(ctx context.Context, file config.FileEntry) []candidate {
	origin := candidate{request: transfer.Request{
		Dest:   file.Dest,
		SHA256: file.SHA256,
		Label:  file.Dest,
		Origin: redact.URL(file.URL),
		NewSource: func(_ context.Context) (storage.Source, error) {
			return storage.NewSource(file.URL, downloader.cfg.Aliases, downloader.cfg.Settings.Timeout)
		},
	}}

	if !downloader.cacheHas(ctx, file) {
		return []candidate{origin}
	}

	cached := candidate{
		fromCache: true,
		request: transfer.Request{
			Dest:   file.Dest,
			SHA256: file.SHA256,
			Label:  cacheLabelPrefix + file.Dest,
			Origin: "cache",
			NewSource: func(sourceCtx context.Context) (storage.Source, error) {
				return downloader.cache.NewSource(sourceCtx, file.SHA256)
			},
		},
	}

	return []candidate{cached, origin}
}

// cacheHas reports whether the cache is enabled and holds file's hash. A
// failed check is reported and treated as a miss.
func (downloader *Downloader) cacheHas(ctx context.Context, file config.FileEntry) bool {
	if downloader.cache == nil {
		return false
	}

	cached, err := downloader.cache.Has(ctx, file.SHA256)
	if err != nil {
		downloader.reporter.Errorf("cache check for %s: %v", file.Dest, err)

		return false
	}

	if !cached {
		downloader.reporter.Debugf("cache miss for %s (sha256 %s)", file.Dest, file.SHA256)

		return false
	}

	downloader.reporter.Debugf("cache hit for %s (sha256 %s)", file.Dest, file.SHA256)

	return true
}

// reportCacheFailure reports a failed cache transfer before the fetch falls
// back to the origin. A checksum mismatch names the content hash, since it
// means the cache holds a corrupt object.
func (downloader *Downloader) reportCacheFailure(file config.FileEntry, err error) {
	if errors.Is(err, verified.ErrChecksumMismatch) {
		downloader.reporter.Errorf("cache object %s for %s does not match its hash, falling back to origin: %v",
			file.SHA256, file.Dest, err)

		return
	}

	downloader.reporter.Errorf("cache download for %s: %v", file.Dest, err)
}

// finishFetch runs after the winning transfer: a cache hit needs nothing more,
// an origin transfer is uploaded to the cache, replacing a corrupt object.
func (downloader *Downloader) finishFetch(
	ctx context.Context,
	file config.FileEntry,
	winner candidate,
	cacheMismatch bool,
) {
	if winner.fromCache {
		downloader.reporter.Debugf("source for %s: cache", file.Dest)

		return
	}

	if downloader.cache == nil {
		return
	}

	upload := downloader.cache.Put
	if cacheMismatch {
		upload = downloader.cache.Replace

		downloader.reporter.Debugf("replacing corrupt cache object for %s (sha256 %s)", file.Dest, file.SHA256)
	} else {
		downloader.reporter.Debugf("uploading %s to cache (sha256 %s)", file.Dest, file.SHA256)
	}

	err := upload(ctx, file.SHA256, file.Dest)
	if err != nil {
		downloader.reporter.Errorf("could not cache %s: %v", file.Dest, err)
	}
}

// checkExistingFile reports whether file.Dest already holds the expected
// content, so the fetch can be skipped.
func (downloader *Downloader) checkExistingFile(ctx context.Context, file config.FileEntry) (bool, error) {
	outcome, err := verified.Check(ctx, file.Dest, file.SHA256, downloader.cfg.Settings.IsFullVerify())
	if err != nil {
		return false, err
	}

	if outcome == verified.Trusted {
		downloader.reporter.Debugf("trusting sidecar of %s (size and mtime unchanged)", file.Dest)
	}

	return outcome.Verified(), nil
}

// transferOptions maps settings onto the options of one transfer.
func (downloader *Downloader) transferOptions() transfer.Options {
	settings := downloader.cfg.Settings

	segments := settings.SegmentsPerFile
	if settings.IsSingleStream() {
		segments = 1
	}

	return transfer.Options{
		AttemptLimit:   settings.Retries,
		RetryDelay:     settings.RetryDelay,
		Segments:       segments,
		SegmentMinSize: settings.SegmentMinSize,
	}
}
