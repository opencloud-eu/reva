// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmshareprovider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	user "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	storage "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/opencloud-eu/reva/v3/pkg/conversions"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/sharedconf"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

const (
	granularFile   = `[{"name":"file","protocols":{"webdav":"/dav/","webdav-receive":{"uri":"absolute","granular-permissions":true}}},{"name":"folder","protocols":{"webdav":"/dav/"}}]`
	granularFolder = `[{"name":"file","protocols":{"webdav-receive":{"uri":"absolute"}}},{"name":"folder","protocols":{"webdav-receive":{"granular-permissions":true}}}]`
	plainPeer      = `[{"name":"file","protocols":{"webdav":"/dav/","webdav-receive":{"uri":"absolute"}}}]`
)

// receivingPeer is a TLS peer with configurable discovery. It records what the
// sender posts to it.
type receivingPeer struct {
	domain  string
	url     string
	mu      sync.Mutex
	shares  []string
	notices []string
}

func newReceivingPeer(t *testing.T, resourceTypes string, discoveryStatus int) *receivingPeer {
	t.Helper()
	p := &receivingPeer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, r *http.Request) {
		if discoveryStatus != 0 {
			w.WriteHeader(discoveryStatus)
			return
		}
		body := `{"enabled":true,"endPoint":"https://` + r.Host + `/ocm","capabilities":["notifications"]`
		if resourceTypes != "" {
			body += `,"resourceTypes":` + resourceTypes
		}
		_, _ = io.WriteString(w, body+`}`)
	})
	record := func(into *[]string, status int, reply string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			p.mu.Lock()
			*into = append(*into, string(body))
			p.mu.Unlock()
			w.WriteHeader(status)
			_, _ = io.WriteString(w, reply)
		}
	}
	mux.HandleFunc("/ocm/shares", record(&p.shares, http.StatusCreated, `{"recipientDisplayName":"Recipient"}`))
	mux.HandleFunc("/ocm/notifications", record(&p.notices, http.StatusCreated, `{}`))
	server := httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	p.url = server.URL
	p.domain = strings.TrimPrefix(server.URL, "https://")
	return p
}

// sentPermissions returns the WebDAV permission names of the last recorded body.
func sentPermissions(t *testing.T, bodies []string, notice bool) []string {
	t.Helper()
	require.NotEmpty(t, bodies, "the peer received nothing")
	last := bodies[len(bodies)-1]
	if notice {
		var n struct {
			Notification struct {
				File struct {
					Permissions []string `json:"permissions"`
				} `json:"file"`
			} `json:"notification"`
		}
		require.NoError(t, json.Unmarshal([]byte(last), &n))
		return n.Notification.File.Permissions
	}
	var share struct {
		Protocols map[string]json.RawMessage `json:"protocol"`
	}
	require.NoError(t, json.Unmarshal([]byte(last), &share))
	var webdav struct {
		Permissions []string `json:"permissions"`
	}
	require.NoError(t, json.Unmarshal(share.Protocols["webdav"], &webdav))
	return webdav.Permissions
}

func createShareService(t *testing.T, owner *user.User, kind storage.ResourceType, peer *receivingPeer, signing bool) (*service, context.Context) {
	t.Helper()
	gateway := &standardGateway{stat: func(*storage.StatRequest) *storage.StatResponse {
		return &storage.StatResponse{
			Status: &rpc.Status{Code: rpc.Code_CODE_OK},
			Info:   &storage.ResourceInfo{Owner: owner.GetId(), Path: "/item", Type: kind},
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
	if signing {
		standardSender(t, s, "local.example", peer.domain, standardKeyFile(t), gateway)
	}
	return s, appctx.WithLogger(ctxpkg.ContextSetUser(t.Context(), owner), &log)
}

func TestCreateOCMShareNamesFileUpdateForCapablePeers(t *testing.T) {
	owner := &user.User{Id: &user.UserId{Idp: "local.example", OpaqueId: "owner"}}
	for _, tc := range []struct {
		name      string
		kind      storage.ResourceType
		discovery string
		status    int
		signing   bool
		write     bool
		want      []string
	}{
		{name: "file editor, flag true", kind: storage.ResourceType_RESOURCE_TYPE_FILE, discovery: granularFile, signing: true, write: true, want: []string{"read", "update"}},
		{name: "file editor, flag absent", kind: storage.ResourceType_RESOURCE_TYPE_FILE, discovery: plainPeer, signing: true, write: true, want: []string{"read", "write"}},
		{name: "file editor, no resource types", kind: storage.ResourceType_RESOURCE_TYPE_FILE, signing: true, write: true, want: []string{"read", "write"}},
		{name: "file editor, discovery fails", kind: storage.ResourceType_RESOURCE_TYPE_FILE, status: http.StatusInternalServerError, signing: true, write: true, want: []string{"read", "write"}},
		{name: "file editor, flag only for folders", kind: storage.ResourceType_RESOURCE_TYPE_FILE, discovery: granularFolder, signing: true, write: true, want: []string{"read", "write"}},
		{name: "file editor, no discovery client", kind: storage.ResourceType_RESOURCE_TYPE_FILE, discovery: granularFile, write: true, want: []string{"read", "write"}},
		{name: "viewer, flag true", kind: storage.ResourceType_RESOURCE_TYPE_FILE, discovery: granularFile, signing: true, want: []string{"read"}},
		{name: "folder editor, flag true for files", kind: storage.ResourceType_RESOURCE_TYPE_CONTAINER, discovery: granularFile, signing: true, write: true, want: []string{"read", "write"}},
		{name: "folder editor, flag true for folders", kind: storage.ResourceType_RESOURCE_TYPE_CONTAINER, discovery: granularFolder, signing: true, write: true, want: []string{"read", "write"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := newReceivingPeer(t, tc.discovery, tc.status)
			s, ctx := createShareService(t, owner, tc.kind, peer, tc.signing)
			res, err := s.CreateOCMShare(ctx, &ocm.CreateOCMShareRequest{
				ResourceId: &storage.ResourceId{StorageId: "local", OpaqueId: "resource"},
				Grantee: &storage.Grantee{
					Type: storage.GranteeType_GRANTEE_TYPE_USER, Id: &storage.Grantee_UserId{
						UserId: &user.UserId{Idp: peer.domain, OpaqueId: "recipient"},
					},
				},
				AccessMethods:         []*ocm.AccessMethod{notificationAccess(tc.write)},
				RecipientMeshProvider: notificationPeer(peer.url + "/ocm").GetProviderInfo(),
			})
			require.NoError(t, err)
			require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode(), res.GetStatus().GetMessage())
			require.Equal(t, tc.want, sentPermissions(t, peer.shares, false))
		})
	}
}

func TestUpdateOCMShareNamesFileUpdateForCapablePeers(t *testing.T) {
	require.NoError(t, sharedconf.Decode(map[string]any{"jwt_secret": "test-notification-attestation"}))
	for _, tc := range []struct {
		name      string
		kind      storage.ResourceType
		discovery string
		status    int
		role      *storage.ResourcePermissions
		webapp    bool
		want      []string
	}{
		{name: "file editor, flag true", kind: storage.ResourceType_RESOURCE_TYPE_FILE, discovery: granularFile, role: conversions.NewFileEditorRole().CS3ResourcePermissions(), want: []string{"read", "update"}},
		{name: "file editor, flag true, next to a web app method", kind: storage.ResourceType_RESOURCE_TYPE_FILE, discovery: granularFile, role: conversions.NewFileEditorRole().CS3ResourcePermissions(), webapp: true, want: []string{"read", "update"}},
		{name: "file editor, flag absent", kind: storage.ResourceType_RESOURCE_TYPE_FILE, discovery: plainPeer, role: conversions.NewFileEditorRole().CS3ResourcePermissions(), want: []string{"read", "write"}},
		{name: "file editor, flag only for folders", kind: storage.ResourceType_RESOURCE_TYPE_FILE, discovery: granularFolder, role: conversions.NewFileEditorRole().CS3ResourcePermissions(), want: []string{"read", "write"}},
		{name: "file viewer, flag true", kind: storage.ResourceType_RESOURCE_TYPE_FILE, discovery: granularFile, role: conversions.NewViewerRole().CS3ResourcePermissions(), want: []string{"read"}},
		{name: "folder editor, flag true for files", kind: storage.ResourceType_RESOURCE_TYPE_CONTAINER, discovery: granularFile, role: conversions.NewEditorRole().CS3ResourcePermissions(), want: []string{"read", "write"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := newReceivingPeer(t, tc.discovery, tc.status)
			s, ownerCtx, sample := notificationService(t, nil)
			sample.Grantee.GetUserId().Idp = peer.domain
			if tc.webapp {
				sample.AccessMethods = append(sample.AccessMethods, &ocm.AccessMethod{Term: &ocm.AccessMethod_WebappOptions{WebappOptions: &ocm.WebappAccessMethod{}}})
			}
			sent, err := s.repo.StoreShare(ownerCtx, sample)
			require.NoError(t, err)
			gateway := &standardGateway{stat: func(*storage.StatRequest) *storage.StatResponse {
				return &storage.StatResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Info: &storage.ResourceInfo{Type: tc.kind}}
			}}
			standardSender(t, s, "local.example", peer.domain, standardKeyFile(t), gateway)

			request := notificationUpdate(shareIDReference(sent), false)
			request.Field[0].GetAccessMethods().GetWebdavOptions().Permissions = tc.role
			res, err := s.UpdateOCMShare(ownerCtx, request)
			require.NoError(t, err)
			require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode(), res.GetStatus().GetMessage())
			require.Equal(t, tc.want, sentPermissions(t, peer.notices, true), fmt.Sprint(peer.notices))
		})
	}
}
