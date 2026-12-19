// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmd

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocmcore "github.com/cs3org/go-cs3apis/cs3/ocm/core/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/opencloud-eu/reva/v3/internal/http/services/reqres"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/httpsig"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"github.com/yaronf/httpsign"
	"google.golang.org/grpc"
)

type inboundGateway struct {
	gateway.GatewayAPIClient
	denied, fail   bool
	status         rpc.Code // overrides the provider check result when set
	authorizations atomic.Int32
	domain, ip     string
	recipientReads int
	inviteCalls    int
	share          *ocmcore.CreateOCMCoreShareRequest
	invite         *invitepb.AcceptInviteRequest
}

func (g *inboundGateway) IsProviderAllowed(_ context.Context, req *provider.IsProviderAllowedRequest, _ ...grpc.CallOption) (*provider.IsProviderAllowedResponse, error) {
	g.domain = req.GetProvider().GetDomain()
	g.ip = req.GetProvider().GetServices()[0].GetHost()
	g.authorizations.Add(1)
	code := rpc.Code_CODE_OK
	if g.fail {
		return nil, errors.New("redact-gateway-error")
	}
	if g.denied {
		code = rpc.Code_CODE_PERMISSION_DENIED
	}
	if g.status != rpc.Code_CODE_INVALID {
		code = g.status
	}
	return &provider.IsProviderAllowedResponse{Status: &rpc.Status{Code: code, Message: "redact-gateway-status"}}, nil
}

func (*inboundGateway) ListAllProviders(context.Context, *provider.ListAllProvidersRequest, ...grpc.CallOption) (*provider.ListAllProvidersResponse, error) {
	return &provider.ListAllProvidersResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
}

func (g *inboundGateway) GetUser(context.Context, *userpb.GetUserRequest, ...grpc.CallOption) (*userpb.GetUserResponse, error) {
	g.recipientReads++
	return &userpb.GetUserResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK}, User: &userpb.User{Id: &userpb.UserId{OpaqueId: "recipient"}},
	}, nil
}

func (g *inboundGateway) CreateOCMCoreShare(_ context.Context, req *ocmcore.CreateOCMCoreShareRequest, _ ...grpc.CallOption) (*ocmcore.CreateOCMCoreShareResponse, error) {
	g.share = req
	return &ocmcore.CreateOCMCoreShareResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
}

func (g *inboundGateway) AcceptInvite(_ context.Context, req *invitepb.AcceptInviteRequest, _ ...grpc.CallOption) (*invitepb.AcceptInviteResponse, error) {
	g.inviteCalls++
	g.invite = req
	return &invitepb.AcceptInviteResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK}, UserId: &userpb.UserId{OpaqueId: "inviter", Idp: "local.example"},
	}, nil
}

const ingressOrigin = "https://receiver.example:8443"
const ingressQuery = "token=redact-query&route=%2F"

func signUnrelated(t *testing.T, r *http.Request) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	config := httpsign.NewSignConfig().SetTag("custom").SetKeyID(`custom,key;"id"`)
	signer, err := httpsign.NewEd25519Signer(key, config, httpsign.Headers("@method", "@target-uri"))
	require.NoError(t, err)
	input, signature, err := httpsign.SignRequest("custom", *signer, r)
	require.NoError(t, err)
	r.Header.Add("Signature-Input", input)
	r.Header.Add("Signature", signature)
}

func signExpired(t *testing.T, r *http.Request, body []byte, key *httpsig.Key, private ed25519.PrivateKey) {
	t.Helper()
	require.NoError(t, key.Sign(r, body))
	config := httpsign.NewSignConfig().SetTag("ocm").SetKeyID(key.ID).SetExpires(time.Now().Add(-time.Second).Unix())
	signer, err := httpsign.NewEd25519Signer(private, config, httpsign.Headers("@method", "@target-uri", "content-digest", "content-length"))
	require.NoError(t, err)
	input, signature, err := httpsign.SignRequest("ocm", *signer, r)
	require.NoError(t, err)
	r.Header.Set("Signature-Input", input)
	r.Header.Set("Signature", signature)
}

func TestOffIngressDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, route, mediaType, body string
		message, operation           string
		badSocket                    bool
		status                       int
	}{
		{name: "unsupported share media", route: "shares", mediaType: "text/plain", message: "body request not recognised", status: 400},
		{name: "malformed invite", route: "invite-accepted", body: "{", message: "missing parameters in request", status: 400},
		{name: "invalid sender", route: "shares", body: strings.ReplaceAll(ingressJSON("shares", "peer.example"), "alice@idp.example@peer.example", "redact-invalid-id"), message: "not in the form <id>@<provider>", status: 400},
		{name: "invalid socket", route: "shares", badSocket: true, message: "error retrieving client IP from request: invalid-socket", status: 500},
		{name: "share authorization transport failure", route: "shares", operation: "IsProviderAllowed", message: "error sending a grpc is provider allowed request", status: 500},
		{name: "invite authorization transport failure", route: "invite-accepted", operation: "IsProviderAllowed", message: "error sending a grpc is provider allowed request", status: 500},
		{name: "unsafe protocol options", route: "shares", body: strings.Replace(ingressJSON("shares", "peer.example"), `"protocol":{`, `"protocol":{"options":{"private":"redact-protocol-secret"},`, 1), message: "invalid OCM share request", status: 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &inboundGateway{fail: tc.operation != ""}
			handler := inboundHandler(t, tc.route, g, true, "", nil)
			body := tc.body
			if body == "" {
				body = ingressJSON(tc.route, "peer.example")
			}
			mediaType := tc.mediaType
			if mediaType == "" {
				mediaType = "application/json"
			}
			r := httptest.NewRequest(http.MethodPost, "/"+tc.route, strings.NewReader(body))
			r.Header.Set("Content-Type", mediaType)
			if tc.badSocket {
				r.RemoteAddr = "invalid-socket"
			}
			var logs bytes.Buffer
			log := zerolog.New(&logs)
			w := httptest.NewRecorder()
			handler(w, r.WithContext(appctx.WithLogger(r.Context(), &log)))
			require.Equal(t, tc.status, w.Code)
			var apiError reqres.APIError
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &apiError))
			require.False(t, strings.Contains(w.Body.String(), "redact-"), "response contains a fixture secret")
			require.False(t, strings.Contains(logs.String(), "redact-"), "logs contain a fixture secret")
			require.Equal(t, tc.message, apiError.Message)
			if tc.operation != "" {
				require.Contains(t, logs.String(), `"level":"error"`)
				require.Contains(t, logs.String(), tc.operation)
			}
		})
	}
}

func TestInboundSignatureBindsToClaimedSender(t *testing.T) {
	firstKey, secondKey := testNotificationKey(t), testNotificationKey(t)
	var delegate atomic.Bool
	newSender := func(key *httpsig.Key, metadata func(string) string) (*httptest.Server, *atomic.Int32) {
		jwks, err := key.JWKS()
		require.NoError(t, err)
		var keyFetches atomic.Int32
		mux := http.NewServeMux()
		server := httptest.NewTLSServer(mux)
		t.Cleanup(server.Close)
		mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, _ *http.Request) {
			origin := metadata(server.URL)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"enabled": true, "endPoint": origin + "/ocm", "jwksUri": origin + "/keys",
			})
		})
		mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
			keyFetches.Add(1)
			_, _ = w.Write(jwks)
		})
		return server, &keyFetches
	}
	second, secondFetches := newSender(secondKey, func(origin string) string { return origin })
	first, firstFetches := newSender(firstKey, func(origin string) string {
		if delegate.Load() {
			return second.URL
		}
		return origin
	})
	firstAuthority, secondAuthority := first.Listener.Addr().String(), second.Listener.Addr().String()
	for _, tc := range []struct {
		name, sender  string
		delegate      bool
		wantStatus    int
		first, second int32
	}{
		{name: "key belongs to another allowed sender", sender: firstAuthority, wantStatus: 401, first: 1},
		{name: "key belongs to the claimed sender", sender: secondAuthority, wantStatus: 200, second: 1},
		{name: "public delegation cannot borrow another peer's private socket", sender: firstAuthority, delegate: true, wantStatus: 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			delegate.Store(tc.delegate)
			firstFetches.Store(0)
			secondFetches.Store(0)
			g := &inboundGateway{}
			handler := inboundHandler(t, "shares", g, false, "strict", map[string][]string{
				firstAuthority: {firstAuthority}, secondAuthority: {secondAuthority},
			})
			body := ingressJSON("shares", tc.sender)
			r := httptest.NewRequest(http.MethodPost, ingressOrigin+"/ocm/shares", strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			require.NoError(t, secondKey.Sign(r, []byte(body)))
			receiveBehindProxy(r, "shares")
			w := httptest.NewRecorder()
			handler(w, r)
			require.Equal(t, tc.wantStatus, w.Code, w.Body.String())
			require.Equal(t, tc.sender, g.domain)
			require.Equal(t, tc.first, firstFetches.Load())
			require.Equal(t, tc.second, secondFetches.Load())
			if tc.wantStatus == 200 {
				require.NotNil(t, g.share)
			} else {
				require.Nil(t, g.share)
				require.Zero(t, g.recipientReads)
			}
		})
	}
}

func TestInboundSignaturePolicy(t *testing.T) {
	key, private := testNotificationKeyPair(t)
	other := testNotificationKey(t)
	for _, route := range []string{"shares", "invite-accepted"} {
		t.Run(route, func(t *testing.T) {
			unauthenticated, discoveryFailure := http.StatusUnauthorized, http.StatusBadRequest
			if route == "invite-accepted" {
				unauthenticated, discoveryFailure = http.StatusForbidden, http.StatusForbidden
			}
			for _, tc := range []struct {
				name, mode, headers, reason           string
				off, advertises, denied, gatewayError bool
				badAuthority, oversized, shortBody    bool
				discoveryFails, keysFail, blockSocket bool
				malformed, tamperBody, badTarget      bool
				badPath, badQuery                     bool
				want, authorization, discovery, keys  int
			}{
				{name: "disabled ignores broken signature header", off: true, headers: "missing signature", want: 200, authorization: 1},
				{name: "permissive unsigned", want: 200, authorization: 1, discovery: 1},
				{name: "permissive unsigned signer", reason: "signature missing", advertises: true, want: unauthenticated, authorization: 1, discovery: 1},
				{name: "strict unsigned", reason: "signature missing", mode: "strict", advertises: true, want: unauthenticated},
				{name: "strict unsigned non-signer", reason: "signature missing", mode: "strict", want: unauthenticated},
				{name: "strict signed", mode: "strict", headers: "signed", advertises: true, want: 200, authorization: 1, discovery: 1, keys: 1},
				{name: "permissive signed non-signer", headers: "signed", want: 200, authorization: 1, discovery: 1, keys: 1},
				{name: "valid unrelated tag", headers: "unrelated", want: 200, authorization: 1, discovery: 1},
				{name: "valid unrelated tag strict", reason: "signature missing", mode: "strict", headers: "unrelated", want: unauthenticated},
				{name: "unrelated with valid OCM signature", headers: "mixed", want: 200, authorization: 1, discovery: 1, keys: 1},
				{name: "missing signature header", reason: "signature malformed or not current", headers: "missing signature", want: unauthenticated},
				{name: "missing input header", reason: "signature malformed or not current", headers: "missing input", want: unauthenticated},
				{name: "multiple OCM labels", reason: "signature malformed or not current", headers: "multiple", want: unauthenticated},
				{name: "duplicate label cannot hide OCM tag", reason: "signature malformed or not current", headers: "duplicate label", want: unauthenticated},
				{name: "duplicate tag parameter", reason: "signature malformed or not current", headers: "duplicate tag", want: unauthenticated},
				{name: "unpaired signature label", reason: "signature malformed or not current", headers: "unpaired", want: unauthenticated},
				{name: "non-binary unrelated signature", reason: "signature malformed or not current", headers: "non-binary", want: unauthenticated},
				{name: "non-string signature tag", reason: "signature malformed or not current", headers: "invalid tag", want: unauthenticated},
				{name: "unrelated non-string covered identifier", reason: "signature malformed or not current", headers: "invalid component", want: unauthenticated},
				{name: "unrelated duplicate covered parameter", reason: "signature malformed or not current", headers: "duplicate component parameter", want: unauthenticated},
				{name: "tampered body", reason: "signature does not verify", headers: "signed", tamperBody: true, want: unauthenticated, authorization: 1, discovery: 1, keys: 1},
				{name: "wrong provider key", reason: "signature does not verify", headers: "wrong key", advertises: true, want: unauthenticated, authorization: 1, discovery: 1, keys: 1},
				{name: "wrong public origin", reason: "signature does not verify", headers: "signed", badTarget: true, want: unauthenticated, authorization: 1, discovery: 1, keys: 1},
				{name: "wrong original path", reason: "signature does not verify", headers: "signed", badPath: true, want: unauthenticated, authorization: 1, discovery: 1, keys: 1},
				{name: "wrong original query", reason: "signature does not verify", headers: "signed", badQuery: true, want: unauthenticated, authorization: 1, discovery: 1, keys: 1},
				{name: "stale signed request", reason: "signature malformed or not current", headers: "stale", want: unauthenticated},
				{name: "future signed request", reason: "signature malformed or not current", headers: "future", want: unauthenticated},
				{name: "expired signed request with fresh creation", reason: "signature malformed or not current", headers: "expired", want: unauthenticated},
				{name: "malformed JSON", malformed: true, want: 400},
				{name: "invalid sender port", badAuthority: true, want: 400},
				{name: "oversized exact body", oversized: true, want: 413},
				{name: "short body", shortBody: true, want: 400},
				{name: "provider denied before discovery", headers: "signed", denied: true, want: http.StatusForbidden, authorization: 1},
				{name: "gateway failure before discovery", headers: "signed", gatewayError: true, want: 500, authorization: 1},
				{name: "permissive unsigned discovery failure", reason: "sender discovery failed", discoveryFails: true, want: discoveryFailure, authorization: 1, discovery: 1},
				{name: "signed keys unavailable", reason: "sender keys unavailable", headers: "signed", keysFail: true, want: unauthenticated, authorization: 1, discovery: 1, keys: 1},
				{name: "wrong authorized socket port", reason: "sender discovery failed", headers: "signed", blockSocket: true, want: discoveryFailure, authorization: 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					g := &inboundGateway{denied: tc.denied, fail: tc.gatewayError}
					var discoveries, keyFetches atomic.Int32
					jwks, err := key.JWKS()
					require.NoError(t, err)
					mux := http.NewServeMux()
					sender := httptest.NewTLSServer(mux)
					defer sender.Close()
					socket := sender.Listener.Addr().String()
					authority := "localhost:" + sender.URL[strings.LastIndexByte(sender.URL, ':')+1:]
					mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, _ *http.Request) {
						if g.authorizations.Load() == 0 {
							t.Error("discovery reached the peer before provider authorization")
						}
						discoveries.Add(1)
						if tc.discoveryFails {
							http.Error(w, "redact-discovery-body", http.StatusServiceUnavailable)
							return
						}
						var capabilities []string
						if tc.advertises {
							capabilities = []string{"http-sig"}
						}
						_ = json.NewEncoder(w).Encode(map[string]any{
							"enabled": true, "endPoint": "https://" + authority + "/ocm",
							"jwksUri": "https://" + authority + "/keys", "capabilities": capabilities,
						})
					})
					mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
						keyFetches.Add(1)
						if tc.keysFail {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
						_, _ = w.Write(jwks)
					})
					if tc.blockSocket {
						socket = "127.0.0.1:1"
					}

					handler := inboundHandler(t, route, g, tc.off, tc.mode, map[string][]string{authority: {socket}})
					claimed := strings.ToUpper(authority)
					if tc.badAuthority {
						claimed = "LOCALHOST:65536"
					}
					data := ingressJSON(route, claimed)
					if tc.oversized {
						data += strings.Repeat(" ", 1<<20)
					}
					if tc.malformed {
						data += `{"redact-invalid":`
					}
					origin := ingressOrigin
					if tc.badTarget {
						origin = "https://different.example:8443"
					}
					request := httptest.NewRequest(http.MethodPost, origin+"/public%20prefix/ocm/"+route+"?"+ingressQuery, strings.NewReader(data))
					request.Header.Set("Content-Type", "application/json; charset=utf-8")
					if tc.headers == "expired" {
						signExpired(t, request, []byte(data), key, private)
					} else {
						applyTestSignatures(t, request, []byte(data), key, other, tc.headers)
					}
					receiveBehindProxy(request, route)
					if tc.badPath {
						request.RequestURI = strings.Replace(request.RequestURI, "public%20prefix", "different", 1)
					}
					if tc.badQuery {
						request.RequestURI = strings.Replace(request.RequestURI, "%2F", "%3F", 1)
					}
					if tc.tamperBody {
						request.Body = io.NopCloser(strings.NewReader(strings.Replace(data, "Alice", "Bobby", 1)))
					}
					if tc.shortBody {
						request.ContentLength++
					}
					var logs bytes.Buffer
					logger := zerolog.New(&logs)
					w := httptest.NewRecorder()
					handler(w, request.WithContext(appctx.WithLogger(request.Context(), &logger)))
					require.False(t, strings.Contains(logs.String(), "redact-"), "handler logged a request secret or remote error")
					require.NotContains(t, w.Body.String(), "redact-")
					require.Equal(t, tc.want, w.Code, w.Body.String())
					if tc.reason == "" {
						require.NotContains(t, logs.String(), "OCM signature refused")
					} else {
						requireRefusalLine(t, logs.String(), route, tc.reason)
					}
					if tc.discoveryFails {
						require.Contains(t, logs.String(), `"level":"warn"`)
						require.Contains(t, logs.String(), `"peer":"`+authority+`"`)
						require.Equal(t, 1, strings.Count(logs.String(), "HTTP 503"))
						require.Contains(t, w.Body.String(), errSenderDiscovery.Error())
						require.NotContains(t, w.Body.String(), "HTTP 503")
					}
					require.EqualValues(t, tc.authorization, g.authorizations.Load())
					require.EqualValues(t, tc.discovery, discoveries.Load())
					require.EqualValues(t, tc.keys, keyFetches.Load())
					if tc.authorization != 0 {
						if tc.off {
							require.Equal(t, claimed, g.domain)
						} else {
							require.Equal(t, authority, g.domain)
						}
						require.Equal(t, "192.0.2.10", g.ip)
					}
					if tc.want == http.StatusOK {
						if route == "shares" {
							require.Equal(t, 1, g.recipientReads)
							require.Equal(t, "alice@idp.example", g.share.GetSender().GetOpaqueId())
							require.Equal(t, g.domain, g.share.GetSender().GetIdp())
						} else {
							require.Equal(t, "redact-invite-token", g.invite.GetInviteToken().GetToken())
							require.Equal(t, g.domain, g.invite.GetRemoteUser().GetId().GetIdp())
						}
					} else {
						require.Zero(t, g.recipientReads)
						require.Nil(t, g.share)
						require.Nil(t, g.invite)
						if tc.want == unauthenticated {
							code := reqres.APIErrorUnauthenticated
							if route == "invite-accepted" {
								code = reqres.APIErrorUntrustedService
							}
							require.Contains(t, w.Body.String(), string(code))
						}
					}
				})
			}
		})
	}
}

func inboundHandler(t *testing.T, route string, g *inboundGateway, off bool, mode string, peers map[string][]string) http.HandlerFunc {
	t.Helper()
	id := "passthrough:///" + t.Name()
	pool.GetSelector("GatewaySelector", id, func(grpc.ClientConnInterface) gateway.GatewayAPIClient { return g })
	t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + id) })
	cfg := &config{
		GatewaySvc: id, HTTPSig: !off, HTTPSigMode: mode,
		Endpoint: ingressOrigin + "/configured-prefix", HTTPSigPrivatePeers: peers, Insecure: true,
	}
	if route == "shares" {
		handler := &sharesHandler{}
		require.NoError(t, handler.init(cfg))
		return handler.CreateShare
	}
	handler := &invitesHandler{}
	require.NoError(t, handler.init(cfg))
	return handler.AcceptInvite
}

func ingressJSON(route, authority string) string {
	if route == "shares" {
		return `{"shareWith":"recipient@local.example","name":"Alice file","providerId":"remote-id","owner":"alice@idp.example@` +
			authority + `","sender":"alice@idp.example@` + authority + `","shareType":"user","resourceType":"file","protocol":{"webdav":{"uri":"https://sender.example/dav","sharedSecret":"redact-share-secret","permissions":["read"]}}}`
	}
	return `{"token":"redact-invite-token","userID":"alice@idp.example","recipientProvider":"` + authority + `","name":"Alice","email":"a@example.org"}`
}

func receiveBehindProxy(r *http.Request, route string) {
	r.RequestURI = r.URL.RequestURI()
	r.URL.Scheme, r.URL.Host = "", ""
	r.URL.Path, r.URL.RawPath = "/"+route, ""
	r.Host = "backend.example:9443"
	r.Header.Set("X-Forwarded-For", "192.0.2.10")
}

func applyTestSignatures(t *testing.T, r *http.Request, body []byte, key, other *httpsig.Key, kind string) {
	t.Helper()
	switch kind {
	case "":
		return
	case "unrelated", "unpaired", "non-binary", "invalid tag", "invalid component", "duplicate component parameter":
		signUnrelated(t, r)
	case "wrong key":
		require.NoError(t, other.Sign(r, body))
	case "stale", "future":
		created := time.Now().Add(-6 * time.Minute)
		if kind == "future" {
			created = time.Now().Add(2 * time.Minute)
		}
		synctest.Test(t, func(t *testing.T) {
			time.Sleep(time.Until(created))
			require.NoError(t, key.Sign(r, body))
		})
	default:
		require.NoError(t, key.Sign(r, body))
	}
	switch kind {
	case "mixed":
		signUnrelated(t, r)
	case "missing signature":
		r.Header.Del("Signature")
	case "missing input":
		r.Header.Del("Signature-Input")
	case "multiple":
		for _, name := range []string{"Signature", "Signature-Input"} {
			r.Header.Add(name, strings.Replace(r.Header.Get(name), "ocm=", "second=", 1))
		}
	case "duplicate label":
		r.Header.Add("Signature-Input", strings.Replace(r.Header.Get("Signature-Input"), `tag="ocm"`, `tag="custom"`, 1))
	case "duplicate tag":
		r.Header.Set("Signature-Input", r.Header.Get("Signature-Input")+`;tag="custom"`)
	case "unpaired":
		r.Header.Add("Signature", "ocm=:YQ==:")
	case "non-binary":
		r.Header.Set("Signature", "custom=?1")
	case "invalid tag":
		r.Header.Set("Signature-Input", strings.Replace(r.Header.Get("Signature-Input"), `tag="custom"`, "tag=123", 1))
	case "invalid component":
		r.Header.Set("Signature-Input", `custom=(123);tag="custom"`)
	case "duplicate component parameter":
		r.Header.Set("Signature-Input", `custom=("x-example";key="first";key="second");tag="custom"`)
	}
}

type inviteMetadataCalls struct {
	discovery atomic.Int32
	keys      atomic.Int32
}

func inviteMetadataPeer(t *testing.T, key *httpsig.Key) (string, *inviteMetadataCalls) {
	t.Helper()
	calls := new(inviteMetadataCalls)
	mux := http.NewServeMux()
	server := httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	document := map[string]any{"enabled": true}
	var jwks []byte
	if key != nil {
		var err error
		jwks, err = key.JWKS()
		require.NoError(t, err)
		document["jwksUri"] = server.URL + "/keys"
	}
	mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, _ *http.Request) {
		calls.discovery.Add(1)
		_ = json.NewEncoder(w).Encode(document)
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		calls.keys.Add(1)
		_, _ = w.Write(jwks)
	})
	return server.Listener.Addr().String(), calls
}

func inviteFormBodies(t *testing.T, authority string) (url.Values, string, string) {
	t.Helper()
	fields := url.Values{
		"token": {"body+token"}, "userID": {"alice@idp.example"}, "recipientProvider": {authority},
		"name": {"Alice & Co"}, "email": {"alice+test@example.org"},
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for name, values := range fields {
		require.NoError(t, writer.WriteField(name, values[0]))
	}
	require.NoError(t, writer.Close())
	return fields, body.String(), writer.FormDataContentType()
}

func TestInboundSignedInviteJSON(t *testing.T) {
	key := testNotificationKey(t)
	authority, calls := inviteMetadataPeer(t, key)
	fields, multipartBody, multipartType := inviteFormBodies(t, authority)
	g := &inboundGateway{}
	handler := inboundHandler(t, "invite-accepted", g, false, "strict", map[string][]string{authority: {authority}})
	jsonBody := ingressJSON("invite-accepted", authority)
	const jsonType = "application/json; charset=utf-8"
	signedRequest := func(t *testing.T, contentType, body string) *http.Request {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, ingressOrigin+"/public%20prefix/ocm/invite-accepted?"+fields.Encode(), strings.NewReader(body))
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
		require.NoError(t, key.Sign(r, []byte(body)))
		receiveBehindProxy(r, "invite-accepted")
		return r
	}

	accepted := signedRequest(t, jsonType, jsonBody)
	w := httptest.NewRecorder()
	handler(w, accepted)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, "redact-invite-token", g.invite.GetInviteToken().GetToken())
	require.Equal(t, "Alice", g.invite.GetRemoteUser().GetDisplayName())
	require.EqualValues(t, 1, g.authorizations.Load())
	require.EqualValues(t, 1, calls.discovery.Load())
	require.EqualValues(t, 1, calls.keys.Load())
	require.Equal(t, 1, g.inviteCalls)

	for _, tc := range []struct {
		name, contentType, body string
		relabel                 bool
	}{
		{name: "accepted JSON relabelled as form", contentType: "application/x-www-form-urlencoded", relabel: true},
		{name: "accepted JSON relabelled as multipart", contentType: multipartType, relabel: true},
		{name: "signed form", contentType: "application/x-www-form-urlencoded", body: fields.Encode()},
		{name: "signed multipart", contentType: multipartType, body: multipartBody},
		{name: "missing signed media type", body: jsonBody},
		{name: "unsupported media type", contentType: "text/plain", body: jsonBody},
		{name: "invalid media type parameters", contentType: "application/json; charset", body: jsonBody},
		{name: "JSON null", contentType: jsonType, body: "null"},
		{name: "JSON array", contentType: jsonType, body: "[" + jsonBody + "]"},
		{name: "multiple JSON values", contentType: jsonType, body: jsonBody + jsonBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authorized, discovered := g.authorizations.Load(), calls.discovery.Load()
			keys, invited := calls.keys.Load(), g.inviteCalls
			var r *http.Request
			if tc.relabel {
				r = accepted.Clone(t.Context())
				r.Body = io.NopCloser(strings.NewReader(jsonBody))
				r.Header.Set("Content-Type", tc.contentType)
			} else {
				r = signedRequest(t, tc.contentType, tc.body)
			}
			w := httptest.NewRecorder()
			handler(w, r)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var apiError reqres.APIError
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &apiError))
			require.Equal(t, reqres.APIErrorInvalidParameter, apiError.Code)
			require.Equal(t, "invalid OCM invite request", apiError.Message)
			require.Equal(t, authorized, g.authorizations.Load(), "authorization ran on a refused request")
			require.Equal(t, discovered, calls.discovery.Load(), "discovery ran on a refused request")
			require.Equal(t, keys, calls.keys.Load(), "JWKS fetch ran on a refused request")
			require.Equal(t, invited, g.inviteCalls, "application RPC ran on a refused request")
		})
	}
}

func TestInboundInviteForms(t *testing.T) {
	authority, calls := inviteMetadataPeer(t, nil)
	fields, multipartBody, multipartType := inviteFormBodies(t, authority)
	for _, mode := range []string{"off", "permissive"} {
		t.Run(mode, func(t *testing.T) {
			off := mode == "off"
			for _, tc := range []struct {
				name, mediaType, body, query, wantToken string
			}{
				{"urlencoded", "application/x-www-form-urlencoded; charset=UTF-8", fields.Encode(), "token=query%2Btoken", "body+token"},
				{"multipart", multipartType, multipartBody, "token=query%2Btoken", "query+token"},
				{"query fallback", "application/x-www-form-urlencoded", "", fields.Encode(), "body+token"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					calls.discovery.Store(0)
					calls.keys.Store(0)
					g := &inboundGateway{}
					handler := inboundHandler(t, "invite-accepted", g, off, "permissive", map[string][]string{authority: {authority}})
					r := httptest.NewRequest(http.MethodPost, ingressOrigin+"/public%20prefix/ocm/invite-accepted?"+tc.query, strings.NewReader(tc.body))
					r.Header.Set("Content-Type", tc.mediaType)
					receiveBehindProxy(r, "invite-accepted")
					if !off {
						r.URL.RawQuery = "token=rewritten-query"
					}
					w := httptest.NewRecorder()
					handler(w, r)
					require.Equal(t, http.StatusOK, w.Code, w.Body.String())
					require.Equal(t, 1, g.inviteCalls)
					require.Equal(t, tc.wantToken, g.invite.GetInviteToken().GetToken())
					remote := g.invite.GetRemoteUser()
					require.Equal(t, "alice@idp.example", remote.GetId().GetOpaqueId())
					require.Equal(t, authority, remote.GetId().GetIdp())
					require.Equal(t, "Alice & Co", remote.GetDisplayName())
					require.Equal(t, "alice+test@example.org", remote.GetMail())
					if off {
						require.Zero(t, calls.discovery.Load())
					} else {
						require.EqualValues(t, 1, calls.discovery.Load())
					}
					require.Zero(t, calls.keys.Load())
				})
			}
		})
	}
}
