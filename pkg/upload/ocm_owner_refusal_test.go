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

package upload

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocmpb "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/errtypes"
	ocm "github.com/opencloud-eu/reva/v3/pkg/ocm/storage/received"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/status"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	cs3mocks "github.com/opencloud-eu/reva/v3/tests/cs3mocks/mocks"
)

// An inline commit to a mounted share whose owner answers PUT with 403 must end
// in errtypes.PermissionDenied: the data handlers turn that into HTTP 403.
func TestInlineCommitKeepsOwnerRefusal(t *testing.T) {
	gomega.RegisterTestingT(t)
	var mu sync.Mutex
	puts := 0
	owner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		puts++
		w.WriteHeader(http.StatusForbidden)
	}))
	defer owner.Close()

	const gatewaySVC = "dns:///upload-owner-refusal-test"
	gw := &cs3mocks.GatewayAPIClient{}
	gw.On("Authenticate", mock.Anything, mock.Anything).
		Return(&gateway.AuthenticateResponse{Status: status.NewOK(t.Context()), Token: "service-token"}, nil)
	gw.On("GetReceivedOCMShare", mock.Anything, mock.Anything).Return(&ocmpb.GetReceivedOCMShareResponse{
		Status: status.NewOK(t.Context()),
		Share: &ocmpb.ReceivedShare{Id: &ocmpb.ShareId{OpaqueId: spaceRoot}, Protocols: []*ocmpb.Protocol{{
			Term: &ocmpb.Protocol_WebdavOptions{WebdavOptions: &ocmpb.WebDAVProtocol{Uri: owner.URL, SharedSecret: "owner-secret"}},
		}}},
	}, nil)
	pool.RemoveSelector("GatewaySelector" + gatewaySVC)
	t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + gatewaySVC) })
	pool.GetSelector("GatewaySelector", gatewaySVC, func(grpc.ClientConnInterface) gateway.GatewayAPIClient { return gw })
	fs, err := ocm.New(map[string]any{"gatewaysvc": gatewaySVC}, nil, nil)
	require.NoError(t, err)

	store := NewFileStore(filepath.Join(t.TempDir(), "uploads"), TokenOptions{}, nopLog())
	require.NoError(t, store.Setup())
	ctx := ctxpkg.ContextSetUser(context.Background(), &userpb.User{Id: &userpb.UserId{OpaqueId: "alice", Idp: "idp.example.com"}})
	session := stagedSession(ctx, store, true) // an existing file, so no TouchFile

	_, err = NewCoordinator(fs, store, "", nil).finishUpload(ctx, session) // no publisher: commits inline

	require.IsType(t, errtypes.PermissionDenied(""), err)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, puts, "the owner saw the PUT")
}
