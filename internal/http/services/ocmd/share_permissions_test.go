// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmd

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	jsonrepo "github.com/opencloud-eu/reva/v3/pkg/ocm/share/repository/json"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func permissionShare(resourceType, permissions string) string {
	return `{"shareWith":"recipient@local.example","name":"Alice file","providerId":"remote-id","owner":"alice@idp.example@peer.example",` +
		`"sender":"alice@idp.example@peer.example","shareType":"user","resourceType":"` + resourceType +
		`","protocol":{"webdav":{"uri":"https://sender.example/dav","sharedSecret":"redact-share-secret","permissions":` + permissions + `}}}`
}

// A share is created with the same rights that a signed edit of it would give,
// for a file and for a folder. The stored snapshot survives reopening the file.
func TestCreatedShareRightsFollowTheResourceType(t *testing.T) {
	view := provider.ResourcePermissions{GetPath: true, GetQuota: true, InitiateFileDownload: true, ListContainer: true, ListRecycle: true, Stat: true}
	with := func(f func(*provider.ResourcePermissions)) *provider.ResourcePermissions {
		p := proto.CloneOf(&view)
		f(p)
		return p
	}
	for _, tc := range []struct {
		name, resourceType, permissions string
		want                            *provider.ResourcePermissions // nil: refused with 400
	}{
		{"file read", "file", `["read"]`, &view},
		{"file read and update overwrites only", "file", `["read","update"]`, with(func(p *provider.ResourcePermissions) { p.InitiateFileUpload = true })},
		{"file legacy write", "file", `["read","write"]`, with(func(p *provider.ResourcePermissions) { p.InitiateFileUpload, p.RestoreRecycleItem = true, true })},
		{"file read and share", "file", `["read","share"]`, &view},
		{"file cannot create", "file", `["read","create","update"]`, nil},
		{"folder legacy write moves and deletes", "folder", `["read","write"]`, with(func(p *provider.ResourcePermissions) {
			p.InitiateFileUpload, p.RestoreRecycleItem, p.CreateContainer, p.Move, p.Delete = true, true, true, true, true
		})},
		{"folder create and update does not delete", "folder", `["read","create","update"]`, with(func(p *provider.ResourcePermissions) {
			p.InitiateFileUpload, p.CreateContainer = true, true
		})},
		{"folder update alone", "folder", `["read","update"]`, nil},
		{"folder create alone", "folder", `["read","create"]`, nil},
		{"empty list gives no rights", "file", `[]`, &provider.ResourcePermissions{}},
		{"omitted list gives no rights, as before", "file", `null`, &provider.ResourcePermissions{}},
		{"unknown name", "file", `["read","delete"]`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &inboundGateway{}
			handler := inboundHandler(t, "shares", g, true, "", nil)
			r := httptest.NewRequest(http.MethodPost, "/shares", strings.NewReader(permissionShare(tc.resourceType, tc.permissions)))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			handler(w, r)
			require.NotContains(t, w.Body.String(), "redact-")
			if tc.want == nil {
				require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
				require.Zero(t, g.authorizations.Load(), "the provider was approved for rights the resource cannot hold")
				require.Nil(t, g.share)
				return
			}
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Len(t, g.share.GetProtocols(), 1)
			got := g.share.GetProtocols()[0].GetWebdavOptions().GetPermissions().GetPermissions()
			require.Equal(t, tc.want.String(), got.String())

			// The snapshot that the receiving side stores is the same after a reopen.
			file := filepath.Join(t.TempDir(), "shares.json")
			repo, err := jsonrepo.New(map[string]any{"file": file})
			require.NoError(t, err)
			grantee := &userpb.UserId{Idp: "local.example", OpaqueId: "recipient"}
			kind := provider.ResourceType_RESOURCE_TYPE_FILE
			if tc.resourceType == "folder" {
				kind = provider.ResourceType_RESOURCE_TYPE_CONTAINER
			}
			stored, err := repo.StoreReceivedShare(t.Context(), &ocm.ReceivedShare{
				RemoteShareId: "remote-id", Creator: g.share.GetSender(), ResourceType: kind, ShareType: ocm.ShareType_SHARE_TYPE_USER,
				Grantee:   &provider.Grantee{Type: provider.GranteeType_GRANTEE_TYPE_USER, Id: &provider.Grantee_UserId{UserId: grantee}},
				Protocols: g.share.GetProtocols(),
			})
			require.NoError(t, err)
			reopened, err := jsonrepo.New(map[string]any{"file": file})
			require.NoError(t, err)
			again, err := reopened.GetReceivedShare(t.Context(), &userpb.User{Id: grantee}, &ocm.ShareReference{
				Spec: &ocm.ShareReference_Id{Id: stored.GetId()},
			})
			require.NoError(t, err)
			require.Equal(t, tc.want.String(), again.GetProtocols()[0].GetWebdavOptions().GetPermissions().GetPermissions().String())
		})
	}
}
