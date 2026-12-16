# xget

xget puts a configured set of files onto local disk, each verified against a
known content hash. Bytes come from each file's origin or from a shared,
content-addressed cache.

## Work hierarchy

**Run**:
One invocation of xget over a merged set of config files, fetching every file
entry they list.
_Avoid_: download, session, job

**Fetch**:
Getting one file entry onto disk with its content hash verified, by whatever
sources it takes.
_Avoid_: download, file download

**Transfer**:
Moving one file entry's bytes from a single source, including every attempt
made against that source. A fetch has one transfer, or two when a cache
transfer fails and the origin takes over.
_Avoid_: download, job

**Attempt**:
One try at a transfer. A failed attempt is followed by another until the
attempt limit is reached.
_Avoid_: retry (a retry is any attempt after the first)

**Attempt limit**:
The most attempts a transfer may make, the first try included. A limit of 3
means one try and at most two retries.
_Avoid_: retries, retry count

**Segment**:
One byte range of a file, moved independently of and alongside the other
ranges within an attempt.
_Avoid_: chunk, part, range

**Staging**:
The files an attempt writes before its bytes verify: `<dest>.partial` and, for
a segmented attempt, its `.segments` progress file, which together record
which byte ranges are already covered. Staging outlives a failed attempt or
transfer, and the next one (from any source, since all deliver the same bytes)
resumes from the covered ranges it can use, whatever strategy or segment count
wrote them (ADR 0003). A checksum mismatch discards it.
_Avoid_: temp file, partial (alone)

**Segment resume**:
Picking a failed segment back up from the last byte written, without ending
the attempt it belongs to. A segment gets a limited number of resumes; running
out of them fails the attempt.
_Avoid_: segment attempt, segment retry

**Permanent error**:
A failure another attempt would repeat, such as a 404, a 403 or an unknown
alias. It ends the transfer without further attempts or segment resumes, but
keeps staging; the fetch still moves on to the next source (ADR 0002).
_Avoid_: fatal error, non-retryable error

## Where bytes come from

**Origin**:
The location a file entry names as its home. The cache is never an origin.
_Avoid_: source, URL (when the cache is meant too)

**Source**:
Whatever a transfer reads bytes from: the origin or the cache.
_Avoid_: origin, backend

**Cache**:
A shared store holding file contents keyed by their content hash, consulted
before the origin.
_Avoid_: mirror

## Concurrency

**File concurrency**:
How many fetches in a run proceed at the same time.
_Avoid_: parallel downloads, parallelism (ambiguous with segments)
