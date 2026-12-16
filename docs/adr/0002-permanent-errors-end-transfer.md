# 2. A permanent error ends the transfer

Date: 2026-12-16

## Status

Accepted. Implemented in #21.

## Context

After ADR 0001, a transfer still retried every error other than a checksum mismatch and ctx cancellation, up to the attempt limit (`settings.retries`) with backoff of up to 5m between attempts. Inside a segmented attempt, each segment also made two segment resumes before failing it.

Many errors give the same answer on every attempt:

- an HTTP 404, 403 or 401 from the origin;
- S3 `NoSuchKey`, `NoSuchBucket`, `AccessDenied` or rejected credentials;
- an unsupported URL scheme, an unknown alias or an unparseable `s3://` URL, which fail when the source is created at the start of every attempt.

Retrying them only delays the failure. A 404 on a segmented attempt cost up to (1 + 2 resumes) × attempt limit requests per segment.

## Decision

1. **Sources mark permanent errors.** A permanent error wraps `storage.ErrPermanent`, joined with its cause (`fmt.Errorf("%w: %w", ErrPermanent, cause)`), so `errors.As` still reaches the underlying error. Only the `storage` package classifies errors; `transfer` and `segment` check `errors.Is` and know nothing of HTTP or S3.
2. **The rule is the HTTP status.** Every 4xx is permanent except 408 (request timeout), 429 (too many requests) and 416, which keeps its own `ErrRangeNotSatisfiable` handling. Every 5xx and every error without a response (connection reset, timeout) stays transient. S3 errors follow the same rule, using the status of the S3 response. An unsupported scheme, an unknown alias and an unparseable `s3://` URL are permanent. A failure to load the AWS config is not.
3. **A permanent error ends the transfer.** `transfer.Run` makes no further attempt, prints no "retrying" line and does not prefix the error with the attempt count. `downloadSegment` makes no further segment resume, which fails the attempt.
4. **Staging is kept.** A 404 or 403 says nothing about the bytes already downloaded, unlike a checksum mismatch.
5. **The fetch is unchanged.** A permanent error on the cache transfer moves on to the origin. A permanent error on the origin, which is the last source, fails the fetch. Other fetches in the run continue.

The size probe still ignores its errors: it falls back to single stream, which meets the same error once and ends the transfer.

## Consequences

- A missing or forbidden file fails after one request, or one per segment, instead of after every attempt and its backoff.
- A cache object deleted after `Cache.Has` reported it costs one request before the origin takes over.
- A misclassified error ends a transfer that a later attempt might have completed. 408 and 429 are excluded for that reason. A server answering a transient condition with another 4xx would need a new exception here.
- A bad alias or scheme still fails only when its fetch starts. Rejecting those when the config is validated is tracked in #29.
