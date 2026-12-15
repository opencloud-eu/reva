// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package spacefs

import "golang.org/x/sys/unix"

// dirFlag opens the folders on the way to a file, see spacefs_linux.go
const dirFlag = unix.O_RDONLY
