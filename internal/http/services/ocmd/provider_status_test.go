// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmd

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocmnotification "github.com/opencloud-eu/reva/v3/pkg/ocm/notification"
	"github.com/stretchr/testify/require"
)

// A provider that the policy refuses gets 403 on every inbound route. A check
// that fails to decide gets 500, so that the sender can tell the difference.
func TestProviderCheckStatuses(t *testing.T) {
	key := testNotificationKey(t)
	attester, err := ocmnotification.NewAttester("test-only-notification-secret")
	require.NoError(t, err)
	const notice = `{"notificationType":"SHARE_CHANGE_PERMISSION","senderDomain":"peer.example","resourceType":"folder","shareType":"user","notification":{"file":{"providerId":"remote-id","permissions":[]}}}`

	for _, tc := range []struct {
		code rpc.Code
		want int
	}{
		{rpc.Code_CODE_NOT_FOUND, http.StatusForbidden},
		{rpc.Code_CODE_PERMISSION_DENIED, http.StatusForbidden},
		{rpc.Code_CODE_INTERNAL, http.StatusInternalServerError},
		{rpc.Code_CODE_UNAVAILABLE, http.StatusInternalServerError},
		{rpc.Code_CODE_UNIMPLEMENTED, http.StatusInternalServerError},
	} {
		t.Run(tc.code.String(), func(t *testing.T) {
			for _, route := range []string{"shares", "invite-accepted"} {
				t.Run(route, func(t *testing.T) {
					g := &inboundGateway{status: tc.code}
					handler := inboundHandler(t, route, g, true, "", nil)
					r := httptest.NewRequest(http.MethodPost, "/"+route, strings.NewReader(ingressJSON(route, "peer.example")))
					r.Header.Set("Content-Type", "application/json")
					w := httptest.NewRecorder()
					handler(w, r)
					require.Equal(t, tc.want, w.Code, w.Body.String())
					require.EqualValues(t, 1, g.authorizations.Load())
					require.NotContains(t, w.Body.String(), "redact-")
				})
			}

			g := &notificationGateway{status: tc.code}
			h := notifHandler{
				attester:      attester,
				gatewayClient: func() (gateway.GatewayAPIClient, error) { return g, nil },
				signatures:    &inboundSignatures{endpoint: "https://receiver.example"},
			}
			r := httptest.NewRequest(http.MethodPost, "https://receiver.example/ocm/notifications", strings.NewReader(notice))
			r.Header.Set("Content-Type", "application/json")
			require.NoError(t, key.Sign(r, []byte(notice)))
			r.RequestURI = "/ocm/notifications"
			w := httptest.NewRecorder()
			h.Notifications(w, r)
			require.Equal(t, tc.want, w.Code, "notifications")
		})
	}
}
