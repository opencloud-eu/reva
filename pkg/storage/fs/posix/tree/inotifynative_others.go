//go:build !linux

// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"github.com/rs/zerolog"

	"github.com/opencloud-eu/reva/v3/pkg/storage/fs/posix/options"
)

// newInotifyNativeWatcher fails: inotify is only available on Linux.
func newInotifyNativeWatcher(_ *Tree, _ *options.Options, _ *zerolog.Logger) (*NoopWatcher, error) {
	return nil, ErrUnsupportedWatcher
}
