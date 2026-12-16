package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"xget/src/config"
	"xget/src/output"
	"xget/src/verified"
)

func TestDownload(t *testing.T) {
	content := []byte(strings.Repeat("abcdefghij", 200))

	tests := []struct {
		name string
		// existing is written to dest before the run; nil leaves it missing.
		existing     []byte
		sha256       string
		wantErr      error
		wantRequests bool
		wantContent  []byte
	}{
		{
			name:         "downloads a missing file",
			sha256:       hashOf(content),
			wantRequests: true,
			wantContent:  content,
		},
		{
			name:        "skips a file that is already verified",
			existing:    content,
			sha256:      hashOf(content),
			wantContent: content,
		},
		{
			name:         "replaces a file with the wrong content",
			existing:     []byte("stale"),
			sha256:       hashOf(content),
			wantRequests: true,
			wantContent:  content,
		},
		{
			name:         "fails on a checksum mismatch",
			sha256:       hashOf([]byte("something else")),
			wantErr:      verified.ErrChecksumMismatch,
			wantRequests: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int64

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(content)))
				_, _ = w.Write(content)
			}))
			t.Cleanup(server.Close)

			dest := filepath.Join(t.TempDir(), "file.bin")
			if test.existing != nil {
				writeTestFile(t, dest, test.existing)
			}

			cfg := &config.Config{
				Settings: testSettings(),
				Files:    []config.FileEntry{{URL: server.URL, Dest: dest, SHA256: test.sha256}},
			}

			reporter := output.NewDebugReporter(context.Background(), io.Discard, io.Discard, time.Hour)
			results := NewDownloader(cfg, nil, reporter).Download(context.Background())

			if len(results) != 1 {
				t.Fatalf("got %d results, want 1", len(results))
			}

			err := results[0].Error

			switch {
			case test.wantErr != nil:
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("result error = %v, want %v", err, test.wantErr)
				}
			case err != nil:
				t.Fatalf("result error: %v", err)
			}

			if test.wantContent != nil {
				assertFileContent(t, dest, test.wantContent)
			}

			if gotRequests := requests.Load() > 0; gotRequests != test.wantRequests {
				t.Errorf("origin requested = %v, want %v", gotRequests, test.wantRequests)
			}
		})
	}
}

func testSettings() config.Settings {
	return config.Settings{
		Parallel:        1,
		Retries:         3,
		RetryDelay:      time.Millisecond,
		Timeout:         30 * time.Second,
		SegmentsPerFile: 1,
		SegmentMinSize:  1,
	}
}

func hashOf(content []byte) string {
	sum := sha256.Sum256(content)

	return hex.EncodeToString(sum[:])
}

func assertFileContent(t *testing.T, path string, want []byte) {
	t.Helper()

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}

	if !bytes.Equal(got, want) {
		t.Errorf("content of %s: got %d bytes, want %d bytes", path, len(got), len(want))
	}
}

func writeTestFile(t *testing.T, path string, content []byte) {
	t.Helper()

	err := os.WriteFile(path, content, 0o600)
	if err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}
