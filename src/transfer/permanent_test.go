package transfer_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"xget/src/storage"
	"xget/src/transfer"
)

func TestRunPermanentStatusEndsTransfer(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden} {
		for _, segments := range []int{1, 4} {
			t.Run(fmt.Sprintf("%d with %d segments", status, segments), func(t *testing.T) {
				server, gets := newFailingGetServer(t, status)
				reporter, logs := newTestReporter(t)
				dest := filepath.Join(t.TempDir(), "file.bin")

				// Staging from an earlier run must survive: a 404 says
				// nothing about the bytes already downloaded.
				writeTestFile(t, partialOf(dest), content[:10])

				req, attempts := countAttempts(newRequest(server.URL, dest, hashOf(content)))

				err := transfer.Run(context.Background(), req, testOptions(segments), reporter)
				if !errors.Is(err, storage.ErrPermanent) {
					t.Fatalf("Run() error = %v, want storage.ErrPermanent", err)
				}

				if strings.Contains(err.Error(), "all 3 attempts") {
					t.Errorf("Run() error = %q, want no attempt count for a permanent error", err)
				}

				if attempts.Load() != 1 {
					t.Errorf("made %d attempts, want 1", attempts.Load())
				}

				// One GET per segment: neither attempts nor segment resumes
				// repeat a permanent error.
				if gets.Load() != int64(segments) {
					t.Errorf("made %d GET requests, want %d", gets.Load(), segments)
				}

				if strings.Contains(logs.String(), "retrying in") || strings.Contains(logs.String(), "resume") {
					t.Errorf("logs = %q, want no retry or resume lines", logs.String())
				}

				// Both strategies resume the single-stream leftover, so its
				// bytes are still in staging.
				assertStagingPrefix(t, dest, content[:10])

				assertNotExists(t, dest)
			})
		}
	}
}

func TestRunRetriesTransientErrors(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{name: "503", handler: statusHandler(http.StatusServiceUnavailable)},
		{name: "429", handler: statusHandler(http.StatusTooManyRequests)},
		{name: "408", handler: statusHandler(http.StatusRequestTimeout)},
		{name: "connection reset", handler: resetHandler(t)},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			server := httptest.NewServer(testCase.handler)
			t.Cleanup(server.Close)

			reporter, _ := newTestReporter(t)
			dest := filepath.Join(t.TempDir(), "file.bin")
			req, attempts := countAttempts(newRequest(server.URL, dest, hashOf(content)))

			err := transfer.Run(context.Background(), req, testOptions(1), reporter)
			if err == nil {
				t.Fatal("Run() error = nil, want an error")
			}

			if errors.Is(err, storage.ErrPermanent) {
				t.Errorf("Run() error = %v, want it not permanent", err)
			}

			if attempts.Load() != 3 {
				t.Errorf("made %d attempts, want the attempt limit of 3", attempts.Load())
			}
		})
	}
}

func TestRunPermanentSourceErrorEndsTransfer(t *testing.T) {
	const unknownAliasURL = "s3://missing/file.bin"

	reporter, _ := newTestReporter(t)
	dest := filepath.Join(t.TempDir(), "file.bin")

	req, attempts := countAttempts(transfer.Request{
		Dest:   dest,
		SHA256: hashOf(content),
		Label:  dest,
		Origin: unknownAliasURL,
		NewSource: func(_ context.Context) (storage.Source, error) {
			return storage.NewSource(unknownAliasURL, nil, 0)
		},
	})

	err := transfer.Run(context.Background(), req, testOptions(1), reporter)
	if !errors.Is(err, storage.ErrPermanent) {
		t.Fatalf("Run() error = %v, want storage.ErrPermanent", err)
	}

	if attempts.Load() != 1 {
		t.Errorf("made %d attempts, want 1", attempts.Load())
	}
}

// newFailingGetServer answers HEAD as a range-capable server, so a segmented
// attempt is chosen, but every GET with status. It counts the GETs.
func newFailingGetServer(t *testing.T, status int) (*httptest.Server, *atomic.Int64) {
	t.Helper()

	var gets atomic.Int64

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(content)))
			w.Header().Set("Accept-Ranges", "bytes")
			w.WriteHeader(http.StatusOK)

			return
		}

		gets.Add(1)
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)

	return server, &gets
}

// assertStagingPrefix fails unless dest's .partial starts with prefix; a
// segmented attempt pre-allocates it, so it may be longer.
func assertStagingPrefix(t *testing.T, dest string, prefix []byte) {
	t.Helper()

	got, err := os.ReadFile(partialOf(dest))
	if err != nil {
		t.Fatalf("%s: %v, want it kept", partialOf(dest), err)
	}

	if !bytes.HasPrefix(got, prefix) {
		t.Errorf("%s does not start with the %d bytes written earlier", partialOf(dest), len(prefix))
	}
}

func countAttempts(req transfer.Request) (transfer.Request, *atomic.Int64) {
	var attempts atomic.Int64

	newSource := req.NewSource
	req.NewSource = func(ctx context.Context) (storage.Source, error) {
		attempts.Add(1)

		return newSource(ctx)
	}

	return req, &attempts
}

func statusHandler(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	}
}

// resetHandler closes the connection before sending any response.
func resetHandler(t *testing.T) http.HandlerFunc {
	t.Helper()

	return func(w http.ResponseWriter, _ *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("response writer does not support hijacking")

			return
		}

		conn, _, err := hijacker.Hijack()
		if err != nil {
			t.Errorf("hijacking connection: %v", err)

			return
		}

		tcpConn, ok := conn.(*net.TCPConn)
		if ok {
			_ = tcpConn.SetLinger(0)
		}

		conn.Close()
	}
}
