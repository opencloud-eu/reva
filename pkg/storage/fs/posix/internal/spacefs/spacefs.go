// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

// Package spacefs opens the files of a space on disk without following symlinks inside it.
package spacefs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// Open opens the file at path, which must be inside spaceRoot, with the given flags
// (os.O_RDONLY, ...).
//
// Neither the file nor any folder between spaceRoot and the file may be a symlink, or Open
// fails with an error that matches syscall.ELOOP. Someone with write access to the tree
// on disk could otherwise swap in a symlink and make the storage serve another file, also
// one in the same space that the user has no share on. Plain O_NOFOLLOW only covers the
// file itself, and os.Root follows symlinks that stay inside it.
//
// spaceRoot itself may be a symlink, and so may the folders above it.
func Open(spaceRoot, path string, flag int) (*os.File, error) {
	rel, err := filepath.Rel(spaceRoot, path)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return nil, &os.PathError{Op: "open", Path: path, Err: errors.New("not inside the space root " + spaceRoot)}
	}

	dirfd, err := openat(unix.AT_FDCWD, spaceRoot, dirFlag|unix.O_DIRECTORY|unix.O_CLOEXEC)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: spaceRoot, Err: err}
	}

	parts := strings.Split(rel, string(filepath.Separator))
	for i, part := range parts[:len(parts)-1] {
		fd, err := openat(dirfd, part, dirFlag|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC)
		if err != nil {
			err = noFollowErr(dirfd, part, err)
			_ = unix.Close(dirfd)
			return nil, &os.PathError{Op: "open", Path: filepath.Join(spaceRoot, filepath.Join(parts[:i+1]...)), Err: err}
		}
		_ = unix.Close(dirfd)
		dirfd = fd
	}

	fd, err := openat(dirfd, parts[len(parts)-1], flag|unix.O_NOFOLLOW|unix.O_CLOEXEC)
	_ = unix.Close(dirfd)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

func openat(dirfd int, name string, flag int) (int, error) {
	for {
		fd, err := unix.Openat(dirfd, name, flag, 0)
		if err != unix.EINTR {
			return fd, err
		}
	}
}

// noFollowErr makes a symlink in place of a folder fail with ELOOP like one in place of
// the file: with O_DIRECTORY|O_NOFOLLOW, Linux reports ENOTDIR for it, the same as for a
// regular file.
func noFollowErr(dirfd int, name string, err error) error {
	if !errors.Is(err, syscall.ENOTDIR) {
		return err
	}
	var st unix.Stat_t
	if unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return syscall.ELOOP
	}
	return err
}
