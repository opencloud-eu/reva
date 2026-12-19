// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmshareprovider

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	app "github.com/cs3org/go-cs3apis/cs3/app/provider/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	user "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	core "github.com/cs3org/go-cs3apis/cs3/ocm/core/v1beta1"
	directory "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	storage "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	ocmsvc "github.com/opencloud-eu/reva/v3/internal/grpc/services/ocmcore"
	"github.com/opencloud-eu/reva/v3/internal/http/services/ocmd"
	"github.com/opencloud-eu/reva/v3/internal/http/services/wellknown"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/opencloud-eu/reva/v3/pkg/conversions"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/client"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/httpsig"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/notification/peer"
	jsonrepo "github.com/opencloud-eu/reva/v3/pkg/ocm/share/repository/json"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/opencloud-eu/reva/v3/pkg/sharedconf"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type standardGateway struct {
	gateway.GatewayAPIClient
	backend core.OcmCoreAPIServer
	entries []*directory.ProviderInfo
	stat    func(*storage.StatRequest) *storage.StatResponse
}

func (g *standardGateway) ListAllProviders(context.Context, *directory.ListAllProvidersRequest, ...grpc.CallOption) (*directory.ListAllProvidersResponse, error) {
	return &directory.ListAllProvidersResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Providers: g.entries}, nil
}

// Model the authorizer's synthesized GetInfoByDomain result.
func (g *standardGateway) GetInfoByDomain(_ context.Context, req *directory.GetInfoByDomainRequest, _ ...grpc.CallOption) (*directory.GetInfoByDomainResponse, error) {
	if len(g.entries) == 0 {
		return nil, fmt.Errorf("no directory matches")
	}
	entry := proto.CloneOf(g.entries[0])
	entry.Domain = req.GetDomain()
	return &directory.GetInfoByDomainResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, ProviderInfo: entry}, nil
}

func (g *standardGateway) Stat(_ context.Context, req *storage.StatRequest, _ ...grpc.CallOption) (*storage.StatResponse, error) {
	return g.stat(req), nil
}

func (g *standardGateway) IsProviderAllowed(context.Context, *directory.IsProviderAllowedRequest, ...grpc.CallOption) (*directory.IsProviderAllowedResponse, error) {
	return &directory.IsProviderAllowedResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
}

func (g *standardGateway) UpdateOCMCoreShare(ctx context.Context, req *core.UpdateOCMCoreShareRequest, _ ...grpc.CallOption) (*core.UpdateOCMCoreShareResponse, error) {
	return g.backend.UpdateOCMCoreShare(ctx, req)
}

func (g *standardGateway) DeleteOCMCoreShare(ctx context.Context, req *core.DeleteOCMCoreShareRequest, _ ...grpc.CallOption) (*core.DeleteOCMCoreShareResponse, error) {
	return g.backend.DeleteOCMCoreShare(ctx, req)
}

func testGatewaySelector(t *testing.T, g *standardGateway) string {
	t.Helper()
	id := fmt.Sprintf("passthrough:///r4-gateway-%p", g)
	pool.GetSelector("GatewaySelector", id, func(grpc.ClientConnInterface) gateway.GatewayAPIClient { return g })
	t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + id) })
	return id
}

func standardKeyFile(t *testing.T) string {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	raw, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "key.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw}), 0600))
	return path
}

func TestOCMShareProviderSigningStartup(t *testing.T) {
	log := zerolog.Nop()
	validKey := standardKeyFile(t)
	missingKey := filepath.Join(t.TempDir(), "missing.pem")
	for _, tc := range []struct {
		name  string
		key   string
		peers map[string][]string
		want  string
	}{
		{name: "disabled"},
		{name: "enabled with key", key: validKey},
		{name: "missing key file", key: missingKey, want: "signing_key"},
		{name: "invalid private socket", key: validKey, peers: map[string][]string{"peer.example": {"127.0.0.1"}}, want: "http_sig_private_peers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, err := New(map[string]any{
				"gatewaysvc": "127.0.0.1:19000", "provider_domain": "local.example",
				"webdav_endpoint": "https://local.example", "signing_key": tc.key,
				"http_sig_private_peers": tc.peers,
				"drivers":                map[string]any{"json": map[string]any{"file": filepath.Join(t.TempDir(), "shares.json")}},
			}, nil, &log)
			if tc.want != "" {
				require.Nil(t, svc)
				require.ErrorContains(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			sender := svc.(*service).notifications
			if tc.key == "" {
				require.Nil(t, sender)
				return
			}
			require.NotNil(t, sender)
			require.NotNil(t, sender.key)
			require.NotEmpty(t, sender.key.ID)
		})
	}
}

func TestCreateOCMShareHTTPSignatures(t *testing.T) {
	keyFile := standardKeyFile(t)
	key, err := httpsig.LoadKey(keyFile)
	require.NoError(t, err)
	jwks, err := key.JWKS()
	require.NoError(t, err)
	for _, tc := range []struct {
		name     string
		sign     bool
		response int
		wantCode rpc.Code
	}{
		{name: "disabled", response: http.StatusCreated, wantCode: rpc.Code_CODE_OK},
		{name: "signed without discovery", sign: true, response: http.StatusCreated, wantCode: rpc.Code_CODE_OK},
		{name: "signed unauthorized rolls back", sign: true, response: http.StatusUnauthorized, wantCode: rpc.Code_CODE_INVALID_ARGUMENT},
		{name: "peer error rolls back without leaking content", sign: true, response: http.StatusTeapot, wantCode: rpc.Code_CODE_INTERNAL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type receivedShare struct {
				request *http.Request
				body    []byte
				err     error
			}
			requests := make(chan receivedShare, 4)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				requests <- receivedShare{request: r.Clone(r.Context()), body: body, err: err}
				w.WriteHeader(tc.response)
				if tc.response == http.StatusCreated {
					_, _ = io.WriteString(w, `{"recipientDisplayName":"Recipient"}`)
					return
				}
				_, _ = io.WriteString(w, "redact-peer-content")
			}))
			defer server.Close()

			owner := &user.User{Id: &user.UserId{Idp: "local.example", OpaqueId: "owner"}, DisplayName: "Alice & Bob"}
			gateway := &standardGateway{stat: func(*storage.StatRequest) *storage.StatResponse {
				return &storage.StatResponse{
					Status: &rpc.Status{Code: rpc.Code_CODE_OK},
					Info:   &storage.ResourceInfo{Owner: owner.GetId(), Path: "/document<&>.txt", Type: storage.ResourceType_RESOURCE_TYPE_FILE},
				}
			}}
			keyPath := ""
			if tc.sign {
				keyPath = keyFile
			}
			var logs bytes.Buffer
			log := zerolog.New(&logs)
			svc, err := New(map[string]any{
				"gatewaysvc": testGatewaySelector(t, gateway), "provider_domain": "local.example",
				"webdav_endpoint": "https://local.example", "signing_key": keyPath, "client_insecure": true,
				"drivers": map[string]any{"json": map[string]any{"file": filepath.Join(t.TempDir(), "shares.json")}},
			}, nil, &log)
			require.NoError(t, err)
			s := svc.(*service)
			ctx := appctx.WithLogger(ctxpkg.ContextSetUser(t.Context(), owner), &log)
			result, err := s.CreateOCMShare(ctx, &ocm.CreateOCMShareRequest{
				ResourceId: &storage.ResourceId{StorageId: "local", OpaqueId: "resource"},
				Grantee: &storage.Grantee{
					Type: storage.GranteeType_GRANTEE_TYPE_USER, Id: &storage.Grantee_UserId{
						UserId: &user.UserId{Idp: "peer.example", OpaqueId: "recipient"},
					},
				},
				AccessMethods:         []*ocm.AccessMethod{notificationAccess(false)},
				RecipientMeshProvider: notificationPeer(server.URL + "/public%20prefix?token=redact-target").GetProviderInfo(),
			})
			require.NoError(t, err)
			require.Equal(t, tc.wantCode, result.GetStatus().GetCode(), result.GetStatus().GetMessage())
			require.NotContains(t, result.GetStatus().GetMessage(), "redact-")
			require.False(t, strings.Contains(logs.String(), "redact-"), "logs contain the target query or peer response")
			require.False(t, strings.Contains(logs.String(), "document"), "logs contain the outbound payload")
			require.Len(t, requests, 1)
			got := <-requests
			require.NoError(t, got.err)
			require.Equal(t, http.MethodPost, got.request.Method)
			require.Equal(t, "/public%20prefix/shares?token=redact-target", got.request.RequestURI)
			require.EqualValues(t, len(got.body), got.request.ContentLength)
			var payload client.NewShareRequest
			require.NoError(t, json.Unmarshal(got.body, &payload))
			require.Equal(t, "document<&>.txt", payload.Name)
			require.Equal(t, "recipient@peer.example", payload.ShareWith)
			var expected bytes.Buffer
			require.NoError(t, json.NewEncoder(&expected).Encode(payload))
			require.Equal(t, expected.Bytes(), got.body)
			if tc.sign {
				require.NoError(t, httpsig.Verify(got.request, got.body, server.URL, func() ([]byte, error) { return jwks, nil }))
			} else {
				require.Empty(t, got.request.Header.Get("Signature"))
				require.Empty(t, got.request.Header.Get("Signature-Input"))
				require.Empty(t, got.request.Header.Get("Content-Digest"))
			}

			shares, err := s.repo.ListShares(ctx, owner, nil)
			require.NoError(t, err)
			if tc.wantCode == rpc.Code_CODE_OK {
				require.Len(t, shares, 1)
				require.Equal(t, result.GetShare().GetId().GetOpaqueId(), payload.ProviderID)
				require.False(t, strings.Contains(logs.String(), result.GetShare().GetToken()), "logs contain the share token")
			} else {
				require.Empty(t, shares)
			}
		})
	}
}

func standardSender(t *testing.T, s *service, local, target, keyPath string, g *standardGateway) {
	t.Helper()
	id := testGatewaySelector(t, g)
	s.gatewaySelector, _ = pool.GatewaySelector(id)
	log := zerolog.Nop()
	sender, err := newNotificationSender(&config{
		ClientInsecure: true, ClientTimeout: 5, ProviderDomain: local,
		HTTPSigPrivatePeers: map[string][]string{target: {target}}, SigningKey: keyPath,
	}, &log)
	require.NoError(t, err)
	s.notifications = sender
}

// The fixtures are the output of CERNBox's wellknown builder at 2105496931a73aeb5c911e847e50ef2e5d6e4a58.
// The final EVENTS pin fa6a8349c10781f45ba8fd8f5ed01aaed79c7ed1 has the same builder.
// Replace only the test origin and let the production wellknown handler serve the JWKS.
func serveCERNBoxDiscovery(t *testing.T, mux *http.ServeMux, origin, profile string) *atomic.Bool {
	t.Helper()
	var malformed atomic.Bool
	if profile == "" {
		return &malformed
	}
	fixture, err := os.ReadFile(filepath.Join("testdata", "cernbox-discovery-"+profile+".json"))
	require.NoError(t, err)
	payload := bytes.ReplaceAll(fixture, []byte("https://peer.example"), []byte(origin))
	mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if malformed.Load() {
			_, _ = fmt.Fprintf(w, `{"enabled":true,"endPoint":%q,"jwksUri":%q,"capabilities":{"notifications":true}}`, origin+"/ocm", origin+"/.well-known/jwks.json")
			return
		}
		_, _ = w.Write(payload)
	})
	return &malformed
}

// requireNoWarning allows only the version entry that is meant for the gateway.
func requireNoWarning(t *testing.T, res *ocm.UpdateOCMShareResponse) {
	t.Helper()
	opaque := proto.CloneOf(res.GetOpaque())
	delete(opaque.GetMap(), "ocm-finalized-version")
	require.Empty(t, opaque.GetMap())
}

func TestSignedNotificationTLSRoundTrip(t *testing.T) {
	require.NoError(t, sharedconf.Decode(map[string]any{"jwt_secret": "test-notification-attestation"}))
	for _, tc := range []struct {
		name    string
		h2      bool
		profile string
	}{
		{name: "OpenCloud HTTP1"},
		{name: "OpenCloud HTTP2", h2: true},
		{name: "CERNBox permissive", profile: "permissive"},
		{name: "CERNBox strict", h2: true, profile: "strict"},
		{name: "CERNBox extended", h2: true, profile: "extended"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h2 := tc.h2
			log := zerolog.Nop()
			ctx := t.Context()
			keyPath := standardKeyFile(t)
			localMux := http.NewServeMux()
			localTLS := httptest.NewTLSServer(localMux)
			defer localTLS.Close()
			senderDomain := strings.TrimPrefix(localTLS.URL, "https://")
			published, err := wellknown.New(map[string]any{"ocmprovider": map[string]any{
				"endpoint": localTLS.URL, "signing_key": keyPath,
			}}, &log)
			require.NoError(t, err)
			localMux.Handle("/", published.Handler())
			malformedSender := serveCERNBoxDiscovery(t, localMux, localTLS.URL, tc.profile)
			signer, err := httpsig.LoadKey(keyPath)
			require.NoError(t, err)
			keys, err := signer.JWKS()
			require.NoError(t, err)

			receiverMux := http.NewServeMux()
			receiverTLS := httptest.NewUnstartedServer(receiverMux)
			receiverTLS.EnableHTTP2 = h2
			receiverTLS.StartTLS()
			defer receiverTLS.Close()
			receiverDomain := strings.TrimPrefix(receiverTLS.URL, "https://")

			file := filepath.Join(t.TempDir(), "received.json")
			receivedRepo, err := jsonrepo.New(map[string]any{"file": file})
			require.NoError(t, err)
			backend, err := ocmsvc.New(map[string]any{"drivers": map[string]any{"json": map[string]any{"file": file}}}, nil, &log)
			require.NoError(t, err)
			ingressGateway := &standardGateway{backend: backend.(core.OcmCoreAPIServer)}
			ingressID := testGatewaySelector(t, ingressGateway)
			// The receiver reuses the sender's keys for a minute, so a test that changes
			// what the sender publishes needs a new receiver to see it.
			newReceiver := func() http.Handler {
				service, err := ocmd.New(map[string]any{
					"gatewaysvc": ingressID, "endpoint": receiverTLS.URL, "http_sig": true, "insecure": true,
					"http_sig_private_peers": map[string][]string{senderDomain: {senderDomain}},
				}, &log)
				require.NoError(t, err)
				return service.Handler()
			}
			var receiver atomic.Value
			receiver.Store(newReceiver())
			metadata, err := wellknown.New(map[string]any{"ocmprovider": map[string]any{"endpoint": receiverTLS.URL}}, &log)
			require.NoError(t, err)
			metadata.(interface{ AdvertiseNotifications() }).AdvertiseNotifications()
			receiverMux.Handle("/", metadata.Handler())
			malformedRecipient := serveCERNBoxDiscovery(t, receiverMux, receiverTLS.URL, tc.profile)

			type request struct {
				body           string
				protocol       int
				signatureError error
				originError    error
				status         int
			}
			receivedHTTP := make(chan request, 8)
			receiverMux.HandleFunc("/ocm/notifications", func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				signatureErr := httpsig.Verify(r, body, receiverTLS.URL, func() ([]byte, error) { return keys, nil })
				originErr := httpsig.Verify(r, body, "https://127.0.0.1", func() ([]byte, error) { return keys, nil })
				r.Body = io.NopCloser(bytes.NewReader(body))
				response := httptest.NewRecorder()
				http.StripPrefix("/ocm", receiver.Load().(http.Handler)).ServeHTTP(response, r)
				receivedHTTP <- request{string(body), r.ProtoMajor, signatureErr, originErr, response.Code}
				w.WriteHeader(response.Code)
			})

			s, ownerCtx, sample := notificationService(t, nil)
			sample.Grantee.GetUserId().Idp = receiverDomain
			sent, err := s.repo.StoreShare(ownerCtx, sample)
			require.NoError(t, err)
			ref := shareIDReference(sent)
			localOwner := ctxpkg.ContextMustGetUser(ownerCtx)

			kind := storage.ResourceType_RESOURCE_TYPE_CONTAINER
			if h2 {
				kind = storage.ResourceType_RESOURCE_TYPE_FILE
			}
			resourceType := getResourceType(&storage.ResourceInfo{Type: kind})
			statCount := 0
			var prior *ocm.Share
			statMissing := false
			senderGateway := &standardGateway{stat: func(req *storage.StatRequest) *storage.StatResponse {
				statCount++
				require.True(t, proto.Equal(sent.GetResourceId(), req.GetRef().GetResourceId()))
				snapshot, err := s.repo.GetShare(ownerCtx, localOwner, ref)
				require.NoError(t, err)
				require.True(t, proto.Equal(prior, snapshot), "Stat must run before the local mutation")
				if statMissing {
					return &storage.StatResponse{Status: &rpc.Status{Code: rpc.Code_CODE_NOT_FOUND}}
				}
				return &storage.StatResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Info: &storage.ResourceInfo{Type: kind}}
			}}
			standardSender(t, s, senderDomain, receiverDomain, keyPath, senderGateway)

			remoteOwner := &user.User{Id: &user.UserId{Idp: receiverDomain, OpaqueId: "recipient"}}
			stored := func(domain string) *ocm.ShareReference {
				item, err := receivedRepo.StoreReceivedShare(ctx, &ocm.ReceivedShare{
					RemoteShareId: sent.GetId().GetOpaqueId(), Creator: &user.UserId{Idp: domain, OpaqueId: "owner"},
					Grantee:      &storage.Grantee{Type: storage.GranteeType_GRANTEE_TYPE_USER, Id: &storage.Grantee_UserId{UserId: remoteOwner.GetId()}},
					ResourceType: kind,
					ShareType:    ocm.ShareType_SHARE_TYPE_USER, //nolint:staticcheck // Matches the received user share used by legacy and standard notifications.
					Protocols:    []*ocm.Protocol{readOnlyProtocol(t)},
				})
				require.NoError(t, err)
				return &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: item.GetId()}}
			}
			receivedRef := stored(senderDomain)
			decoy := stored("different.example")
			read := func(ref *ocm.ShareReference) *storage.ResourcePermissions {
				item, err := receivedRepo.GetReceivedShare(ctx, remoteOwner, ref)
				require.NoError(t, err)
				return item.GetProtocols()[0].GetWebdavOptions().GetPermissions().GetPermissions()
			}
			getLocal := func() *ocm.Share {
				item, err := s.repo.GetShare(ownerCtx, localOwner, ref)
				require.NoError(t, err)
				return item
			}
			update := func(req *ocm.UpdateOCMShareRequest) *ocm.UpdateOCMShareResponse {
				prior = getLocal()
				result, err := s.UpdateOCMShare(ownerCtx, req)
				require.NoError(t, err)
				require.Equal(t, rpc.Code_CODE_OK, result.GetStatus().GetCode(), result.GetStatus().GetMessage())
				return result
			}
			expectWire := func(kind, list string, status int, signed bool) {
				t.Helper()
				select {
				case req := <-receivedHTTP:
					protocol := 1
					if h2 {
						protocol = 2
					}
					require.Equal(t, protocol, req.protocol)
					require.Equal(t, status, req.status)
					require.Equal(t, signed, req.signatureError == nil)
					require.Error(t, req.originError, "the receiver must reconstruct the same signed authority including the port")
					require.JSONEq(t, fmt.Sprintf(`{"notificationType":%q,"senderDomain":%q,"resourceType":%q,"shareType":"user","notification":{"file":{"providerId":%q%s}}}`,
						kind, senderDomain, resourceType, sent.GetId().GetOpaqueId(), list), req.body)
					require.NotContains(t, req.body, sent.GetToken())
				default:
					t.Fatal("no notification arrived")
				}
			}

			permissionUpdate := func(p *storage.ResourcePermissions) *ocm.UpdateOCMShareRequest {
				request := notificationUpdate(ref, false)
				request.Field[0].GetAccessMethods().GetWebdavOptions().Permissions = p
				return request
			}
			viewer := conversions.NewViewerRole().CS3ResourcePermissions()
			editor := conversions.NewEditorRole().CS3ResourcePermissions()
			fileEditor := conversions.NewFileEditorRole().CS3ResourcePermissions()
			type snapshotCase struct {
				native *storage.ResourcePermissions
				wire   []string
			}
			snapshots := []snapshotCase{{viewer, []string{"read"}}}
			unsupportedEditor := fileEditor
			if kind == storage.ResourceType_RESOURCE_TYPE_CONTAINER {
				snapshots = append(snapshots, snapshotCase{editor, []string{"read", "write"}})
			} else {
				snapshots = append(snapshots, snapshotCase{fileEditor, []string{"read", "write"}})
				unsupportedEditor = editor
			}
			snapshots = append(snapshots, snapshotCase{&storage.ResourcePermissions{}, []string{}})
			decoyBefore := read(decoy)
			for _, snapshot := range snapshots {
				req := permissionUpdate(snapshot.native)
				var expiry *types.Timestamp
				if snapshot.native == fileEditor {
					expiry = utils.TimeToTS(time.Now().Add(time.Hour))
					req.Field = append(req.Field, &ocm.UpdateOCMShareRequest_UpdateField{
						Field: &ocm.UpdateOCMShareRequest_UpdateField_Expiration{Expiration: expiry},
					})
				}
				res := update(req)
				requireNoWarning(t, res)
				local := getLocal()
				require.True(t, proto.Equal(snapshot.native, local.GetAccessMethods()[0].GetWebdavOptions().GetPermissions()))
				if expiry != nil {
					require.True(t, proto.Equal(expiry, local.GetExpiration()))
				}
				encoded, err := json.Marshal(snapshot.wire)
				require.NoError(t, err)
				expectWire(client.SHARE_CHANGE_PERMISSION, `,"permissions":`+string(encoded), http.StatusCreated, true)
				require.Empty(t, receivedHTTP)
				require.True(t, proto.Equal(snapshot.native, read(receivedRef)))
				require.True(t, proto.Equal(decoyBefore, read(decoy)))
			}

			reshare := proto.CloneOf(viewer)
			reshare.AddGrant = true
			deleteWithoutWrite := proto.CloneOf(viewer)
			deleteWithoutWrite.Delete = true
			unsupported := []*storage.ResourcePermissions{
				conversions.NewUploaderRole().CS3ResourcePermissions(),
				unsupportedEditor,
				reshare,
				deleteWithoutWrite,
			}
			for _, perms := range unsupported {
				prior = getLocal()
				remoteBefore := read(receivedRef)
				res, err := s.UpdateOCMShare(ownerCtx, permissionUpdate(perms))
				require.NoError(t, err)
				require.Equal(t, rpc.Code_CODE_INVALID_ARGUMENT, res.GetStatus().GetCode(), res.GetStatus().GetMessage())
				require.True(t, proto.Equal(prior, getLocal()), "a refused update must leave the local share version untouched")
				require.True(t, proto.Equal(remoteBefore, read(receivedRef)))
				require.Empty(t, receivedHTTP)
			}

			otherKey, err := httpsig.LoadKey(standardKeyFile(t))
			require.NoError(t, err)
			s.notifications.key = otherKey
			response := update(permissionUpdate(viewer))
			expectWire(client.SHARE_CHANGE_PERMISSION, `,"permissions":["read"]`, http.StatusUnauthorized, false)
			require.NotEmpty(t, utils.ReadPlainFromOpaque(response.GetOpaque(), client.NotificationWarningKey))
			require.True(t, proto.Equal(viewer, getLocal().GetAccessMethods()[0].GetWebdavOptions().GetPermissions()))
			require.False(t, read(receivedRef).GetInitiateFileDownload())

			extraStats := 0
			if tc.profile == "extended" {
				malformedRecipient.Store(true)
				// Discovery answers are reused for a minute, so a new client is needed to see the next one.
				standardSender(t, s, senderDomain, receiverDomain, keyPath, senderGateway)
				prior = getLocal()
				response, err := s.UpdateOCMShare(ownerCtx, permissionUpdate(viewer))
				require.NoError(t, err)
				require.Equal(t, rpc.Code_CODE_INTERNAL, response.GetStatus().GetCode())
				require.True(t, proto.Equal(prior, getLocal()))
				require.Empty(t, receivedHTTP)
				malformedRecipient.Store(false)

				s.notifications.key = signer
				malformedSender.Store(true)
				receiver.Store(newReceiver())
				response = update(permissionUpdate(viewer))
				expectWire(client.SHARE_CHANGE_PERMISSION, `,"permissions":["read"]`, http.StatusUnauthorized, true)
				require.NotEmpty(t, utils.ReadPlainFromOpaque(response.GetOpaque(), client.NotificationWarningKey))
				require.False(t, read(receivedRef).GetInitiateFileDownload())
				malformedSender.Store(false)
				extraStats++
			}

			s.notifications.key = signer
			prior = getLocal()
			removed, err := s.RemoveOCMShare(ownerCtx, &ocm.RemoveOCMShareRequest{Ref: ref})
			require.NoError(t, err)
			require.Equal(t, rpc.Code_CODE_OK, removed.GetStatus().GetCode())
			expectWire(client.SHARE_UNSHARED, "", http.StatusCreated, true)
			_, err = receivedRepo.GetReceivedShare(ctx, remoteOwner, receivedRef)
			require.Error(t, err)
			require.True(t, read(decoy).GetInitiateFileDownload())
			_, err = s.repo.GetShare(ownerCtx, localOwner, ref)
			require.Error(t, err)

			// Missing resource metadata suppresses only the outgoing unshare notice.
			sent, err = s.repo.StoreShare(ownerCtx, sample)
			require.NoError(t, err)
			ref = shareIDReference(sent)
			prior = getLocal()
			statMissing = true
			removed, err = s.RemoveOCMShare(ownerCtx, &ocm.RemoveOCMShareRequest{Ref: ref})
			require.NoError(t, err)
			require.Equal(t, rpc.Code_CODE_OK, removed.GetStatus().GetCode())
			_, err = s.repo.GetShare(ownerCtx, localOwner, ref)
			require.Error(t, err)
			require.Empty(t, receivedHTTP)
			require.Equal(t, len(snapshots)+len(unsupported)+3+extraStats, statCount)
		})
	}
}

func TestStandardNotificationModeSelection(t *testing.T) {
	keyFile := standardKeyFile(t)
	key, err := httpsig.LoadKey(keyFile)
	require.NoError(t, err)
	jwks, err := key.JWKS()
	require.NoError(t, err)
	for _, tc := range []struct {
		name                                    string
		capabilities, criteria                  []string
		directoryDomain                         string
		discoverStatus                          int
		endpoint                                string
		withoutKey, privateBlocked, unversioned bool
		webapp, mixed, legacyExpiry             bool
		wantStat, wantPost                      bool
		wantCode                                rpc.Code
	}{
		{name: "exact directory legacy", directoryDomain: "exact", wantPost: true, wantCode: rpc.Code_CODE_OK},
		{name: "legacy expiry keeps its notification", directoryDomain: "exact", legacyExpiry: true, wantPost: true, wantCode: rpc.Code_CODE_OK},
		{name: "synthesized directory lookup", directoryDomain: "^.*$", wantCode: rpc.Code_CODE_INTERNAL},
		{name: "http sig capability with legacy route", directoryDomain: "exact", capabilities: []string{"http-sig"}, wantPost: true, wantCode: rpc.Code_CODE_OK},
		{name: "http sig required with legacy route", directoryDomain: "exact", criteria: []string{"must-use-http-sig"}, wantPost: true, wantCode: rpc.Code_CODE_OK},
		{name: "signatures required with legacy route", directoryDomain: "exact", criteria: []string{"http-request-signatures"}, wantPost: true, wantCode: rpc.Code_CODE_OK},
		{name: "http sig capability without a notification route", capabilities: []string{"http-sig"}, wantCode: rpc.Code_CODE_INTERNAL},
		{name: "missing signing key", directoryDomain: "exact", withoutKey: true, capabilities: []string{"notifications", "http-sig"}, wantCode: rpc.Code_CODE_INTERNAL},
		{name: "no key cannot fall back", directoryDomain: "exact", withoutKey: true, wantCode: rpc.Code_CODE_INTERNAL},
		{name: "failed discovery", directoryDomain: "exact", discoverStatus: http.StatusServiceUnavailable, wantCode: rpc.Code_CODE_INTERNAL},
		{name: "discovery cannot follow redirects", directoryDomain: "exact", discoverStatus: http.StatusTemporaryRedirect, wantCode: rpc.Code_CODE_INTERNAL},
		{name: "http endpoint with insecure tls", directoryDomain: "exact", capabilities: []string{"notifications"}, endpoint: "http://example.test/ocm?credential=redact-me", wantCode: rpc.Code_CODE_INTERNAL},
		{name: "unlisted endpoint", directoryDomain: "exact", capabilities: []string{"notifications"}, endpoint: "https://example.test/ocm", wantCode: rpc.Code_CODE_INTERNAL},
		{name: "private discovery blocked", directoryDomain: "exact", privateBlocked: true, wantCode: rpc.Code_CODE_INTERNAL},
		{name: "repository without versioned updates", capabilities: []string{"notifications"}, unversioned: true, wantCode: rpc.Code_CODE_UNIMPLEMENTED},
		{name: "webapp only stays local", capabilities: []string{"notifications"}, webapp: true, wantStat: true, wantCode: rpc.Code_CODE_OK},
		{name: "webapp change cannot silently drop WebDAV", capabilities: []string{"notifications"}, mixed: true, wantStat: true, wantCode: rpc.Code_CODE_INVALID_ARGUMENT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts, discoveries atomic.Int32
			mux := http.NewServeMux()
			endpoint := httptest.NewTLSServer(mux)
			defer endpoint.Close()
			domain := strings.TrimPrefix(endpoint.URL, "https://")
			mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, _ *http.Request) {
				discoveries.Add(1)
				if tc.discoverStatus != 0 {
					w.Header().Set("Location", "/legacy/notifications")
					http.Error(w, "redact-discovery-body", tc.discoverStatus)
					return
				}
				target := tc.endpoint
				if target == "" {
					target = endpoint.URL + "/standard"
				}
				_ = json.NewEncoder(w).Encode(wellknown.OcmDiscoveryData{
					Enabled: true, Endpoint: target, Capabilities: tc.capabilities, Criteria: tc.criteria,
				})
			})
			type legacyDelivery struct {
				request *http.Request
				body    []byte
			}
			received := make(chan legacyDelivery, 2)
			mux.HandleFunc("/legacy/notifications", func(w http.ResponseWriter, r *http.Request) {
				posts.Add(1)
				if body, err := io.ReadAll(r.Body); err == nil {
					received <- legacyDelivery{request: r.Clone(r.Context()), body: body}
				}
				w.WriteHeader(http.StatusNoContent)
			})
			mux.HandleFunc("/standard/notifications", func(w http.ResponseWriter, _ *http.Request) {
				posts.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			})

			s, ctx, sample := notificationService(t, nil)
			sample.Grantee.GetUserId().Idp = domain
			webapp := &ocm.AccessMethod{Term: &ocm.AccessMethod_WebappOptions{WebappOptions: &ocm.WebappAccessMethod{}}}
			if tc.webapp {
				sample.AccessMethods = []*ocm.AccessMethod{webapp}
			}
			if tc.mixed {
				sample.AccessMethods = append(sample.GetAccessMethods(), webapp)
			}
			sent, err := s.repo.StoreShare(ctx, sample)
			require.NoError(t, err)
			ref := shareIDReference(sent)
			if tc.unversioned {
				s.repo = &legacyNotificationRepository{Repository: s.repo}
			}
			statCalls := 0
			g := &standardGateway{stat: func(*storage.StatRequest) *storage.StatResponse {
				statCalls++
				return &storage.StatResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Info: &storage.ResourceInfo{Type: storage.ResourceType_RESOURCE_TYPE_FILE}}
			}}
			if tc.directoryDomain != "" {
				info := notificationPeer(endpoint.URL + "/legacy").GetProviderInfo()
				info.Domain = tc.directoryDomain
				if info.Domain == "exact" {
					info.Domain = domain
				}
				g.entries = []*directory.ProviderInfo{info}
			}
			standardSender(t, s, "LOCAL.EXAMPLE", domain, keyFile, g)
			if tc.withoutKey {
				s.notifications.key = nil
			}
			if tc.privateBlocked {
				s.notifications.peers, err = peer.New(true, s.notifications.timeout, nil)
				require.NoError(t, err)
			}
			req := notificationUpdate(ref, true)
			if tc.webapp || tc.mixed {
				requested := proto.CloneOf(webapp)
				requested.GetWebappOptions().ViewMode = app.ViewMode_VIEW_MODE_READ_WRITE
				req.Field[0].Field = &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{AccessMethods: requested}
			}
			if tc.legacyExpiry {
				req.Field[0].Field = &ocm.UpdateOCMShareRequest_UpdateField_Expiration{Expiration: utils.TimeToTS(time.Now().Add(time.Hour))}
			} else if tc.wantPost {
				// The enabled legacy branch also preserves null for an empty permission list.
				req.Field[0].GetAccessMethods().GetWebdavOptions().Permissions = &storage.ResourcePermissions{}
			}
			var logs bytes.Buffer
			log := zerolog.New(&logs)
			response, err := s.UpdateOCMShare(appctx.WithLogger(ctx, &log), req)
			require.NoError(t, err)
			require.NotContains(t, logs.String(), "redact-")
			require.NotContains(t, logs.String(), sent.GetToken())
			if tc.discoverStatus != 0 {
				require.Contains(t, logs.String(), `"share_id":"`+sent.GetId().GetOpaqueId()+`"`)
				require.Contains(t, logs.String(), `"peer":"`+domain+`"`)
				require.Equal(t, 1, strings.Count(logs.String(), fmt.Sprintf("HTTP %d", tc.discoverStatus)))
				require.Equal(t, "could not discover the OCM notification peer over HTTPS", response.GetStatus().GetMessage())
			}
			require.Equal(t, tc.wantCode, response.GetStatus().GetCode(), response.GetStatus().GetMessage())
			require.NotContains(t, response.GetStatus().GetMessage(), "redact-me")
			persisted, err := s.repo.GetShare(ctx, ctxpkg.ContextMustGetUser(ctx), ref)
			require.NoError(t, err)
			if tc.wantCode != rpc.Code_CODE_OK {
				require.True(t, proto.Equal(sent, persisted))
			}
			if tc.webapp {
				require.NotEmpty(t, utils.ReadPlainFromOpaque(response.GetOpaque(), client.NotificationWarningKey))
				require.Equal(t, app.ViewMode_VIEW_MODE_READ_WRITE, persisted.GetAccessMethods()[0].GetWebappOptions().GetViewMode())
			}
			if tc.wantPost {
				require.EqualValues(t, 1, posts.Load())
				select {
				case delivery := <-received:
					require.NoError(t, httpsig.Verify(delivery.request, delivery.body, endpoint.URL, func() ([]byte, error) { return jwks, nil }))
					require.EqualValues(t, len(delivery.body), delivery.request.ContentLength)
					expected, err := s.legacyNotification(ctx, client.SHARE_CHANGE_PERMISSION, persisted).ToJSON()
					require.NoError(t, err)
					expectedBytes, err := io.ReadAll(expected)
					require.NoError(t, err)
					require.Equal(t, expectedBytes, delivery.body)
					body := string(delivery.body)
					if tc.legacyExpiry {
						require.Contains(t, body, `"permissions":["read"]`)
						require.True(t, proto.Equal(req.Field[0].GetExpiration(), persisted.GetExpiration()))
					} else {
						require.Contains(t, body, `"permissions":null`)
					}
					require.Contains(t, body, `"grantee":`)
					require.Contains(t, body, `"providerId":"`+sent.GetId().GetOpaqueId()+`"`)
					require.NotContains(t, body, "senderDomain")
				default:
					t.Fatal("no legacy notification arrived")
				}
			} else {
				require.Zero(t, posts.Load())
			}
			require.Equal(t, tc.wantStat, statCalls == 1)
			if tc.unversioned || tc.privateBlocked {
				require.Zero(t, discoveries.Load())
			} else {
				require.EqualValues(t, 1, discoveries.Load())
			}
		})
	}
}

func TestStandardNotificationConflictingWebDAVSnapshots(t *testing.T) {
	viewer := notificationAccess(false)
	viewer.GetWebdavOptions().Permissions = conversions.NewViewerRole().CS3ResourcePermissions()
	editor := notificationAccess(true)
	editor.GetWebdavOptions().Permissions = conversions.NewEditorRole().CS3ResourcePermissions()

	sh := &ocm.Share{AccessMethods: []*ocm.AccessMethod{viewer, editor}}
	_, err := notificationPermissions(sh, "folder")
	require.ErrorIs(t, err, errUnrepresentablePermissions)
	sh.AccessMethods[1] = viewer
	perms, err := notificationPermissions(sh, "folder")
	require.NoError(t, err)
	require.Equal(t, []string{"read"}, perms)
}

func TestSignedDeliveryThroughDestinationPolicy(t *testing.T) {
	for _, tc := range []struct {
		name               string
		acknowledge        int
		blocked, truncated bool
		want               client.DeliveryOutcome
	}{
		{name: "private address blocked at POST dial", blocked: true, want: client.DeliveryNotSent},
		{name: "no redirect on signed POST", acknowledge: http.StatusTemporaryRedirect, want: client.DeliveryUnknown},
		{name: "not found is unconfirmed", acknowledge: http.StatusNotFound, want: client.DeliveryUnknown},
		{name: "truncated acknowledgment", acknowledge: http.StatusCreated, truncated: true, want: client.DeliveryUnknown},
		{name: "complete 2xx", acknowledge: http.StatusAccepted, want: client.DeliveryDelivered},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts, redirects atomic.Int32
			mux := http.NewServeMux()
			endpoint := httptest.NewTLSServer(mux)
			defer endpoint.Close()
			domain := strings.TrimPrefix(endpoint.URL, "https://")
			mux.HandleFunc("/ocm/notifications", func(w http.ResponseWriter, _ *http.Request) {
				posts.Add(1)
				w.Header().Set("Location", "/redirect?token=redact-me")
				if tc.truncated {
					w.Header().Set("Content-Length", "100")
				}
				w.WriteHeader(tc.acknowledge)
				_, _ = io.WriteString(w, "redact-me")
			})
			mux.HandleFunc("/redirect", func(w http.ResponseWriter, _ *http.Request) {
				redirects.Add(1)
				w.WriteHeader(http.StatusAccepted)
			})
			var allowed map[string][]string
			if !tc.blocked {
				allowed = map[string][]string{domain: {domain}}
			}
			policy, err := peer.New(true, time.Second, allowed)
			require.NoError(t, err)
			target, err := policy.Endpoint(t.Context(), domain, endpoint.URL+"/ocm", &standardGateway{})
			require.NoError(t, err)
			key, err := httpsig.LoadKey(standardKeyFile(t))
			require.NoError(t, err)
			hc := policy.HTTPClient(domain)
			defer hc.CloseIdleConnections()

			result, err := client.NotifySignedPeer(t.Context(), hc, target, key, client.StandardNotification{
				NotificationType: client.SHARE_UNSHARED, SenderDomain: "local.example", ResourceType: "file", ShareType: "user",
				Notification: client.StandardNotificationPayload{File: client.StandardNotificationFile{ProviderID: "id"}},
			})
			require.Equal(t, tc.want, result)
			require.Zero(t, redirects.Load())
			if tc.blocked {
				require.Zero(t, posts.Load())
			} else {
				require.EqualValues(t, 1, posts.Load())
			}
			if tc.want != client.DeliveryDelivered {
				require.Error(t, err)
				require.NotContains(t, err.Error(), "redact-me")
			}
		})
	}
}

func TestStandardWebDAVPermissionProjection(t *testing.T) {
	viewer := conversions.NewViewerRole().CS3ResourcePermissions()
	folderEditor := conversions.NewEditorRole().CS3ResourcePermissions()
	fileEditor := conversions.NewFileEditorRole().CS3ResourcePermissions()
	uploader := conversions.NewUploaderRole().CS3ResourcePermissions()
	opaque := utils.AppendPlainToOpaque(&types.Opaque{}, "resourceType", "file")
	decoded, err := (&ocmd.WebDAV{Permissions: []string{"read", "write"}}).ToOCMProtocol(opaque)
	require.NoError(t, err)
	require.True(t, proto.Equal(fileEditor, decoded.GetWebdavOptions().GetPermissions().GetPermissions()))
	withExtraRight := func(p *storage.ResourcePermissions, add func(*storage.ResourcePermissions)) *storage.ResourcePermissions {
		result := proto.CloneOf(p)
		add(result)
		return result
	}

	for _, tc := range []struct {
		name, resourceType string
		native             *storage.ResourcePermissions
		want               []string
	}{
		{name: "empty snapshot", resourceType: "file", native: &storage.ResourcePermissions{}, want: []string{}},
		{name: "file viewer", resourceType: "file", native: viewer, want: []string{"read"}},
		{name: "folder viewer with grant listing", resourceType: "folder", native: conversions.NewViewerListGrantsRole().CS3ResourcePermissions(), want: []string{"read"}},
		{name: "folder editor", resourceType: "folder", native: folderEditor, want: []string{"read", "write"}},
		{name: "folder editor with version listing and restore", resourceType: "folder", native: conversions.NewEditorWithVersionsRole().CS3ResourcePermissions(), want: []string{"read", "write"}},
		{name: "file editor", resourceType: "file", native: fileEditor, want: []string{"read", "write"}},
		{name: "file editor with grant listing", resourceType: "file", native: conversions.NewFileEditorListGrantsRole().CS3ResourcePermissions(), want: []string{"read", "write"}},
		{name: "file editor with grant listing and versions", resourceType: "file", native: conversions.NewFileEditorListGrantsWithVersionsRole().CS3ResourcePermissions(), want: []string{"read", "write"}},
		{name: "file editor used on a folder", resourceType: "folder", native: fileEditor},
		{name: "folder editor used on a file", resourceType: "file", native: folderEditor},
		{name: "file editor on an unknown type", resourceType: "unknown", native: fileEditor},
		{name: "viewer without a type", native: viewer},
		{name: "file upload only", resourceType: "file", native: uploader},
		{name: "folder upload only", resourceType: "folder", native: uploader},
		{name: "folder editor lite", resourceType: "folder", native: conversions.NewEditorLiteRole().CS3ResourcePermissions()},
		{name: "folder editor without deletion", resourceType: "folder", native: withExtraRight(folderEditor, func(p *storage.ResourcePermissions) { p.Delete = false })},
		{name: "viewer with delete", resourceType: "folder", native: withExtraRight(viewer, func(p *storage.ResourcePermissions) { p.Delete = true })},
		{name: "file viewer with delete", resourceType: "file", native: withExtraRight(viewer, func(p *storage.ResourcePermissions) { p.Delete = true })},
		{name: "viewer with create", resourceType: "folder", native: withExtraRight(viewer, func(p *storage.ResourcePermissions) { p.CreateContainer = true })},
		{name: "viewer with reshare", resourceType: "file", native: withExtraRight(viewer, func(p *storage.ResourcePermissions) { p.AddGrant = true })},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prior := proto.CloneOf(tc.native)
			got, err := standardWebDAVPermissions(tc.native, tc.resourceType)
			if tc.want != nil {
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			} else {
				require.ErrorIs(t, err, errUnrepresentablePermissions)
				require.Nil(t, got)
			}
			require.True(t, proto.Equal(prior, tc.native))
		})
	}
	// Creation and legacy notification use the original two-bit mapping.
	require.Equal(t, []string{"write"}, webDAVPermissions(uploader))
	require.Nil(t, webDAVPermissions(&storage.ResourcePermissions{}))
}

func TestSignedNotificationExpirationOnlyKeepsExistingRights(t *testing.T) {
	var posts atomic.Int32
	mux := http.NewServeMux()
	server := httptest.NewTLSServer(mux)
	defer server.Close()
	domain := strings.TrimPrefix(server.URL, "https://")
	mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(wellknown.OcmDiscoveryData{
			Enabled: true, Endpoint: server.URL + "/ocm", Capabilities: []string{"notifications"},
		})
	})
	mux.HandleFunc("/ocm/notifications", func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusCreated)
	})
	s, ctx, sample := notificationService(t, nil)
	sample.Grantee.GetUserId().Idp = domain
	sample.AccessMethods[0].GetWebdavOptions().Permissions = conversions.NewFileEditorRole().CS3ResourcePermissions()
	sample.Expiration = utils.TimeToTS(time.Now().Add(2 * time.Hour))
	created, err := s.repo.StoreShare(ctx, sample)
	require.NoError(t, err)
	ref := shareIDReference(created)
	statCalls := 0
	standardSender(t, s, "local.example", domain, standardKeyFile(t), &standardGateway{stat: func(*storage.StatRequest) *storage.StatResponse {
		statCalls++
		return &storage.StatResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Info: &storage.ResourceInfo{Type: storage.ResourceType_RESOURCE_TYPE_FILE}}
	}})
	expiryField := func(expiry *types.Timestamp) *ocm.UpdateOCMShareRequest_UpdateField {
		return &ocm.UpdateOCMShareRequest_UpdateField{Field: &ocm.UpdateOCMShareRequest_UpdateField_Expiration{Expiration: expiry}}
	}
	shorten := expiryField(utils.TimeToTS(time.Now().Add(time.Hour)))
	response, err := s.UpdateOCMShare(ctx, &ocm.UpdateOCMShareRequest{Ref: ref, Field: []*ocm.UpdateOCMShareRequest_UpdateField{shorten}})
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_OK, response.GetStatus().GetCode(), response.GetStatus().GetMessage())
	requireNoWarning(t, response)
	read := func() *ocm.Share {
		t.Helper()
		got, err := s.repo.GetShare(ctx, ctxpkg.ContextMustGetUser(ctx), ref)
		require.NoError(t, err)
		return got
	}
	updated := read()
	require.True(t, proto.Equal(shorten.GetExpiration(), updated.GetExpiration()))
	require.True(t, proto.Equal(created.GetAccessMethods()[0], updated.GetAccessMethods()[0]))
	require.Zero(t, posts.Load())
	require.Zero(t, statCalls)

	mixed := notificationUpdate(ref, true)
	mixed.Field[0].GetAccessMethods().GetWebdavOptions().Permissions = conversions.NewUploaderRole().CS3ResourcePermissions()
	mixed.Field = append([]*ocm.UpdateOCMShareRequest_UpdateField{expiryField(utils.TimeToTS(time.Now().Add(time.Minute)))}, mixed.Field...)
	response, err = s.UpdateOCMShare(ctx, mixed)
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_INVALID_ARGUMENT, response.GetStatus().GetCode())
	require.True(t, proto.Equal(updated, read()), "neither the expiry nor the permissions may change")
	require.Zero(t, posts.Load())
	require.Equal(t, 1, statCalls)
}

func readOnlyProtocol(t *testing.T) *ocm.Protocol {
	t.Helper()
	protocol, err := (&ocmd.WebDAV{Permissions: []string{"read"}}).ToOCMProtocol(nil)
	require.NoError(t, err)
	return protocol
}
