package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"

	"xget/src/config"
	"xget/src/storage"
	"xget/src/verified"
)

var errStore = errors.New("store unavailable")

func TestCacheHas(t *testing.T) {
	tests := []struct {
		name    string
		store   *fakeStore
		want    bool
		wantErr bool
	}{
		{
			name:  "hit",
			store: newFakeStore(map[string][]byte{"abc": []byte("cached")}),
			want:  true,
		},
		{
			name:  "miss",
			store: newFakeStore(nil),
		},
		{
			name:    "error",
			store:   &fakeStore{existsErr: errStore},
			wantErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cache := &Cache{store: test.store}

			got, err := cache.Has(context.Background(), "abc")
			if (err != nil) != test.wantErr {
				t.Fatalf("Has() error = %v, want error %v", err, test.wantErr)
			}

			if got != test.want {
				t.Errorf("Has() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestCacheUpload(t *testing.T) {
	stored := []byte("stored")
	onDisk := []byte("on disk")
	key := hashOf(onDisk)

	tests := []struct {
		name string
		// replace calls Replace instead of Put.
		replace bool
		objects map[string][]byte
		// file is written to the uploaded path; nil leaves it missing.
		file        []byte
		existsErr   error
		wantErr     error
		wantAnyErr  bool
		wantObject  []byte
		wantUploads int
	}{
		{
			name:        "put uploads a missing object",
			file:        onDisk,
			wantObject:  onDisk,
			wantUploads: 1,
		},
		{
			name:       "put skips an existing object",
			objects:    map[string][]byte{key: stored},
			file:       onDisk,
			wantObject: stored,
		},
		{
			name:      "put fails when the store check fails",
			file:      onDisk,
			existsErr: errStore,
			wantErr:   errStore,
		},
		{
			name:       "put fails on a missing file",
			wantAnyErr: true,
		},
		{
			name:    "put refuses a file that does not match the key",
			file:    []byte("tampered"),
			wantErr: verified.ErrChecksumMismatch,
		},
		{
			name:        "replace overwrites an existing object",
			replace:     true,
			objects:     map[string][]byte{key: stored},
			file:        onDisk,
			wantObject:  onDisk,
			wantUploads: 1,
		},
		{
			name:        "replace does not consult the store",
			replace:     true,
			file:        onDisk,
			existsErr:   errStore,
			wantObject:  onDisk,
			wantUploads: 1,
		},
		{
			name:       "replace fails on a missing file",
			replace:    true,
			objects:    map[string][]byte{key: stored},
			wantAnyErr: true,
			wantObject: stored,
		},
		{
			name:       "replace refuses a file that does not match the key",
			replace:    true,
			objects:    map[string][]byte{key: stored},
			file:       []byte("tampered"),
			wantErr:    verified.ErrChecksumMismatch,
			wantObject: stored,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := newFakeStore(test.objects)
			store.existsErr = test.existsErr
			cache := &Cache{store: store}

			path := filepath.Join(t.TempDir(), "file.bin")
			if test.file != nil {
				writeTestFile(t, path, test.file)
			}

			upload := cache.Put
			if test.replace {
				upload = cache.Replace
			}

			err := upload(context.Background(), key, path)
			assertError(t, err, test.wantErr, test.wantAnyErr)

			got, _ := store.object(key)
			if !bytes.Equal(got, test.wantObject) {
				t.Errorf("stored object = %q, want %q", got, test.wantObject)
			}

			if store.uploadCount() != test.wantUploads {
				t.Errorf("uploads = %d, want %d", store.uploadCount(), test.wantUploads)
			}
		})
	}
}

func TestCacheNewSource(t *testing.T) {
	cached := []byte("cached content")
	cache := &Cache{store: newFakeStore(map[string][]byte{"abc": cached})}

	source, err := cache.NewSource(context.Background(), "abc")
	if err != nil {
		t.Fatalf("NewSource: %v", err)
	}

	reader, size, err := source.Download(context.Background(), 0)
	if err != nil {
		t.Fatalf("Download: %v", err)
	}

	defer reader.Close()

	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("reading: %v", err)
	}

	if !bytes.Equal(got, cached) || size != int64(len(cached)) {
		t.Errorf("Download() = %q (size %d), want %q (size %d)", got, size, cached, len(cached))
	}

	// Like S3, a missing object only fails once it is read.
	missing, err := cache.NewSource(context.Background(), "missing")
	if err != nil {
		t.Fatalf("NewSource(missing): %v", err)
	}

	_, _, err = missing.Download(context.Background(), 0)
	if err == nil {
		t.Error("Download of a missing object: error = nil, want an error")
	}
}

func TestS3ObjectStoreBuildsClientOnce(t *testing.T) {
	var builds atomic.Int64

	store := &s3ObjectStore{build: func(_ context.Context, _ config.Alias) (*storage.S3Bucket, error) {
		builds.Add(1)

		return &storage.S3Bucket{}, nil
	}}

	var (
		wait    sync.WaitGroup
		mu      sync.Mutex
		buckets = map[*storage.S3Bucket]bool{}
	)

	for range 20 {
		wait.Go(func() {
			bucket, err := store.open(context.Background())
			if err != nil {
				t.Errorf("open: %v", err)

				return
			}

			mu.Lock()
			defer mu.Unlock()

			buckets[bucket] = true
		})
	}

	wait.Wait()

	if builds.Load() != 1 || len(buckets) != 1 {
		t.Errorf("built %d clients and handed out %d, want one of each", builds.Load(), len(buckets))
	}
}

func TestS3ObjectStoreRetriesFailedBuild(t *testing.T) {
	var builds atomic.Int64

	store := &s3ObjectStore{build: func(_ context.Context, _ config.Alias) (*storage.S3Bucket, error) {
		if builds.Add(1) == 1 {
			return nil, errStore
		}

		return &storage.S3Bucket{}, nil
	}}

	_, err := store.open(context.Background())
	if !errors.Is(err, errStore) {
		t.Fatalf("first open error = %v, want %v", err, errStore)
	}

	bucket, err := store.open(context.Background())
	if err != nil || bucket == nil {
		t.Fatalf("second open = %v, %v; want a client", bucket, err)
	}

	if builds.Load() != 2 {
		t.Errorf("builds = %d, want 2", builds.Load())
	}
}

// assertError fails unless err wraps want, or, with want nil, unless err is
// set exactly when wantAny is.
func assertError(t *testing.T, err, want error, wantAny bool) {
	t.Helper()

	switch {
	case want != nil:
		if !errors.Is(err, want) {
			t.Fatalf("error = %v, want %v", err, want)
		}
	case wantAny:
		if err == nil {
			t.Fatal("error = nil, want an error")
		}
	case err != nil:
		t.Fatalf("unexpected error: %v", err)
	}
}

// fakeStore is an in-memory objectStore.
type fakeStore struct {
	existsErr error
	// failAt, when positive, makes every source stop with errSourceBroken
	// on reaching that byte offset.
	failAt int64
	// onSource, when set, runs each time a source is opened.
	onSource func()
	// vanished makes every object read as missing once Exists has reported
	// it, like an object deleted between the check and the transfer.
	vanished bool

	mu      sync.Mutex
	objects map[string][]byte
	uploads int
}

func newFakeStore(objects map[string][]byte) *fakeStore {
	store := &fakeStore{objects: map[string][]byte{}}
	for key, data := range objects {
		store.objects[key] = bytes.Clone(data)
	}

	return store
}

func (store *fakeStore) Exists(_ context.Context, key string) (bool, error) {
	if store.existsErr != nil {
		return false, store.existsErr
	}

	_, ok := store.object(key)

	return ok, nil
}

func (store *fakeStore) Upload(_ context.Context, key string, body io.Reader) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return fmt.Errorf("reading upload: %w", err)
	}

	store.mu.Lock()
	defer store.mu.Unlock()

	if store.objects == nil {
		store.objects = map[string][]byte{}
	}

	store.objects[key] = data
	store.uploads++

	return nil
}

// Source never fails, like the S3 store: a missing object fails when read.
func (store *fakeStore) Source(_ context.Context, key string) (storage.Source, error) {
	if store.onSource != nil {
		store.onSource()
	}

	data, ok := store.object(key)

	return &memSource{data: data, missing: !ok || store.vanished, failAt: store.failAt}, nil
}

func (store *fakeStore) object(key string) ([]byte, bool) {
	store.mu.Lock()
	defer store.mu.Unlock()

	data, ok := store.objects[key]

	return data, ok
}

func (store *fakeStore) uploadCount() int {
	store.mu.Lock()
	defer store.mu.Unlock()

	return store.uploads
}

var (
	// errNoSuchObject is what memSource reports for a missing object; like
	// S3's NoSuchKey it is permanent.
	errNoSuchObject = fmt.Errorf("%w: no such object", storage.ErrPermanent)
	// errSourceBroken is what memSource reports on reaching failAt.
	errSourceBroken = errors.New("connection reset")
)

// memSource serves bytes from memory and supports ranges, like an S3 object.
type memSource struct {
	data    []byte
	missing bool
	// failAt, when positive, ends every read at that offset with errSourceBroken.
	failAt int64
}

// read returns a reader over data[start:end], cut short at failAt.
func (source *memSource) read(start, end int64) io.ReadCloser {
	breaks := source.failAt > 0
	if breaks {
		breaks = end > source.failAt
	}

	if !breaks {
		return io.NopCloser(bytes.NewReader(source.data[start:end]))
	}

	cut := max(start, source.failAt)

	return io.NopCloser(io.MultiReader(
		bytes.NewReader(source.data[start:cut]),
		iotest.ErrReader(errSourceBroken),
	))
}

func (source *memSource) Download(_ context.Context, offset int64) (io.ReadCloser, int64, error) {
	if source.missing {
		return nil, 0, errNoSuchObject
	}

	if offset < 0 || offset > int64(len(source.data)) {
		return nil, 0, fmt.Errorf("offset %d beyond %d bytes", offset, len(source.data))
	}

	return source.read(offset, int64(len(source.data))), int64(len(source.data)), nil
}

func (source *memSource) GetSize(_ context.Context) (int64, error) {
	if source.missing {
		return 0, errNoSuchObject
	}

	return int64(len(source.data)), nil
}

func (source *memSource) DownloadRange(_ context.Context, start, end int64) (io.ReadCloser, error) {
	if source.missing {
		return nil, errNoSuchObject
	}

	if start < 0 || end >= int64(len(source.data)) || start > end {
		return nil, fmt.Errorf("range %d-%d outside %d bytes", start, end, len(source.data))
	}

	return source.read(start, end+1), nil
}

func (source *memSource) AcceptsRanges(_ context.Context) (bool, error) {
	return true, nil
}
