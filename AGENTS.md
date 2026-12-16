# AGENTS.md

## Project Overview

Domain vocabulary (run, fetch, transfer, attempt, segment resume, origin vs source) is
defined in `GLOSSARY.md`; use those terms in code, logs and docs.

xget is a parallel file downloader with caching capabilities. It downloads files from HTTP/HTTPS and S3-compatible storage (including MinIO), with support for:

- Parallel downloads with configurable concurrency
- Download resumption from partial files
- SHA256 checksum verification
- S3-based caching layer
- Retry mechanism with exponential backoff

## Building and Development

```bash
# Build binary (outputs to bin/xget)
make build

# Run tests (-race, writes coverage.out; CI runs exactly this target)
make test

# Run a single test
go test -race -run TestName ./src/transfer

# Run linter (golangci-lint, 5m timeout; requires the version in .golangci-lint-version)
make lint

# Update dependencies
make go-update   # go get -u ./...
make go-tidy     # go mod tidy -v

# Run directly
./bin/xget config.yaml

# Build Docker image (stamps version/commit/date; plain `docker build` stamps dev/unknown)
make docker
```

**CI gating:** `.github/workflows/test.yml` (`make test` + golangci-lint) is a reusable
workflow; `ci.yml`, `release.yml` and `docker.yml` call it and their build/publish jobs
`needs:` it, so nothing is released or pushed to ghcr.io from a commit that fails checks.

**golangci-lint version:** pinned in `.golangci-lint-version`, the single source: CI reads it
through the action's `version-file`, and `make lint` stops when the installed version differs.
Bump it deliberately: edit that file, install the new version, run `make lint`, fix the new
findings and open a PR with both.

**Before committing:** always run `make lint` — 33 linters are active (see `.golangci.yml`). Common violations: `wsl_v5` blank-line rules, `godot` missing period on block comments, `lll` line length.

**After changing imports:** run `go mod tidy` to keep direct/indirect dependency sections correct.

**Module layout:** the module is named `xget` and the `main` package lives in `src/`, so the
build target is `xget/src` (not `./src`) and internal imports are `xget/src/...`.

`AGENTS.md` at the repo root carries the same gotchas for non-Claude agents — keep it in
sync when changing anything documented in both.

## Configuration

The application uses YAML config files (see `config.yaml.template` for full example):

- **aliases**: Storage endpoint configurations (S3/MinIO)
- **cache**: Optional S3-based caching layer
- **settings**: Download behavior (parallel, retries, retry_delay, debug, debug_interval, full_verify)
- **files**: List of files to download with URLs, destinations, and SHA256 checksums

Several config files can be passed (`xget a.yaml b.yaml`); `LoadMultiple` merges them
left-to-right: aliases override per name, cache/settings override per field but only with
non-zero/non-empty values (a later `0` never resets an earlier value), and files accumulate.
Defaults and validation run once, after merging.

Every file entry requires `url`, `dest`, and `sha256` — config validation (`src/config/config.go`) rejects entries missing any of them, so test configs need a dummy `sha256`.

Config supports environment variable expansion using `${VAR_NAME}` syntax in:

- Alias credentials and configuration fields
- Cache enabled flag
- File destination paths

Unset `${VAR}` references are left as the literal `${VAR}` text (not emptied) — see `expandEnvVars` in `src/config/env.go`. A masked credential showing a `}` tail usually means its env var wasn't exported.

## Architecture

### Storage Abstraction (`src/storage/`)

The `Source` interface abstracts download sources:

- **HTTPSource**: Downloads from HTTP/HTTPS URLs with Range request support.
  `Download(offset)` and `DownloadRange` always return bytes starting at the
  requested offset (contract on `Source.Download`): Cloudflare answers a Range
  request on a cold cache miss with 200 and the full body, so the prefix is
  skipped; a 206 starting elsewhere fails the attempt.
  Deliberately HTTP/1.1-only (like `curl --http1.1`): Cloudflare R2 resets
  multiplexed HTTP/2 streams under concurrent range load. Do not re-enable
  HTTP/2 or remove the `TLSClientConfig.NextProtos = ["http/1.1"]` scrub —
  `Transport.Clone()` of `http.DefaultTransport` leaves "h2" in the cloned
  ALPN list, so disabling `TLSNextProto` alone is NOT enough (servers still
  negotiate h2 → "malformed HTTP response"). Regression test:
  `TestHTTPSourceUsesHTTP1AgainstHTTP2Server`.
- **S3Source**: Downloads from S3/MinIO using AWS SDK v2
  - Parses URLs as `s3://alias/path` where alias references a configured storage endpoint
  - Supports path-style URLs (required for MinIO)
  - Handles optional key prefixes from alias configuration
  - Uses the AWS SDK default HTTP client, which offers h2 in ALPN. Works with
    R2 today only because `r2.cloudflarestorage.com` offers http/1.1-only; if
    HTTP/2 errors ever appear on `s3://` aliases, force HTTP/1.1 in
    `createS3Client` the same way.

### Download Manager (`src/downloader.go`)

Runs the **fetches** of a run (worker pool, a semaphore sized by `settings.parallel`).
Each fetch:

1. `verified.Check` — skip when dest already holds the content (trusts the `.xget`
   sidecar when size and mtime are unchanged)
2. `fetch` runs `transfer.Run` over `candidates()` in order — the cache (if enabled and
   `Has` the hash), then the origin — stopping at the first success or on ctx cancel.
   Any other failure, including a cache checksum mismatch or a permanent error, moves to
   the next candidate;
   the origin's failure fails the fetch.
3. after an origin transfer, upload to the cache: `Put`, or `Replace` when the cache
   transfer ended in a checksum mismatch, to repair the corrupt object (`docs/adr/0001`)

`candidate` (private) pairs a `transfer.Request` with `fromCache`, so `transfer` never
knows about the cache.

`transferOptions` maps `config.Settings` onto `transfer.Options`; `downloader.go` never
touches `.partial`, `.segments` or the `segment` package.

### Transfer (`src/transfer/`)

`transfer.Run(ctx, Request, Options, reporter)` moves one entry's bytes from one source,
all attempts included, and commits them through `verified.Commit`. On success no staging
remains; on error staging is kept for the next run or source, except after a checksum
mismatch.

- **transfer.go**: `Request`, `Options` and the attempt loop. `Request.NewSource` is called
  once per attempt, so state cached by a source never carries over.
- **attempt.go**: one attempt — the strategy choice (segmented only when `Segments > 1`,
  the source is a `RangeSource`, the size probe succeeds and reaches `SegmentMinSize`, and
  `AcceptsRanges`; any probe failure falls back to single stream) and the single-stream
  copy.
- **staging.go** / **coverage.go**: the private `staging` helper owns `.partial` and
  `.segments` and reads them as a `coverage` (sorted covered byte ranges, `docs/adr/0003`).
  Single stream truncates `.partial` to the prefix covered from 0 and drops `.segments`;
  segmented builds a fresh `segment.State` for the configured count, seeding each segment
  from the coverage that runs without a gap from its start. Staging is discarded only
  when its bookkeeping can't be trusted (state for another size, unreadable state, a
  single-stream `.partial` longer than the file — checked only by segmented attempts,
  which know the probed size) and on a checksum mismatch; coverage is
  clipped to the real `.partial` size. Commit removes `.segments` on success.
- **internal/segment/**: splits one file into N byte ranges downloaded in parallel
  (`NewDownloader(source, state, ...).Download`). It takes the starting `State` from
  staging and never decides what to reuse; it saves that state before pre-allocating
  `.partial` (so a `.partial` without `.segments` is always a plain prefix), then persists
  per-segment progress (`Written`, saved on a 1s throttle plus a final flush) so an
  interrupted attempt resumes mid-segment. `HasState`/`ReadState`/`RemoveState` are the
  only way staging reaches that file.

Retries happen at two levels, both with capped exponential backoff from `src/backoff/`:
**attempts** of a whole transfer (`transfer.Run`; `settings.retries` is the attempt
limit, first try included; `retry_delay` doubles per attempt up to 5m) and **segment
resumes** inside one attempt (`downloadSegment`; 2 resumes, 1s doubling up to 30s), which
continue a failed segment from its last written byte. A checksum mismatch or ctx
cancellation ends the transfer without further attempts (`docs/adr/0001`).

A **permanent error** (`storage.ErrPermanent`, `docs/adr/0002`) ends the transfer too,
and stops segment resumes, but keeps staging. Only `src/storage` classifies errors:
HTTP and S3 responses with a 4xx status other than 408, 416 and 429, an unsupported
scheme, an unknown alias and an unparseable `s3://` URL. 5xx and errors without a
response stay transient. The fetch still moves on to the next candidate.

Switching between segmented and single stream, or changing `segments_per_file`, keeps
the covered bytes (`docs/adr/0003`). Accepted loss: single stream keeps only the prefix
from 0 (done segments after the first gap are re-downloaded), and a re-split loses
covered bytes that start inside a new segment's gap.

A resume range at or past the end of the file (416, or S3 `InvalidRange`) wraps
`storage.ErrRangeNotSatisfiable`: single stream then discards staging and the next
attempt restarts from 0. A 416 whose `Content-Range: bytes */N` equals the offset means
`.partial` is already complete, so `Download` returns an empty body and commit verifies it. This
is the one failed cache transfer that does not leave staging for the origin.

### Output Layer (`src/output/`)

All user-facing output goes through the `output.Reporter` interface — nothing in the
download path writes to stdout/stderr directly:

- **reporter.go**: `Reporter` (`NewTracker`, `Logf`, `Debugf`, `Errorf`, `Wait`) and `Tracker` (`io.Writer` + `SetCurrent`/`Finish`/`Abort`) interfaces.
- **bar.go**: `NewBarReporter(ctx, out)` — mpb progress bars; `Debugf` is a no-op. `Logf` routes through the mpb container only while bars are active, because a container with no bars silently discards writes.
- **debug.go** / **stats.go**: `NewDebugReporter(out, errOut, interval)` — no bars, timestamped lines only, plus a stats line per running transfer (and a totals line for several) every `interval`.

Debug mode is resolved in `applyDebugSettings` (`src/main.go`) from three sources, in
increasing order of precedence: `settings.debug` in the config, the `XGET_DEBUG` env var
(which also disables debug when set to a falsy value) and the `-debug`/`--debug` flag.
`settings.debug_interval` (default 5s, floored at 100ms) sets the stats cadence. `Tracker.Abort()` must be
deferred right after creating a tracker, or the bar container's `Wait` blocks forever on
error paths.

### Redaction (`src/redact/`)

`redact.Secret()` masks a credential (keeps the last 4 chars) and `redact.URL()` masks
any `user:password` embedded in a URL. Every place that prints a file URL — config dump,
debug lines, retry errors, the final failure summary and `storage.NewSource`'s
unsupported-scheme error — must go through `redact.URL()`, so output stays safe to paste
into a log.

### Cache Layer (`src/cache.go`)

S3-based caching using SHA256 hash as the key:

- `Has()`: Reports whether the content hash is present in the cache
- `NewSource()`: Builds a `storage.Source` for the cached object
- `Put()`: Uploads a verified file, skipping hashes the cache already holds
- `Replace()`: Uploads unconditionally, to repair an object whose bytes do not match
  its key (`docs/adr/0001`)
- Deduplicates downloads across configurations by content hash

`Cache` talks to its backing store only through the private `objectStore` interface
(`Exists`, `Upload`, `Source` by key). `NewCache` wires `s3ObjectStore`, which builds one
`storage.S3Bucket` (one S3 client) on first use and shares it (a failed build is retried);
tests in `cache_test.go` build `Cache` from `fakeStore`, an in-memory store whose
`memSource` supports ranges and, like S3, fails a missing object on read, not on open.

`Put` and `Replace` run `verified.Check` on the file before uploading and refuse a
mismatch: the cache is shared and keyed by content, so unverified bytes would poison
every later fetch. A freshly committed file has a matching sidecar, so this is a stat,
not a re-hash.

The cache does **not** implement its own transfer loop. `Cache` only locates the
object; the fetch (`src/downloader.go`) then runs it through the same
`transfer.Run` as an origin download, so cache hits get segmented parallel
ranges, `.partial`/`.segments` resume and the configured retries. Cache transfers
are labelled with `cacheLabelPrefix` (`[cache] `) in progress and debug output.

Because the cache key is the content hash, a cache transfer and an origin download
of the same entry produce identical bytes — so a failed cache transfer leaves its
staging in place and the origin resumes from it. After a cache checksum mismatch the
staging is gone and the origin starts from 0.

### Config System (`src/config/`)

- **types.go**: Config structure definitions
- **config.go**: YAML parsing, validation, defaults
- **env.go**: Environment variable expansion in alias credentials and file destination paths

### Partial Download Support

Bytes land in **staging** (`GLOSSARY.md`) — `<dest>.partial`, plus `.partial.segments`
for segmented attempts — owned by `src/transfer/staging.go`:

- Existing staging is resumed using Range requests, whichever strategy wrote it
- Only renamed to dest after its checksum matches (`verified.Commit`)
- Failed attempts and transfers keep staging for the next one; a checksum mismatch
  discards it

### Verified Destination (`src/verified/`)

Everything about "dest holds the content for hash X" lives behind two functions; the
sidecar format and hashing helpers are private to the package, which has no output
dependency:

- `Check(ctx, dest, sha256, fullVerify) (Outcome, error)` — `Absent`, `Mismatch`
  (sidecar removed), `Trusted` (sidecar matched, not re-hashed) or `Rehashed` (fresh
  sidecar written). A directory at `dest` is an error. The caller logs the "trusting"
  debug line on `Trusted`.
- `Commit(ctx, partial, dest, sha256)` — hashes `partial`, renames it to `dest` and records
  the sidecar. On mismatch `partial` is removed and the error wraps
  `verified.ErrChecksumMismatch` (`errors.Is`). A cancelled ctx stops hashing and keeps
  `partial`.

After a file passes SHA256 verification (fresh download, cache hit, or a full re-hash of
an existing file), `<dest>.xget` records `{sha256, size, mtime_ns}`. On later runs
`Check` skips re-hashing when the sidecar's hash equals the configured one and
size/mtime are unchanged — so a 20 GB file isn't re-read on every run. The sidecar is
written *after* the rename to `dest`, since it records dest's mtime. Missing, corrupt or
unwritable sidecars just fall back to a full hash. The sidecar
records the `FileInfo` taken *before* hashing (so edits during hashing aren't blessed) and
is written via temp file + rename (atomic, never follows a symlink at `<dest>.xget`).
Config validation rejects a `dest` equal to another entry's `dest + ".xget"`. `settings.full_verify: true` ignores
sidecars and always re-hashes (a same-size in-place edit that restores mtime is the one
case the quick check can't catch).

## Key Dependencies

- **Progress bars**: `github.com/vbauerster/mpb/v8` — used in `src/output/bar.go` only. Do NOT add `schollz/progressbar` (removed).
- **S3 client**: `github.com/aws/aws-sdk-go-v2` family.
- **YAML parsing**: `gopkg.in/yaml.v3`.

## Test Coverage

Tested:

- `src/config/` — comprehensive (config parsing, merging, env expansion)
- `src/transfer/` — `transfer.Run` only (`transfer_test.go`, `permanent_test.go`):
  segmented vs single stream, single-stream and segmented resume, coverage kept across
  strategy and segment-count changes, untrusted staging discarded, retry after a
  mid-body failure, a mismatch ending the
  transfer, ctx cancel during backoff, permanent errors ending the transfer and
  transient statuses still retried; `coverage.go` table tests (`coverage_test.go`)
- `src/transfer/internal/segment/` — state and download tests (`state_test.go`, `download_test.go`)
- `src/output/` — bar/debug reporter behaviour, stats formatting
- `src/redact/` — credential and URL masking
- `src/backoff/` — delay growth, cap and cancellable wait
- `src/main.go` — debug mode resolution and argument parsing (`main_test.go`)
- `src/generate.go` — full table-driven tests
- `src/downloader.go` — `Download` end to end (`downloader_test.go`): fresh download,
  verified skip, stale dest replaced, checksum mismatch
- `src/verified/` — `Check`/`Commit`: sidecar trust, stale size/mtime, `fullVerify`,
  mismatch, unwritable or symlinked sidecar, cancellation (`verified_test.go`)
- `src/storage/http.go` — HTTP/1.1 enforcement and range requests (`http_test.go`)
- fetch (`src/downloader.go`) — through `Download` with an httptest origin and the fake
  cache (`fetch_test.go`): cache hit, miss and upload, origin resuming a failed cache
  transfer's staging, corrupt cache object replaced, origin mismatch, cancel
- `src/cache.go` — `Has`/`Put`/`Replace`/`NewSource` against the fake store, refusal to
  upload unverified bytes, one S3 client per store and retry of a failed build (`cache_test.go`)

- `src/storage/` — permanent-error classification for HTTP, S3 and `NewSource`
  (`permanent_test.go`), S3 `Download` against an httptest server (`s3_test.go`)

`src/storage/s3.go` has no tests for `Upload`, `Exists` or client construction; when
touching those, consider adding tests.

## Output / Logging

Download-path output goes through `output.Reporter` (see Output Layer above): `Logf` for
messages the user always needs, `Debugf` for source/segment detail shown only in debug mode,
`Errorf` for failures. Startup banner, config dump and the final summary in `src/main.go` /
`src/configprint.go` still use plain `fmt.Printf` / `fmt.Fprintf(os.Stderr, ...)`; there is no
structured logger. The `go-codestyle.md` rule about `logrus.FieldLogger` describes the desired
direction but is not yet implemented. Do not add logrus to new code without a broader refactor plan.

## Code Style

See `.claude/rules/go-codestyle.md` for detailed guidelines. Key points:

- Wrap errors with context using `fmt.Errorf("...: %w", err)`
- Use `errors.Is()` and `errors.As()` for error comparison
- Accept `context.Context` as first parameter where applicable
- Use lowercase in log messages
- Prefer singular package names
- Always use `any` instead of `interface{}`

## Commit Guidelines

See `.claude/rules/commit-messages.md` for format. Summary:

- Format: `<type>: <subject>` (types: feat, fix, refactor, perf, test, docs, build, ci, chore)
- Imperative mood, lowercase, no period, max 50 chars
- Example: `feat: add retry mechanism for failed downloads`

## Agent skills

### Issue tracker

Issues are tracked in GitHub Issues for `slapshin/xget` via the `gh` CLI. See `docs/agents/issue-tracker.md`.

### Triage labels

Default five-role vocabulary (`needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`). See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: `GLOSSARY.md` and `docs/adr/` at the repo root. See `docs/agents/domain.md`.

## Subagents

Use these subagents automatically when the situation matches — no need to ask.

| Agent              | When to use                                                                          |
| ------------------ | ------------------------------------------------------------------------------------ |
| `go-reviewer`      | After writing or modifying any Go file — review against codestyle rules              |
| `security-auditor` | When auth, key handling, command execution, or config parsing is touched             |
| `test-runner`      | When asked to run tests or when a test failure needs to be diagnosed and fixed       |
| `lint-runner`      | After writing or modifying any Go file — run `make lint` and fix any reported issues |
