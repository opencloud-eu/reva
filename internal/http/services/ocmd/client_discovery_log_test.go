// Copyright 2018-2026 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// In applying this license, CERN does not waive the privileges and immunities
// granted to it by virtue of its status as an Intergovernmental Organization
// or submit itself to any jurisdiction.

package ocmd

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

const peerBodyMarker = "peer-body-marker-7f3a"

// discoveryLogCtx returns a context whose logger records every level.
func discoveryLogCtx(t *testing.T) (context.Context, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	logger := zerolog.New(&logs).Level(zerolog.TraceLevel)
	return appctx.WithLogger(t.Context(), &logger), &logs
}

func newPeer(t *testing.T, routes map[string]func(http.ResponseWriter)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h, ok := routes[r.URL.Path]; ok {
			h(w)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func body(s string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { _, _ = w.Write([]byte(s)) }
}

// A peer's discovery and directory bodies are untrusted input: they must not
// be copied into the log, whether they parse or not.
func TestDiscoveryDoesNotLogPeerBodies(t *testing.T) {
	validDisco := `{"enabled":true,"apiVersion":"1.2.0","endPoint":"https://peer.example/ocm","provider":"` + peerBodyMarker + `-provider","resourceTypes":[]}`

	tests := map[string]struct {
		routes  map[string]func(http.ResponseWriter)
		wantErr bool
	}{
		"empty at both endpoints": {
			routes: map[string]func(http.ResponseWriter){
				"/.well-known/ocm": body(""),
				"/ocm-provider":    body(""),
			},
			wantErr: true,
		},
		"malformed": {
			routes: map[string]func(http.ResponseWriter){
				"/.well-known/ocm": body("{" + peerBodyMarker),
			},
			wantErr: true,
		},
		"error response": {
			routes: map[string]func(http.ResponseWriter){
				"/.well-known/ocm": func(w http.ResponseWriter) {
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(peerBodyMarker))
				},
				"/ocm-provider": func(w http.ResponseWriter) {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = w.Write([]byte(peerBodyMarker))
				},
			},
			wantErr: true,
		},
		"legacy fallback succeeds": {
			routes: map[string]func(http.ResponseWriter){
				"/.well-known/ocm": func(w http.ResponseWriter) {
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(peerBodyMarker))
				},
				"/ocm-provider": body(validDisco),
			},
		},
		"success": {
			routes: map[string]func(http.ResponseWriter){
				"/.well-known/ocm": body(validDisco),
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, logs := discoveryLogCtx(t)
			srv := newPeer(t, tc.routes)

			disco, err := NewClient(5*time.Second, false).Discover(ctx, srv.URL)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, "1.2.0", disco.APIVersion)
			}
			require.NotEmpty(t, logs.String(), "the outcome is logged")
			require.NotContains(t, logs.String(), peerBodyMarker)
		})
	}
}

func TestDirectoryServiceDoesNotLogPeerBody(t *testing.T) {
	ctx, logs := discoveryLogCtx(t)
	srv := newPeer(t, map[string]func(http.ResponseWriter){
		"/directory": body(`{"federation":` + peerBodyMarker),
	})

	_, err := NewClient(5*time.Second, false).GetDirectoryService(ctx, srv.URL+"/directory")
	require.Error(t, err)
	require.NotEmpty(t, logs.String(), "the failure is logged")
	require.NotContains(t, logs.String(), peerBodyMarker)
}

// Successful lookups keep the non-secret outcome in the debug log.
func TestDiscoveryKeepsOutcomeFields(t *testing.T) {
	ctx, logs := discoveryLogCtx(t)
	srv := newPeer(t, map[string]func(http.ResponseWriter){
		"/.well-known/ocm": body(`{"enabled":true,"apiVersion":"1.2.0","endPoint":"https://peer.example/ocm","provider":"peer"}`),
	})

	_, err := NewClient(5*time.Second, false).Discover(ctx, srv.URL)
	require.NoError(t, err)
	require.Contains(t, logs.String(), `"sender":"`+srv.URL+`/.well-known/ocm"`)
	require.Contains(t, logs.String(), `"apiVersion":"1.2.0"`)
}
