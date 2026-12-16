// Package verified decides whether a destination file holds the content a
// file entry expects, and moves freshly downloaded bytes into place only once
// they match.
//
// It owns the <dest>.xget verification sidecar and the ordering rules around
// it: file info is taken before hashing (so edits made while hashing are not
// trusted), the sidecar is written after the rename to dest (it records dest's
// mtime), and it is removed whenever verification fails.
package verified

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// ErrChecksumMismatch reports that content does not hash to the expected
// SHA256. Check for it with errors.Is.
var ErrChecksumMismatch = errors.New("checksum mismatch")

// Outcome is what Check found at a destination.
type Outcome int

const (
	// Absent means there is no file at dest.
	Absent Outcome = iota
	// Mismatch means a file is present but does not hash to the expected
	// value. Its sidecar has been removed.
	Mismatch
	// Trusted means the sidecar records a verification against the expected
	// hash and size and mtime are unchanged, so the file was not re-hashed.
	Trusted
	// Rehashed means a full re-hash matched. A fresh sidecar was written.
	Rehashed
)

// String returns the outcome's name.
func (outcome Outcome) String() string {
	switch outcome {
	case Absent:
		return "absent"
	case Mismatch:
		return "mismatch"
	case Trusted:
		return "trusted"
	case Rehashed:
		return "rehashed"
	default:
		return fmt.Sprintf("Outcome(%d)", int(outcome))
	}
}

// Verified reports whether the outcome means dest already holds the expected
// content.
func (outcome Outcome) Verified() bool {
	return outcome == Trusted || outcome == Rehashed
}

// Check reports what is at dest relative to sha256Hash. It trusts the
// <dest>.xget sidecar when size and mtime are unchanged, unless fullVerify.
// A directory at dest is an error. Hashing stops when ctx is cancelled.
// The outcome is meaningless when the error is not nil.
func Check(ctx context.Context, dest, sha256Hash string, fullVerify bool) (Outcome, error) {
	// Taken before hashing: a change made while hashing then fails the
	// size/mtime check on later runs instead of being trusted.
	info, err := os.Stat(dest)
	if errors.Is(err, fs.ErrNotExist) {
		return Absent, nil
	}

	if err != nil {
		return Absent, fmt.Errorf("stating destination: %w", err)
	}

	if info.IsDir() {
		return Absent, fmt.Errorf("destination %s is a directory", dest)
	}

	if !fullVerify && sidecarMatches(dest, sha256Hash, info) {
		return Trusted, nil
	}

	matches, err := hashMatches(ctx, dest, sha256Hash)
	if err != nil {
		// An interrupted re-hash proves nothing about dest: keep its sidecar.
		if ctx.Err() == nil {
			removeSidecar(dest)
		}

		return Absent, fmt.Errorf("verifying destination: %w", err)
	}

	if !matches {
		removeSidecar(dest)

		return Mismatch, nil
	}

	recordVerification(dest, sha256Hash, info)

	return Rehashed, nil
}

// Commit hashes partial, and if it matches renames it to dest and records the
// sidecar. On mismatch partial is removed and an error wrapping
// ErrChecksumMismatch is returned. A sidecar write failure is not an error: it
// only costs a re-hash on the next run. If ctx is cancelled while hashing,
// partial is kept.
func Commit(ctx context.Context, partial, dest, sha256Hash string) error {
	matches, err := hashMatches(ctx, partial, sha256Hash)
	if err != nil {
		return fmt.Errorf("verifying checksum: %w", err)
	}

	if !matches {
		os.Remove(partial)

		return fmt.Errorf("%w for %s", ErrChecksumMismatch, dest)
	}

	err = os.Rename(partial, dest)
	if err != nil {
		return fmt.Errorf("renaming file: %w", err)
	}

	recordCommitted(dest, sha256Hash)

	return nil
}

// recordCommitted writes the sidecar for a file just renamed to dest. It stats
// dest after the rename because the sidecar records dest's own mtime.
func recordCommitted(dest, sha256Hash string) {
	info, err := os.Stat(dest)
	if err != nil {
		removeSidecar(dest)

		return
	}

	recordVerification(dest, sha256Hash, info)
}

// recordVerification writes the sidecar that lets later runs skip re-hashing
// dest. A stale sidecar must not survive a failed write, so it is removed.
func recordVerification(dest, sha256Hash string, info os.FileInfo) {
	err := writeSidecar(dest, sha256Hash, info)
	if err != nil {
		removeSidecar(dest)
	}
}
