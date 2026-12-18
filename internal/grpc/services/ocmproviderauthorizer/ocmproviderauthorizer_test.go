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

package ocmproviderauthorizer

import (
	"bytes"
	"context"
	"errors"
	"testing"

	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/opencloud-eu/reva/v3/pkg/errtypes"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/provider"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

type fakeAuthorizer struct {
	provider.Authorizer
	info *ocmprovider.ProviderInfo
	err  error
}

func (a fakeAuthorizer) GetInfoByDomain(context.Context, string) (*ocmprovider.ProviderInfo, error) {
	return a.info, a.err
}

func newCtx(t *testing.T) (context.Context, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	logger := zerolog.New(&logs)
	return appctx.WithLogger(t.Context(), &logger), &logs
}

func TestGetInfoByDomainSuccess(t *testing.T) {
	ctx, _ := newCtx(t)
	info := &ocmprovider.ProviderInfo{Domain: "peer.example"}
	s := service{pa: fakeAuthorizer{info: info}}

	res, err := s.GetInfoByDomain(ctx, &ocmprovider.GetInfoByDomainRequest{Domain: "peer.example"})
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode())
	require.Equal(t, info, res.GetProviderInfo())
}

func TestGetInfoByDomainFixedErrorMessage(t *testing.T) {
	tests := map[string]error{
		"missing domain":  errtypes.NotFound("backend detail: unknown.example"),
		"backend failure": errors.New("backend detail: dial tcp 10.0.0.1:443: refused"),
	}
	for name, cause := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, logs := newCtx(t)
			s := service{pa: fakeAuthorizer{err: cause}}

			res, err := s.GetInfoByDomain(ctx, &ocmprovider.GetInfoByDomainRequest{Domain: "peer.example"})
			require.NoError(t, err)
			require.Equal(t, rpc.Code_CODE_INTERNAL, res.GetStatus().GetCode())
			require.Equal(t, "error getting provider info", res.GetStatus().GetMessage())
			require.Nil(t, res.GetProviderInfo())
			// the cause stays available to operators
			require.Contains(t, logs.String(), cause.Error())
		})
	}
}
