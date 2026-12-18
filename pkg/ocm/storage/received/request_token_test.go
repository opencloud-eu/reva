// Copyright 2018-2026 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// In applying this license, CERN does not waive the privileges and immunities
// granted to it by virtue of its status as an Intergovernmental Organization
// or submit itself to any jurisdiction.

package ocm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocmpb "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/status"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	cs3mocks "github.com/opencloud-eu/reva/v3/tests/cs3mocks/mocks"
)

// The storage provider that serves DELETE and file creation runs the request of
// the signed-in user, so the driver must use that user's token. Only the data
// provider has a service account configured, so a driver without one has to
// work when the request carries its token.
func TestMountedWritesUseTheRequestToken(t *testing.T) {
	for _, tc := range writeCases() {
		t.Run(tc.name, func(t *testing.T) {
			owner := &scriptedOwner{status: tc.status, hits: map[string]int{}, bytes: "owner bytes", etag: `"etag-1"`, exists: true}
			auth := &authRecorder{next: owner}
			srv := httptest.NewServer(auth)
			defer srv.Close()
			d, ctx, gw := mountedDriverWith(t, srv, &config{}, true, status.NewUnauthenticated(t.Context(), nil, "unknown user"))

			err := tc.op(d, ctx, &provider.Reference{Path: "/share-1/" + tc.path})

			st := status.NewStatusFromErrType(ctx, "op", err)
			require.Equal(t, tc.wantCode, st.GetCode(), "owner answered %v (%v)", tc.status, err)
			require.Equal(t, 1, owner.hits[tc.hit], "the owner saw one %s (hits %v)", tc.hit, owner.hits)
			gw.mock.AssertNotCalled(t, "Authenticate", mock.Anything, mock.Anything)

			// the share is looked up for the caller of the request: with the request's
			// own context and token, and without a user id the client could choose
			require.NotNil(t, gw.lookup, "the share was looked up")
			token, _ := ctxpkg.ContextGetToken(gw.lookupCtx)
			require.Equal(t, "request-token", token)
			require.NotContains(t, gw.lookup.GetOpaque().GetMap(), "userid")

			// the owner is given the share's secret and never the user's token
			require.Equal(t, []string{"Bearer owner-secret"}, auth.headers())
		})
	}
}

// A context whose request is gone has no token. It still goes through the
// service account, for the executant of the request.
func TestMountedWritesWithoutTokenUseTheServiceAccount(t *testing.T) {
	for _, tc := range writeCases() {
		if tc.wantCode != rpc.Code_CODE_OK {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			owner := &scriptedOwner{status: tc.status, hits: map[string]int{}, bytes: "owner bytes", etag: `"etag-1"`, exists: true}
			auth := &authRecorder{next: owner}
			srv := httptest.NewServer(auth)
			defer srv.Close()
			d, ctx, gw := mountedDriverWith(t, srv, &config{ServiceAccountID: "svc", ServiceAccountSecret: "svc-secret"}, false, status.NewOK(t.Context()))

			err := tc.op(d, ctx, &provider.Reference{Path: "/share-1/" + tc.path})

			require.NoError(t, err)
			require.Equal(t, 1, owner.hits[tc.hit], "the owner saw one %s (hits %v)", tc.hit, owner.hits)
			gw.mock.AssertNumberOfCalls(t, "Authenticate", 1)
			require.Contains(t, gw.lookup.GetOpaque().GetMap(), "userid", "the lookup is for the executant")
			require.Equal(t, []string{"Bearer owner-secret"}, auth.headers())
		})
	}
}

type writeCase struct {
	name     string
	op       func(*driver, context.Context, *provider.Reference) error
	path     string
	status   map[string]int
	wantCode rpc.Code
	hit      string
}

func writeCases() []writeCase {
	del := func(d *driver, ctx context.Context, ref *provider.Reference) error {
		_, err := d.Delete(ctx, ref)
		return err
	}
	touch := func(d *driver, ctx context.Context, ref *provider.Reference) error {
		_, err := d.TouchFile(ctx, ref, false, "")
		return err
	}
	return []writeCase{
		{"DELETE done", del, "file.txt", map[string]int{"DELETE": 204}, rpc.Code_CODE_OK, "DELETE"},
		{"DELETE denied", del, "file.txt", map[string]int{"DELETE": 403}, rpc.Code_CODE_PERMISSION_DENIED, "DELETE"},
		{"TouchFile done", touch, "new.txt", map[string]int{"PUT": 201}, rpc.Code_CODE_OK, "PUT"},
		{"TouchFile denied", touch, "new.txt", map[string]int{"PUT": 403}, rpc.Code_CODE_PERMISSION_DENIED, "PUT"},
	}
}

// authRecorder remembers the credentials the owner is given.
type authRecorder struct {
	next http.Handler
	mu   sync.Mutex
	seen []string
}

func (a *authRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.seen = append(a.seen, r.Header.Get("Authorization"))
	a.mu.Unlock()
	a.next.ServeHTTP(w, r)
}

func (a *authRecorder) headers() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.seen...)
}

// recordingGateway is the gateway mock plus the share lookup it was given.
type recordingGateway struct {
	mock      *cs3mocks.GatewayAPIClient
	lookup    *ocmpb.GetReceivedOCMShareRequest
	lookupCtx context.Context
}

// mountedDriverWith is a driver as the storage provider runs it, with the given
// config and a gateway whose Authenticate answers authStatus. The context
// carries the user, and the request token when withToken is set.
func mountedDriverWith(t *testing.T, owner *httptest.Server, cfg *config, withToken bool, authStatus *rpc.Status) (*driver, context.Context, *recordingGateway) {
	t.Helper()
	const gatewaySVC = "dns:///ocm-received-request-token-test"
	rec := &recordingGateway{mock: &cs3mocks.GatewayAPIClient{}}
	rec.mock.On("Authenticate", mock.Anything, mock.Anything).
		Return(&gateway.AuthenticateResponse{Status: authStatus, Token: "service-token"}, nil).Maybe()
	rec.mock.On("GetReceivedOCMShare", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			rec.lookupCtx = args.Get(0).(context.Context)
			rec.lookup = args.Get(1).(*ocmpb.GetReceivedOCMShareRequest)
		}).
		Return(&ocmpb.GetReceivedOCMShareResponse{
			Status: status.NewOK(t.Context()),
			Share: &ocmpb.ReceivedShare{
				Id: &ocmpb.ShareId{OpaqueId: "share-1"},
				Protocols: []*ocmpb.Protocol{{Term: &ocmpb.Protocol_WebdavOptions{
					WebdavOptions: &ocmpb.WebDAVProtocol{Uri: owner.URL, SharedSecret: "owner-secret"},
				}}},
			},
		}, nil)

	pool.RemoveSelector("GatewaySelector" + gatewaySVC)
	t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + gatewaySVC) })
	sel := pool.GetSelector("GatewaySelector", gatewaySVC, func(grpc.ClientConnInterface) gateway.GatewayAPIClient { return rec.mock })

	ctx := ctxpkg.ContextSetUser(t.Context(), &userpb.User{Id: &userpb.UserId{OpaqueId: "recipient"}})
	if withToken {
		ctx = ctxpkg.ContextSetToken(ctx, "request-token")
	}
	return &driver{c: cfg, gateway: sel}, ctx, rec
}
