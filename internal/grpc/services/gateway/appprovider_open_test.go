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

package gateway

import (
	"context"
	"testing"

	appprovider "github.com/cs3org/go-cs3apis/cs3/app/provider/v1beta1"
	appregistry "github.com/cs3org/go-cs3apis/cs3/app/registry/v1beta1"
	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	storageregistry "github.com/cs3org/go-cs3apis/cs3/storage/registry/v1beta1"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/status"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/opencloud-eu/reva/v3/pkg/storage/cache"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

const openTestAddr = "open-in-app-test:9999"

// openPeers records every call OpenInApp makes beyond the gateway itself.
type openPeers struct {
	statResults []*provider.ResourceInfo // answers to successive Stat calls, the last one repeats
	stats       int
	peerLookups int // GetInfoByDomain calls: the gateway looking for a peer to forward to
	opened      []*provider.ResourceInfo
}

type fakeStorageRegistry struct {
	storageregistry.RegistryAPIClient
}

func (fakeStorageRegistry) ListStorageProviders(context.Context, *storageregistry.ListStorageProvidersRequest, ...grpc.CallOption) (*storageregistry.ListStorageProvidersResponse, error) {
	return &storageregistry.ListStorageProvidersResponse{
		Status:    status.NewOK(context.Background()),
		Providers: []*storageregistry.ProviderInfo{{Address: openTestAddr, ProviderPath: "/"}},
	}, nil
}

type fakeStorageProvider struct {
	provider.ProviderAPIClient
	peers *openPeers
}

func (p fakeStorageProvider) Stat(context.Context, *provider.StatRequest, ...grpc.CallOption) (*provider.StatResponse, error) {
	i := min(p.peers.stats, len(p.peers.statResults)-1)
	p.peers.stats++
	return &provider.StatResponse{Status: status.NewOK(context.Background()), Info: p.peers.statResults[i]}, nil
}

type fakeAppRegistry struct {
	appregistry.RegistryAPIClient
}

func (fakeAppRegistry) GetDefaultAppProviderForMimeType(context.Context, *appregistry.GetDefaultAppProviderForMimeTypeRequest, ...grpc.CallOption) (*appregistry.GetDefaultAppProviderForMimeTypeResponse, error) {
	return &appregistry.GetDefaultAppProviderForMimeTypeResponse{
		Status:   status.NewOK(context.Background()),
		Provider: &appregistry.ProviderInfo{Address: openTestAddr},
	}, nil
}

type fakeAppProvider struct {
	appprovider.ProviderAPIClient
	peers *openPeers
}

func (a fakeAppProvider) OpenInApp(_ context.Context, req *appprovider.OpenInAppRequest, _ ...grpc.CallOption) (*appprovider.OpenInAppResponse, error) {
	a.peers.opened = append(a.peers.opened, req.GetResourceInfo())
	return &appprovider.OpenInAppResponse{Status: status.NewOK(context.Background())}, nil
}

type fakeOCMAuthorizer struct {
	ocmprovider.ProviderAPIClient
	peers *openPeers
}

func (a fakeOCMAuthorizer) GetInfoByDomain(context.Context, *ocmprovider.GetInfoByDomainRequest, ...grpc.CallOption) (*ocmprovider.GetInfoByDomainResponse, error) {
	a.peers.peerLookups++
	return &ocmprovider.GetInfoByDomainResponse{
		Status:       status.NewOK(context.Background()),
		ProviderInfo: &ocmprovider.ProviderInfo{},
	}, nil
}

func newOpenInAppSvc(t *testing.T, peers *openPeers) *svc {
	t.Helper()
	use := func(name string, c any) {
		pool.RemoveSelector(name + openTestAddr)
		t.Cleanup(func() { pool.RemoveSelector(name + openTestAddr) })
		switch c := c.(type) {
		case storageregistry.RegistryAPIClient:
			pool.GetSelector(name, openTestAddr, func(grpc.ClientConnInterface) storageregistry.RegistryAPIClient { return c })
		case provider.ProviderAPIClient:
			pool.GetSelector(name, openTestAddr, func(grpc.ClientConnInterface) provider.ProviderAPIClient { return c })
		case appregistry.RegistryAPIClient:
			pool.GetSelector(name, openTestAddr, func(grpc.ClientConnInterface) appregistry.RegistryAPIClient { return c })
		case appprovider.ProviderAPIClient:
			pool.GetSelector(name, openTestAddr, func(grpc.ClientConnInterface) appprovider.ProviderAPIClient { return c })
		case ocmprovider.ProviderAPIClient:
			pool.GetSelector(name, openTestAddr, func(grpc.ClientConnInterface) ocmprovider.ProviderAPIClient { return c })
		}
	}
	use("StorageRegistrySelector", fakeStorageRegistry{})
	use("StorageProviderSelector", fakeStorageProvider{peers: peers})
	use("AppRegistrySelector", fakeAppRegistry{})
	use("AppProviderSelector", fakeAppProvider{peers: peers})
	use("OCMProviderSelector", fakeOCMAuthorizer{peers: peers})

	return &svc{
		c: &config{
			StorageRegistryEndpoint:       openTestAddr,
			AppRegistryEndpoint:           openTestAddr,
			OCMProviderAuthorizerEndpoint: openTestAddr,
		},
		providerCache: cache.GetProviderCache(cache.Config{Store: "noop"}),
	}
}

func TestOpenInApp(t *testing.T) {
	file := &provider.ResourceInfo{
		Id:       &provider.ResourceId{StorageId: "s", SpaceId: "sp", OpaqueId: "file"},
		Path:     "/home/a.txt",
		Type:     provider.ResourceType_RESOURCE_TYPE_FILE,
		MimeType: "text/plain",
	}
	reference := func(target string) *provider.ResourceInfo {
		return &provider.ResourceInfo{Path: "/home/MyShares/a.txt", Type: provider.ResourceType_RESOURCE_TYPE_REFERENCE, Target: target}
	}

	tests := map[string]struct {
		stats      []*provider.ResourceInfo
		wantCode   rpc.Code
		wantOpened *provider.ResourceInfo
	}{
		"local file": {
			stats:      []*provider.ResourceInfo{file},
			wantCode:   rpc.Code_CODE_OK,
			wantOpened: file,
		},
		"reference resolved by the second stat": {
			stats:      []*provider.ResourceInfo{reference("cs3:s/sp/file"), file},
			wantCode:   rpc.Code_CODE_OK,
			wantOpened: file,
		},
		"unresolved webdav target": {
			stats:    []*provider.ResourceInfo{reference("webdav://token@peer.example/?name=a.txt")},
			wantCode: rpc.Code_CODE_INVALID_ARGUMENT,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			peers := &openPeers{statResults: tc.stats}
			s := newOpenInAppSvc(t, peers)
			ctx := ctxpkg.ContextSetToken(t.Context(), "test-token")

			res, err := s.OpenInApp(ctx, &gateway.OpenInAppRequest{Ref: &provider.Reference{Path: "/home/MyShares/a.txt"}})

			require.NoError(t, err)
			require.Equal(t, tc.wantCode, res.GetStatus().GetCode())
			require.Zero(t, peers.peerLookups, "no peer is looked up for forwarding")
			if tc.wantOpened != nil {
				require.Len(t, peers.opened, 1)
				require.Equal(t, tc.wantOpened.GetPath(), peers.opened[0].GetPath())
			} else {
				require.Empty(t, peers.opened)
			}
		})
	}
}
