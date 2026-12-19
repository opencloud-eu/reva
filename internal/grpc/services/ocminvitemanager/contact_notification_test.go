// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocminvitemanager

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	typespb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/opencloud-eu/reva/v3/pkg/auth/scope"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/httpsig"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/invite"
	invitejson "github.com/opencloud-eu/reva/v3/pkg/ocm/invite/repository/json"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/notification"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type contactDeletionFixture struct {
	invite.Repository
	verified  invite.VerifiedContactRepository
	saveFails bool
	cancel    context.CancelFunc
}

func (f contactDeletionFixture) DeleteVerifiedRemoteUser(ctx context.Context, owner, actor *userpb.UserId, options invite.ContactRemovalOptions) (*invite.RemoteUserRemoval, error) {
	if f.saveFails {
		return nil, errors.New("test: contact save failed")
	}
	receipt, err := f.verified.DeleteVerifiedRemoteUser(ctx, owner, actor, options)
	f.cancel()
	return receipt, err
}

func (d *contactDirectory) GetUser(
	context.Context,
	*userpb.GetUserRequest,
	...grpc.CallOption,
) (*userpb.GetUserResponse, error) {
	return &userpb.GetUserResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, User: &userpb.User{Id: d.owner}}, nil
}

func TestSignedContactRemovalAfterLocalCommit(t *testing.T) {
	keyFile := inviteSigningKeyFile(t)
	key, err := httpsig.LoadKey(keyFile)
	require.NoError(t, err)
	jwks, err := key.JWKS()
	require.NoError(t, err)

	const local = "local.example:8443"
	const gatewayID = "passthrough:///contact-outbound-test"
	directory := &contactDirectory{}
	pool.GetSelector("GatewaySelector", gatewayID, func(grpc.ClientConnInterface) gateway.GatewayAPIClient {
		return directory
	})
	t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + gatewayID) })
	scopes, err := scope.AddOwnerScope(nil)
	require.NoError(t, err)
	for _, tc := range []struct {
		name            string
		optOut          bool
		saveFails       bool
		historical      bool
		verifiedHistory bool
		partialLogin    bool
		wrongTenant     bool
		cancelAfterSave bool
		inbound         bool
		sameAuthority   bool
		discoveryFails  bool
		response        int
		wantCode        rpc.Code
		wantSend        bool
	}{
		{name: "same OCM authority keeps exact opaque owner", sameAuthority: true, response: http.StatusCreated, wantCode: rpc.Code_CODE_OK, wantSend: true},
		{name: "signed after commit", response: http.StatusCreated, wantCode: rpc.Code_CODE_OK, wantSend: true},
		{
			name: "partial login sends stored owner after commit", partialLogin: true,
			response: http.StatusCreated, wantCode: rpc.Code_CODE_OK, wantSend: true,
		},
		{name: "discovery failure leaves unlink committed", discoveryFails: true, wantCode: rpc.Code_CODE_OK},
		{name: "peer failure leaves unlink committed", response: http.StatusServiceUnavailable, wantCode: rpc.Code_CODE_OK, wantSend: true},
		{name: "save failure prevents send", saveFails: true, wantCode: rpc.Code_CODE_INTERNAL},
		{name: "opt out keeps local unlink", optOut: true, wantCode: rpc.Code_CODE_OK},
		{name: "opt out preserves local historical behavior", optOut: true, historical: true, wantCode: rpc.Code_CODE_OK},
		{name: "unresolved historical owner preserves pair", historical: true, wantCode: rpc.Code_CODE_PERMISSION_DENIED},
		{name: "other tenant cannot unlink historical pair", historical: true, wrongTenant: true, wantCode: rpc.Code_CODE_PERMISSION_DENIED},
		{name: "verified historical owner can unlink", historical: true, verifiedHistory: true, response: http.StatusCreated, wantCode: rpc.Code_CODE_OK, wantSend: true},
		{name: "commit still sends after caller cancellation", cancelAfterSave: true, response: http.StatusCreated, wantCode: rpc.Code_CODE_OK, wantSend: true},
		{name: "inbound never echoes", inbound: true, wantCode: rpc.Code_CODE_OK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := &userpb.UserId{OpaqueId: "owner", Idp: "owner-directory", TenantId: "tenant", Type: userpb.UserType_USER_TYPE_PRIMARY}
			wantActor := "owner@owner-directory"
			if tc.sameAuthority {
				owner.OpaqueId = "owner@unrelated-directory"
				owner.Idp = "https://" + local
				wantActor = "owner@unrelated-directory"
			}
			login := proto.CloneOf(owner)
			if tc.partialLogin {
				login.Idp = ""
			}
			ctx := ctxpkg.ContextSetUser(t.Context(), &userpb.User{Id: login})
			ctx = ctxpkg.ContextSetScopes(ctxpkg.ContextSetToken(ctx, "local-test-token"), scopes)
			directory.owner = nil
			if tc.verifiedHistory || tc.wrongTenant || tc.partialLogin {
				directory.owner = proto.CloneOf(owner)
				if tc.wrongTenant {
					directory.owner.TenantId = "other-tenant"
				}
			}
			file := filepath.Join(t.TempDir(), "invites.json")
			type delivery struct {
				request *http.Request
				body    []byte
				err     error
				rows    int
			}
			deliveries := make(chan delivery, 4)
			var discoveries atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/.well-known/ocm":
					discoveries.Add(1)
					if tc.discoveryFails {
						http.Error(w, "redact-discovery-body", http.StatusServiceUnavailable)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"enabled": true, "endPoint": "https://" + r.Host + "/ocm", "capabilities": []string{"http-sig", "notifications"},
					})
				case "/ocm/notifications":
					body, err := io.ReadAll(r.Body)
					got := delivery{request: r.Clone(r.Context()), body: body, err: err}
					if err == nil {
						var reopened invite.Repository
						reopened, got.err = invitejson.New(map[string]any{"file": file})
						if got.err == nil {
							var contacts []*userpb.User
							contacts, got.err = reopened.FindRemoteUsers(r.Context(), owner, "")
							got.rows = len(contacts)
						}
					}
					deliveries <- got
					if tc.response == 0 {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					w.WriteHeader(tc.response)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			ca := filepath.Join(t.TempDir(), "ca.pem")
			require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600))
			t.Setenv("SSL_CERT_FILE", ca)
			domain := strings.TrimPrefix(server.URL, "https://")
			remote := &userpb.UserId{OpaqueId: "remote@directory", Idp: "https://" + domain + "/old/ocm", Type: userpb.UserType_USER_TYPE_FEDERATED}
			signingKey := keyFile
			if tc.optOut {
				signingKey = ""
			}
			if tc.historical {
				data, err := json.Marshal(map[string]any{"accepted_users": map[string][]*userpb.User{
					owner.GetOpaqueId(): {{Id: remote}},
				}})
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(file, data, 0600))
			}
			log := zerolog.Nop()
			instance, err := New(map[string]any{
				"driver": "json", "gatewaysvc": gatewayID, "provider_domain": local,
				"signing_key": signingKey, "ocm_timeout": 5,
				"http_sig_private_peers": map[string][]string{domain: {domain}},
				"drivers":                map[string]any{"json": map[string]any{"file": file}},
			}, nil, &log)
			require.NoError(t, err)
			m := instance.(*service)
			if !tc.historical {
				require.NoError(t, m.repo.AddRemoteUser(ctx, owner, &userpb.User{Id: remote}))
			}
			neighbor := &userpb.UserId{OpaqueId: remote.OpaqueId, Idp: "other.example"}
			require.NoError(t, m.repo.AddRemoteUser(ctx, owner, &userpb.User{Id: neighbor}))
			if tc.saveFails || tc.cancelAfterSave {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				t.Cleanup(cancel)
				m.repo = contactDeletionFixture{
					Repository: m.repo, verified: m.repo.(invite.VerifiedContactRepository),
					saveFails: tc.saveFails, cancel: cancel,
				}
			}
			request := &invitepb.DeleteAcceptedUserRequest{
				RemoteUserId: &userpb.UserId{OpaqueId: remote.OpaqueId, Idp: domain, Type: remote.Type},
			}
			var logs bytes.Buffer
			logger := zerolog.New(&logs)
			requestCtx := appctx.WithLogger(ctx, &logger)
			if tc.inbound {
				requestCtx = t.Context()
				attester, err := notification.NewContactAttester("contact-outbound-no-echo-test")
				require.NoError(t, err)
				m.contactAttester = attester
				claims := notification.ContactClaims{
					SenderDomain: domain, ActorID: remote.GetOpaqueId(), TargetDomain: local,
					TargetID: owner.GetOpaqueId(), BodyDigest: strings.Repeat("0", 64),
				}
				signed, err := attester.Sign(claims)
				require.NoError(t, err)
				request.Opaque = utils.AppendPlainToOpaque(&typespb.Opaque{}, notification.ContactAttestationKey, signed)
			}
			res, err := m.DeleteAcceptedUser(requestCtx, request)
			require.NoError(t, err)
			require.Equal(t, tc.wantCode, res.GetStatus().GetCode())
			if tc.wantSend {
				var got delivery
				select {
				case got = <-deliveries:
				default:
					t.Fatal("expected a signed notification after the local unlink")
				}
				require.NoError(t, got.err)
				require.Equal(t, 1, got.rows, "peer must see the contact already gone")
				require.NoError(t, httpsig.Verify(got.request, got.body, server.URL, func() ([]byte, error) { return jwks, nil }))
				want, err := json.Marshal(map[string]any{
					"notificationType": "CONTACT_REMOVED", "senderDomain": local, "shareType": "user",
					"notification": map[string]any{"user": map[string]string{
						"userId": wantActor + "@" + local, "targetUserId": "remote@directory@" + domain,
					}},
				})
				require.NoError(t, err)
				require.JSONEq(t, string(want), string(got.body))
			}
			if tc.wantCode == rpc.Code_CODE_OK && !tc.cancelAfterSave {
				res, err = m.DeleteAcceptedUser(requestCtx, request)
				require.NoError(t, err)
				require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode())
			}
			require.Empty(t, deliveries)
			if tc.discoveryFails {
				require.Contains(t, logs.String(), `"peer":"`+domain+`"`)
				require.Equal(t, 1, strings.Count(logs.String(), "OCM notification metadata request failed"))
				require.NotContains(t, logs.String(), "redact-discovery-body")
				require.NotContains(t, logs.String(), remote.GetOpaqueId())
			}
			if tc.wantSend || tc.discoveryFails {
				require.EqualValues(t, 1, discoveries.Load())
			} else {
				require.Zero(t, discoveries.Load())
			}
			contacts, err := m.repo.FindRemoteUsers(t.Context(), owner, "")
			require.NoError(t, err)
			if tc.wantCode != rpc.Code_CODE_OK {
				require.Len(t, contacts, 2)
				require.True(t, proto.Equal(remote, contacts[0].GetId()) || proto.Equal(remote, contacts[1].GetId()))
			} else {
				require.Len(t, contacts, 1)
				require.Equal(t, neighbor.Idp, contacts[0].GetId().GetIdp())
			}
		})
	}
}
