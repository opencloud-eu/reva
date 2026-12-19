// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// Keys that were fetched moments ago are not fetched again for a signature that
// names a key they lack: a peer cannot make us call it once per request. The
// refusal keeps its reason. Picking up a rotated key after the cooldown is
// covered where the clock can be moved, in the peer package.
func TestUnknownSenderKeyDoesNotRefetchPerRequest(t *testing.T) {
	signer, unknown := testNotificationKey(t), testNotificationKey(t)
	keys, err := signer.JWKS()
	require.NoError(t, err)
	var keyFetches atomic.Int32
	mux := http.NewServeMux()
	sender := httptest.NewTLSServer(mux)
	defer sender.Close()
	authority := "localhost:" + sender.URL[strings.LastIndexByte(sender.URL, ':')+1:]
	mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"enabled": true, "endPoint": "https://" + authority + "/ocm",
			"jwksUri": "https://" + authority + "/keys", "capabilities": []string{"http-sig"},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		keyFetches.Add(1)
		_, _ = w.Write(keys)
	})
	handler := inboundHandler(t, "shares", &inboundGateway{}, false, "", map[string][]string{authority: {sender.Listener.Addr().String()}})
	send := func(key interface {
		Sign(*http.Request, []byte) error
	},
	) (int, string) {
		data := ingressJSON("shares", strings.ToUpper(authority))
		r := httptest.NewRequest(http.MethodPost, ingressOrigin+"/public%20prefix/ocm/shares?"+ingressQuery, strings.NewReader(data))
		r.Header.Set("Content-Type", "application/json; charset=utf-8")
		require.NoError(t, key.Sign(r, []byte(data)))
		receiveBehindProxy(r, "shares")
		var logs strings.Builder
		logger := zerolog.New(&logs)
		w := httptest.NewRecorder()
		handler(w, r.WithContext(appctx.WithLogger(r.Context(), &logger)))
		return w.Code, logs.String()
	}

	code, _ := send(signer)
	require.Equal(t, http.StatusOK, code)
	require.EqualValues(t, 1, keyFetches.Load())
	for range 4 {
		code, logs := send(unknown)
		require.Equal(t, http.StatusUnauthorized, code)
		requireRefusalLine(t, logs, "shares", "signature does not verify")
	}
	require.EqualValues(t, 1, keyFetches.Load())
	code, _ = send(signer)
	require.Equal(t, http.StatusOK, code)
	require.EqualValues(t, 1, keyFetches.Load())
}
