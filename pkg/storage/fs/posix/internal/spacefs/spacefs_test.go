// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package spacefs_test

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/internal/spacefs"
)

// newSpace creates a space root with private/secret.txt and shared/file.txt, and a
// file outside of it
func newSpace(t *testing.T) (spaceRoot, outside string) {
	t.Helper()
	dir := t.TempDir()
	spaceRoot = filepath.Join(dir, "space")
	for _, d := range []string{"private", "shared"} {
		if err := os.MkdirAll(filepath.Join(spaceRoot, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, content string) {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(spaceRoot, "private", "secret.txt"), "secret")
	write(filepath.Join(spaceRoot, "shared", "file.txt"), "shared")
	outside = filepath.Join(dir, "outside")
	if err := os.Mkdir(outside, 0700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(outside, "secret.txt"), "outside")
	return spaceRoot, outside
}

func readAll(t *testing.T, f *os.File) string {
	t.Helper()
	defer func() {
		_ = f.Close()
	}()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestOpenReadsARegularFile(t *testing.T) {
	spaceRoot, _ := newSpace(t)
	path := filepath.Join(spaceRoot, "shared", "file.txt")

	f, err := spacefs.Open(spaceRoot, path, os.O_RDONLY)
	if err != nil {
		t.Fatal(err)
	}
	if f.Name() != path {
		t.Errorf("name = %q, want %q", f.Name(), path)
	}
	if got := readAll(t, f); got != "shared" {
		t.Errorf("read %q, want %q", got, "shared")
	}
}

func TestOpenFollowsASymlinkedSpaceRoot(t *testing.T) {
	spaceRoot, _ := newSpace(t)
	link := filepath.Join(t.TempDir(), "space-link")
	if err := os.Symlink(spaceRoot, link); err != nil {
		t.Fatal(err)
	}

	f, err := spacefs.Open(link, filepath.Join(link, "shared", "file.txt"), os.O_RDONLY)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, f); got != "shared" {
		t.Errorf("read %q, want %q", got, "shared")
	}
}

func TestOpenRefusesSymlinks(t *testing.T) {
	tests := []struct {
		name string
		// swap replaces a part of the space with a symlink and returns the path to open
		swap func(t *testing.T, spaceRoot, outside string) string
	}{
		{"file to a file in the space", func(t *testing.T, spaceRoot, _ string) string {
			return replaceWithSymlink(t, filepath.Join(spaceRoot, "private", "secret.txt"), filepath.Join(spaceRoot, "shared", "file.txt"))
		}},
		{"file to a file outside", func(t *testing.T, spaceRoot, outside string) string {
			return replaceWithSymlink(t, filepath.Join(outside, "secret.txt"), filepath.Join(spaceRoot, "shared", "file.txt"))
		}},
		{"folder to a folder in the space", func(t *testing.T, spaceRoot, _ string) string {
			replaceWithSymlink(t, filepath.Join(spaceRoot, "private"), filepath.Join(spaceRoot, "shared"))
			return filepath.Join(spaceRoot, "shared", "secret.txt")
		}},
		{"folder to a folder outside", func(t *testing.T, spaceRoot, outside string) string {
			replaceWithSymlink(t, outside, filepath.Join(spaceRoot, "shared"))
			return filepath.Join(spaceRoot, "shared", "secret.txt")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spaceRoot, outside := newSpace(t)
			path := tt.swap(t, spaceRoot, outside)

			f, err := spacefs.Open(spaceRoot, path, os.O_RDONLY)
			if err == nil {
				t.Fatalf("read %q through a symlink", readAll(t, f))
			}
			if !errors.Is(err, syscall.ELOOP) {
				t.Errorf("err = %v, want ELOOP", err)
			}
		})
	}
}

func TestOpenReportsAFileInPlaceOfAFolder(t *testing.T) {
	spaceRoot, _ := newSpace(t)

	_, err := spacefs.Open(spaceRoot, filepath.Join(spaceRoot, "shared", "file.txt", "x"), os.O_RDONLY)
	if !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("err = %v, want ENOTDIR", err)
	}
}

func TestOpenRefusesPathsOutsideTheSpaceRoot(t *testing.T) {
	spaceRoot, outside := newSpace(t)
	for _, path := range []string{
		spaceRoot,
		filepath.Join(outside, "secret.txt"),
		"relative/path",
	} {
		if f, err := spacefs.Open(spaceRoot, path, os.O_RDONLY); err == nil {
			_ = f.Close()
			t.Errorf("opened %q", path)
		}
	}
}

// replaceWithSymlink atomically replaces path with a symlink to target, the way someone
// with write access to the tree on disk could, and returns path
func replaceWithSymlink(t *testing.T, target, path string) string {
	t.Helper()
	staging := path + ".staging"
	if err := os.Symlink(target, staging); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(staging, path); err != nil {
		t.Fatal(err)
	}
	return path
}
