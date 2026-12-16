package storage

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// HTTPSource implements Source for HTTP/HTTPS URLs.
type HTTPSource struct {
	url              string
	client           *http.Client
	rangeOnce        sync.Once
	acceptsRangesVal bool
	acceptsRangesErr error
}

// NewHTTPSource creates an HTTPSource for the given URL and timeout.
func NewHTTPSource(url string, timeout time.Duration) *HTTPSource {
	baseTransport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		baseTransport = &http.Transport{}
	}

	// Force HTTP/1.1: some CDNs (e.g. Cloudflare R2) reset multiplexed HTTP/2
	// streams under concurrent range-request load (RST_STREAM INTERNAL_ERROR).
	// With HTTP/1.1 each range request gets its own connection.
	http1Transport := baseTransport.Clone()
	http1Transport.ForceAttemptHTTP2 = false
	http1Transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}

	// Clone() initializes HTTP/2 on the base transport first, which leaves
	// "h2" in the cloned TLS ALPN list. Without scrubbing it the server still
	// negotiates HTTP/2 during the handshake and answers with HTTP/2 frames
	// that the HTTP/1.1 connection cannot parse ("malformed HTTP response").
	if http1Transport.TLSClientConfig == nil {
		http1Transport.TLSClientConfig = &tls.Config{}
	}

	http1Transport.TLSClientConfig.NextProtos = []string{"http/1.1"}

	return &HTTPSource{
		url: url,
		client: &http.Client{
			Timeout:   timeout,
			Transport: http1Transport,
		},
	}
}

// Download retrieves the file content starting from the given offset.
func (httpSource *HTTPSource) Download(ctx context.Context, offset int64) (io.ReadCloser, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpSource.url, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("creating request: %w", err)
	}

	// Set Range header for resume support.
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}

	resp, err := httpSource.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("executing request: %w", err)
	}

	switch resp.StatusCode {
	case http.StatusOK:
		return fullBodyFrom(resp, offset)
	case http.StatusPartialContent:
		return partialBodyFrom(resp, offset)
	case http.StatusRequestedRangeNotSatisfiable:
		resp.Body.Close()

		return rangeNotSatisfiable(resp, offset)
	default:
		resp.Body.Close()

		return nil, 0, statusError(resp.StatusCode, "200 or 206")
	}
}

// fullBodyFrom serves offset from a 200 reply. Some CDNs (e.g. Cloudflare on
// a cache miss) ignore the Range header and send the whole body, so the
// prefix already in staging is skipped.
func fullBodyFrom(resp *http.Response, offset int64) (io.ReadCloser, int64, error) {
	if offset > 0 {
		err := skipPrefix(resp.Body, offset)
		if err != nil {
			return nil, 0, err
		}
	}

	return resp.Body, resp.ContentLength, nil
}

// partialBodyFrom checks that a 206 reply starts at offset and returns it
// with the total size from Content-Range, when the server knows it.
func partialBodyFrom(resp *http.Response, offset int64) (io.ReadCloser, int64, error) {
	contentRange := resp.Header.Get("Content-Range")

	start, total, ok := parseContentRange(contentRange)
	if !ok {
		return resp.Body, offset + resp.ContentLength, nil
	}

	if start != offset {
		resp.Body.Close()

		return nil, 0, fmt.Errorf("server sent range %q for offset %d", contentRange, offset)
	}

	if total < 0 {
		total = offset + resp.ContentLength
	}

	return resp.Body, total, nil
}

// parseContentRange reads "bytes start-end/total". The total is -1 when the
// server does not know it ("bytes 0-19/*"); a missing or unparsable header
// reports false.
func parseContentRange(contentRange string) (int64, int64, bool) {
	var start, end int64

	_, err := fmt.Sscanf(contentRange, "bytes %d-%d/", &start, &end)
	if err != nil {
		return 0, 0, false
	}

	_, totalText, _ := strings.Cut(contentRange, "/")

	total, err := strconv.ParseInt(totalText, 10, 64)
	if err != nil {
		return start, -1, true
	}

	return start, total, true
}

// rangeNotSatisfiable reads a 416 reply: an offset equal to the size in
// "Content-Range: bytes */size" means staging already holds the whole file.
func rangeNotSatisfiable(resp *http.Response, offset int64) (io.ReadCloser, int64, error) {
	var total int64

	_, err := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes */%d", &total)
	if err == nil && total == offset {
		return http.NoBody, total, nil
	}

	return nil, 0, fmt.Errorf("resuming at byte %d: %w", offset, ErrRangeNotSatisfiable)
}

// GetSize returns the total size of the file using HEAD request.
func (httpSource *HTTPSource) GetSize(ctx context.Context) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, httpSource.url, nil)
	if err != nil {
		return 0, fmt.Errorf("creating HEAD request: %w", err)
	}

	resp, err := httpSource.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("executing HEAD request: %w", err)
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, statusError(resp.StatusCode, "200")
	}

	contentLength := resp.Header.Get("Content-Length")
	if contentLength == "" {
		return 0, fmt.Errorf("content-length header not present")
	}

	size, err := strconv.ParseInt(contentLength, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parsing content-length: %w", err)
	}

	return size, nil
}

// DownloadRange downloads bytes [start, end] inclusive.
func (httpSource *HTTPSource) DownloadRange(ctx context.Context, start, end int64) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpSource.url, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))

	resp, err := httpSource.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("executing request: %w", err)
	}

	if resp.StatusCode == http.StatusPartialContent {
		return resp.Body, nil
	}

	// Some CDNs (e.g. Cloudflare on a cache miss) ignore the Range header and
	// return 200 with the full body. Skip the prefix and cap the body so the
	// caller still receives exactly the requested range.
	if resp.StatusCode == http.StatusOK {
		if start > 0 {
			err = skipPrefix(resp.Body, start)
			if err != nil {
				return nil, err
			}
		}

		return newLimitedReadCloser(resp.Body, end-start+1), nil
	}

	resp.Body.Close()

	return nil, statusError(resp.StatusCode, "206")
}

// statusError reports an unexpected HTTP status, marked ErrPermanent when
// another attempt would get the same answer.
func statusError(status int, expected string) error {
	err := fmt.Errorf("unexpected status code: %d %s (expected %s)",
		status, http.StatusText(status), expected)

	return markPermanent(err, status)
}

// skipPrefix discards the first count bytes of a body that ignored the Range
// header, closing it on error.
func skipPrefix(body io.ReadCloser, count int64) error {
	_, err := io.CopyN(io.Discard, body, count)
	if err != nil {
		body.Close()

		return fmt.Errorf("discarding %d bytes before range start: %w", count, err)
	}

	return nil
}

// limitedReadCloser reads at most a fixed number of bytes from the underlying
// body while closing the full response body on Close.
type limitedReadCloser struct {
	reader io.Reader
	body   io.Closer
}

func newLimitedReadCloser(body io.ReadCloser, limit int64) io.ReadCloser {
	return &limitedReadCloser{
		reader: io.LimitReader(body, limit),
		body:   body,
	}
}

// Read reads from the limited range body.
func (limited *limitedReadCloser) Read(p []byte) (int, error) {
	return limited.reader.Read(p)
}

// Close closes the underlying response body.
func (limited *limitedReadCloser) Close() error {
	return limited.body.Close()
}

// AcceptsRanges reports whether the server accepts Range requests.
func (httpSource *HTTPSource) AcceptsRanges(ctx context.Context) (bool, error) {
	httpSource.rangeOnce.Do(func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, httpSource.url, nil)
		if err != nil {
			httpSource.acceptsRangesErr = fmt.Errorf("creating HEAD request: %w", err)

			return
		}

		resp, err := httpSource.client.Do(req)
		if err != nil {
			httpSource.acceptsRangesErr = fmt.Errorf("executing HEAD request: %w", err)

			return
		}

		defer resp.Body.Close()

		acceptRanges := resp.Header.Get("Accept-Ranges")
		httpSource.acceptsRangesVal = strings.EqualFold(acceptRanges, "bytes")
	})

	return httpSource.acceptsRangesVal, httpSource.acceptsRangesErr
}
