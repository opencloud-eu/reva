// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmshareprovider

import (
	"context"
	"os"
	"testing"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/stretchr/testify/require"
)

// Only a share that is known to be missing may look deleted.
func TestGetOCMShareTellsMissingFromUnreadable(t *testing.T) {
	p := newPendingPeer(t, pendingConfig{Domain: "peer.example"})
	s, ctx := p.open(t, p.File)
	sh := p.store(t, s, ctx, "resource", false)
	read := func(ctx context.Context, id string) rpc.Code {
		res, err := s.GetOCMShare(ctx, &ocm.GetOCMShareRequest{Ref: shareIDReference(&ocm.Share{Id: &ocm.ShareId{OpaqueId: id}})})
		require.NoError(t, err)
		require.Equal(t, res.GetStatus().GetCode() == rpc.Code_CODE_OK, res.GetShare() != nil)
		return res.GetStatus().GetCode()
	}
	stored := sh.GetId().GetOpaqueId()
	require.Equal(t, rpc.Code_CODE_OK, read(ctx, stored))
	require.Equal(t, rpc.Code_CODE_NOT_FOUND, read(ctx, "missing"))

	token, err := s.GetOCMShareByToken(ctx, &ocm.GetOCMShareByTokenRequest{Token: "missing"})
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_NOT_FOUND, token.GetStatus().GetCode(), "an unknown token means the share is missing")

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	data, err := os.ReadFile(p.File)
	require.NoError(t, err)
	for _, id := range []string{stored, "missing"} {
		require.Equal(t, rpc.Code_CODE_INTERNAL, read(cancelled, id), "failed lock")
		require.NoError(t, os.WriteFile(p.File, []byte(`{"shares":`), 0600))
		require.Equal(t, rpc.Code_CODE_INTERNAL, read(ctx, id), "failed decode")
		require.NoError(t, os.Remove(p.File))
		require.NoError(t, os.Mkdir(p.File, 0700))
		require.Equal(t, rpc.Code_CODE_INTERNAL, read(ctx, id), "failed load")
		require.NoError(t, os.Remove(p.File))
		require.NoError(t, os.WriteFile(p.File, data, 0600))
	}
	require.Equal(t, rpc.Code_CODE_OK, read(ctx, stored))
}
