package transfer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"xget/src/output"
	"xget/src/storage"
	"xget/src/transfer/internal/segment"
)

// runAttempt makes one try at the transfer: a fresh source, segmented or
// single-stream download into staging, then commit.
func runAttempt(ctx context.Context, req Request, opts Options, reporter output.Reporter) error {
	source, err := req.NewSource(ctx)
	if err != nil {
		return fmt.Errorf("creating source: %w", err)
	}

	err = os.MkdirAll(filepath.Dir(req.Dest), 0o755)
	if err != nil {
		return fmt.Errorf("creating destination directory: %w", err)
	}

	stage := newStaging(req.Dest)

	rangeSource, totalSize, segmented := chooseSegmented(ctx, source, opts)
	if segmented {
		err = downloadSegmented(ctx, rangeSource, totalSize, stage, req, opts, reporter)
	} else {
		err = downloadSingleStream(ctx, source, totalSize, stage, req, reporter)
	}

	if err != nil {
		return err
	}

	return stage.commit(ctx, req.Dest, req.SHA256)
}

// chooseSegmented decides whether this attempt downloads in parallel byte
// ranges. Any probe failure falls back to single stream rather than failing
// the attempt. The returned size is the probed file size, also when falling
// back, or 0 when it is unknown.
func chooseSegmented(
	ctx context.Context,
	source storage.Source,
	opts Options,
) (storage.RangeSource, int64, bool) {
	if opts.Segments <= 1 {
		return nil, 0, false
	}

	rangeSource, ok := source.(storage.RangeSource)
	if !ok {
		return nil, 0, false
	}

	totalSize, err := rangeSource.GetSize(ctx)
	if err != nil {
		return nil, 0, false
	}

	if totalSize <= 0 {
		return nil, 0, false
	}

	if totalSize < opts.SegmentMinSize {
		return nil, totalSize, false
	}

	acceptsRanges, err := rangeSource.AcceptsRanges(ctx)
	if err != nil {
		return nil, totalSize, false
	}

	if !acceptsRanges {
		return nil, totalSize, false
	}

	return rangeSource, totalSize, true
}

func downloadSegmented(
	ctx context.Context,
	rangeSource storage.RangeSource,
	totalSize int64,
	stage staging,
	req Request,
	opts Options,
	reporter output.Reporter,
) error {
	reporter.Debugf("source for %s: %s (segmented, %d segments, %d bytes)",
		req.Dest, req.Origin, opts.Segments, totalSize)

	segDownloader := segment.NewDownloader(
		rangeSource,
		stage.segmentedState(totalSize, opts.Segments, req.Dest, reporter),
		stage.partialPath,
		reporter,
		req.Label,
	)

	err := segDownloader.Download(ctx)
	if err != nil {
		return fmt.Errorf("segmented download: %w", err)
	}

	return nil
}

func downloadSingleStream(
	ctx context.Context,
	source storage.Source,
	totalSize int64,
	stage staging,
	req Request,
	reporter output.Reporter,
) error {
	destFile, offset, err := stage.openForSingleStream(totalSize, req.Dest, reporter)
	if err != nil {
		return fmt.Errorf("creating destination file: %w", err)
	}

	defer destFile.Close()

	reporter.Debugf("source for %s: %s (single stream, offset %d)", req.Dest, req.Origin, offset)

	err = copyToStaging(ctx, source, destFile, offset, req.Label, reporter)
	if errors.Is(err, storage.ErrRangeNotSatisfiable) {
		// Staging runs past the end of the file: the next attempt starts from 0.
		destFile.Close()
		stage.discard()
	}

	return err
}

// copyToStaging streams the source from offset onto the end of destFile.
func copyToStaging(
	ctx context.Context,
	source storage.Source,
	destFile *os.File,
	offset int64,
	label string,
	reporter output.Reporter,
) error {
	reader, totalSize, err := source.Download(ctx, offset)
	if err != nil {
		return fmt.Errorf("downloading: %w", err)
	}

	defer reader.Close()

	tracker := reporter.NewTracker(totalSize, label)
	defer tracker.Abort()

	if offset > 0 {
		tracker.SetCurrent(offset)
	}

	_, err = io.Copy(io.MultiWriter(destFile, tracker), reader)
	if err != nil {
		return fmt.Errorf("writing file: %w", err)
	}

	tracker.Finish()

	err = destFile.Close()
	if err != nil {
		return fmt.Errorf("closing file: %w", err)
	}

	return nil
}
