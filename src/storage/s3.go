package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"xget/src/config"
	"xget/src/redact"
)

// S3Source implements Source for S3/MinIO storage.
type S3Source struct {
	client *s3.Client
	bucket string
	key    string
}

// S3Bucket is the bucket an alias points at. It holds one client, shared by
// every object opened through it.
type S3Bucket struct {
	client *s3.Client
	bucket string
	prefix string
}

// NewS3Bucket builds the client for alias.
func NewS3Bucket(ctx context.Context, alias config.Alias) (*S3Bucket, error) {
	client, err := createS3Client(ctx, alias)
	if err != nil {
		return nil, fmt.Errorf("creating S3 client: %w", err)
	}

	return &S3Bucket{
		client: client,
		bucket: alias.Bucket,
		prefix: alias.Prefix,
	}, nil
}

// Object returns the object stored under key, after the alias prefix.
func (bucket *S3Bucket) Object(key string) *S3Source {
	return &S3Source{
		client: bucket.client,
		bucket: bucket.bucket,
		key:    bucket.prefix + key,
	}
}

func newS3Source(url string, aliases map[string]config.Alias) (*S3Source, error) {
	// Parse s3://alias/path format.
	aliasName, key, err := parseS3URL(url)
	if err != nil {
		return nil, err
	}

	alias, exists := aliases[aliasName]
	if !exists {
		return nil, fmt.Errorf("%w: alias %q not found", ErrPermanent, aliasName)
	}

	bucket, err := NewS3Bucket(context.Background(), alias)
	if err != nil {
		return nil, err
	}

	return bucket.Object(key), nil
}

// parseS3URL parses s3://alias/path into alias name and path.
func parseS3URL(url string) (string, string, error) {
	// Remove s3:// prefix.
	withoutScheme := strings.TrimPrefix(url, "s3://")

	parts := strings.SplitN(withoutScheme, "/", 2)
	if len(parts) < 2 {
		return "", "", fmt.Errorf("%w: invalid s3 URL format: %s (expected s3://alias/path)",
			ErrPermanent, redact.URL(url))
	}

	return parts[0], parts[1], nil
}

func createS3Client(ctx context.Context, alias config.Alias) (*s3.Client, error) {
	var opts []func(*awsconfig.LoadOptions) error

	// Set region if provided.
	if alias.Region != "" {
		opts = append(opts, awsconfig.WithRegion(alias.Region))
	}

	if alias.IsNoSignRequest() {
		opts = append(opts, awsconfig.WithCredentialsProvider(aws.AnonymousCredentials{}))
	} else if alias.AccessKey != "" && alias.SecretKey != "" {
		opts = append(opts, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(alias.AccessKey, alias.SecretKey, ""),
		))
	}

	cfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("loading AWS config: %w", err)
	}

	// Create S3 client with custom endpoint for MinIO support.
	clientOpts := []func(*s3.Options){}
	if alias.Endpoint != "" {
		clientOpts = append(clientOpts, func(o *s3.Options) {
			o.BaseEndpoint = aws.String(alias.Endpoint)
			o.UsePathStyle = true // Required for MinIO.
		})
	}

	return s3.NewFromConfig(cfg, clientOpts...), nil
}

// Download retrieves the file content starting from the given offset.
func (s3Source *S3Source) Download(ctx context.Context, offset int64) (io.ReadCloser, int64, error) {
	input := &s3.GetObjectInput{
		Bucket: aws.String(s3Source.bucket),
		Key:    aws.String(s3Source.key),
	}

	// Set Range header for resume support.
	if offset > 0 {
		input.Range = aws.String(fmt.Sprintf("bytes=%d-", offset))
	}

	result, err := s3Source.client.GetObject(ctx, input)
	if err != nil {
		if isInvalidRange(err) {
			return nil, 0, fmt.Errorf("resuming at byte %d: %w", offset, ErrRangeNotSatisfiable)
		}

		return nil, 0, classifyS3Error(fmt.Errorf("getting object: %w", err))
	}

	totalSize, err := s3TotalSize(result, offset)
	if err != nil {
		result.Body.Close()

		return nil, 0, err
	}

	// A store that ignored the Range header sent the whole object.
	if offset > 0 && result.ContentRange == nil {
		err = skipPrefix(result.Body, offset)
		if err != nil {
			return nil, 0, err
		}
	}

	return result.Body, totalSize, nil
}

// isInvalidRange reports whether S3 refused a range starting past the object.
func isInvalidRange(err error) bool {
	var apiErr smithy.APIError

	if !errors.As(err, &apiErr) {
		return false
	}

	return apiErr.ErrorCode() == "InvalidRange"
}

// classifyS3Error marks err ErrPermanent when the S3 response carries a
// permanent HTTP status (NoSuchKey, AccessDenied, NoSuchBucket, bad
// credentials), using the same rule as HTTP sources.
func classifyS3Error(err error) error {
	var statusErr interface{ HTTPStatusCode() int }

	if !errors.As(err, &statusErr) {
		return err
	}

	return markPermanent(err, statusErr.HTTPStatusCode())
}

// s3TotalSize returns the object size from a GetObject reply, checking that a
// ranged reply starts at offset.
func s3TotalSize(result *s3.GetObjectOutput, offset int64) (int64, error) {
	var contentLength int64
	if result.ContentLength != nil {
		contentLength = *result.ContentLength
	}

	if result.ContentRange == nil {
		return contentLength, nil
	}

	start, totalSize, ok := parseContentRange(*result.ContentRange)
	if !ok {
		return offset + contentLength, nil
	}

	if start != offset {
		return 0, fmt.Errorf("server sent range %q for offset %d", *result.ContentRange, offset)
	}

	if totalSize < 0 {
		totalSize = offset + contentLength
	}

	return totalSize, nil
}

// GetSize returns the total size of the file.
func (s3Source *S3Source) GetSize(ctx context.Context) (int64, error) {
	input := &s3.HeadObjectInput{
		Bucket: aws.String(s3Source.bucket),
		Key:    aws.String(s3Source.key),
	}

	result, err := s3Source.client.HeadObject(ctx, input)
	if err != nil {
		return 0, classifyS3Error(fmt.Errorf("head object: %w", err))
	}

	if result.ContentLength == nil {
		return 0, fmt.Errorf("content length not available")
	}

	return *result.ContentLength, nil
}

// DownloadRange downloads bytes [start, end] inclusive.
func (s3Source *S3Source) DownloadRange(ctx context.Context, start, end int64) (io.ReadCloser, error) {
	input := &s3.GetObjectInput{
		Bucket: aws.String(s3Source.bucket),
		Key:    aws.String(s3Source.key),
		Range:  aws.String(fmt.Sprintf("bytes=%d-%d", start, end)),
	}

	result, err := s3Source.client.GetObject(ctx, input)
	if err != nil {
		return nil, classifyS3Error(fmt.Errorf("getting object range: %w", err))
	}

	return result.Body, nil
}

// AcceptsRanges reports whether the server accepts Range requests.
// S3 always supports range requests.
func (s3Source *S3Source) AcceptsRanges(_ context.Context) (bool, error) {
	return true, nil
}

// Upload uploads content to S3.
func (s3Source *S3Source) Upload(ctx context.Context, reader io.Reader) error {
	_, err := s3Source.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s3Source.bucket),
		Key:    aws.String(s3Source.key),
		Body:   reader,
	})
	if err != nil {
		return fmt.Errorf("putting object: %w", err)
	}

	return nil
}

// Exists checks if the object exists in S3.
func (s3Source *S3Source) Exists(ctx context.Context) (bool, error) {
	_, err := s3Source.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s3Source.bucket),
		Key:    aws.String(s3Source.key),
	})
	if err != nil {
		// Check if it's a "not found" error.
		if strings.Contains(err.Error(), "NotFound") || strings.Contains(err.Error(), "404") {
			return false, nil
		}

		return false, fmt.Errorf("head object: %w", err)
	}

	return true, nil
}
