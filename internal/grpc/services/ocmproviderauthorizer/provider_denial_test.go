// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmproviderauthorizer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/opencloud-eu/reva/v3/pkg/errtypes"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/provider"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

type failingAuthorizer struct {
	provider.Authorizer
	err error
}

func (a failingAuthorizer) IsProviderAllowed(context.Context, *ocmprovider.ProviderInfo) error {
	return a.err
}

// The caller must be able to tell a provider that policy refuses from a check
// that failed, and the status text must not carry the backend's error.
func TestIsProviderAllowedKeepsDenial(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		want  rpc.Code
		level string // level of the log line that keeps the cause for the operator
	}{
		{"allowed", nil, rpc.Code_CODE_OK, ""},
		{"unlisted provider", errtypes.NotFound("redact-domain"), rpc.Code_CODE_NOT_FOUND, "debug"},
		{"wrapped denial", fmt.Errorf("redact-context: %w", errtypes.NotFound("redact-domain")), rpc.Code_CODE_NOT_FOUND, "debug"},
		{"forbidden provider", errtypes.PermissionDenied("redact-domain"), rpc.Code_CODE_PERMISSION_DENIED, "debug"},
		{"lookup failure", errors.New("redact-lookup failed"), rpc.Code_CODE_INTERNAL, "error"},
		{"misconfiguration", errtypes.InternalError("redact-config"), rpc.Code_CODE_INTERNAL, "error"},
		{"unavailable backend", errtypes.Unavailable("redact-backend"), rpc.Code_CODE_INTERNAL, "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &service{pa: failingAuthorizer{err: tc.err}}
			var logs bytes.Buffer
			logger := zerolog.New(&logs)
			ctx := appctx.WithLogger(t.Context(), &logger)
			res, err := s.IsProviderAllowed(ctx, &ocmprovider.IsProviderAllowedRequest{Provider: &ocmprovider.ProviderInfo{Domain: "peer.example"}})
			require.NoError(t, err)
			require.Equal(t, tc.want, res.GetStatus().GetCode())
			require.NotContains(t, res.GetStatus().GetMessage(), "redact-")
			// The caller gets fixed text, the operator gets the cause.
			if tc.level == "" {
				require.Empty(t, logs.String())
				return
			}
			require.Equal(t, 1, strings.Count(logs.String(), "\n"), logs.String())
			require.Contains(t, logs.String(), `"level":"`+tc.level+`"`)
			require.Contains(t, logs.String(), `"domain":"peer.example"`)
			require.Contains(t, logs.String(), "redact-")
		})
	}
}
