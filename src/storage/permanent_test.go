package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"xget/src/config"
)

func TestIsPermanentStatus(t *testing.T) {
	tests := []struct {
		status int
		want   bool
	}{
		{status: http.StatusBadRequest, want: true},
		{status: http.StatusUnauthorized, want: true},
		{status: http.StatusForbidden, want: true},
		{status: http.StatusNotFound, want: true},
		{status: http.StatusGone, want: true},
		{status: http.StatusRequestTimeout, want: false},
		{status: http.StatusRequestedRangeNotSatisfiable, want: false},
		{status: http.StatusTooManyRequests, want: false},
		{status: http.StatusInternalServerError, want: false},
		{status: http.StatusNotImplemented, want: false},
		{status: http.StatusServiceUnavailable, want: false},
		{status: http.StatusMovedPermanently, want: false},
	}

	for _, testCase := range tests {
		t.Run(fmt.Sprintf("%d", testCase.status), func(t *testing.T) {
			got := isPermanentStatus(testCase.status)
			if got != testCase.want {
				t.Errorf("isPermanentStatus(%d) = %v, want %v", testCase.status, got, testCase.want)
			}
		})
	}
}

func TestNewSourcePermanentErrors(t *testing.T) {
	aliases := map[string]config.Alias{"known": {Bucket: "bucket", Region: "us-east-1"}}

	tests := []struct {
		name string
		url  string
	}{
		{name: "unsupported scheme", url: "ftp://example.com/file.bin"},
		{name: "unknown alias", url: "s3://missing/file.bin"},
		{name: "s3 URL without a key", url: "s3://known"},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := NewSource(testCase.url, aliases, time.Second)
			if !errors.Is(err, ErrPermanent) {
				t.Errorf("NewSource(%q) error = %v, want ErrPermanent", testCase.url, err)
			}
		})
	}
}

func TestHTTPSourceStatusErrors(t *testing.T) {
	calls := map[string]func(*HTTPSource) error{
		"Download": func(source *HTTPSource) error {
			_, _, err := source.Download(context.Background(), 0)

			return err
		},
		"DownloadRange": func(source *HTTPSource) error {
			_, err := source.DownloadRange(context.Background(), 0, 9)

			return err
		},
		"GetSize": func(source *HTTPSource) error {
			_, err := source.GetSize(context.Background())

			return err
		},
	}

	tests := []struct {
		status        int
		wantPermanent bool
	}{
		{status: http.StatusNotFound, wantPermanent: true},
		{status: http.StatusForbidden, wantPermanent: true},
		{status: http.StatusUnauthorized, wantPermanent: true},
		{status: http.StatusRequestTimeout, wantPermanent: false},
		{status: http.StatusTooManyRequests, wantPermanent: false},
		{status: http.StatusServiceUnavailable, wantPermanent: false},
	}

	for name, call := range calls {
		for _, testCase := range tests {
			t.Run(fmt.Sprintf("%s %d", name, testCase.status), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(testCase.status)
				}))
				defer server.Close()

				err := call(NewHTTPSource(server.URL, 5*time.Second))
				if err == nil {
					t.Fatal("expected error, got nil")
				}

				if errors.Is(err, ErrPermanent) != testCase.wantPermanent {
					t.Errorf("error = %v, permanent = %v, want %v",
						err, errors.Is(err, ErrPermanent), testCase.wantPermanent)
				}

				wantText := fmt.Sprintf("%d %s", testCase.status, http.StatusText(testCase.status))
				if !strings.Contains(err.Error(), wantText) {
					t.Errorf("error = %q, want it to contain %q", err, wantText)
				}
			})
		}
	}
}

func TestS3SourcePermanentErrors(t *testing.T) {
	calls := map[string]func(*S3Source) error{
		"Download": func(source *S3Source) error {
			_, _, err := source.Download(context.Background(), 0)

			return err
		},
		"DownloadRange": func(source *S3Source) error {
			_, err := source.DownloadRange(context.Background(), 0, 9)

			return err
		},
		"GetSize": func(source *S3Source) error {
			_, err := source.GetSize(context.Background())

			return err
		},
	}

	tests := []struct {
		status int
		code   string
	}{
		{status: http.StatusNotFound, code: "NoSuchKey"},
		{status: http.StatusForbidden, code: "AccessDenied"},
	}

	for name, call := range calls {
		for _, testCase := range tests {
			t.Run(fmt.Sprintf("%s %s", name, testCase.code), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/xml")
					w.WriteHeader(testCase.status)
					_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", testCase.code)
				}))
				defer server.Close()

				bucket, err := NewS3Bucket(context.Background(), config.Alias{
					Endpoint:  server.URL,
					Region:    "us-east-1",
					Bucket:    "bucket",
					AccessKey: "access",
					SecretKey: "secret",
				})
				if err != nil {
					t.Fatalf("NewS3Bucket: %v", err)
				}

				err = call(bucket.Object("file.bin"))
				if !errors.Is(err, ErrPermanent) {
					t.Errorf("error = %v, want ErrPermanent", err)
				}
			})
		}
	}
}

func TestClassifyS3Error(t *testing.T) {
	tests := []struct {
		name          string
		err           error
		wantPermanent bool
	}{
		{name: "404", err: s3ResponseError(http.StatusNotFound), wantPermanent: true},
		{name: "403", err: s3ResponseError(http.StatusForbidden), wantPermanent: true},
		{name: "408", err: s3ResponseError(http.StatusRequestTimeout), wantPermanent: false},
		{name: "429", err: s3ResponseError(http.StatusTooManyRequests), wantPermanent: false},
		{name: "503", err: s3ResponseError(http.StatusServiceUnavailable), wantPermanent: false},
		{name: "no response", err: io.ErrUnexpectedEOF, wantPermanent: false},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			err := classifyS3Error(fmt.Errorf("getting object: %w", testCase.err))
			if errors.Is(err, ErrPermanent) != testCase.wantPermanent {
				t.Errorf("classifyS3Error() = %v, permanent = %v, want %v",
					err, errors.Is(err, ErrPermanent), testCase.wantPermanent)
			}

			if !errors.Is(err, testCase.err) {
				t.Errorf("classifyS3Error() = %v, lost the cause %v", err, testCase.err)
			}
		})
	}
}

func s3ResponseError(status int) error {
	return &awshttp.ResponseError{
		ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
			Err:      errors.New("api error"),
		},
	}
}
