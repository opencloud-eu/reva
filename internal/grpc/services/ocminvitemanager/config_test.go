// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocminvitemanager

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/httpsig"
	_ "github.com/opencloud-eu/reva/v3/pkg/ocm/invite/repository/json"
	_ "github.com/opencloud-eu/reva/v3/pkg/ocm/invite/repository/memory"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func inviteSigningKeyFile(t *testing.T) string {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	filename := filepath.Join(t.TempDir(), "valid.pem")
	require.NoError(t, os.WriteFile(filename, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600))
	return filename
}

func TestOCMInviteManagerSigningStartup(t *testing.T) {
	validKey := inviteSigningKeyFile(t)
	dir := t.TempDir()
	malformedKey := filepath.Join(dir, "malformed.pem")
	require.NoError(t, os.WriteFile(malformedKey, []byte("invalid key"), 0600))

	log := zerolog.Nop()
	for _, tc := range []struct {
		name  string
		key   string
		valid bool
	}{
		{name: "disabled", valid: true},
		{name: "enabled with key", key: validKey, valid: true},
		{name: "missing file", key: filepath.Join(dir, "missing.pem")},
		{name: "malformed file", key: malformedKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, err := New(map[string]any{
				"driver": "memory", "gatewaysvc": "127.0.0.1:19000",
				"provider_domain": "local.example", "signing_key": tc.key,
			}, nil, &log)
			if tc.valid {
				require.NoError(t, err)
				require.NotNil(t, svc)
				return
			}
			require.Nil(t, svc)
			require.ErrorContains(t, err, "signing_key")
		})
	}
}

func TestForwardInviteHTTPSignatures(t *testing.T) {
	keyFile := inviteSigningKeyFile(t)
	key, err := httpsig.LoadKey(keyFile)
	require.NoError(t, err)
	jwks, err := key.JWKS()
	require.NoError(t, err)

	for _, tc := range []struct {
		name      string
		sign      bool
		response  int
		plainHTTP bool
		wantCode  rpc.Code
	}{
		{name: "disabled with HTTP", plainHTTP: true, response: http.StatusOK, wantCode: rpc.Code_CODE_OK},
		{name: "signed without discovery", sign: true, response: http.StatusOK, wantCode: rpc.Code_CODE_OK},
		{name: "signed HTTP refused before sending", sign: true, plainHTTP: true, response: http.StatusOK, wantCode: rpc.Code_CODE_INTERNAL},
		{name: "signed redirect not followed", sign: true, response: http.StatusFound, wantCode: rpc.Code_CODE_INTERNAL},
		{name: "signed redirect with preserved method not followed", sign: true, response: http.StatusTemporaryRedirect, wantCode: rpc.Code_CODE_INTERNAL},
		{name: "signed forbidden", sign: true, response: http.StatusForbidden, wantCode: rpc.Code_CODE_PERMISSION_DENIED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type receivedInvite struct {
				request *http.Request
				body    []byte
				err     error
			}
			requests := make(chan receivedInvite, 4)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				requests <- receivedInvite{request: r.Clone(r.Context()), body: body, err: err}
				if r.URL.Path == "/redirected" || tc.response == http.StatusOK {
					_, _ = io.WriteString(w, `{"userID":"remote-user","email":"remote@example.org","name":"Remote User"}`)
					return
				}
				w.Header().Set("Location", "/redirected?secret=redact-location")
				w.WriteHeader(tc.response)
				_, _ = io.WriteString(w, "redact-peer-content")
			}))
			if tc.plainHTTP {
				server.Start()
			} else {
				server.StartTLS()
			}
			defer server.Close()

			signingKey := ""
			if tc.sign {
				signingKey = keyFile
			}
			log := zerolog.Nop()
			inviteManager, err := New(map[string]any{
				"driver": "json", "gatewaysvc": "127.0.0.1:19000", "provider_domain": "local.example",
				"ocm_insecure": true, "ocm_timeout": 5, "signing_key": signingKey,
				"drivers": map[string]any{"json": map[string]any{"file": filepath.Join(t.TempDir(), "invites.json")}},
			}, nil, &log)
			require.NoError(t, err)
			ctx := ctxpkg.ContextSetUser(t.Context(), &userpb.User{
				Id:   &userpb.UserId{Idp: "idp.example", OpaqueId: "alice"},
				Mail: "alice@example.org", DisplayName: "Alice & Bob",
			})
			result, err := inviteManager.(*service).ForwardInvite(ctx, &invitepb.ForwardInviteRequest{
				InviteToken: &invitepb.InviteToken{Token: "test-invite-token"},
				OriginSystemProvider: &provider.ProviderInfo{Domain: "peer.example", Services: []*provider.Service{{
					Endpoint: &provider.ServiceEndpoint{Type: &provider.ServiceType{Name: "OCM"}, Path: server.URL + "/public%20prefix?value=%2F"},
				}}},
			})
			require.NoError(t, err)
			require.Equal(t, tc.wantCode, result.GetStatus().GetCode(), result.GetStatus().GetMessage())
			require.NotContains(t, result.GetStatus().GetMessage(), "redact-")
			if tc.sign && tc.plainHTTP {
				require.Empty(t, requests)
				return
			}
			require.Len(t, requests, 1)
			got := <-requests
			require.NoError(t, got.err)
			require.Equal(t, http.MethodPost, got.request.Method)
			require.Equal(t, "/public%20prefix/invite-accepted?value=%2F", got.request.RequestURI)
			require.Equal(t, `{"userID":"alice@idp.example","email":"alice@example.org","name":"Alice \u0026 Bob","recipientProvider":"local.example","token":"test-invite-token"}`+"\n", string(got.body))
			require.EqualValues(t, len(got.body), got.request.ContentLength)
			if tc.sign {
				require.NoError(t, httpsig.Verify(got.request, got.body, server.URL, func() ([]byte, error) { return jwks, nil }))
			} else {
				require.Empty(t, got.request.Header.Get("Signature"))
				require.Empty(t, got.request.Header.Get("Signature-Input"))
				require.Empty(t, got.request.Header.Get("Content-Digest"))
			}
		})
	}
}
