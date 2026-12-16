package transfer_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xget/src/output"
	"xget/src/storage"
	"xget/src/transfer"
	"xget/src/transfer/internal/segment"
	"xget/src/verified"
)

var content = []byte(strings.Repeat("abcdefghij", 200))

func TestRun(t *testing.T) {
	tests := []struct {
		name       string
		segments   int
		wantMarker string
	}{
		{
			name:       "segmented",
			segments:   4,
			wantMarker: "(segmented,",
		},
		{
			name:       "single stream when segments disabled",
			segments:   1,
			wantMarker: "(single stream",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := newRangeServer(t, content)
			reporter, logs := newTestReporter(t)
			dest := filepath.Join(t.TempDir(), "file.bin")

			err := transfer.Run(context.Background(), newRequest(server.URL, dest, hashOf(content)),
				testOptions(test.segments), reporter)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}

			assertFileContent(t, dest, content)
			assertNoStaging(t, dest)
			assertTrusted(t, dest)

			if !strings.Contains(logs.String(), test.wantMarker) {
				t.Errorf("debug output %q does not report %q", logs.String(), test.wantMarker)
			}
		})
	}
}

func TestRunResumesSingleStreamPartial(t *testing.T) {
	server := newRangeServer(t, content)
	reporter, _ := newTestReporter(t)
	dest := filepath.Join(t.TempDir(), "file.bin")

	// An interrupted single-stream transfer already wrote the first half.
	half := len(content) / 2
	writeTestFile(t, partialOf(dest), content[:half])

	err := transfer.Run(context.Background(), newRequest(server.URL, dest, hashOf(content)),
		testOptions(1), reporter)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	assertFileContent(t, dest, content)
	assertNoStaging(t, dest)

	wantRange := fmt.Sprintf("bytes=%d-", half)
	if got := server.ranges(); len(got) != 1 || got[0] != wantRange {
		t.Errorf("ranges requested = %q, want [%q]", got, wantRange)
	}
}

func TestRunResumeAgainstServerIgnoringRange(t *testing.T) {
	// Like Cloudflare on a cold cache miss: every GET gets 200 and the whole body.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(content)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(content)
	}))
	t.Cleanup(server.Close)

	reporter, _ := newTestReporter(t)
	dest := filepath.Join(t.TempDir(), "file.bin")
	writeTestFile(t, partialOf(dest), content[:len(content)/2])

	err := transfer.Run(context.Background(), newRequest(server.URL, dest, hashOf(content)),
		testOptions(1), reporter)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	assertFileContent(t, dest, content)
	assertNoStaging(t, dest)
}

func TestRunRangeNotSatisfiable(t *testing.T) {
	tests := []struct {
		name         string
		partial      []byte
		wantAttempts int64
	}{
		{
			name:         "complete partial is committed",
			partial:      content,
			wantAttempts: 1,
		},
		{
			name:         "partial past the end restarts from zero",
			partial:      append(append([]byte(nil), content...), "garbage"...),
			wantAttempts: 2,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// ServeContent answers a range at or past the end with 416 and
			// "Content-Range: bytes */<size>".
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.ServeContent(w, r, "file.bin", time.Time{}, bytes.NewReader(content))
			}))
			t.Cleanup(server.Close)

			reporter, _ := newTestReporter(t)
			dest := filepath.Join(t.TempDir(), "file.bin")
			writeTestFile(t, partialOf(dest), test.partial)

			req := newRequest(server.URL, dest, hashOf(content))

			var attempts atomic.Int64

			newSource := req.NewSource
			req.NewSource = func(ctx context.Context) (storage.Source, error) {
				attempts.Add(1)

				return newSource(ctx)
			}

			err := transfer.Run(context.Background(), req, testOptions(1), reporter)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}

			assertFileContent(t, dest, content)
			assertNoStaging(t, dest)

			if attempts.Load() != test.wantAttempts {
				t.Errorf("made %d attempts, want %d", attempts.Load(), test.wantAttempts)
			}
		})
	}
}

func TestRunResumesSegmentedStaging(t *testing.T) {
	server := newRangeServer(t, content)
	reporter, _ := newTestReporter(t)
	dest := filepath.Join(t.TempDir(), "file.bin")

	// An interrupted segmented transfer finished its first segment.
	state := segment.NewState(int64(len(content)), 4)
	first := state.Segments[0]
	state.Segments[0].Done = true

	partial := make([]byte, len(content))
	copy(partial, content[:first.End+1])
	writeTestFile(t, partialOf(dest), partial)

	err := segment.SaveState(statesOf(dest), state)
	if err != nil {
		t.Fatalf("SaveState: %v", err)
	}

	err = transfer.Run(context.Background(), newRequest(server.URL, dest, hashOf(content)),
		testOptions(4), reporter)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	assertFileContent(t, dest, content)
	assertNoStaging(t, dest)

	for _, requested := range server.ranges() {
		if strings.HasPrefix(requested, "bytes=0-") {
			t.Errorf("finished first segment was requested again: %q", requested)
		}
	}
}

func TestRunSingleStreamKeepsSegmentedPrefix(t *testing.T) {
	server := newRangeServer(t, content)
	reporter, logs := newTestReporter(t)
	dest := filepath.Join(t.TempDir(), "file.bin")

	// Segment 0 done, segment 1 interrupted after 100 bytes, segment 2 done:
	// only the first 600 bytes run without a gap from 0.
	writeSegmentedStaging(t, dest, 4, 500, 100, 500, 0)

	err := transfer.Run(context.Background(), newRequest(server.URL, dest, hashOf(content)),
		testOptions(1), reporter)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	assertFileContent(t, dest, content)
	assertNoStaging(t, dest)

	assertRanges(t, server.ranges(), "bytes=600-")

	if !strings.Contains(logs.String(), "segmented(4) -> single stream, keeping 600 of 1100 bytes") {
		t.Errorf("debug output %q does not report the conversion", logs.String())
	}
}

func TestRunSegmentedSeedsFromSingleStreamPartial(t *testing.T) {
	server := newRangeServer(t, content)
	reporter, logs := newTestReporter(t)
	dest := filepath.Join(t.TempDir(), "file.bin")

	writeTestFile(t, partialOf(dest), content[:1100])

	err := transfer.Run(context.Background(), newRequest(server.URL, dest, hashOf(content)),
		testOptions(4), reporter)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	assertFileContent(t, dest, content)
	assertNoStaging(t, dest)
	assertRanges(t, server.ranges(), "bytes=1100-1499", "bytes=1500-1999")

	if !strings.Contains(logs.String(), "single stream -> segmented(4), keeping 1100 of 1100 bytes") {
		t.Errorf("debug output %q does not report the conversion", logs.String())
	}
}

func TestRunSegmentedResplitsOnSegmentCountChange(t *testing.T) {
	server := newRangeServer(t, content)
	reporter, logs := newTestReporter(t)
	dest := filepath.Join(t.TempDir(), "file.bin")

	// Covered: [0,600) and [1000,1500). Two new segments keep 600 and 500.
	writeSegmentedStaging(t, dest, 4, 500, 100, 500, 0)

	err := transfer.Run(context.Background(), newRequest(server.URL, dest, hashOf(content)),
		testOptions(2), reporter)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	assertFileContent(t, dest, content)
	assertNoStaging(t, dest)
	assertRanges(t, server.ranges(), "bytes=600-999", "bytes=1500-1999")

	if !strings.Contains(logs.String(), "segmented(4) -> segmented(2), keeping 1100 of 1100 bytes") {
		t.Errorf("debug output %q does not report the conversion", logs.String())
	}
}

func TestRunSegmentedDiscardsUntrustedStaging(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, dest string)
	}{
		{
			name: "state for another size",
			prepare: func(t *testing.T, dest string) {
				t.Helper()
				writeTestFile(t, partialOf(dest), content)

				state := segment.NewState(int64(len(content))+1, 4)
				state.Segments[0].Done = true

				err := segment.SaveState(statesOf(dest), state)
				if err != nil {
					t.Fatalf("SaveState: %v", err)
				}
			},
		},
		{
			name: "unparseable state",
			prepare: func(t *testing.T, dest string) {
				t.Helper()
				writeTestFile(t, partialOf(dest), content)
				writeTestFile(t, statesOf(dest), []byte("{not json"))
			},
		},
		{
			name: "single-stream partial longer than the file",
			prepare: func(t *testing.T, dest string) {
				t.Helper()
				writeTestFile(t, partialOf(dest), append(append([]byte(nil), content...), "garbage"...))
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := newRangeServer(t, content)
			reporter, _ := newTestReporter(t)
			dest := filepath.Join(t.TempDir(), "file.bin")

			test.prepare(t, dest)

			err := transfer.Run(context.Background(), newRequest(server.URL, dest, hashOf(content)),
				testOptions(4), reporter)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}

			assertFileContent(t, dest, content)
			assertNoStaging(t, dest)
			assertRanges(t, server.ranges(), "bytes=0-499", "bytes=500-999", "bytes=1000-1499", "bytes=1500-1999")
		})
	}
}

func TestRunSingleStreamDiscardsStateForAnotherSize(t *testing.T) {
	server := newRangeServer(t, content)
	reporter, _ := newTestReporter(t)
	dest := filepath.Join(t.TempDir(), "file.bin")

	// A state for other content: its prefix must not be resumed.
	writeTestFile(t, partialOf(dest), content)

	state := segment.NewState(int64(len(content))+1, 4)
	state.Segments[0].Done = true
	state.Segments[0].Written = state.Segments[0].Size()

	err := segment.SaveState(statesOf(dest), state)
	if err != nil {
		t.Fatalf("SaveState: %v", err)
	}

	// Segments are enabled, but the probed size is below the minimum, so the
	// attempt falls back to single stream knowing the size.
	opts := testOptions(4)
	opts.SegmentMinSize = int64(len(content)) + 1

	err = transfer.Run(context.Background(), newRequest(server.URL, dest, hashOf(content)), opts, reporter)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	assertFileContent(t, dest, content)
	assertNoStaging(t, dest)
	assertRanges(t, server.ranges(), "")
}

func TestRunSegmentedIgnoresOrphanState(t *testing.T) {
	server := newRangeServer(t, content)
	reporter, _ := newTestReporter(t)
	dest := filepath.Join(t.TempDir(), "file.bin")

	// .segments claims everything, but .partial is gone.
	writeSegmentedStaging(t, dest, 4, 500, 500, 500, 500)

	err := os.Remove(partialOf(dest))
	if err != nil {
		t.Fatalf("removing partial: %v", err)
	}

	err = transfer.Run(context.Background(), newRequest(server.URL, dest, hashOf(content)),
		testOptions(4), reporter)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	assertFileContent(t, dest, content)
	assertNoStaging(t, dest)
	assertRanges(t, server.ranges(), "bytes=0-499", "bytes=500-999", "bytes=1000-1499", "bytes=1500-1999")
}

func TestRunRetriesFailedAttempts(t *testing.T) {
	var (
		requests atomic.Int64
		mu       sync.Mutex
		retried  []string
	)

	record := func(header string) {
		mu.Lock()
		defer mu.Unlock()

		retried = append(retried, header)
	}

	// The first attempt hangs up after 10 bytes; later attempts serve normally.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			serveTruncated(t, w)

			return
		}

		newRangeServerHandler(t, content, record)(w, r)
	}))
	t.Cleanup(server.Close)

	reporter, _ := newTestReporter(t)
	dest := filepath.Join(t.TempDir(), "file.bin")

	err := transfer.Run(context.Background(), newRequest(server.URL, dest, hashOf(content)),
		testOptions(1), reporter)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	assertFileContent(t, dest, content)

	mu.Lock()
	defer mu.Unlock()

	// The retry resumes from the bytes the failed attempt left in staging.
	if len(retried) != 1 || retried[0] != "bytes=10-" {
		t.Errorf("retry ranges = %q, want [\"bytes=10-\"]", retried)
	}
}

func TestRunChecksumMismatchEndsTransfer(t *testing.T) {
	for _, segments := range []int{1, 4} {
		t.Run(fmt.Sprintf("%d segments", segments), func(t *testing.T) {
			server := newRangeServer(t, content)
			reporter, _ := newTestReporter(t)
			dest := filepath.Join(t.TempDir(), "file.bin")

			req := newRequest(server.URL, dest, hashOf([]byte("something else")))

			var attempts atomic.Int64

			newSource := req.NewSource
			req.NewSource = func(ctx context.Context) (storage.Source, error) {
				attempts.Add(1)

				return newSource(ctx)
			}

			err := transfer.Run(context.Background(), req, testOptions(segments), reporter)
			if !errors.Is(err, verified.ErrChecksumMismatch) {
				t.Fatalf("Run() error = %v, want %v", err, verified.ErrChecksumMismatch)
			}

			if attempts.Load() != 1 {
				t.Errorf("made %d attempts, want 1: a mismatch must not be retried", attempts.Load())
			}

			assertNotExists(t, dest)
			assertNoStaging(t, dest)
		})
	}
}

func TestRunCancelDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		serveTruncated(t, w)
	}))
	t.Cleanup(server.Close)

	reporter, logs := newTestReporter(t)
	dest := filepath.Join(t.TempDir(), "file.bin")

	opts := testOptions(1)
	opts.RetryDelay = time.Hour

	done := make(chan error, 1)

	go func() {
		done <- transfer.Run(ctx, newRequest(server.URL, dest, hashOf(content)), opts, reporter)
	}()

	waitFor(t, func() bool { return strings.Contains(logs.String(), "retrying in") })
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run() error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}

	assertFileContent(t, partialOf(dest), content[:10])
}

func TestRunAttemptLimitBelowOneMakesOneAttempt(t *testing.T) {
	for _, limit := range []int{0, -1} {
		t.Run(fmt.Sprintf("limit %d", limit), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				serveTruncated(t, w)
			}))
			t.Cleanup(server.Close)

			reporter, _ := newTestReporter(t)
			req := newRequest(server.URL, filepath.Join(t.TempDir(), "file.bin"), hashOf(content))

			var attempts atomic.Int64

			newSource := req.NewSource
			req.NewSource = func(ctx context.Context) (storage.Source, error) {
				attempts.Add(1)

				return newSource(ctx)
			}

			opts := testOptions(1)
			opts.AttemptLimit = limit

			err := transfer.Run(context.Background(), req, opts, reporter)
			if err == nil || !strings.Contains(err.Error(), "all 1 attempts") {
				t.Errorf("Run() error = %v, want it to report all 1 attempts", err)
			}

			if attempts.Load() != 1 {
				t.Errorf("made %d attempts, want 1", attempts.Load())
			}
		})
	}
}

func testOptions(segments int) transfer.Options {
	return transfer.Options{
		AttemptLimit:   3,
		RetryDelay:     time.Millisecond,
		Segments:       segments,
		SegmentMinSize: 1,
	}
}

func newRequest(url, dest, sha256Hash string) transfer.Request {
	return transfer.Request{
		Dest:   dest,
		SHA256: sha256Hash,
		Label:  dest,
		Origin: "test",
		NewSource: func(_ context.Context) (storage.Source, error) {
			return storage.NewHTTPSource(url, 30*time.Second), nil
		},
	}
}

// rangeServer serves content with Range support and records the Range header
// of every GET ("" for a request without one).
type rangeServer struct {
	*httptest.Server

	mu        sync.Mutex
	requested []string
}

func (server *rangeServer) ranges() []string {
	server.mu.Lock()
	defer server.mu.Unlock()

	return append([]string(nil), server.requested...)
}

func newRangeServer(t *testing.T, data []byte) *rangeServer {
	t.Helper()

	server := &rangeServer{}
	server.Server = httptest.NewServer(newRangeServerHandler(t, data, func(header string) {
		server.mu.Lock()
		defer server.mu.Unlock()

		server.requested = append(server.requested, header)
	}))
	t.Cleanup(server.Close)

	return server
}

func newRangeServerHandler(t *testing.T, data []byte, record func(string)) http.HandlerFunc {
	t.Helper()

	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
			w.WriteHeader(http.StatusOK)

			return
		}

		if record != nil {
			record(r.Header.Get("Range"))
		}

		start, end, ok := parseTestRange(r.Header.Get("Range"), int64(len(data)))
		if !ok {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)

			return
		}

		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[start : end+1])
	}
}

func parseTestRange(header string, size int64) (int64, int64, bool) {
	if header == "" {
		return 0, 0, false
	}

	var start, end int64

	_, err := fmt.Sscanf(header, "bytes=%d-%d", &start, &end)
	if err != nil {
		_, err = fmt.Sscanf(header, "bytes=%d-", &start)
		if err != nil {
			return 0, 0, false
		}

		end = size - 1
	}

	if start < 0 || end >= size || start > end {
		return 0, 0, false
	}

	return start, end, true
}

// serveTruncated announces the whole content, sends 10 bytes and hangs up.
func serveTruncated(t *testing.T, w http.ResponseWriter) {
	t.Helper()

	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(content)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(content[:10])

	// Flush first: hijacking drops whatever is still buffered.
	flusher, ok := w.(http.Flusher)
	if ok {
		flusher.Flush()
	}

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

	conn.Close()
}

// syncBuffer collects reporter output; the debug reporter writes from its stats
// goroutine as well as from the transfer, so it needs its own lock.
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

// newTestReporter returns a debug reporter rendering into the returned buffer,
// so tests can assert which transfer path was taken.
func newTestReporter(t *testing.T) (output.Reporter, *syncBuffer) {
	t.Helper()

	logs := &syncBuffer{}
	reporter := output.NewDebugReporter(context.Background(), logs, logs, time.Hour)

	t.Cleanup(reporter.Wait)

	return reporter, logs
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 5s")
		}

		time.Sleep(5 * time.Millisecond)
	}
}

func hashOf(data []byte) string {
	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:])
}

// partialOf and statesOf spell out the on-disk staging names, which resuming
// across runs depends on.
func partialOf(dest string) string {
	return dest + ".partial"
}

func statesOf(dest string) string {
	return dest + ".partial.segments"
}

func assertNoStaging(t *testing.T, dest string) {
	t.Helper()
	assertNotExists(t, partialOf(dest))
	assertNotExists(t, statesOf(dest))
}

func assertTrusted(t *testing.T, dest string) {
	t.Helper()

	outcome, err := verified.Check(context.Background(), dest, hashOf(content), false)
	if err != nil {
		t.Fatalf("verified.Check: %v", err)
	}

	if outcome != verified.Trusted {
		t.Errorf("verified.Check() = %v, want %v: sidecar does not record the transfer",
			outcome, verified.Trusted)
	}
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

func assertNotExists(t *testing.T, path string) {
	t.Helper()

	_, err := os.Stat(path)
	if !os.IsNotExist(err) {
		t.Errorf("%s should not exist", path)
	}
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()

	err := os.WriteFile(path, data, 0o600)
	if err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}

// writeSegmentedStaging leaves the staging of an interrupted segmented transfer:
// a pre-allocated .partial holding the written bytes of each of count segments,
// and its state. A count equal to the segment size marks it done.
func writeSegmentedStaging(t *testing.T, dest string, count int, written ...int64) {
	t.Helper()

	state := segment.NewState(int64(len(content)), count)
	partial := make([]byte, len(content))

	for i, bytesWritten := range written {
		seg := &state.Segments[i]
		seg.Written = bytesWritten
		seg.Done = bytesWritten == seg.Size()
		copy(partial[seg.Start:seg.Start+bytesWritten], content[seg.Start:seg.Start+bytesWritten])
	}

	writeTestFile(t, partialOf(dest), partial)

	err := segment.SaveState(statesOf(dest), state)
	if err != nil {
		t.Fatalf("SaveState: %v", err)
	}
}

// assertRanges compares the Range headers a server saw, in any order.
func assertRanges(t *testing.T, got []string, want ...string) {
	t.Helper()

	sortedGot := append([]string(nil), got...)
	sort.Strings(sortedGot)

	sortedWant := append([]string(nil), want...)
	sort.Strings(sortedWant)

	if !reflect.DeepEqual(sortedGot, sortedWant) {
		t.Errorf("ranges requested = %q, want %q", got, want)
	}
}
