// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	ocmcore "github.com/cs3org/go-cs3apis/cs3/ocm/core/v1beta1"
	"github.com/opencloud-eu/reva/v3/internal/http/services/wellknown"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	ocmnotification "github.com/opencloud-eu/reva/v3/pkg/ocm/notification"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/notification/peer"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// requireRefusalLine expects exactly one refusal line, with exactly the keys
// level, message, reason and route, so that a new field has to be reviewed.
func requireRefusalLine(t *testing.T, logs, route, reason string) {
	t.Helper()
	var found []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if !strings.Contains(line, "OCM signature refused") {
			continue
		}
		entry := map[string]any{}
		require.NoError(t, json.Unmarshal([]byte(line), &entry), line)
		found = append(found, entry)
	}
	require.Len(t, found, 1, logs)
	require.Equal(t, map[string]any{
		"level": "warn", "message": "OCM signature refused", "route": route, "reason": reason,
	}, found[0])
}

// Shares and invites are covered by TestInboundSignaturePolicy.
func TestNotificationSignatureRefusalReasons(t *testing.T) {
	key, private := testNotificationKeyPair(t)
	other := testNotificationKey(t)
	jwks, err := key.JWKS()
	require.NoError(t, err)
	var discoveryFails, keysFail bool
	mux := http.NewServeMux()
	server := httptest.NewTLSServer(mux)
	defer server.Close()
	mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, _ *http.Request) {
		if discoveryFails {
			http.Error(w, "redact-discovery-body", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(wellknown.OcmDiscoveryData{Enabled: true, Endpoint: server.URL, JWKSURI: server.URL + "/jwks"})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		if keysFail {
			http.Error(w, "redact-keys-body", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(jwks)
	})
	sender := strings.TrimPrefix(server.URL, "https://")
	attester, err := ocmnotification.NewAttester("test-only-notification-secret")
	require.NoError(t, err)
	contactAttester, err := ocmnotification.NewContactAttester("test-only-notification-secret")
	require.NoError(t, err)
	g := &notificationGateway{allowed: true, mutation: func(*ocmcore.UpdateOCMCoreShareRequest) {}}
	const publicURL = "https://receiver.example"
	body := strings.ReplaceAll(`{"notificationType":"SHARE_CHANGE_PERMISSION","senderDomain":"SENDER","resourceType":"folder","shareType":"user","notification":{"file":{"providerId":"remote-id","permissions":[]}}}`, "SENDER", sender)

	for _, tc := range []struct {
		name, sign, reason string
		strict             bool
		discovery          bool
		keys               bool
		status             int
	}{
		{name: "signed", sign: "key", status: http.StatusCreated},
		{name: "unsigned", status: http.StatusUnauthorized, reason: "signature missing"},
		{name: "unsigned strict", strict: true, status: http.StatusUnauthorized, reason: "signature missing"},
		{name: "one header only", sign: "half", status: http.StatusUnauthorized, reason: "signature malformed or not current"},
		{name: "expired", sign: "expired", status: http.StatusUnauthorized, reason: "signature malformed or not current"},
		{name: "tampered", sign: "tampered", status: http.StatusUnauthorized, reason: "signature does not verify"},
		{name: "wrong key", sign: "other", status: http.StatusUnauthorized, reason: "signature does not verify"},
		{name: "keys unavailable", sign: "key", keys: true, status: http.StatusUnauthorized, reason: "sender keys unavailable"},
		{name: "discovery fails", sign: "key", discovery: true, status: http.StatusUnauthorized, reason: "sender discovery failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			discoveryFails, keysFail = tc.discovery, tc.keys
			// Each row starts cold, as the sender's metadata and keys are reused otherwise.
			client, err := peer.New(true, 5*time.Second, map[string][]string{sender: {sender}})
			require.NoError(t, err)
			h := notifHandler{
				attester: attester, contactAttester: contactAttester,
				gatewayClient: func() (gateway.GatewayAPIClient, error) { return g, nil },
				signatures:    &inboundSignatures{endpoint: publicURL, client: client, strict: tc.strict},
			}
			data := body
			r := httptest.NewRequest(http.MethodPost, publicURL+"/ocm/notifications", strings.NewReader(data))
			r.Header.Set("Content-Type", "application/json")
			switch tc.sign {
			case "key", "tampered":
				require.NoError(t, key.Sign(r, []byte(data)))
			case "half":
				require.NoError(t, key.Sign(r, []byte(data)))
				r.Header.Del("Signature")
			case "other":
				require.NoError(t, other.Sign(r, []byte(data)))
			case "expired":
				signExpired(t, r, []byte(data), key, private)
			}
			if tc.sign == "tampered" {
				r.Body = io.NopCloser(strings.NewReader(strings.Replace(data, "remote-id", "other-id", 1)))
			}
			r.RequestURI = "/ocm/notifications"
			var logs bytes.Buffer
			logger := zerolog.New(&logs)
			w := httptest.NewRecorder()
			h.Notifications(w, r.WithContext(appctx.WithLogger(r.Context(), &logger)))
			require.Equal(t, tc.status, w.Code)
			require.NotContains(t, logs.String(), "redact-")
			if tc.reason == "" {
				require.NotContains(t, logs.String(), "OCM signature refused")
				return
			}
			requireRefusalLine(t, logs.String(), "notifications", tc.reason)
		})
	}
}
