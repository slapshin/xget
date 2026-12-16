# 3. Staging coverage survives strategy and segment-count changes

Date: 2026-12-16

## Status

Accepted. Implemented in #20.

## Context

Staging is `<dest>.partial` plus, for a segmented attempt, its `.partial.segments` state. Until now the two were treated as an inseparable pair, which threw valid bytes away whenever the next attempt laid the file out differently:

1. **Segmented → single stream.** A later attempt can pick single stream: a probe or `GetSize` fails, the size is below `segment_min_size`, the source is not a `RangeSource`, or `single_stream: true`. Single stream deleted both files.
2. **Single stream → segmented.** A single-stream `.partial` was ignored and the file restarted from 0, although its first N bytes were valid.
3. **`segments_per_file` changed.** The state was discarded when its segment count differed, and `.partial` was reused from 0.

The cache key is the content hash, so every source delivers the same bytes: the bytes are valid however they were written. Only the bookkeeping differs.

## Decision

1. **Staging is a set of covered byte ranges.** A single-stream `.partial` covers `[0, size)`. A segmented state covers `[Start, Start+Written)` of each segment, and the whole of each done segment. Coverage is clipped to the real `.partial` size, so a truncated or missing `.partial` never counts bytes that are not on disk.
2. **Each strategy takes the part it can resume from.** Single stream keeps the longest covered prefix from offset 0: `.partial` is truncated to it and `.segments` is removed. Segmented lays out a fresh state for the configured count, and each segment resumes from the coverage that runs without a gap from its start. A new `segments_per_file` is respected.
3. **Staging owns the conversion.** `src/transfer` (`staging.go`, `coverage.go`) works out the coverage and builds the starting `segment.State`. `segment.NewDownloader` takes that state and no longer decides what to reuse.
4. **Untrusted bookkeeping is still discarded.** A state for another total size, an unreadable state, or a single-stream `.partial` longer than the file says that something is wrong, not which bytes are good. Staging is discarded, as it is after a checksum mismatch (ADR 0001). These checks need the probed size. Single stream makes them too when the probe ran and only the strategy choice fell back (size below `segment_min_size`, ranges not accepted); when the size is unknown it trusts any readable state, a `.partial` past the end of the file is caught by the 416 handling, and a state for other content survives until the checksum mismatch discards it.
5. **The order of writes keeps staging readable.** A segmented attempt saves its state before pre-allocating `.partial`, `discard` removes `.partial` before the state, and conversion to single stream truncates `.partial` before removing the state. A `.partial` without a state file is therefore always a plain prefix.

## Consequences

- No layout change ever loses more than before, and the common cases lose nothing: single stream → segmented and an unchanged layout keep every covered byte.
- Accepted loss: segmented → single stream keeps only the prefix, so done segments after the first gap are downloaded again. This mostly hits a probe that fails once mid-run. Failing the attempt instead, to retry segmented, was rejected: it would change "any probe failure falls back to single stream".
- Accepted loss: a re-split keeps only coverage that runs from a new segment's start, so covered bytes that start inside a new segment's gap are downloaded again.
- A conversion is logged as one debug line naming the old and new layout and the bytes kept.
- The checksum still decides: bytes kept by mistake fail `verified.Commit`, which discards staging.
