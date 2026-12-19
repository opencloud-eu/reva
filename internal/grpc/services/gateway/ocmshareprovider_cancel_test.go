// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
)

// ocmRemoteClient returns as soon as its context ends, as a connection does,
// while the provider is still working on the request.
type ocmRemoteClient struct {
	*ocmShareClient
	calls   sync.WaitGroup
	started atomic.Int32
	lost    bool
	token   string
}

func (c *ocmRemoteClient) start(ctx context.Context) {
	c.started.Add(1)
	c.token, _ = ctxpkg.ContextGetToken(ctx)
}

var errReplyLost = errors.New("connection lost")

func remoteCall[T any](ctx context.Context, calls *sync.WaitGroup, call func() (T, error)) (T, error) {
	type reply struct {
		res T
		err error
	}
	done := make(chan reply, 1)
	calls.Go(func() {
		res, err := call()
		done <- reply{res, err}
	})
	select {
	case r := <-done:
		return r.res, r.err
	case <-ctx.Done():
		var none T
		return none, status.FromContextError(ctx.Err()).Err()
	}
}

func (c *ocmRemoteClient) UpdateOCMShare(ctx context.Context, req *ocm.UpdateOCMShareRequest, opts ...grpc.CallOption) (*ocm.UpdateOCMShareResponse, error) {
	c.start(ctx)
	return remoteCall(ctx, &c.calls, func() (*ocm.UpdateOCMShareResponse, error) {
		res, err := c.ocmShareClient.UpdateOCMShare(ctx, req, opts...)
		if c.lost {
			return nil, errReplyLost
		}
		return res, err
	})
}

func (c *ocmRemoteClient) RemoveOCMShare(ctx context.Context, req *ocm.RemoveOCMShareRequest, opts ...grpc.CallOption) (*ocm.RemoveOCMShareResponse, error) {
	c.start(ctx)
	return remoteCall(ctx, &c.calls, func() (*ocm.RemoveOCMShareResponse, error) {
		res, err := c.ocmShareClient.RemoveOCMShare(ctx, req, opts...)
		if c.lost {
			return nil, errReplyLost
		}
		return res, err
	})
}

// cancelDuringNotice returns a gateway and a context that ends once the peer
// has read a notice. The peer answers only after that.
func (f *ocmStorageFixture) cancelDuringNotice(t *testing.T) (*svc, context.Context, *ocmRemoteClient) {
	t.Helper()
	ctx, cancel := context.WithCancel(f.ctx)
	t.Cleanup(cancel)
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.posts.Add(1)
		cancel()
		time.Sleep(100 * time.Millisecond)
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(peer.Close)
	f.peer = peer.URL + "/ocm"
	s, remote := f.remoteGateway(t)
	return s, ctxpkg.ContextSetToken(ctx, "caller"), remote
}

func (f *ocmStorageFixture) remoteGateway(t *testing.T) (*svc, *ocmRemoteClient) {
	t.Helper()
	s, shares := f.gateway(t)
	remote := &ocmRemoteClient{ocmShareClient: shares}
	pool.RemoveSelector("SharingOCMSelector" + s.c.OCMShareProviderEndpoint)
	pool.GetSelector("SharingOCMSelector", s.c.OCMShareProviderEndpoint, func(grpc.ClientConnInterface) ocm.OcmAPIClient { return remote })
	return s, remote
}

func TestOCMRemoveFinishesWhenCallerLeavesDuringNotice(t *testing.T) {
	f := newOCMStorageFixture(t)
	sh := f.share(t, true)
	s, ctx, remote := f.cancelDuringNotice(t)
	_, _ = s.RemoveOCMShare(ctx, &ocm.RemoveOCMShareRequest{Ref: ocmByID(sh)})
	remote.calls.Wait()
	require.EqualValues(t, 1, f.posts.Load())
	_, err := f.repo.GetShare(f.ctx, f.env.Owner, ocmByID(sh))
	require.Error(t, err, "the record must be gone")
	require.Nil(t, f.grant(t), "the grant outlived its share")
	require.Equal(t, "caller", remote.token)
}

func TestOCMUpdateFinishesWhenCallerLeavesDuringNotice(t *testing.T) {
	f := newOCMStorageFixture(t)
	sh := f.share(t, true)
	s, ctx, remote := f.cancelDuringNotice(t)
	_, _ = s.UpdateOCMShare(ctx, ocmEdit(sh, false, 2))
	remote.calls.Wait()
	require.EqualValues(t, 1, f.posts.Load())
	f.requireRecord(t, sh, false, 2)
	f.requireGrant(t, false, 2)
	require.Equal(t, "caller", remote.token)
}

func TestOCMChangeDoesNotStartForCancelledCaller(t *testing.T) {
	f := newOCMStorageFixture(t)
	sh := f.share(t, true)
	s, remote := f.remoteGateway(t)
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	updated, err := s.UpdateOCMShare(ctx, ocmEdit(sh, false, 2))
	requireOCMFailure(t, updated, err)
	removed, err := s.RemoveOCMShare(ctx, &ocm.RemoveOCMShareRequest{Ref: ocmByID(sh)})
	require.False(t, err == nil && removed.GetStatus().GetCode() == rpc.Code_CODE_OK)
	remote.calls.Wait()
	require.Zero(t, remote.started.Load(), "the provider was called")
	require.Zero(t, f.posts.Load())
	f.requireRecord(t, sh, true, 1)
	f.requireGrant(t, true, 1)
}

func TestOCMRemoveWithLostReply(t *testing.T) {
	for _, tc := range []struct {
		name          string
		kept, removed bool
		reread        error
	}{
		{name: "share is gone", removed: true},
		{name: "share still exists", kept: true},
		{name: "share cannot be read", reread: errors.New("share provider unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOCMStorageFixture(t)
			sh := f.share(t, true)
			s, remote := f.remoteGateway(t)
			remote.lost = true
			if tc.kept {
				// The request never reached the provider's store.
				remote.service = refusingOCMRemove{remote.service}
			}
			remote.read = func(read int) error {
				if read > 1 {
					return tc.reread
				}
				return nil
			}
			ctx, logs := f.logged()
			res, err := s.RemoveOCMShare(ctx, &ocm.RemoveOCMShareRequest{Ref: ocmByID(sh)})
			require.False(t, err == nil && res.GetStatus().GetCode() == rpc.Code_CODE_OK, "the lost reply was hidden")
			require.Contains(t, logs.String(), sh.GetId().GetOpaqueId())
			require.NotContains(t, logs.String(), sh.GetToken())
			if tc.reread != nil {
				require.Contains(t, logs.String(), tc.reread.Error())
			}
			if tc.removed {
				require.Nil(t, f.grant(t), "the grant outlived its share")
				return
			}
			require.Zero(t, f.storage.removes.Load())
			f.requireGrant(t, true, 1)
		})
	}
}

type refusingOCMRemove struct{ ocm.OcmAPIServer }

func (refusingOCMRemove) RemoveOCMShare(context.Context, *ocm.RemoveOCMShareRequest) (*ocm.RemoveOCMShareResponse, error) {
	return nil, errReplyLost
}

// The provider can still commit after a lost reply, so a reread proves nothing.
func TestOCMUpdateWithLostReply(t *testing.T) {
	f := newOCMStorageFixture(t)
	sh := f.share(t, true)
	s, remote := f.remoteGateway(t)
	remote.lost = true
	ctx, logs := f.logged()
	res, err := s.UpdateOCMShare(ctx, ocmEdit(sh, false, 2))
	requireOCMFailure(t, res, err)
	require.Zero(t, f.storage.updates.Load())
	require.Contains(t, logs.String(), sh.GetId().GetOpaqueId())
	require.Contains(t, logs.String(), "Save its permissions again")
	require.Contains(t, logs.String(), errReplyLost.Error())
	require.NotContains(t, logs.String(), sh.GetToken())
	f.requireRecord(t, sh, false, 2)
	f.requireGrant(t, true, 1)

	remote.lost = false
	res, err = s.UpdateOCMShare(f.ctx, ocmEdit(sh, false, 2))
	requireOCMCode(t, rpc.Code_CODE_OK, res, err)
	f.requireGrant(t, false, 2)
}

func TestOCMRemoveReportsFailedGrantRemoval(t *testing.T) {
	f := newOCMStorageFixture(t)
	sh := f.share(t, true)
	s, _ := f.gateway(t)
	f.storage.remove = func() error { return errors.New("storage unavailable") }
	ctx, logs := f.logged()
	res, err := s.RemoveOCMShare(ctx, &ocm.RemoveOCMShareRequest{Ref: ocmByID(sh)})
	require.False(t, err == nil && res.GetStatus().GetCode() == rpc.Code_CODE_OK, "the failure was hidden")
	require.Contains(t, logs.String(), sh.GetId().GetOpaqueId())
	f.requireGrant(t, true, 1)
}

func TestOCMRemoveLogsMissingStatus(t *testing.T) {
	for name, reply := range map[string]*ocm.RemoveOCMShareResponse{"missing status": {}, "missing reply": nil} {
		t.Run(name, func(t *testing.T) {
			f := newOCMStorageFixture(t)
			sh := f.share(t, true)
			s, shares := f.gateway(t)
			shares.removed = func(*ocm.RemoveOCMShareResponse) *ocm.RemoveOCMShareResponse { return reply }
			ctx, logs := f.logged()
			res, err := s.RemoveOCMShare(ctx, &ocm.RemoveOCMShareRequest{Ref: ocmByID(sh)})
			requireOCMCode(t, rpc.Code_CODE_INTERNAL, res, err)
			require.Contains(t, logs.String(), sh.GetId().GetOpaqueId())
			require.Zero(t, f.storage.removes.Load())
			f.requireGrant(t, true, 1)
		})
	}
}
