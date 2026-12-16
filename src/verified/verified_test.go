package verified

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var (
	content = []byte(strings.Repeat("abcdefghij", 200))
	// tampered has the same size as content, so only a full re-hash notices it.
	tampered = []byte(strings.Repeat("ABCDEFGHIJ", 200))
)

func TestCheck(t *testing.T) {
	tests := []struct {
		name string
		// prepare lays out dest (and its sidecar) in a fresh temp dir.
		prepare     func(t *testing.T, dest string)
		fullVerify  bool
		want        Outcome
		wantErr     bool
		wantSidecar bool
	}{
		{
			name:    "missing file",
			prepare: func(_ *testing.T, _ string) {},
			want:    Absent,
		},
		{
			name: "directory",
			prepare: func(t *testing.T, dest string) {
				t.Helper()

				err := os.Mkdir(dest, 0o755)
				if err != nil {
					t.Fatalf("creating directory: %v", err)
				}
			},
			wantErr: true,
		},
		{
			name: "trusts sidecar when size and mtime are unchanged",
			prepare: func(t *testing.T, dest string) {
				t.Helper()
				writeVerified(t, dest)
				rewriteKeepingModTime(t, dest, tampered)
			},
			want:        Trusted,
			wantSidecar: true,
		},
		{
			name: "stale mtime re-hashes",
			prepare: func(t *testing.T, dest string) {
				t.Helper()
				writeVerified(t, dest)
				setTestModTime(t, dest, statTestFile(t, dest).ModTime().Add(time.Second))
			},
			want:        Rehashed,
			wantSidecar: true,
		},
		{
			name: "stale size re-hashes and drops sidecar on mismatch",
			prepare: func(t *testing.T, dest string) {
				t.Helper()
				writeVerified(t, dest)
				rewriteKeepingModTime(t, dest, append(bytes.Clone(content), '!'))
			},
			want: Mismatch,
		},
		{
			name: "wrong hash in sidecar re-hashes",
			prepare: func(t *testing.T, dest string) {
				t.Helper()
				writeTestFile(t, dest, content)

				err := writeSidecar(dest, hashOf([]byte("other")), statTestFile(t, dest))
				if err != nil {
					t.Fatalf("writeSidecar: %v", err)
				}
			},
			want:        Rehashed,
			wantSidecar: true,
		},
		{
			name: "corrupt sidecar re-hashes",
			prepare: func(t *testing.T, dest string) {
				t.Helper()
				writeTestFile(t, dest, content)
				writeTestFile(t, sidecarPath(dest), []byte("{not json"))
			},
			want:        Rehashed,
			wantSidecar: true,
		},
		{
			name: "valid file without sidecar gets one",
			prepare: func(t *testing.T, dest string) {
				t.Helper()
				writeTestFile(t, dest, content)
			},
			want:        Rehashed,
			wantSidecar: true,
		},
		{
			name: "invalid file without sidecar",
			prepare: func(t *testing.T, dest string) {
				t.Helper()
				writeTestFile(t, dest, tampered)
			},
			want: Mismatch,
		},
		{
			name: "full verify ignores sidecar and drops it on mismatch",
			prepare: func(t *testing.T, dest string) {
				t.Helper()
				writeVerified(t, dest)
				rewriteKeepingModTime(t, dest, tampered)
			},
			fullVerify: true,
			want:       Mismatch,
		},
		{
			name:        "full verify refreshes sidecar of a valid file",
			prepare:     writeVerified,
			fullVerify:  true,
			want:        Rehashed,
			wantSidecar: true,
		},
		{
			name: "sidecar unwritable is not an error",
			prepare: func(t *testing.T, dest string) {
				t.Helper()
				writeTestFile(t, dest, content)
				blockSidecar(t, dest)
			},
			want: Rehashed,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "file.bin")
			test.prepare(t, dest)

			got, err := Check(context.Background(), dest, hashOf(content), test.fullVerify)
			if test.wantErr {
				if err == nil {
					t.Fatalf("Check() = %v, want an error", got)
				}

				return
			}

			if err != nil {
				t.Fatalf("Check: %v", err)
			}

			if got != test.want {
				t.Errorf("Check() = %v, want %v", got, test.want)
			}

			assertSidecar(t, dest, test.wantSidecar)
		})
	}
}

func TestCheckCancelledKeepsSidecar(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "file.bin")
	writeVerified(t, dest)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// fullVerify forces a re-hash, which the cancelled ctx interrupts.
	_, err := Check(ctx, dest, hashOf(content), true)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Check() error = %v, want context.Canceled", err)
	}

	assertSidecar(t, dest, true)
}

func TestCheckReplacesSymlinkedSidecar(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "file.bin")
	victim := filepath.Join(dir, "victim.txt")

	writeTestFile(t, dest, content)
	writeTestFile(t, victim, []byte("keep me"))

	err := os.Symlink(victim, sidecarPath(dest))
	if err != nil {
		t.Fatalf("creating symlink: %v", err)
	}

	got, err := Check(context.Background(), dest, hashOf(content), false)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}

	if got != Rehashed {
		t.Errorf("Check() = %v, want %v", got, Rehashed)
	}

	assertFileContent(t, victim, []byte("keep me"))

	info, err := os.Lstat(sidecarPath(dest))
	if err != nil {
		t.Fatalf("stating sidecar: %v", err)
	}

	if info.Mode()&os.ModeSymlink != 0 {
		t.Error("sidecar is still a symlink")
	}

	assertSidecar(t, dest, true)
}

func TestCommit(t *testing.T) {
	tests := []struct {
		name string
		// partial is written to the .partial file; nil leaves it missing.
		partial     []byte
		blockSide   bool
		cancelled   bool
		wantErr     error
		wantAnyErr  bool
		wantDest    []byte
		wantPartial bool
		wantSidecar bool
	}{
		{
			name:        "match renames and records sidecar",
			partial:     content,
			wantDest:    content,
			wantSidecar: true,
		},
		{
			name:     "mismatch removes partial and keeps old dest",
			partial:  tampered,
			wantErr:  ErrChecksumMismatch,
			wantDest: []byte("old"),
		},
		{
			name:      "sidecar unwritable is not an error",
			partial:   content,
			blockSide: true,
			wantDest:  content,
		},
		{
			name:        "cancelled while hashing keeps partial",
			partial:     content,
			cancelled:   true,
			wantErr:     context.Canceled,
			wantDest:    []byte("old"),
			wantPartial: true,
		},
		{
			name:       "missing partial",
			wantAnyErr: true,
			wantDest:   []byte("old"),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "file.bin")
			partial := dest + ".partial"

			// An older, unverified dest: Commit must only replace it on a match.
			writeTestFile(t, dest, []byte("old"))

			if test.partial != nil {
				writeTestFile(t, partial, test.partial)
			}

			if test.blockSide {
				blockSidecar(t, dest)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			if test.cancelled {
				cancel()
			}

			err := Commit(ctx, partial, dest, hashOf(content))

			switch {
			case test.wantErr != nil:
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("Commit() error = %v, want %v", err, test.wantErr)
				}
			case test.wantAnyErr:
				if err == nil {
					t.Fatal("Commit() error = nil, want an error")
				}
			case err != nil:
				t.Fatalf("Commit: %v", err)
			}

			assertFileContent(t, dest, test.wantDest)
			assertExists(t, partial, test.wantPartial)
			assertSidecar(t, dest, test.wantSidecar)
		})
	}
}

func TestOutcomeVerified(t *testing.T) {
	tests := []struct {
		outcome Outcome
		want    bool
	}{
		{outcome: Absent, want: false},
		{outcome: Mismatch, want: false},
		{outcome: Trusted, want: true},
		{outcome: Rehashed, want: true},
	}

	for _, test := range tests {
		t.Run(test.outcome.String(), func(t *testing.T) {
			got := test.outcome.Verified()
			if got != test.want {
				t.Errorf("%v.Verified() = %v, want %v", test.outcome, got, test.want)
			}
		})
	}
}

// assertSidecar checks whether dest carries a sidecar, and that a present one
// records content's hash for dest as it is now.
func assertSidecar(t *testing.T, dest string, want bool) {
	t.Helper()

	// A directory at the sidecar path is a blocker (see blockSidecar), not a sidecar.
	info, err := os.Lstat(sidecarPath(dest))
	exists := err == nil && info.Mode().IsRegular()

	if exists != want {
		t.Fatalf("sidecar exists = %v, want %v", exists, want)
	}

	if want && !sidecarMatches(dest, hashOf(content), statTestFile(t, dest)) {
		t.Error("sidecar does not record the verification of dest")
	}
}

// writeVerified writes content to dest along with a matching sidecar.
func writeVerified(t *testing.T, dest string) {
	t.Helper()
	writeTestFile(t, dest, content)

	err := writeSidecar(dest, hashOf(content), statTestFile(t, dest))
	if err != nil {
		t.Fatalf("writeSidecar: %v", err)
	}
}

// rewriteKeepingModTime replaces dest's bytes but restores its mtime.
func rewriteKeepingModTime(t *testing.T, dest string, data []byte) {
	t.Helper()

	modTime := statTestFile(t, dest).ModTime()
	writeTestFile(t, dest, data)
	setTestModTime(t, dest, modTime)
}

// blockSidecar puts a non-empty directory at the sidecar path, so the sidecar
// can neither be renamed into place nor removed.
func blockSidecar(t *testing.T, dest string) {
	t.Helper()

	blocker := sidecarPath(dest)

	err := os.Mkdir(blocker, 0o755)
	if err != nil {
		t.Fatalf("creating sidecar blocker: %v", err)
	}

	writeTestFile(t, filepath.Join(blocker, "keep"), nil)

	t.Cleanup(func() {
		info, statErr := os.Stat(blocker)
		if statErr != nil || !info.IsDir() {
			t.Errorf("sidecar blocker at %s was replaced", blocker)
		}
	})
}

func hashOf(data []byte) string {
	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:])
}

func assertFileContent(t *testing.T, path string, want []byte) {
	t.Helper()

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}

	if !bytes.Equal(got, want) {
		t.Errorf("content of %s: got %q, want %q", path, truncate(got), truncate(want))
	}
}

func assertExists(t *testing.T, path string, want bool) {
	t.Helper()

	_, err := os.Stat(path)
	exists := err == nil

	if exists != want {
		t.Errorf("%s exists = %v, want %v", path, exists, want)
	}
}

func truncate(data []byte) []byte {
	const limit = 16
	if len(data) <= limit {
		return data
	}

	return data[:limit]
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()

	err := os.WriteFile(path, data, 0o600)
	if err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}

func statTestFile(t *testing.T, path string) os.FileInfo {
	t.Helper()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stating %s: %v", path, err)
	}

	return info
}

func setTestModTime(t *testing.T, path string, modTime time.Time) {
	t.Helper()

	err := os.Chtimes(path, modTime, modTime)
	if err != nil {
		t.Fatalf("setting mtime of %s: %v", path, err)
	}
}
