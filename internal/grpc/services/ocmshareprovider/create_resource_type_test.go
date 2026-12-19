// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmshareprovider

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	user "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	storage "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/client"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestCreateOCMShareChecksResourceType(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     storage.ResourceType
		wantCode rpc.Code
		wantType string
	}{
		{name: "file", kind: storage.ResourceType_RESOURCE_TYPE_FILE, wantCode: rpc.Code_CODE_OK, wantType: "file"},
		{name: "folder", kind: storage.ResourceType_RESOURCE_TYPE_CONTAINER, wantCode: rpc.Code_CODE_OK, wantType: "folder"},
		{name: "invalid", kind: storage.ResourceType_RESOURCE_TYPE_INVALID, wantCode: rpc.Code_CODE_INVALID_ARGUMENT},
		{name: "reference", kind: storage.ResourceType_RESOURCE_TYPE_REFERENCE, wantCode: rpc.Code_CODE_INVALID_ARGUMENT},
		{name: "symlink", kind: storage.ResourceType_RESOURCE_TYPE_SYMLINK, wantCode: rpc.Code_CODE_INVALID_ARGUMENT},
		{name: "internal", kind: storage.ResourceType_RESOURCE_TYPE_INTERNAL, wantCode: rpc.Code_CODE_INVALID_ARGUMENT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent atomic.Int32
			var gotType atomic.Value
			peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sent.Add(1)
				var payload client.NewShareRequest
				body, _ := io.ReadAll(r.Body)
				if json.Unmarshal(body, &payload) == nil {
					gotType.Store(payload.ResourceType)
				}
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, `{"recipientDisplayName":"Recipient"}`)
			}))
			defer peer.Close()

			owner := &user.User{Id: &user.UserId{Idp: "local.example", OpaqueId: "owner"}}
			gateway := &standardGateway{stat: func(*storage.StatRequest) *storage.StatResponse {
				return &storage.StatResponse{
					Status: &rpc.Status{Code: rpc.Code_CODE_OK},
					Info:   &storage.ResourceInfo{Owner: owner.GetId(), Path: "/item", Type: tc.kind},
				}
			}}
			log := zerolog.Nop()
			svc, err := New(map[string]any{
				"gatewaysvc": testGatewaySelector(t, gateway), "provider_domain": "local.example",
				"webdav_endpoint": "https://local.example", "client_insecure": true,
				"drivers": map[string]any{"json": map[string]any{"file": filepath.Join(t.TempDir(), "shares.json")}},
			}, nil, &log)
			require.NoError(t, err)
			s := svc.(*service)
			ctx := appctx.WithLogger(ctxpkg.ContextSetUser(t.Context(), owner), &log)
			res, err := s.CreateOCMShare(ctx, &ocm.CreateOCMShareRequest{
				ResourceId: &storage.ResourceId{StorageId: "local", OpaqueId: "resource"},
				Grantee: &storage.Grantee{
					Type: storage.GranteeType_GRANTEE_TYPE_USER, Id: &storage.Grantee_UserId{
						UserId: &user.UserId{Idp: "peer.example", OpaqueId: "recipient"},
					},
				},
				AccessMethods:         []*ocm.AccessMethod{notificationAccess(false)},
				RecipientMeshProvider: notificationPeer(peer.URL).GetProviderInfo(),
			})
			require.NoError(t, err)
			require.Equal(t, tc.wantCode, res.GetStatus().GetCode(), res.GetStatus().GetMessage())

			shares, err := s.repo.ListShares(ctx, owner, nil)
			require.NoError(t, err)
			if tc.wantCode == rpc.Code_CODE_OK {
				require.Len(t, shares, 1)
				require.EqualValues(t, 1, sent.Load())
				require.Equal(t, tc.wantType, gotType.Load())
				return
			}
			require.Empty(t, shares, "an unsupported resource must not be stored")
			require.Zero(t, sent.Load(), "an unsupported resource must not be sent")
		})
	}
}

// Shares stored before the check must stay revocable when the resource has an
// unsupported or unreadable type.
func TestRemoveOCMShareIgnoresResourceType(t *testing.T) {
	s, ctx, sh := notificationService(t, nil)
	gateway := &standardGateway{stat: func(*storage.StatRequest) *storage.StatResponse {
		return &storage.StatResponse{
			Status: &rpc.Status{Code: rpc.Code_CODE_OK},
			Info:   &storage.ResourceInfo{Type: storage.ResourceType_RESOURCE_TYPE_SYMLINK},
		}
	}}
	s.gatewaySelector, _ = pool.GatewaySelector(testGatewaySelector(t, gateway))
	res, err := s.RemoveOCMShare(ctx, &ocm.RemoveOCMShareRequest{
		Ref: &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: sh.GetId()}},
	})
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode(), res.GetStatus().GetMessage())
}
