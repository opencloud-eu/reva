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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
	"github.com/opencloud-eu/reva/v3/pkg/storage"
	cs3mocks "github.com/opencloud-eu/reva/v3/tests/cs3mocks/mocks"
)

// scriptedOwner is the instance that owns the shared file. It answers each
// method with its scripted status (404 when unscripted). A successful PUT stores
// the body under a new ETag and a successful DELETE removes the file, so the
// checks on a refused request prove the refusal left the file alone.
type scriptedOwner struct {
	mu     sync.Mutex
	status map[string]int
	hits   map[string]int
	bytes  string
	etag   string
	exists bool
}

func (o *scriptedOwner) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.hits[r.Method]++
	code, ok := o.status[r.Method]
	if !ok {
		code = http.StatusNotFound
	}
	if code < 300 {
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			o.bytes, o.etag, o.exists = string(b), `"etag-2"`, true
		case http.MethodDelete:
			o.exists = false
		}
	}
	w.WriteHeader(code)
}

// mountedDriver returns a driver whose only share points at the owner.
func mountedDriver(t *testing.T, owner *httptest.Server) (*driver, context.Context) {
	t.Helper()
	const gatewaySVC = "dns:///ocm-received-refusal-test"
	gw := &cs3mocks.GatewayAPIClient{}
	gw.On("Authenticate", mock.Anything, mock.Anything).
		Return(&gateway.AuthenticateResponse{Status: status.NewOK(t.Context()), Token: "service-token"}, nil)
	gw.On("GetReceivedOCMShare", mock.Anything, mock.Anything).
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
	sel := pool.GetSelector("GatewaySelector", gatewaySVC, func(grpc.ClientConnInterface) gateway.GatewayAPIClient { return gw })

	ctx := ctxpkg.ContextSetUser(t.Context(), &userpb.User{Id: &userpb.UserId{OpaqueId: "recipient"}})
	return &driver{c: &config{}, gateway: sel}, ctx
}

// When the owner refuses a write through a mounted share, the caller must see
// the refusal as such (PERMISSION_DENIED, HTTP 403). Other outcomes keep their
// meaning: success stays success, and a failing or unauthenticated owner is not
// reported as a refusal. The owner's file stays as it was throughout.
func TestMountedOwnerStatus(t *testing.T) {
	del := func(d *driver, ctx context.Context, ref *provider.Reference) error {
		_, err := d.Delete(ctx, ref)
		return err
	}
	put := func(d *driver, ctx context.Context, ref *provider.Reference) error {
		body := "replacement bytes"
		return d.CommitUpload(ctx, ref, "session-1", storage.UploadSource{
			Body:   io.NopCloser(strings.NewReader(body)),
			Length: int64(len(body)),
		})
	}
	touch := func(d *driver, ctx context.Context, ref *provider.Reference) error {
		_, err := d.TouchFile(ctx, ref, false, "")
		return err
	}

	tests := []struct {
		name     string
		op       func(*driver, context.Context, *provider.Reference) error
		path     string
		status   map[string]int
		wantCode rpc.Code // CODE_OK means no error
		hit      string   // the owner operation that must have been reached once
		changed  bool     // whether the owner's file may differ afterwards
	}{
		{"DELETE denied", del, "file.txt", map[string]int{"DELETE": 403}, rpc.Code_CODE_PERMISSION_DENIED, "DELETE", false},
		{"DELETE done", del, "file.txt", map[string]int{"DELETE": 204}, rpc.Code_CODE_OK, "DELETE", true},
		{"DELETE owner failure", del, "file.txt", map[string]int{"DELETE": 500}, rpc.Code_CODE_INTERNAL, "DELETE", false},
		{"PUT denied", put, "file.txt", map[string]int{"PUT": 403}, rpc.Code_CODE_PERMISSION_DENIED, "PUT", false},
		{"PUT overwrite", put, "file.txt", map[string]int{"PUT": 204}, rpc.Code_CODE_OK, "PUT", true},
		{"PUT owner failure", put, "file.txt", map[string]int{"PUT": 503}, rpc.Code_CODE_INTERNAL, "PUT", false},
		{"PUT unauthenticated", put, "file.txt", map[string]int{"PUT": 401}, rpc.Code_CODE_INTERNAL, "PUT", false},
		{"TouchFile denied", touch, "new.txt", map[string]int{"PUT": 403}, rpc.Code_CODE_PERMISSION_DENIED, "PUT", false},
		{"parent MKCOL denied", put, "dir/child.txt", map[string]int{"MKCOL": 403}, rpc.Code_CODE_PERMISSION_DENIED, "MKCOL", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			owner := &scriptedOwner{status: tc.status, hits: map[string]int{}, bytes: "owner bytes", etag: `"etag-1"`, exists: true}
			srv := httptest.NewServer(owner)
			defer srv.Close()
			d, ctx := mountedDriver(t, srv)

			err := tc.op(d, ctx, &provider.Reference{Path: "/share-1/" + tc.path})

			// the request reached the owner's operation, and the file is unchanged
			require.Equal(t, 1, owner.hits[tc.hit], "the owner saw one %s (hits %v)", tc.hit, owner.hits)
			if tc.changed {
				// the fake does store a successful write or delete, so the checks below can fail
				require.True(t, owner.bytes != "owner bytes" || !owner.exists, "the owner's file changed")
			} else {
				require.Equal(t, "owner bytes", owner.bytes)
				require.Equal(t, `"etag-1"`, owner.etag)
				require.True(t, owner.exists)
			}
			if tc.name == "parent MKCOL denied" {
				require.Zero(t, owner.hits["PUT"], "no PUT after a refused parent")
			}

			st := status.NewStatusFromErrType(ctx, "op", err)
			require.Equal(t, tc.wantCode, st.GetCode(), "owner answered %v, the caller gets %s (%v)", tc.status, st.GetCode(), err)
		})
	}
}
