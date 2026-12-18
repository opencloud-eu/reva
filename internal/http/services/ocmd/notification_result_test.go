// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmd

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	ocmcore "github.com/cs3org/go-cs3apis/cs3/ocm/core/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/httpsig"
	ocmnotification "github.com/opencloud-eu/reva/v3/pkg/ocm/notification"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

const notificationEndpoint = "https://receiver.example"

type notificationResultGateway struct {
	gateway.GatewayAPIClient
	result     *rpc.Status
	err        error
	noResponse bool
	calls      []string
}

func (g *notificationResultGateway) UpdateOCMCoreShare(
	context.Context,
	*ocmcore.UpdateOCMCoreShareRequest,
	...grpc.CallOption,
) (*ocmcore.UpdateOCMCoreShareResponse, error) {
	g.calls = append(g.calls, "update")
	if g.noResponse {
		return nil, g.err
	}
	return &ocmcore.UpdateOCMCoreShareResponse{Status: g.result}, g.err
}

func (g *notificationResultGateway) DeleteOCMCoreShare(
	context.Context,
	*ocmcore.DeleteOCMCoreShareRequest,
	...grpc.CallOption,
) (*ocmcore.DeleteOCMCoreShareResponse, error) {
	g.calls = append(g.calls, "delete")
	if g.noResponse {
		return nil, g.err
	}
	return &ocmcore.DeleteOCMCoreShareResponse{Status: g.result}, g.err
}

func (g *notificationResultGateway) DeleteAcceptedUser(
	context.Context,
	*invitepb.DeleteAcceptedUserRequest,
	...grpc.CallOption,
) (*invitepb.DeleteAcceptedUserResponse, error) {
	g.calls = append(g.calls, "contact")
	if g.noResponse {
		return nil, g.err
	}
	return &invitepb.DeleteAcceptedUserResponse{Status: g.result}, g.err
}

// Supply the sender's public keys in memory and exercise dispatch after verification.
func verifiedNotificationRequest(t *testing.T, body string) (*http.Request, verifiedNotification) {
	t.Helper()
	data := []byte(body)
	envelope, err := parseNotificationEnvelope(data)
	require.NoError(t, err)
	claims, known, err := envelope.standardClaims()
	require.NoError(t, err)
	key := testNotificationKey(t)
	r := httptest.NewRequest(http.MethodPost, notificationEndpoint+"/ocm/notifications", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	require.NoError(t, key.Sign(r, data))
	r.RequestURI = "/ocm/notifications"
	require.NoError(t, httpsig.Verify(r, data, notificationEndpoint, key.JWKS))
	return r, verifiedNotification{envelope: envelope, body: data, claims: claims, known: known}
}

func testSignedResults(t *testing.T, h *notifHandler, body, operation string) {
	t.Helper()
	r, n := verifiedNotificationRequest(t, body)
	require.True(t, n.known)
	unimplemented := grpcstatus.Error(codes.Unimplemented, "method unavailable")
	for _, tc := range []struct {
		name       string
		result     *rpc.Status
		err        error
		noResponse bool
		want       int
	}{
		{name: "committed", result: &rpc.Status{Code: rpc.Code_CODE_OK}, want: http.StatusCreated},
		{name: "denied", result: &rpc.Status{Code: rpc.Code_CODE_PERMISSION_DENIED}, want: http.StatusForbidden},
		{
			name: "local authentication", result: &rpc.Status{Code: rpc.Code_CODE_UNAUTHENTICATED},
			want: http.StatusInternalServerError,
		},
		{name: "missing status", want: http.StatusInternalServerError},
		{name: "missing response", noResponse: true, want: http.StatusInternalServerError},
		{name: "internal", result: &rpc.Status{Code: rpc.Code_CODE_INTERNAL}, want: http.StatusInternalServerError},
		{name: "call failed", err: errors.New("gateway unavailable"), want: http.StatusInternalServerError},
		{
			name: "unauthenticated RPC", noResponse: true, err: grpcstatus.Error(codes.Unauthenticated, "local service"),
			want: http.StatusInternalServerError,
		},
		{
			name: "error overrides OK", result: &rpc.Status{Code: rpc.Code_CODE_OK},
			err: errors.New("call failed"), want: http.StatusInternalServerError,
		},
		{name: "absent", result: &rpc.Status{Code: rpc.Code_CODE_NOT_FOUND}, want: http.StatusNotFound},
		{name: "bad selector", result: &rpc.Status{Code: rpc.Code_CODE_INVALID_ARGUMENT}, want: http.StatusBadRequest},
		{name: "unsupported", result: &rpc.Status{Code: rpc.Code_CODE_UNIMPLEMENTED}, want: http.StatusNotImplemented},
		{name: "unimplemented RPC", noResponse: true, err: unimplemented, want: http.StatusNotImplemented},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &notificationResultGateway{result: tc.result, err: tc.err, noResponse: tc.noResponse}
			w := httptest.NewRecorder()
			var logs bytes.Buffer
			log := zerolog.New(&logs)
			h.dispatchVerifiedNotification(w, r.Clone(appctx.WithLogger(t.Context(), &log)), g, n)
			if tc.want == http.StatusInternalServerError {
				require.Contains(t, logs.String(), r.RemoteAddr)
				require.NotContains(t, logs.String(), r.Header.Get("Signature"))
				require.Empty(t, w.Body.String())
				if tc.err != nil {
					require.Contains(t, logs.String(), tc.err.Error())
				}
			}
			require.Equal(t, []string{operation}, g.calls)
			require.Equal(t, tc.want, w.Code)
			if tc.want == http.StatusCreated {
				require.Zero(t, w.Body.Len())
			}
		})
	}
}

func TestSignedGrantNotificationResult(t *testing.T) {
	attester, err := ocmnotification.NewAttester("test-only-notification-secret")
	require.NoError(t, err)
	h := &notifHandler{attester: attester, signatures: &inboundSignatures{endpoint: notificationEndpoint}}
	t.Run("withdrawal", func(t *testing.T) {
		const body = `{"notificationType":"SHARE_UNSHARED","senderDomain":"sender.example",
			"resourceType":"file","notification":{"file":{"providerId":"remote-id"}}}`
		testSignedResults(t, h, body, "delete")
	})
	t.Run("permission change", func(t *testing.T) {
		const body = `{"notificationType":"SHARE_CHANGE_PERMISSION","senderDomain":"sender.example",
			"resourceType":"file","notification":{"file":{"providerId":"remote-id","permissions":["read"]}}}`
		testSignedResults(t, h, body, "update")
	})
}

func TestSignedContactNotificationResult(t *testing.T) {
	const body = `{"notificationType":"CONTACT_REMOVED","senderDomain":"sender.example","shareType":"user",
		"notification":{"user":{"userId":"a@sender.example","targetUserId":"b@receiver.example"}}}`
	attester, err := ocmnotification.NewContactAttester("test-only-notification-secret")
	require.NoError(t, err)
	h := &notifHandler{contactAttester: attester, signatures: &inboundSignatures{endpoint: notificationEndpoint}}
	testSignedResults(t, h, body, "contact")
}

func TestSignedNotificationControls(t *testing.T) {
	h := &notifHandler{signatures: &inboundSignatures{endpoint: notificationEndpoint}}
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{
			name: "collection request",
			body: `{"notificationType":"REQUEST_SHARE","senderDomain":"sender.example","shareType":"user",
				"resourceType":"collection","collectionId":"group","notification":{"collection":{
				"owner":"owner@receiver.example","shareWith":"a@sender.example","permissions":["read"]}}}`,
			want: http.StatusNotImplemented,
		},
		{
			name: "collection decline with share ID",
			body: `{"notificationType":"SHARE_DECLINED","senderDomain":"sender.example",
				"resourceType":"collection","collectionId":"group","providerId":"remote-id",
				"notification":{"collection":{"shareWith":"owner@receiver.example"},"file":{"providerId":"remote-id"}}}`,
			want: http.StatusNotImplemented,
		},
		{
			name: "collection decline with nonlocal recipient",
			body: `{"notificationType":"SHARE_DECLINED","senderDomain":"sender.example",
				"resourceType":"collection","collectionId":"group",
				"notification":{"collection":{"shareWith":"owner@other.example"}}}`,
			want: http.StatusBadRequest,
		},
		{
			name: "unsupported event",
			body: `{"notificationType":"SHARE_ACCEPTED","senderDomain":"sender.example",
				"resourceType":"file","notification":{"file":{"providerId":"remote-id"}}}`,
			want: http.StatusNotImplemented,
		},
		{
			name: "unknown collection event",
			body: `{"notificationType":"FUTURE_EVENT","senderDomain":"sender.example",
				"resourceType":"collection","notification":{"example":{"count":3}}}`,
			want: http.StatusCreated,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, n := verifiedNotificationRequest(t, tc.body)
			g := &notificationResultGateway{}
			w := httptest.NewRecorder()
			h.dispatchVerifiedNotification(w, r, g, n)
			require.Empty(t, g.calls)
			require.Equal(t, tc.want, w.Code)
		})
	}
}

func TestInvalidNotificationSignature(t *testing.T) {
	const body = `{"notificationType":"SHARE_UNSHARED","senderDomain":"sender.example",
		"resourceType":"file","notification":{"file":{"providerId":"remote-id"}}}`
	g := &notificationResultGateway{}
	attester, err := ocmnotification.NewAttester("test-only-notification-secret")
	require.NoError(t, err)
	h := notifHandler{
		attester:      attester,
		gatewayClient: func() (gateway.GatewayAPIClient, error) { return g, nil },
		signatures:    &inboundSignatures{endpoint: notificationEndpoint},
	}
	r := httptest.NewRequest(http.MethodPost, "/ocm/notifications", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Signature-Input", "malformed")
	r.Header.Set("Signature", "malformed")
	w := httptest.NewRecorder()
	h.Notifications(w, r)
	require.Empty(t, g.calls)
	require.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestLegacyNotificationResult(t *testing.T) {
	const body = `{"notificationType":"SHARE_UNSHARED","providerId":"remote-id","notification":{"grantee":"user@host"}}`
	const update = `{"notificationType":"SHARE_CHANGE_PERMISSION","providerId":"remote-id","notification":{"grantee":"user@host","protocol":{"webdav":{"uri":"https://peer.example/dav","sharedSecret":"private-marker","permissions":["read"]}}}}`
	for _, tc := range []struct {
		name   string
		update bool
		result *rpc.Status
		err    error
		want   int
	}{
		{name: "update failed", update: true, err: errors.New("gateway unavailable"), want: http.StatusInternalServerError},
		{name: "unauthenticated", result: &rpc.Status{Code: rpc.Code_CODE_UNAUTHENTICATED}, want: http.StatusUnauthorized},
		{
			name: "unimplemented RPC", err: grpcstatus.Error(codes.Unimplemented, "method unavailable"),
			want: http.StatusInternalServerError,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &notificationResultGateway{result: tc.result, err: tc.err}
			h := notifHandler{gatewayClient: func() (gateway.GatewayAPIClient, error) { return g, nil }}
			payload, operation := body, "delete"
			if tc.update {
				payload, operation = update, "update"
			}
			r := httptest.NewRequest(http.MethodPost, "/ocm/notifications", strings.NewReader(payload))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			var logs bytes.Buffer
			log := zerolog.New(&logs)
			h.Notifications(w, r.WithContext(appctx.WithLogger(t.Context(), &log)))
			require.Equal(t, []string{operation}, g.calls)
			require.Equal(t, tc.want, w.Code)
			if tc.err != nil {
				require.Contains(t, logs.String(), tc.err.Error())
				require.Contains(t, logs.String(), r.RemoteAddr)
				require.Contains(t, logs.String(), `"share_id":"remote-id"`)
				require.NotContains(t, logs.String(), "private-marker")
				require.Empty(t, w.Body.String())
				if tc.update {
					require.Contains(t, logs.String(), "UpdateOCMCoreShare")
				}
			}
		})
	}
}
