# 1. A checksum mismatch ends the transfer

Date: 2026-12-16

## Status

Accepted. Points 1 and 2 are implemented in #12. Point 3 is implemented in #13.

## Context

Before #12, a transfer retried **every** failed attempt up to the attempt limit (`settings.retries`), checksum mismatch included. A mismatch discards the staging files (`.partial` and `.segments`), so each retry downloaded the whole file again.

A mismatch has two likely causes:

- **The configured hash is wrong.** Retrying the same source can never succeed and only costs bandwidth: up to `retries` full downloads, with backoff of up to 5m between them.
- **The source served bad bytes,** for example a corrupt cache object, or a server answering a Range request with 200 (#19). The same source is likely to serve the same bytes again, but another source may not.

The cache is keyed by content hash, and `Cache.Put` skips objects that already exist. A corrupt cache object therefore stays in the cache indefinitely, and every fetch of that entry hits it first.

## Decision

1. **A checksum mismatch ends the transfer.** `transfer.Run` makes no further attempt against that source. The staging files are discarded and the error wraps `verified.ErrChecksumMismatch`.
2. **Only a checksum mismatch and ctx cancellation end a transfer early.** Every other error is still retried up to the attempt limit. Ending early on permanent errors (HTTP 4xx, bad configuration) is a separate decision (#21).
3. **The fetch moves on to the next source after a mismatch.** A cache transfer that ends in a mismatch is logged as an error naming the content hash, and the origin then transfers from scratch. When the origin succeeds, the fetch **replaces** the cache object (`Cache.Replace`) instead of skipping it, so the corrupt object is repaired. A mismatch from the origin, which is the last source, fails the fetch.

## Consequences

- A wrong hash in the config fails after one full download per source, instead of `retries` downloads.
- A transient corruption from a single source is no longer retried against that source. The cache-to-origin fallback covers the common case.
- Cache repair overwrites an object whose bytes did not match its key. This is safe because the origin's bytes were just verified against the same hash.
