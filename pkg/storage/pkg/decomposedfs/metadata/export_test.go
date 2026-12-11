// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package metadata

import "time"

// SetLockWaitWarningForTest sets how long a lock is waited for before a warning is logged and returns a func
// that restores the previous value
func SetLockWaitWarningForTest(d time.Duration) (restore func()) {
	previous := lockWaitWarning
	lockWaitWarning = d
	return func() { lockWaitWarning = previous }
}
