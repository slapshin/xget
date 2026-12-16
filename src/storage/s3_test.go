package storage

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"xget/src/config"
)

const invalidRangeBody = `<?xml version="1.0" encoding="UTF-8"?>
<Error><Code>InvalidRange</Code><Message>The requested range is not satisfiable</Message></Error>`

func TestS3SourceDownload(t *testing.T) {
	content := []byte("0123456789abcdefghij")
	size := int64(len(content))

	tests := []struct {
		name      string
		handler   http.HandlerFunc
		offset    int64
		want      string
		wantTotal int64
		wantErr   error
		wantAnErr bool
	}{
		{
			name: "range honored",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 5-19/%d", size))
				w.Header().Set("Content-Length", "15")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(content[5:])
			},
			offset:    5,
			want:      string(content[5:]),
			wantTotal: size,
		},
		{
			name: "206 starting elsewhere than offset",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-19/%d", size))
				w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(content)
			},
			offset:    5,
			wantAnErr: true,
		},
		{
			name: "store ignores range",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(content)
			},
			offset:    5,
			want:      string(content[5:]),
			wantTotal: size,
		},
		{
			name: "206 with unknown total starting elsewhere",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Range", "bytes 0-19/*")
				w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(content)
			},
			offset:    5,
			wantAnErr: true,
		},
		{
			name: "invalid range",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				_, _ = w.Write([]byte(invalidRangeBody))
			},
			offset:  size,
			wantErr: ErrRangeNotSatisfiable,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			server := httptest.NewServer(testCase.handler)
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

			reader, total, err := bucket.Object("file.bin").Download(context.Background(), testCase.offset)
			assertDownload(t, reader, total, err, downloadWant{
				body:    testCase.want,
				total:   testCase.wantTotal,
				err:     testCase.wantErr,
				anError: testCase.wantAnErr,
			})
		})
	}
}
