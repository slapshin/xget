package transfer

import (
	"context"
	"errors"
	"fmt"
	"os"

	"xget/src/output"
	"xget/src/transfer/internal/segment"
	"xget/src/verified"
)

// partialSuffix names the file bytes are written to until they verify.
const partialSuffix = ".partial"

// singleStreamLayout names the single-stream strategy in conversion messages.
const singleStreamLayout = "single stream"

// staging owns the files a transfer writes before its bytes verify:
// <dest>.partial and, for a segmented download, its .segments state file.
//
// Every source of an entry delivers the same bytes (the cache key is the
// content hash), so whatever staging covers is valid for any later attempt,
// whichever strategy or segment count it uses: each attempt takes the part of
// the coverage it can resume from (ADR 0003). Staging is discarded only when
// its bookkeeping cannot be trusted, or after a checksum mismatch.
type staging struct {
	partialPath string
}

func newStaging(dest string) staging {
	return staging{partialPath: dest + partialSuffix}
}

// openForSingleStream opens .partial for appending and returns the offset to
// resume from. Segmented staging is cut back to the bytes that run without a
// gap from offset 0; done segments after the first gap are lost. totalSize is
// the probed file size, or 0 when the probe was skipped or failed: only a known
// size lets staging for other content be discarded here, otherwise it survives
// until the checksum mismatch discards it.
func (stage staging) openForSingleStream(
	totalSize int64,
	dest string,
	reporter output.Reporter,
) (*os.File, int64, error) {
	if !stage.trustedBy(totalSize) {
		stage.discard()
	}

	if segment.HasState(stage.partialPath) {
		state, loadErr := segment.ReadState(stage.partialPath)
		if loadErr != nil {
			// An unreadable state says nothing about .partial: start over.
			stage.discard()
		} else {
			err := stage.truncateToPrefix(state, dest, reporter)
			if err != nil {
				return nil, 0, fmt.Errorf("converting segmented staging: %w", err)
			}
		}
	}

	info, statErr := os.Stat(stage.partialPath)
	if statErr == nil && info.Size() > 0 {
		file, err := os.OpenFile(stage.partialPath, os.O_APPEND|os.O_WRONLY, 0o644)
		if err == nil {
			return file, info.Size(), nil
		}
	}

	file, err := os.Create(stage.partialPath)
	if err != nil {
		return nil, 0, fmt.Errorf("creating partial file: %w", err)
	}

	return file, 0, nil
}

// segmentedState returns the state a segmented attempt over totalSize bytes in
// count segments resumes from: a fresh layout seeded from whatever staging
// covers.
func (stage staging) segmentedState(
	totalSize int64,
	count int,
	dest string,
	reporter output.Reporter,
) *segment.State {
	held, layout := stage.trustedCoverage(totalSize)
	state := held.toState(totalSize, count)
	target := segmentedLayout(count)

	if layout != target {
		logConversion(reporter, dest, layout, target, state.CompletedBytes(), held.covered())
	}

	return state
}

// commit verifies .partial and moves it to dest. A checksum mismatch discards
// staging; any other failure keeps it for the next attempt.
func (stage staging) commit(ctx context.Context, dest, sha256Hash string) error {
	err := verified.Commit(ctx, stage.partialPath, dest, sha256Hash)
	if err != nil {
		if errors.Is(err, verified.ErrChecksumMismatch) {
			stage.discard()
		}

		return err
	}

	segment.RemoveState(stage.partialPath)

	return nil
}

// discard removes both staging files, ignoring missing ones. .partial goes
// first, so an interruption never leaves a pre-allocated file without state.
func (stage staging) discard() {
	os.Remove(stage.partialPath)
	segment.RemoveState(stage.partialPath)
}

// trustedCoverage reads what staging holds for a file of totalSize bytes, and
// names the layout that wrote it. Staging that cannot be trusted is discarded
// first and covers nothing.
func (stage staging) trustedCoverage(totalSize int64) (coverage, string) {
	if !stage.trustedBy(totalSize) {
		stage.discard()
	}

	fileSize := stage.partialSize()

	if !segment.HasState(stage.partialPath) {
		return coverageOfPrefix(fileSize), singleStreamLayout
	}

	state, err := segment.ReadState(stage.partialPath)
	if err != nil {
		stage.discard()

		return nil, singleStreamLayout
	}

	return coverageOfState(state, fileSize), segmentedLayout(len(state.Segments))
}

// trustedBy reports whether staging can belong to a file of totalSize bytes
// (0 means unknown, which rules nothing out): a state recorded for another
// size, or a single-stream .partial longer than the file, cannot.
func (stage staging) trustedBy(totalSize int64) bool {
	if totalSize <= 0 {
		return true
	}

	if !segment.HasState(stage.partialPath) {
		return stage.partialSize() <= totalSize
	}

	state, err := segment.ReadState(stage.partialPath)
	if err != nil {
		// Unreadable states are handled where they are read.
		return true
	}

	return state.TotalSize == totalSize
}

// truncateToPrefix turns segmented staging into single-stream staging: .partial
// keeps the bytes covered from offset 0 and the state file goes. .partial is
// truncated first, so an interruption leaves a state that still matches it.
func (stage staging) truncateToPrefix(state *segment.State, dest string, reporter output.Reporter) error {
	held := coverageOfState(state, stage.partialSize())
	prefix := held.prefix()

	err := os.Truncate(stage.partialPath, prefix)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}

	if err != nil {
		return fmt.Errorf("truncating staging to its covered prefix: %w", err)
	}

	logConversion(reporter, dest, segmentedLayout(len(state.Segments)), singleStreamLayout, prefix, held.covered())

	segment.RemoveState(stage.partialPath)

	return nil
}

// partialSize returns the size of .partial, or 0 when it is missing.
func (stage staging) partialSize() int64 {
	info, err := os.Stat(stage.partialPath)
	if err != nil {
		return 0
	}

	return info.Size()
}

// segmentedLayout names a segmented layout of count segments in conversion
// messages.
func segmentedLayout(count int) string {
	return fmt.Sprintf("segmented(%d)", count)
}

// logConversion reports staging changing layout, unless it covered nothing.
func logConversion(reporter output.Reporter, dest, from, to string, kept, covered int64) {
	if covered == 0 {
		return
	}

	reporter.Debugf("staging for %s: %s -> %s, keeping %d of %d bytes", dest, from, to, kept, covered)
}
