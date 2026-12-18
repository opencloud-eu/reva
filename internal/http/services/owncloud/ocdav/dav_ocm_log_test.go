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

package ocdav

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/opencloud-eu/reva/v3/internal/http/services/owncloud/ocdav/net"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/opencloud-eu/reva/v3/tests/cs3mocks/mocks"
)

const ocmTestSecret = "ocm-test-secret-value"

// TestOCMRefusalLogsDoNotLeakCredentials sends refused OCM requests through the
// DAV handler with both credential styles and checks the HTTP status, that no
// credential reaches the log, and that the non-secret context stays.
func TestOCMRefusalLogsDoNotLeakCredentials(t *testing.T) {
	for _, mode := range []string{"bearer", "legacy"} {
		for name, tc := range map[string]struct {
			code rpc.Code
			err  error
			want int
		}{
			"permission denied": {code: rpc.Code_CODE_PERMISSION_DENIED, want: http.StatusUnauthorized},
			"unauthenticated":   {code: rpc.Code_CODE_UNAUTHENTICATED, want: http.StatusUnauthorized},
			"not found":         {code: rpc.Code_CODE_NOT_FOUND, want: http.StatusNotFound},
			"rpc failure":       {code: rpc.Code_CODE_INTERNAL, want: http.StatusInternalServerError},
			"transport error":   {err: errors.New("dial failed for " + ocmTestSecret), want: http.StatusInternalServerError},
		} {
			t.Run(mode+"/"+name, func(t *testing.T) {
				client := &mocks.GatewayAPIClient{}
				client.On("Authenticate", mock.Anything, mock.Anything).Return(
					func(context.Context, *gateway.AuthenticateRequest, ...grpc.CallOption) (*gateway.AuthenticateResponse, error) {
						if tc.err != nil {
							return nil, tc.err
						}
						return &gateway.AuthenticateResponse{Status: &rpc.Status{
							Code:    tc.code,
							Message: "refused " + ocmTestSecret,
							Trace:   "trace " + ocmTestSecret,
						}}, nil
					},
				)
				s := &svc{gatewaySelector: gatewayStub{client: client}}

				var logs bytes.Buffer
				logger := zerolog.New(&logs)
				ctx := context.WithValue(t.Context(), net.CtxKeyBaseURI, "/dav")
				ctx = appctx.WithLogger(ctx, &logger)
				r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/ocm/share-one/file", nil)
				if mode == "legacy" {
					r.SetBasicAuth(ocmTestSecret, "unused")
				} else {
					r.Header.Set("Authorization", "Bearer "+ocmTestSecret)
				}
				w := httptest.NewRecorder()

				new(DavHandler).Handler(s).ServeHTTP(w, r)

				require.Equal(t, tc.want, w.Code)
				line := logs.String()
				require.NotEmpty(t, line, "the refusal is logged")
				require.NotContains(t, line, ocmTestSecret)
				require.NotContains(t, line, "Authorization")
				if tc.err == nil {
					require.Contains(t, line, `"code":"`+tc.code.String()+`"`)
				}
				if mode == "bearer" {
					require.Contains(t, line, `"ocmshare":"share-one"`)
				}
				require.True(t, strings.Contains(line, `"mode":"`+mode+`"`), "mode is logged: %s", line)
			})
		}
	}
}
