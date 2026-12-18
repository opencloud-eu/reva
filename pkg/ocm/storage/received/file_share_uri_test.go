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

package ocm

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocmpb "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/status"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/opencloud-eu/reva/v3/pkg/storage"
	cs3mocks "github.com/opencloud-eu/reva/v3/tests/cs3mocks/mocks"
)

const (
	sharedFileName = "report.txt"
	fileShareBody  = "hello"
	shareDavPath   = "/dav/ocm/share-1"
)

// peerFile is an owner that serves what the OCM draft describes: for a file
// share the WebDAV uri is the file. It answers at the uri and nowhere else,
// what a client asks below it is a 404.
type peerFile struct {
	mu       sync.Mutex
	requests []string
	body     string
	alsoName bool // also serve the file at <uri>/<name>, like OpenCloud and CERNBox do
}

func (p *peerFile) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, r.Method+" "+r.URL.Path)
	if r.Header.Get("Authorization") != "Bearer owner-secret" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	at := strings.TrimSuffix(r.URL.Path, "/") == shareDavPath ||
		(p.alsoName && r.URL.Path == shareDavPath+"/"+sharedFileName)
	if !at {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	switch r.Method {
	case "PROPFIND":
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"><d:response><d:href>`+r.URL.Path+`</d:href><d:propstat><d:prop>`+
			`<d:getcontentlength>5</d:getcontentlength><d:getlastmodified>Mon, 02 Jan 2006 15:04:05 GMT</d:getlastmodified>`+
			`<d:getetag>"etag-1"</d:getetag><d:resourcetype/></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`)
	case http.MethodGet:
		_, _ = io.WriteString(w, p.body)
	case http.MethodPut:
		b, _ := io.ReadAll(r.Body)
		p.body = string(b)
		w.WriteHeader(http.StatusNoContent)
	case http.MethodDelete:
		p.body = ""
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (p *peerFile) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.requests...)
}

// receivedFileShare returns a driver whose only share is a received share of the
// given type, with the peer's uri as its WebDAV endpoint.
func receivedFileShare(t *testing.T, peer *httptest.Server, kind provider.ResourceType) (*driver, context.Context) {
	t.Helper()
	const gatewaySVC = "dns:///ocm-received-file-share-test"
	gw := &cs3mocks.GatewayAPIClient{}
	gw.On("Authenticate", mock.Anything, mock.Anything).
		Return(&gateway.AuthenticateResponse{Status: status.NewOK(t.Context()), Token: "service-token"}, nil)
	gw.On("GetReceivedOCMShare", mock.Anything, mock.Anything).
		Return(&ocmpb.GetReceivedOCMShareResponse{
			Status: status.NewOK(t.Context()),
			Share: &ocmpb.ReceivedShare{
				Id:           &ocmpb.ShareId{OpaqueId: "share-1"},
				Name:         sharedFileName,
				ResourceType: kind, //nolint:staticcheck // the driver reads this field, see convertStatToResourceInfo
				Protocols: []*ocmpb.Protocol{{Term: &ocmpb.Protocol_WebdavOptions{
					WebdavOptions: &ocmpb.WebDAVProtocol{
						Uri: peer.URL + shareDavPath, SharedSecret: "owner-secret",
						Permissions: &ocmpb.SharePermissions{Permissions: &provider.ResourcePermissions{Stat: true, InitiateFileDownload: true}},
					},
				}}},
			},
		}, nil)

	pool.RemoveSelector("GatewaySelector" + gatewaySVC)
	t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + gatewaySVC) })
	sel := pool.GetSelector("GatewaySelector", gatewaySVC, func(grpc.ClientConnInterface) gateway.GatewayAPIClient { return gw })

	ctx := ctxpkg.ContextSetToken(ctxpkg.ContextSetUser(t.Context(), &userpb.User{Id: &userpb.UserId{OpaqueId: "recipient"}}), "user-token")
	return &driver{c: &config{}, gateway: sel}, ctx
}

// The two forms of reference Graph and the gateway use for the root of a
// received file share: the share id and the path below it, or the resource id
// whose opaque id carries the path.
func fileShareRefs() map[string]*provider.Reference {
	return map[string]*provider.Reference{
		"by path": {Path: "/share-1/" + sharedFileName},
		"by id": {ResourceId: &provider.ResourceId{
			StorageId: "ocm", SpaceId: "share-1",
			OpaqueId: base64.StdEncoding.EncodeToString([]byte("/" + sharedFileName)),
		}},
	}
}

// A file share's uri is the file. Asking the peer for <uri>/<name> finds
// nothing on a peer that follows the draft, so every operation on the file has
// to go to the uri itself, and the file must still carry its name and id.
func TestFileShareIsAccessedAtItsUri(t *testing.T) {
	for refName, ref := range fileShareRefs() {
		for _, alsoName := range []bool{false, true} {
			name := refName
			if alsoName {
				name += ", peer also serves the name"
			}
			t.Run(name, func(t *testing.T) {
				peer := &peerFile{body: fileShareBody, alsoName: alsoName}
				srv := httptest.NewServer(peer)
				defer srv.Close()
				d, ctx := receivedFileShare(t, srv, provider.ResourceType_RESOURCE_TYPE_FILE)

				info, err := d.GetMD(ctx, ref, nil, nil)
				require.NoError(t, err)
				require.Equal(t, provider.ResourceType_RESOURCE_TYPE_FILE, info.GetType())
				require.Equal(t, sharedFileName, info.GetName())
				require.EqualValues(t, 5, info.GetSize())
				require.Equal(t, "text/plain", info.GetMimeType(), "the type comes from the name of the file, not from the uri it was requested at")
				require.Equal(t, "share-1", info.GetId().GetSpaceId())
				require.Equal(t, base64.StdEncoding.EncodeToString([]byte("/"+sharedFileName)), info.GetId().GetOpaqueId(), "the id of the root stays what Graph builds")

				_, body, err := d.Download(ctx, ref, func(*provider.ResourceInfo) bool { return true })
				require.NoError(t, err)
				got, err := io.ReadAll(body)
				require.NoError(t, err)
				require.NoError(t, body.Close())
				require.Equal(t, fileShareBody, string(got))

				const replacement = "replacement"
				require.NoError(t, d.CommitUpload(ctx, ref, "session-1", storage.UploadSource{
					Body: io.NopCloser(strings.NewReader(replacement)), Length: int64(len(replacement)),
				}))
				require.Equal(t, replacement, peer.body)

				_, err = d.Delete(ctx, ref)
				require.NoError(t, err)
				require.Empty(t, peer.body)

				for _, rq := range peer.seen() {
					path := strings.Fields(rq)[1]
					require.Equal(t, shareDavPath, strings.TrimSuffix(path, "/"), "no request below the uri: %s", rq)
				}
			})
		}
	}
}

// A folder share keeps its meaning: what is below the root is appended to the uri.
func TestFolderShareKeepsItsPaths(t *testing.T) {
	peer := &peerFile{body: fileShareBody}
	srv := httptest.NewServer(peer)
	defer srv.Close()
	d, ctx := receivedFileShare(t, srv, provider.ResourceType_RESOURCE_TYPE_CONTAINER)

	// the name of a file in the folder is the share's name here, so the path of
	// the root of a file share must not be mistaken for it
	_, err := d.GetMD(ctx, &provider.Reference{Path: "/share-1/" + sharedFileName}, nil, nil)
	require.Error(t, err, "the peer has no such file below the uri")
	_, err = d.GetMD(ctx, &provider.Reference{Path: "/share-1"}, nil, nil)
	require.NoError(t, err)

	require.Equal(t, []string{"PROPFIND " + shareDavPath + "/" + sharedFileName, "PROPFIND " + shareDavPath + "/"}, peer.seen())
}

// A file share has nothing below it: any other path is refused without asking the peer.
func TestFileShareHasNothingBelowIt(t *testing.T) {
	peer := &peerFile{body: fileShareBody, alsoName: true}
	srv := httptest.NewServer(peer)
	defer srv.Close()
	d, ctx := receivedFileShare(t, srv, provider.ResourceType_RESOURCE_TYPE_FILE)

	_, err := d.GetMD(ctx, &provider.Reference{Path: "/share-1/other.txt"}, nil, nil)
	require.Error(t, err)
	_, err = d.GetMD(ctx, &provider.Reference{Path: "/share-1/" + sharedFileName + "/more"}, nil, nil)
	require.Error(t, err)
	require.Empty(t, peer.seen())
}
