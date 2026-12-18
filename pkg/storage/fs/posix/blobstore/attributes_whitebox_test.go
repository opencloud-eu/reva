// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package blobstore

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/rs/zerolog"
)

// Without root, a file owned by someone else can't be set up, so keepOwner is tested on its own,
// with the chown failing as it does for a service that may not give away files.
func TestKeepOwnerLeavesTheServiceWriteAccess(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      os.FileMode
		groupKept bool
		want      os.FileMode
	}{
		// e.g. a file of another user that the service may write to through its group
		{"group kept", 0o464, true, 0o664},
		// e.g. a file of another user that the service may write to as one of the others
		{"group not kept", 0o466, false, 0o606},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := chown
			t.Cleanup(func() { chown = previous })
			chown = func(f *os.File, uid, gid int) error {
				if uid == -1 && tc.groupKept {
					return nil
				}
				return &os.PathError{Op: "fchown", Path: f.Name(), Err: syscall.EPERM}
			}
			temp, err := os.Create(filepath.Join(t.TempDir(), "temp"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = temp.Close() }()
			if err := temp.Chmod(tc.mode); err != nil {
				t.Fatal(err)
			}

			log := zerolog.Nop()
			if err := keepOwner(temp, 12345, 12345, tc.mode, &log); err != nil {
				t.Fatal(err)
			}

			fi, err := temp.Stat()
			if err != nil {
				t.Fatal(err)
			}
			if got := fi.Mode().Perm(); got != tc.want {
				t.Errorf("mode %o, want %o", got, tc.want)
			}
		})
	}
}

// Setting the security.* xattrs needs root, so which ones a new version doesn't get is tested on
// its own.
func TestContentBoundAttrsAreNotKept(t *testing.T) {
	for name, want := range map[string]bool{
		"security.capability": true,
		"security.ima":        true,
		"security.evm":        true,
		"security.selinux":    false,
		"user.DOSATTRIB":      false,
		"user.oc.name":        false,
	} {
		if got := isContentBoundAttr(name); got != want {
			t.Errorf("isContentBoundAttr(%q) = %v, want %v", name, got, want)
		}
	}
}
