// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmshareprovider

import (
	"net/http"
	"testing"
	"time"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/stretchr/testify/require"
)

// The gateway waits for a delete even if its caller left, so the provider has
// to end a notice that the peer or the directory never answers.
func TestUnsharedNotificationBoundsStalledPeer(t *testing.T) {
	for _, stalled := range []string{"directory", "peer"} {
		t.Run(stalled, func(t *testing.T) {
			forEachPendingRoute(t, func(t *testing.T, p *pendingPeer) {
				p.Timeout = 1
				s, ctx := p.open(t, p.File)
				sh := p.store(t, s, ctx, "resource", false)
				pause := newPendingPause(t, nil)
				if stalled == "directory" {
					p.set(func(int) error { return pause.hold() }, nil)
				} else {
					p.set(nil, func(http.ResponseWriter) { _ = pause.hold() })
				}
				began := time.Now()
				result := start(func() rpc.Code {
					res, err := s.RemoveOCMShare(ctx, &ocm.RemoveOCMShareRequest{Ref: shareIDReference(sh)})
					require.NoError(t, err)
					return res.GetStatus().GetCode()
				})
				pause.await(t)
				select {
				case code := <-result:
					require.Equal(t, rpc.Code_CODE_OK, code)
					require.Less(t, time.Since(began), 4*time.Second)
				case <-time.After(5 * time.Second):
					t.Error("the notice has no deadline")
					pause.release()
					<-result
				}
				require.Empty(t, p.stored(t))
			})
		})
	}
}

func (c pendingConfig) stored(t *testing.T) []*ocm.Share {
	t.Helper()
	s, ctx := c.open(t, c.File)
	res, err := s.ListOCMShares(ctx, &ocm.ListOCMSharesRequest{})
	require.NoError(t, err)
	return res.GetShares()
}
