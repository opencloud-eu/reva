// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package blobstore

import "golang.org/x/sys/unix"

// faccessat2 is unix.Faccessat2, replaced in tests
var faccessat2 = unix.Faccessat2
