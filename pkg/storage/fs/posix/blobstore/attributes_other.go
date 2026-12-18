// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package blobstore

import "golang.org/x/sys/unix"

// faccessat2 is unix.Faccessat, which has the flags natively outside of Linux
var faccessat2 = unix.Faccessat
