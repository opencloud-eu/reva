// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package json

import (
	"errors"
	"math"

	typespb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
)

// nextShareMtime also serves as the persisted version. Advance it on every
// write, even if the clock stalls or moves backwards.
func nextShareMtime(previous *typespb.Timestamp) (*typespb.Timestamp, error) {
	now := utils.TSNow()
	seconds, nanos := previous.GetSeconds(), previous.GetNanos()
	if now.Seconds > seconds || (now.Seconds == seconds && now.Nanos > nanos) {
		return now, nil
	}
	if nanos < 999999999 {
		return &typespb.Timestamp{Seconds: seconds, Nanos: nanos + 1}, nil
	}
	if seconds == math.MaxUint64 {
		return nil, errors.New("OCM share modification time cannot advance")
	}
	return &typespb.Timestamp{Seconds: seconds + 1}, nil
}
