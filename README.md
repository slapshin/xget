# xget

A high-performance parallel file downloader with caching capabilities for HTTP/HTTPS and S3-compatible storage.

## Features

- **Parallel Downloads** - Configurable concurrent downloads with worker pool pattern
- **Segmented Downloads** - Split large files into multiple segments downloaded in parallel for faster throughput
- **Download Resumption** - Automatically resume interrupted downloads from partial files, including per-segment resume for segmented downloads
- **SHA256 Verification** - Built-in checksum validation for integrity assurance
- **S3 Caching Layer** - Content-addressable cache to deduplicate downloads
- **Retry Mechanism** - Exponential backoff with configurable retry attempts
- **Multi-Source Support** - Download from HTTP/HTTPS and S3/MinIO endpoints
- **Progress Tracking** - Real-time progress bars for visual feedback
- **Graceful Shutdown** - Signal handling (SIGINT/SIGTERM) for clean interruption
- **Environment Variables** - Support for credential management via environment variables

## Installation

### Download Pre-built Binaries

Download the latest release for your platform from the [releases page](https://github.com/slapshin/xget/releases):

- **Linux**: `xget-linux-amd64.tar.gz`, `xget-linux-arm64.tar.gz`, `xget-linux-arm.tar.gz`
- **macOS**: `xget-darwin-amd64.tar.gz`, `xget-darwin-arm64.tar.gz`
- **Windows**: `xget-windows-amd64.exe.zip`, `xget-windows-arm64.exe.zip`

Extract and run:

```bash
# Linux/macOS
tar xzf xget-linux-amd64.tar.gz
chmod +x xget-linux-amd64
./xget-linux-amd64 config.yaml

# Windows (PowerShell)
Expand-Archive xget-windows-amd64.exe.zip
.\xget-windows-amd64.exe config.yaml
```

### From Source

```bash
# Clone the repository
git clone <repository-url>
cd xget

# Build the binary
make build

# Binary will be available at ./bin/xget
./bin/xget config.yaml
```

### Using Docker

```bash
# Build the image (stamps version, commit and build date)
make docker

# Run with config file
docker run -v $(pwd)/config.yaml:/config.yaml xget /config.yaml
```

### Requirements

- Go 1.26.0 or higher

## Usage

### Download Files

```bash
xget [-debug] <config.yaml>
```

The tool takes one or more arguments - paths to YAML configuration files that define:

- Storage endpoints (aliases)
- Cache configuration
- Download settings
- List of files to download

```bash
# Multiple configs can be passed; they are merged in order
xget base.yaml overrides.yaml
```

### Debug Output

```bash
xget -debug config.yaml

# or without touching the command line
XGET_DEBUG=1 xget config.yaml
```

Debug mode replaces the progress bars with plain timestamped lines, which makes the output usable in CI logs and non-interactive terminals. It reports:

- the source each file comes from (cache, or the URL with the chosen mode: segmented with its segment count, or single stream with its resume offset)
- transfer stats for every running download every `debug_interval` (default 5s), plus a totals line when more than one download is running
- a completion line per file with the transferred size, duration and average speed
- every error as it happens: retried attempts, segment resumes and cache problems

Debug mode has three sources, in increasing order of precedence:

1. `settings.debug: true` in the config (supports `${VAR}` expansion like every other setting)
2. the `XGET_DEBUG` environment variable — any of `true`, `1`, `yes` (case-insensitive) enables it, and any other value disables it even when the config enabled it
3. the `-debug` / `--debug` flag, which always wins

`settings.debug_interval` controls how often stats are reported (default 5s, values below 100ms are raised to 100ms).

On startup, xget prints the effective merged configuration before downloading. Credentials are masked (only the last few characters are shown) and URL userinfo is redacted, so the output is safe to share in logs. Any unexpanded `${VAR}` placeholders are printed verbatim, making missing environment variables easy to spot.

### Generate Config from Directory

The `generate` command helps create configuration files by scanning an existing directory and computing SHA256 hashes for all files:

```bash
# Output to stdout
xget generate <directory>

# Write to file
xget generate <directory> -o output.yaml
```

**Example usage:**

```bash
# Scan downloads directory and generate config
xget generate ./downloads -o generated.yaml

# Preview generated config
xget generate ./myfiles
```

**Generated output format:**

```yaml
files:
- url: ""
  dest: file1.tar.gz
  sha256: e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855
- url: ""
  dest: subdir/file2.bin
  sha256: a1b2c3d4e5f6789012345678901234567890123456789012345678901234567890
```

The generate command:

- Recursively walks the directory tree
- Computes SHA256 hash for each regular file
- Uses relative paths from the base directory
- Outputs YAML with empty `url` fields (to be filled in manually)
- Preserves directory structure in file paths
- Skips directories, symlinks, and special files
- Prints warnings to stderr for inaccessible files

**Use cases:**

1. **Verify existing downloads** - Generate checksums to verify files downloaded outside xget
2. **Create download manifests** - Document file checksums before distribution
3. **Populate config templates** - Generate file entries and add URLs later

After generation, edit the config to add:

- URLs for each file
- Storage aliases (if using S3)
- Cache configuration
- Download settings (parallel, retries, etc.)

### Version Information

```bash
xget -version
# or
xget --version
```

Displays version, commit hash, and build timestamp.

## Configuration

Create a configuration file (see `config.yaml.template` for a complete example):

```yaml
# Storage aliases - define S3/MinIO endpoints
aliases:
  # AWS S3 example
  mycloud:
    endpoint: https://s3.amazonaws.com
    region: us-east-1
    bucket: my-bucket
    access_key: ""      # optional, falls back to AWS_ACCESS_KEY_ID env var
    secret_key: ""      # optional, falls back to AWS_SECRET_ACCESS_KEY env var

  # MinIO example with environment variable substitution
  minio:
    endpoint: https://minio.company.com
    bucket: artifacts
    access_key: ${MINIO_ACCESS_KEY}
    secret_key: ${MINIO_SECRET_KEY}
    no_sign_request: false   # optional, set true for anonymous/public buckets

  # Cache storage
  cache:
    endpoint: https://s3.amazonaws.com
    region: us-east-1
    bucket: download-cache
    prefix: files/      # optional key prefix

# Cache configuration
cache:
  alias: cache          # reference to alias defined above
  enabled: true

# Download settings
settings:
  parallel: 4           # max concurrent downloads (default: 4)
  retries: 3            # max attempts per transfer, first try included (default: 3)
  retry_delay: 5s       # first retry delay, doubles per attempt up to 5m (default: 5s)
  timeout: 10m          # per-download timeout (default: 10m)
  segments_per_file: 4  # parallel segments per large file (default: 4)
  segment_min_size: 10485760  # min file size for segmented download in bytes (default: 10MB)
  single_stream: false  # force single-stream download, disabling segmentation (default: false)
  debug: false          # raw output instead of progress bars (default: false)
  debug_interval: 5s    # stats reporting interval in debug mode (default: 5s, min: 100ms)
  full_verify: false    # always re-hash existing files, ignoring .xget sidecars (default: false)

# Files to download
files:
  # Download from S3 using alias
  - url: s3://mycloud/path/to/file1.tar.gz
    dest: ./downloads/file1.tar.gz
    sha256: abc123def456...

  # Download from MinIO
  - url: s3://minio/tools/file2.zip
    dest: /opt/tools/file2.zip
    sha256: def456ghi789...

  # Download from HTTP
  - url: https://example.com/file3.bin
    dest: ./downloads/file3.bin
    sha256: ghi789jkl012...
```

### Environment Variables

The configuration supports environment variable expansion using `${VAR_NAME}` syntax in:

- **Alias fields** - Endpoint, region, bucket, prefix, access key, secret key, and `no_sign_request`
- **Cache config** - The cache `alias` reference and `enabled` flag
- **Download settings** - `parallel`, `retries`, `retry_delay`, `timeout`, `segments_per_file`, `segment_min_size`, `single_stream`, `debug`, `debug_interval`, `full_verify`
- **File destination paths** - Customize download locations

Unset `${VAR}` references are left as the literal `${VAR}` text rather than being emptied, which surfaces missing exports instead of silently downloading to the wrong place.

**Example:**

```yaml
aliases:
  minio:
    access_key: ${MINIO_ACCESS_KEY}
    secret_key: ${MINIO_SECRET_KEY}

cache:
  alias: minio
  enabled: ${CACHE_ENABLED}  # "true", "1", "yes" for enabled

files:
  - url: https://example.com/file.tar.gz
    dest: ${DOWNLOAD_DIR}/file.tar.gz
    sha256: abc123...
```

**Cache enabled values:**

The `cache.enabled` field accepts the following truthy values (case-insensitive):

- `"true"`, `"TRUE"`
- `"yes"`, `"YES"`
- `"1"`

All other values (including empty string) are treated as false.

You can also omit `access_key` and `secret_key` fields to use standard AWS environment variables:

- `AWS_ACCESS_KEY_ID`
- `AWS_SECRET_ACCESS_KEY`

### URL Formats

**HTTP/HTTPS URLs:**

```yaml
url: https://example.com/path/to/file.tar.gz
```

**S3 URLs:**

```yaml
url: s3://alias/path/to/file.tar.gz
```

Where `alias` references a storage endpoint defined in the `aliases` section.

## How It Works

### Download Pipeline

1. **Check Existing File** - Verify if destination file exists with correct SHA256 hash (skip if valid; see [Verification Sidecar](#verification-sidecar))
2. **Try Cache** - Attempt to retrieve from cache by content hash (if cache enabled)
3. **Download from Source** - Download with retry logic and exponential backoff
4. **Verify Checksum** - Validate SHA256 hash against expected value
5. **Update Cache** - Upload to cache on successful download (if cache enabled)

### Segmented Downloads

For large files, xget splits the download into multiple segments that are fetched in parallel:

- Activated automatically when the file size meets the `segment_min_size` threshold (default: 10MB)
- Each file is divided into `segments_per_file` equal byte ranges (default: 4)
- All segments download concurrently using separate HTTP Range requests
- The full file is pre-allocated on disk, and each segment writes to its correct offset
- Segment completion state is persisted to a `.segments` file, enabling per-segment resume on interruption
- Falls back to single-stream download when the source doesn't support Range requests or the file is below the threshold
- Can be disabled entirely with `single_stream: true` (accepts `"true"`, `"1"`, `"yes"`, case-insensitive), forcing every file to download as a plain single stream

### Partial Downloads

Downloads are saved with a `.partial` suffix during transfer:

- Existing partial files are automatically resumed using HTTP Range requests
- Only renamed to final destination after successful checksum verification
- Failed downloads leave partial file intact for next retry attempt
- A checksum mismatch discards the partial file and is not retried against the same source

### Verification Sidecar

Re-hashing a large existing file on every run is expensive (a 20 GB file means reading 20 GB).
After a file is verified, xget writes a small `<dest>.xget` sidecar recording the hash together
with the file's size and modification time. On the next run, if the hash in the sidecar equals
the configured `sha256` and size and mtime are unchanged, the file is trusted without re-reading it
(the same quick check `rsync` uses). Otherwise it is fully re-hashed and the sidecar refreshed.

Set `full_verify: true` to ignore sidecars and always re-hash existing files.

### Caching Strategy

The S3-based cache uses SHA256 hash as the key for content-addressable storage:

- Prevents redundant downloads across different configurations
- Deduplicates files with identical content
- Transparently handles cache misses by falling back to source
- A cache transfer that fails partway hands its partial file to the source, which resumes from it
- A cache object whose content does not match its hash is reported, downloaded from source instead, and replaced
- Only files that verify against their hash are ever uploaded

## Examples

### Basic HTTP Download

```yaml
settings:
  parallel: 2

files:
  - url: https://releases.example.com/tool-v1.2.3.tar.gz
    dest: ./downloads/tool.tar.gz
    sha256: e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855
```

### S3 Downloads with Cache

```yaml
aliases:
  artifacts:
    endpoint: https://s3.amazonaws.com
    region: us-west-2
    bucket: build-artifacts

  cache:
    endpoint: https://s3.amazonaws.com
    region: us-west-2
    bucket: download-cache

cache:
  alias: cache
  enabled: true

settings:
  parallel: 4
  retries: 5
  retry_delay: 10s

files:
  - url: s3://artifacts/releases/app-v2.0.0.tar.gz
    dest: ./releases/app.tar.gz
    sha256: d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2
```

### MinIO with Environment Variables

```bash
# Set environment variables
export MINIO_ACCESS_KEY=myaccesskey
export MINIO_SECRET_KEY=mysecretkey

# Config file
cat > config.yaml <<EOF
aliases:
  minio:
    endpoint: https://minio.company.com
    bucket: artifacts
    access_key: ${MINIO_ACCESS_KEY}
    secret_key: ${MINIO_SECRET_KEY}

files:
  - url: s3://minio/binaries/tool.bin
    dest: ./tool.bin
    sha256: a1b2c3d4e5f6...
EOF

# Run xget
./bin/xget config.yaml
```

### Generate Config from Existing Files

Workflow for creating a download manifest from existing files:

```bash
# Step 1: Generate checksums from existing directory
xget generate ./my-downloads -o manifest.yaml

# Step 2: Edit generated file to add URLs and other config
cat manifest.yaml
```

Output:

```yaml
files:
- url: ""
  dest: app-v1.0.0.tar.gz
  sha256: a1b2c3d4e5f67890abcdef1234567890abcdef1234567890abcdef1234567890
- url: ""
  dest: tools/helper.bin
  sha256: fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210
```

```bash
# Step 3: Add URLs and complete the configuration
cat > config.yaml <<EOF
settings:
  parallel: 3

files:
  - url: https://releases.example.com/app-v1.0.0.tar.gz
    dest: app-v1.0.0.tar.gz
    sha256: a1b2c3d4e5f67890abcdef1234567890abcdef1234567890abcdef1234567890
  - url: https://cdn.example.com/tools/helper.bin
    dest: tools/helper.bin
    sha256: fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210
EOF

# Step 4: Use the config to download (or verify existing files)
xget config.yaml
```

## Development

### Building

```bash
# Build binary
make build

# Run linter (requires the golangci-lint version pinned in .golangci-lint-version)
make lint

# Update dependencies
make go-update
make go-tidy
```

### Project Structure

```text
xget/
├── src/
│   ├── main.go              # Application entry point
│   ├── downloader.go        # Core download orchestration
│   ├── cache.go             # S3-based caching layer
│   ├── progress.go          # Progress bar wrapper
│   ├── generate.go          # Config generation from a directory
│   ├── configprint.go       # Effective-config printer (with masking)
│   ├── config/              # Configuration management
│   │   ├── config.go        # YAML loading and validation
│   │   ├── types.go         # Config structures
│   │   └── env.go           # Environment variable expansion
│   ├── verified/            # SHA256 verification and .xget sidecar
│   ├── transfer/            # One entry's bytes from one source, all attempts
│   │   ├── transfer.go      # Run: attempt loop with backoff
│   │   ├── attempt.go       # Segmented vs single-stream choice
│   │   ├── staging.go       # .partial / .segments pair
│   │   └── internal/segment/ # Parallel segment download and state persistence
│   └── storage/             # Download source abstractions
│       ├── storage.go       # Source interface
│       ├── http.go          # HTTP/HTTPS implementation
│       └── s3.go            # S3/MinIO implementation
├── Makefile                 # Build commands
├── Dockerfile               # Docker build
├── config.yaml.template     # Configuration example
├── .golangci.yml           # Linter configuration
└── .golangci-lint-version  # golangci-lint version used by CI and make lint
```

### Testing

```bash
# Run tests with race detector
go test -race ./...

# Run tests with coverage
go test -coverprofile=coverage.out ./...
go tool cover -html=coverage.out
```

### Code Style

The project follows strict Go coding standards. See `.claude/rules/go-codestyle.md` for detailed guidelines:

- Use `errors.Is()` and `errors.As()` for error comparison
- Wrap errors with context using `fmt.Errorf("...: %w", err)`
- Accept `context.Context` as first parameter where applicable
- Use lowercase in log messages
- Prefer singular package names
- Always use `any` instead of `interface{}`

### Commit Messages

Follow conventional commit format. See `.claude/rules/commit-messages.md` for guidelines:

```md
<type>: <subject>

Types: feat, fix, refactor, perf, test, docs, build, ci, chore
```

Examples:

```text
feat: add retry mechanism for failed downloads
fix: handle nil pointer in download manager
refactor: simplify error handling in S3 source
```

## Architecture

### Storage Abstraction

The `Source` interface abstracts download sources:

```go
type Source interface {
    Download(ctx context.Context, offset int64) (io.ReadCloser, int64, error)
    GetSize(ctx context.Context) (int64, error)
}
```

Sources that support parallel segmented downloads additionally implement `RangeSource`:

```go
type RangeSource interface {
    Source
    DownloadRange(ctx context.Context, start, end int64) (io.ReadCloser, error)
    AcceptsRanges(ctx context.Context) (bool, error)
}
```

**Implementations:**

- **HTTPSource** - Downloads via HTTP/HTTPS with Range request support
- **S3Source** - Downloads from S3/MinIO using AWS SDK v2

### Download Manager

The downloader uses a worker pool pattern with semaphore channel to limit concurrency:

- Processes files in parallel up to configured limit
- Automatically uses segmented downloads for large files when the source supports Range requests
- Falls back to single-stream download for small files or sources without Range support
- Handles partial file resume with `.partial` suffix
- Implements retry logic with exponential backoff
- Propagates context cancellation for graceful shutdown

### Cache Layer

S3-based content-addressable cache:

- `Get(hash)` - Retrieves file from cache by SHA256 hash
- `Put(hash, file)` - Uploads successfully downloaded file to cache
- Transparent fallback to source on cache miss

## Dependencies

- **AWS SDK for Go v2** - S3/MinIO operations
- **mpb/v8** (`github.com/vbauerster/mpb/v8`) - Terminal progress bars
- **yaml.v3** - Configuration parsing

Full dependency list in `go.mod`.

## Exit Codes

- `0` - All downloads completed successfully
- `1` - One or more downloads failed or configuration error

## Contributing

Contributions are welcome. Please:

1. Follow the code style guidelines in `.claude/rules/go-codestyle.md`
2. Use conventional commit messages per `.claude/rules/commit-messages.md`
3. Ensure all tests pass and linter is clean
4. Add tests for new functionality

## Release Process

### For Maintainers

Creating a new release is automated through GitHub Actions.

#### Create and Push Tag

Releases follow [Semantic Versioning](https://semver.org/):

- **Major** (`v2.0.0`) - Breaking changes
- **Minor** (`v1.1.0`) - New features, backward compatible
- **Patch** (`v1.0.1`) - Bug fixes, backward compatible

```bash
# Create annotated tag
git tag -a v0.2.0 -m "v0.2.0"

# Push tag to trigger release workflow
git push origin v0.2.0
```

## License

[Add license information here]
