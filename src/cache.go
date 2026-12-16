package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"

	"xget/src/config"
	"xget/src/storage"
	"xget/src/verified"
)

// objectStore is what Cache needs from its backing store, keyed by content hash.
type objectStore interface {
	Exists(ctx context.Context, key string) (bool, error)
	Upload(ctx context.Context, key string, body io.Reader) error
	Source(ctx context.Context, key string) (storage.Source, error)
}

// Cache is a shared store holding file contents keyed by their SHA256 hash.
type Cache struct {
	store objectStore
}

// NewCache creates a Cache backed by the configured S3 alias.
// Returns nil if cache is not enabled.
func NewCache(cfg *config.Config) *Cache {
	alias, ok := cfg.GetCacheAlias()
	if !ok {
		return nil
	}

	return &Cache{store: &s3ObjectStore{alias: alias, build: storage.NewS3Bucket}}
}

// NewSource creates a download source for the cached object stored under the
// given SHA256 hash.
func (cache *Cache) NewSource(ctx context.Context, sha256Hash string) (storage.Source, error) {
	source, err := cache.store.Source(ctx, sha256Hash)
	if err != nil {
		return nil, fmt.Errorf("opening cache object: %w", err)
	}

	return source, nil
}

// Has reports whether an object with the given SHA256 hash is present in cache.
func (cache *Cache) Has(ctx context.Context, sha256Hash string) (bool, error) {
	exists, err := cache.store.Exists(ctx, sha256Hash)
	if err != nil {
		return false, fmt.Errorf("checking cache: %w", err)
	}

	return exists, nil
}

// Put uploads the file at sourcePath under its SHA256 hash, unless the cache
// already holds that hash. The file must verify against the hash.
func (cache *Cache) Put(ctx context.Context, sha256Hash, sourcePath string) error {
	exists, err := cache.store.Exists(ctx, sha256Hash)
	if err != nil {
		return fmt.Errorf("checking cache: %w", err)
	}

	if exists {
		return nil
	}

	return cache.upload(ctx, sha256Hash, sourcePath)
}

// Replace uploads the file at sourcePath under its SHA256 hash, overwriting
// whatever the cache holds there. It repairs an object whose bytes do not
// match its key. The file must verify against the hash.
func (cache *Cache) Replace(ctx context.Context, sha256Hash, sourcePath string) error {
	return cache.upload(ctx, sha256Hash, sourcePath)
}

// upload stores sourcePath under sha256Hash. The cache is shared and keyed by
// content, so bytes that do not match their key would poison every later
// fetch: the file is checked first. A file just committed by a transfer has a
// fresh sidecar, so this costs a stat, not a re-hash.
func (cache *Cache) upload(ctx context.Context, sha256Hash, sourcePath string) error {
	outcome, err := verified.Check(ctx, sourcePath, sha256Hash, false)
	if err != nil {
		return fmt.Errorf("verifying %s before upload: %w", sourcePath, err)
	}

	if !outcome.Verified() {
		return fmt.Errorf("refusing to upload %s: %w", sourcePath, verified.ErrChecksumMismatch)
	}

	file, err := os.Open(sourcePath)
	if err != nil {
		return fmt.Errorf("opening source file: %w", err)
	}

	defer file.Close()

	err = cache.store.Upload(ctx, sha256Hash, file)
	if err != nil {
		return fmt.Errorf("uploading to cache: %w", err)
	}

	return nil
}

// s3ObjectStore is the objectStore backed by an S3/MinIO alias. Its client is
// built on first use and then shared by every call; a failed build is retried
// on the next call.
type s3ObjectStore struct {
	alias config.Alias
	// build creates the bucket client; storage.NewS3Bucket outside tests.
	build func(ctx context.Context, alias config.Alias) (*storage.S3Bucket, error)

	mu     sync.Mutex
	bucket *storage.S3Bucket
}

func (store *s3ObjectStore) Exists(ctx context.Context, key string) (bool, error) {
	bucket, err := store.open(ctx)
	if err != nil {
		return false, err
	}

	exists, err := bucket.Object(key).Exists(ctx)
	if err != nil {
		return false, fmt.Errorf("checking object %s: %w", key, err)
	}

	return exists, nil
}

func (store *s3ObjectStore) Upload(ctx context.Context, key string, body io.Reader) error {
	bucket, err := store.open(ctx)
	if err != nil {
		return err
	}

	err = bucket.Object(key).Upload(ctx, body)
	if err != nil {
		return fmt.Errorf("uploading object %s: %w", key, err)
	}

	return nil
}

func (store *s3ObjectStore) Source(ctx context.Context, key string) (storage.Source, error) {
	bucket, err := store.open(ctx)
	if err != nil {
		return nil, err
	}

	return bucket.Object(key), nil
}

// open returns the shared bucket client, building it on first use. The lock
// is held while building, so concurrent first callers wait for one build
// instead of each making a client; building only loads local AWS config.
func (store *s3ObjectStore) open(ctx context.Context) (*storage.S3Bucket, error) {
	store.mu.Lock()
	defer store.mu.Unlock()

	if store.bucket != nil {
		return store.bucket, nil
	}

	bucket, err := store.build(ctx, store.alias)
	if err != nil {
		return nil, fmt.Errorf("opening cache bucket: %w", err)
	}

	store.bucket = bucket

	return bucket, nil
}
