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

package ocmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocmcore "github.com/cs3org/go-cs3apis/cs3/ocm/core/v1beta1"
	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	memr "github.com/go-micro/plugins/v4/registry/memory"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/status"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	cs3mocks "github.com/opencloud-eu/reva/v3/tests/cs3mocks/mocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	mreg "go-micro.dev/v4/registry"
	"google.golang.org/grpc"
)

const createShareBody = `{
	"shareWith": "einstein@receiver.example",
	"name": "report.txt",
	"providerId": "42",
	"owner": "marie@sender.example",
	"sender": "marie@sender.example",
	"shareType": "user",
	"resourceType": "file",
	"protocol": {"name": "multi", "webdav": {"sharedSecret": "s3cret", "permissions": ["read"], "uri": "https://sender.example/remote.php/dav/ocm/42"}}
}`

// newCreateShareHandler returns a shares handler whose gateway is a mock.
func newCreateShareHandler(t *testing.T, expose bool, createStatus *rpc.Status) *sharesHandler {
	t.Helper()
	// 192.0.2.0/24 is reserved for documentation (RFC 5737): no request leaves the test.
	const gatewaySVC = "ocmd-create-share-test-gateway"
	const addr = "192.0.2.1:9142"

	gw := &cs3mocks.GatewayAPIClient{}
	gw.On("IsProviderAllowed", mock.Anything, mock.Anything).
		Return(&ocmprovider.IsProviderAllowedResponse{Status: status.NewOK(context.Background())}, nil)
	gw.On("GetUser", mock.Anything, mock.Anything).
		Return(&userpb.GetUserResponse{
			Status: status.NewOK(context.Background()),
			User:   &userpb.User{Id: &userpb.UserId{OpaqueId: "einstein"}, DisplayName: "Albert Einstein"},
		}, nil)
	gw.On("CreateOCMCoreShare", mock.Anything, mock.Anything).
		Return(&ocmcore.CreateOCMCoreShareResponse{Status: createStatus}, nil)

	reg := memr.NewRegistry()
	require.NoError(t, reg.Register(&mreg.Service{Name: gatewaySVC, Nodes: []*mreg.Node{{Id: addr, Address: addr}}}))
	pool.RemoveSelector("GatewaySelector" + gatewaySVC)
	t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + gatewaySVC) })
	pool.GetSelector("GatewaySelector", gatewaySVC, func(grpc.ClientConnInterface) gateway.GatewayAPIClient {
		return gw
	}, pool.WithRegistry(reg))

	h := new(sharesHandler)
	require.NoError(t, h.init(&config{GatewaySvc: gatewaySVC, ExposeRecipientDisplayName: expose}))
	return h
}

func postCreateShare(h *sharesHandler) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/shares", strings.NewReader(createShareBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.CreateShare(rec, req)
	return rec
}

// The 201 must be set before the body: the first WriteHeader call wins, and
// writing the body sends an implicit 200.
func TestCreateShareRepliesCreated(t *testing.T) {
	ctx := context.Background()

	t.Run("without recipient name", func(t *testing.T) {
		rec := postCreateShare(newCreateShareHandler(t, false, status.NewOK(ctx)))
		require.Equal(t, http.StatusCreated, rec.Code)
		require.JSONEq(t, `{}`, rec.Body.String())
	})

	t.Run("with recipient name", func(t *testing.T) {
		rec := postCreateShare(newCreateShareHandler(t, true, status.NewOK(ctx)))
		require.Equal(t, http.StatusCreated, rec.Code)
		require.JSONEq(t, `{"recipientDisplayName":"Albert Einstein"}`, rec.Body.String())
	})

	t.Run("failure is not a created", func(t *testing.T) {
		rec := postCreateShare(newCreateShareHandler(t, true, status.NewInternal(ctx, "boom")))
		require.Equal(t, http.StatusInternalServerError, rec.Code)
		require.NotContains(t, rec.Body.String(), "recipientDisplayName")
	})
}
