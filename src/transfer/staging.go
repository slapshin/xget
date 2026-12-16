package transfer

import (
	"context"
	"errors"
	"os"

	"xget/src/transfer/internal/segment"
	"xget/src/verified"
)

// partialSuffix names the file bytes are written to until they verify.
const partialSuffix = ".partial"

// staging owns the pair of files a transfer writes before its bytes verify:
// <dest>.partial and, for a segmented download, its .segments state file. The
// two belong together: a segmented .partial is pre-allocated, so its size says
// nothing about sequential progress, and single stream cannot resume it.
//
// Because every source of an entry delivers the same bytes (the cache key is
// the content hash), staging left by one transfer is valid for the next one.
type staging struct {
	partialPath string
}

func newStaging(dest string) staging {
	return staging{partialPath: dest + partialSuffix}
}

// openForSingleStream opens .partial for appending and returns the offset to
// resume from. A segmented leftover is discarded first and the download
// restarts from 0.
func (stage staging) openForSingleStream() (*os.File, int64, error) {
	if segment.HasState(stage.partialPath) {
		stage.discard()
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
		return nil, 0, err
	}

	return file, 0, nil
}

// commit verifies .partial and moves it to dest. A checksum mismatch discards
// the whole pair; any other failure keeps it for the next attempt.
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

// discard removes both staging files, ignoring missing ones.
func (stage staging) discard() {
	os.Remove(stage.partialPath)
	segment.RemoveState(stage.partialPath)
}
