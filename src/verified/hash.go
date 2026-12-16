package verified

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
)

// hashMatches reports whether the file at path hashes to expectedHash. Reading
// stops with ctx's error as soon as ctx is cancelled.
func hashMatches(ctx context.Context, path, expectedHash string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("opening file: %w", err)
	}

	defer file.Close()

	hasher := sha256.New()

	_, err = io.Copy(hasher, contextReader{cancelled: ctx.Err, reader: file})
	if err != nil {
		return false, fmt.Errorf("reading file: %w", err)
	}

	return hex.EncodeToString(hasher.Sum(nil)) == expectedHash, nil
}

// contextReader fails reads once cancelled (a context's Err) reports an
// error, so hashing a large file can be interrupted.
type contextReader struct {
	cancelled func() error
	reader    io.Reader
}

// Read implements io.Reader.
func (ctxReader contextReader) Read(buffer []byte) (int, error) {
	err := ctxReader.cancelled()
	if err != nil {
		return 0, err
	}

	return ctxReader.reader.Read(buffer)
}
