// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocminvitemanager

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/opencloud-eu/reva/v3/pkg/ocm/invite/repository/memory"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestOCMInviteManagerSigningStartup(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	dir := t.TempDir()
	validKey := filepath.Join(dir, "valid.pem")
	require.NoError(t, os.WriteFile(validKey, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600))
	malformedKey := filepath.Join(dir, "malformed.pem")
	require.NoError(t, os.WriteFile(malformedKey, []byte("invalid key"), 0600))

	log := zerolog.Nop()
	for _, tc := range []struct {
		name  string
		key   string
		valid bool
	}{
		{name: "disabled", valid: true},
		{name: "enabled with key", key: validKey, valid: true},
		{name: "missing file", key: filepath.Join(dir, "missing.pem")},
		{name: "malformed file", key: malformedKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, err := New(map[string]any{
				"driver": "memory", "gatewaysvc": "127.0.0.1:19000",
				"provider_domain": "local.example", "signing_key": tc.key,
			}, nil, &log)
			if tc.valid {
				require.NoError(t, err)
				require.NotNil(t, svc)
				signer := svc.(*service).signingKey
				if tc.key == "" {
					require.Nil(t, signer)
				} else {
					require.NotNil(t, signer)
					require.NotEmpty(t, signer.ID)
				}
				return
			}
			require.Nil(t, svc)
			require.ErrorContains(t, err, "signing_key")
		})
	}
}
