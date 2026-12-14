// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package spacefs

import "golang.org/x/sys/unix"

// dirFlag opens the folders on the way to a file with O_PATH: they are only used to look
// up the next part of the path, and O_PATH doesn't really open them. A real open of a
// folder makes the NFS client check it with the server (one GETATTR per folder, about
// 0.15 ms each on a LAN), O_PATH costs no NFS operations beyond those of a plain open.
const dirFlag = unix.O_PATH
