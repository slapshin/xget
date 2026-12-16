package transfer

import (
	"cmp"
	"slices"

	"xget/src/transfer/internal/segment"
)

// byteRange is a half-open range [start, end) of staging that holds source
// bytes.
type byteRange struct {
	start int64
	end   int64
}

// coverage is the set of byte ranges staging already holds, sorted, with
// touching ranges merged. Every source of an entry delivers the same bytes, so
// coverage stays valid whichever strategy wrote it; each strategy takes the
// part it can resume from (ADR 0003).
type coverage []byteRange

// coverageOfPrefix is the coverage of a single-stream .partial of size bytes.
func coverageOfPrefix(size int64) coverage {
	if size <= 0 {
		return nil
	}

	return coverage{{start: 0, end: size}}
}

// coverageOfState is the coverage a segmented state records, limited to the
// fileSize bytes actually on disk. Counters out of range cover nothing.
func coverageOfState(state *segment.State, fileSize int64) coverage {
	limit := min(fileSize, state.TotalSize)
	ranges := make([]byteRange, 0, len(state.Segments))

	for _, seg := range state.Segments {
		written := seg.Written
		if seg.Done {
			written = seg.Size()
		}

		if seg.Start < 0 {
			continue
		}

		if written <= 0 {
			continue
		}

		if written > seg.Size() {
			continue
		}

		end := min(seg.Start+written, limit)
		if end > seg.Start {
			ranges = append(ranges, byteRange{start: seg.Start, end: end})
		}
	}

	return mergeRanges(ranges)
}

// covered returns the total number of bytes in the coverage.
func (cover coverage) covered() int64 {
	var total int64

	for _, current := range cover {
		total += current.end - current.start
	}

	return total
}

// prefix returns how many bytes run without a gap from offset 0: all that
// single stream can resume from.
func (cover coverage) prefix() int64 {
	return cover.runFrom(0, -1)
}

// toState lays out count fresh segments over totalSize bytes, each resuming
// from the coverage that runs without a gap from its start.
func (cover coverage) toState(totalSize int64, count int) *segment.State {
	state := segment.NewState(totalSize, count)

	for i := range state.Segments {
		seg := &state.Segments[i]
		seg.Written = cover.runFrom(seg.Start, seg.End+1)
		seg.Done = seg.Written == seg.Size()
	}

	return state
}

// runFrom returns how many bytes are covered without a gap from offset,
// stopping at limit unless limit is negative.
func (cover coverage) runFrom(offset, limit int64) int64 {
	for _, current := range cover {
		if current.start > offset {
			continue
		}

		if current.end <= offset {
			continue
		}

		end := current.end
		if limit >= 0 {
			end = min(end, limit)
		}

		return end - offset
	}

	return 0
}

func mergeRanges(ranges []byteRange) coverage {
	if len(ranges) == 0 {
		return nil
	}

	slices.SortFunc(ranges, func(left, right byteRange) int {
		return cmp.Compare(left.start, right.start)
	})

	merged := coverage{ranges[0]}

	for _, current := range ranges[1:] {
		last := &merged[len(merged)-1]
		if current.start <= last.end {
			last.end = max(last.end, current.end)

			continue
		}

		merged = append(merged, current)
	}

	return merged
}
