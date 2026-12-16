package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xget/src/config"
	"xget/src/output"
	"xget/src/storage"
	"xget/src/verified"
)

func TestFetch(t *testing.T) {
	content := []byte(strings.Repeat("abcdefghij", 200))
	key := hashOf(content)

	tests := []struct {
		name string
		// cached is the cache object under the content hash; nil means a miss.
		cached []byte
		// failAt breaks every cache read at that offset.
		failAt int64
		// existsErr makes the cache's existence check fail.
		existsErr error
		// sha256 defaults to the content hash; the cache object is stored
		// under it.
		sha256  string
		wantErr error
		// wantRanges are the Range headers the origin saw ("" for none);
		// nil means the origin was never asked.
		wantRanges  []string
		wantCached  []byte
		wantUploads int
		wantLog     string
	}{
		{
			name:       "cache hit serves the file from the cache",
			cached:     content,
			wantCached: content,
			wantLog:    "completed " + cacheLabelPrefix,
		},
		{
			name:        "cache miss downloads from the origin and uploads",
			wantRanges:  []string{""},
			wantCached:  content,
			wantUploads: 1,
		},
		{
			// Every cache attempt breaks at byte 500, so staging holds exactly
			// 500 bytes when the origin takes over.
			name:       "origin resumes from the staging a failed cache transfer left",
			cached:     content,
			failAt:     500,
			wantRanges: []string{"bytes=500-"},
			wantCached: content,
			wantLog:    "cache download for",
		},
		{
			name:       "cache check failure is treated as a miss",
			existsErr:  errStore,
			wantRanges: []string{""},
			wantLog:    "cache check for",
		},
		{
			name:        "corrupt cache object is replaced after the origin starts over",
			cached:      bytes.ToUpper(content),
			wantRanges:  []string{""},
			wantCached:  content,
			wantUploads: 1,
			wantLog:     "does not match its hash",
		},
		{
			name:       "origin mismatch fails the fetch",
			sha256:     hashOf([]byte("something else")),
			wantErr:    verified.ErrChecksumMismatch,
			wantRanges: []string{""},
		},
		{
			// The cache error wraps errSourceBroken; the fetch must report the
			// origin's mismatch instead.
			name:       "fetch fails with the origin error after both sources fail",
			cached:     content,
			failAt:     500,
			sha256:     hashOf([]byte("something else")),
			wantErr:    verified.ErrChecksumMismatch,
			wantRanges: []string{"bytes=500-"},
			wantCached: content,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			origin := newOriginServer(t, content)

			sha256Hash := test.sha256
			if sha256Hash == "" {
				sha256Hash = key
			}

			store := newFakeStore(nil)
			if test.cached != nil {
				store = newFakeStore(map[string][]byte{sha256Hash: test.cached})
			}

			store.failAt = test.failAt
			store.existsErr = test.existsErr

			dest := filepath.Join(t.TempDir(), "file.bin")
			cfg := &config.Config{
				Settings: testSettings(),
				Files:    []config.FileEntry{{URL: origin.URL, Dest: dest, SHA256: sha256Hash}},
			}

			logs := &syncBuffer{}
			reporter := output.NewDebugReporter(context.Background(), logs, logs, time.Hour)
			results := NewDownloader(cfg, &Cache{store: store}, reporter).Download(context.Background())

			assertError(t, results[0].Error, test.wantErr, false)

			if test.wantErr == nil {
				assertFileContent(t, dest, content)
			}

			ranges := origin.ranges()
			if !slices.Equal(ranges, test.wantRanges) {
				t.Errorf("origin ranges = %q, want %q", ranges, test.wantRanges)
			}

			got, _ := store.object(sha256Hash)
			if !bytes.Equal(got, test.wantCached) {
				t.Errorf("cache object: got %d bytes, want %d bytes", len(got), len(test.wantCached))
			}

			if store.uploadCount() != test.wantUploads {
				t.Errorf("uploads = %d, want %d", store.uploadCount(), test.wantUploads)
			}

			if !strings.Contains(logs.String(), test.wantLog) {
				t.Errorf("output does not contain %q:\n%s", test.wantLog, logs.String())
			}
		})
	}
}

func TestFetchStopsOnCancel(t *testing.T) {
	content := []byte(strings.Repeat("abcdefghij", 200))
	origin := newOriginServer(t, content)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The run is cancelled while the cache transfer is under way.
	store := newFakeStore(map[string][]byte{hashOf(content): content})
	store.onSource = cancel

	dest := filepath.Join(t.TempDir(), "file.bin")
	cfg := &config.Config{
		Settings: testSettings(),
		Files:    []config.FileEntry{{URL: origin.URL, Dest: dest, SHA256: hashOf(content)}},
	}

	logs := &syncBuffer{}
	reporter := output.NewDebugReporter(context.Background(), logs, logs, time.Hour)
	results := NewDownloader(cfg, &Cache{store: store}, reporter).Download(ctx)

	if !errors.Is(results[0].Error, context.Canceled) {
		t.Errorf("result error = %v, want context.Canceled", results[0].Error)
	}

	// Falling back would first report the cache failure.
	if strings.Contains(logs.String(), "cache download for") {
		t.Errorf("fetch fell back to the origin after cancel:\n%s", logs.String())
	}

	ranges := origin.ranges()
	if ranges != nil {
		t.Errorf("origin ranges = %q, want the origin never asked after cancel", ranges)
	}

	if store.uploadCount() != 0 {
		t.Errorf("uploads = %d, want 0", store.uploadCount())
	}
}

// originServer serves content with Range support and records the Range header
// of every GET ("" for a request without one).
type originServer struct {
	*httptest.Server

	mu        sync.Mutex
	requested []string
}

func newOriginServer(t *testing.T, content []byte) *originServer {
	t.Helper()

	server := &originServer{}
	server.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("Range")

		server.mu.Lock()
		server.requested = append(server.requested, header)
		server.mu.Unlock()

		start, ranged := parseOpenRange(header, len(content))
		if !ranged {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(content)))
			_, _ = w.Write(content)

			return
		}

		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(content)-1, len(content)))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(content)-start))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(content[start:])
	}))
	t.Cleanup(server.Close)

	return server
}

func (server *originServer) ranges() []string {
	server.mu.Lock()
	defer server.mu.Unlock()

	return slices.Clone(server.requested)
}

// parseOpenRange reads a "bytes=N-" header and reports whether it asks for a
// proper suffix of size bytes.
func parseOpenRange(header string, size int) (int, bool) {
	var start int

	_, err := fmt.Sscanf(header, "bytes=%d-", &start)
	if err != nil {
		return 0, false
	}

	if start <= 0 {
		return 0, false
	}

	return start, start < size
}

// syncBuffer collects reporter output; the debug reporter writes from its stats
// goroutine as well as from the fetch, so it needs its own lock.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (buffer *syncBuffer) Write(data []byte) (int, error) {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()

	return buffer.buf.Write(data)
}

func (buffer *syncBuffer) String() string {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()

	return buffer.buf.String()
}

func TestFetchVanishedCacheObjectFallsBackToOrigin(t *testing.T) {
	content := []byte(strings.Repeat("abcdefghij", 200))
	origin := newOriginServer(t, content)

	store := newFakeStore(map[string][]byte{hashOf(content): content})
	store.vanished = true

	var cacheAttempts atomic.Int64

	store.onSource = func() { cacheAttempts.Add(1) }

	dest := filepath.Join(t.TempDir(), "file.bin")
	cfg := &config.Config{
		Settings: testSettings(),
		Files:    []config.FileEntry{{URL: origin.URL, Dest: dest, SHA256: hashOf(content)}},
	}

	logs := &syncBuffer{}
	reporter := output.NewDebugReporter(context.Background(), logs, logs, time.Hour)
	results := NewDownloader(cfg, &Cache{store: store}, reporter).Download(context.Background())

	if results[0].Error != nil {
		t.Fatalf("result error = %v, want the origin to serve the file", results[0].Error)
	}

	assertFileContent(t, dest, content)

	if cacheAttempts.Load() != 1 {
		t.Errorf("cache transfer made %d attempts, want 1 for a missing object", cacheAttempts.Load())
	}

	ranges := origin.ranges()
	if !slices.Equal(ranges, []string{""}) {
		t.Errorf("origin ranges = %q, want one request from the start", ranges)
	}
}

func TestFetchOriginNotFoundFailsAtOnce(t *testing.T) {
	var requests atomic.Int64

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(origin.Close)

	dest := filepath.Join(t.TempDir(), "file.bin")
	cfg := &config.Config{
		Settings: testSettings(),
		Files:    []config.FileEntry{{URL: origin.URL, Dest: dest, SHA256: hashOf([]byte("content"))}},
	}

	logs := &syncBuffer{}
	reporter := output.NewDebugReporter(context.Background(), logs, logs, time.Hour)
	results := NewDownloader(cfg, &Cache{store: newFakeStore(nil)}, reporter).Download(context.Background())

	if !errors.Is(results[0].Error, storage.ErrPermanent) {
		t.Fatalf("result error = %v, want storage.ErrPermanent", results[0].Error)
	}

	if requests.Load() != 1 {
		t.Errorf("origin got %d requests, want 1", requests.Load())
	}
}
