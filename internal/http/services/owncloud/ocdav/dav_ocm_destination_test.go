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
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/opencloud-eu/reva/v3/internal/http/services/owncloud/ocdav/config"
	"github.com/opencloud-eu/reva/v3/internal/http/services/owncloud/ocdav/net"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/opencloud-eu/reva/v3/tests/cs3mocks/mocks"
)

const ocmShareID = "share-one"

// ocmDavLookups sends one request through the DAV handler and returns the
// status and the paths the handler asked the gateway to resolve, in order. The
// first lookup (the source) succeeds, every later one answers not found, so the
// request stops after both paths are known.
func ocmDavLookups(t *testing.T, method string, legacy bool, target, destination string) (int, []string) {
	t.Helper()
	return ocmDavLookupsWith(t, method, legacy, true, target, destination)
}

// ocmDavLookupsWith is ocmDavLookups with the choice of whether the first lookup finds a space.
func ocmDavLookupsWith(t *testing.T, method string, legacy, firstFound bool, target, destination string) (int, []string) {
	t.Helper()

	var mu sync.Mutex
	var lookups []string
	client := &mocks.GatewayAPIClient{}
	client.On("Authenticate", mock.Anything, mock.Anything).Return(&gateway.AuthenticateResponse{
		Status: &rpc.Status{Code: rpc.Code_CODE_OK},
		Token:  "token",
		User:   &userpb.User{Id: &userpb.UserId{OpaqueId: "ocm-user"}, Username: "ocm-user"},
	}, nil)
	client.On("ListStorageSpaces", mock.Anything, mock.Anything).Return(
		func(_ context.Context, req *provider.ListStorageSpacesRequest, _ ...grpc.CallOption) (*provider.ListStorageSpacesResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			lookups = append(lookups, string(req.GetOpaque().GetMap()["path"].GetValue()))
			if len(lookups) > 1 || !firstFound {
				return &provider.ListStorageSpacesResponse{Status: &rpc.Status{Code: rpc.Code_CODE_NOT_FOUND}}, nil
			}
			return &provider.ListStorageSpacesResponse{
				Status: &rpc.Status{Code: rpc.Code_CODE_OK},
				StorageSpaces: []*provider.StorageSpace{{
					Id:   &provider.StorageSpaceId{OpaqueId: "space"},
					Root: &provider.ResourceId{StorageId: "space", OpaqueId: "space"},
				}},
			}, nil
		})

	conf := &config.Config{OCMNamespace: "/ocm"}
	conf.Init()
	h := new(DavHandler)
	require.NoError(t, h.init(conf))
	s := &svc{c: conf, gatewaySelector: gatewayStub{client: client}, nameValidators: ValidatorsFromConfig(conf)}

	logger := zerolog.Nop()
	ctx := context.WithValue(t.Context(), net.CtxKeyBaseURI, "/dav")
	ctx = appctx.WithLogger(ctx, &logger)
	r := httptest.NewRequestWithContext(ctx, method, target, nil)
	r.Header.Set("Destination", destination)
	if legacy {
		r.SetBasicAuth(ocmShareID, "unused")
	} else {
		r.Header.Set("Authorization", "Bearer "+ocmShareID)
	}
	w := httptest.NewRecorder()

	h.Handler(s).ServeHTTP(w, r)

	mu.Lock()
	defer mu.Unlock()
	return w.Code, append([]string(nil), lookups...)
}

// A legacy client does not put the share id in the URL, the handler adds it to
// the source. The destination has to end up in the same share, resolved exactly
// as the one a bearer client names with the id in front.
func TestOCMLegacyDestinationIsRoutedIntoTheShare(t *testing.T) {
	for _, method := range []string{"MOVE", "COPY"} {
		for name, tc := range map[string]struct {
			bearerSrc, bearerDst string
			legacySrc, legacyDst string
		}{
			"rename": {
				bearerSrc: "/ocm/" + ocmShareID + "/a.txt", bearerDst: "https://host/dav/ocm/" + ocmShareID + "/b.txt",
				legacySrc: "/ocm/a.txt", legacyDst: "https://host/dav/ocm/b.txt",
			},
			"into a subfolder": {
				bearerSrc: "/ocm/" + ocmShareID + "/a.txt", bearerDst: "https://host/dav/ocm/" + ocmShareID + "/sub/a.txt",
				legacySrc: "/ocm/a.txt", legacyDst: "https://host/dav/ocm/sub/a.txt",
			},
			"path only destination": {
				bearerSrc: "/ocm/" + ocmShareID + "/a.txt", bearerDst: "/dav/ocm/" + ocmShareID + "/b.txt",
				legacySrc: "/ocm/a.txt", legacyDst: "/dav/ocm/b.txt",
			},
			"encoded name": {
				bearerSrc: "/ocm/" + ocmShareID + "/a.txt", bearerDst: "https://host/dav/ocm/" + ocmShareID + "/a%20b.txt",
				legacySrc: "/ocm/a.txt", legacyDst: "https://host/dav/ocm/a%20b.txt",
			},
		} {
			t.Run(method+"/"+name, func(t *testing.T) {
				_, want := ocmDavLookups(t, method, false, tc.bearerSrc, tc.bearerDst)
				require.Len(t, want, 2, "the bearer request resolves source and destination")
				require.Contains(t, want[1], "/"+ocmShareID+"/")

				code, got := ocmDavLookups(t, method, true, tc.legacySrc, tc.legacyDst)

				require.Equal(t, want, got, "legacy and bearer resolve the same paths")
				require.Equal(t, http.StatusNotFound, code, "the request got as far as the destination lookup")
			})
		}
	}
}

// A destination that climbs out of the share is refused, and so is one that
// names another share, before anything is looked up for it.
func TestOCMLegacyDestinationOutsideTheShareIsRefused(t *testing.T) {
	for _, method := range []string{"MOVE", "COPY"} {
		for name, destination := range map[string]string{
			"dot dot":          "https://host/dav/ocm/../outside.txt",
			"encoded dot dot":  "https://host/dav/ocm/%2e%2e/outside.txt",
			"nested dot dot":   "https://host/dav/ocm/sub/../../outside.txt",
			"another share id": "https://host/dav/ocm/../other-share/b.txt",
		} {
			t.Run(method+"/"+name, func(t *testing.T) {
				code, lookups := ocmDavLookups(t, method, true, "/ocm/a.txt", destination)

				require.Equal(t, http.StatusForbidden, code)
				require.LessOrEqual(t, len(lookups), 1, "nothing is resolved for the destination: %v", lookups)
			})
		}
	}
}

// Legacy requests whose destination is not below the OCM base keep the answer
// they had: the handler rejects the header.
func TestOCMLegacyDestinationOutsideTheBaseKeepsItsAnswer(t *testing.T) {
	for _, method := range []string{"MOVE", "COPY"} {
		t.Run(method, func(t *testing.T) {
			code, lookups := ocmDavLookups(t, method, true, "/ocm/a.txt", "https://host/dav/files/ocm-user/b.txt")

			require.Equal(t, http.StatusBadRequest, code)
			require.Empty(t, lookups)
		})
	}
}

// Only MOVE and COPY carry a destination the handler has to route. Another
// method with a Destination header is not looked at, the request goes on as
// it did.
func TestOCMLegacyDestinationHeaderIsOnlyReadForMoveAndCopy(t *testing.T) {
	code, lookups := ocmDavLookupsWith(t, "PROPFIND", true, false, "/ocm/a.txt", "https://host/dav/ocm/../outside.txt")

	require.NotEqual(t, http.StatusForbidden, code)
	require.Len(t, lookups, 1, "only the path of the request itself is looked up")
}
