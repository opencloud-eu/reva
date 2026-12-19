// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"testing"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/stretchr/testify/require"
)

func TestOCMRemoveKeepsGrantWhenRefused(t *testing.T) {
	for name, reply := range map[string]*ocm.RemoveOCMShareResponse{
		"internal":       {Status: &rpc.Status{Code: rpc.Code_CODE_INTERNAL}},
		"not found":      {Status: &rpc.Status{Code: rpc.Code_CODE_NOT_FOUND}},
		"missing status": {},
		"missing reply":  nil,
	} {
		t.Run(name, func(t *testing.T) {
			f := newOCMStorageFixture(t)
			sh := f.share(t, true)
			s, shares := f.gateway(t)
			shares.removed = func(*ocm.RemoveOCMShareResponse) *ocm.RemoveOCMShareResponse { return reply }
			res, err := s.RemoveOCMShare(f.ctx, &ocm.RemoveOCMShareRequest{Ref: ocmByID(sh)})
			require.NoError(t, err)
			require.Zero(t, f.storage.removes.Load(), "a refused delete removed the storage grant")
			want := reply.GetStatus().GetCode()
			if want == rpc.Code_CODE_INVALID {
				want = rpc.Code_CODE_INTERNAL
			}
			require.Equal(t, want, res.GetStatus().GetCode())
			f.requireGrant(t, true, 1)
		})
	}
}
