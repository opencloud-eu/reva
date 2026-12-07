// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package notification

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

func TestAttestationConstraints(t *testing.T) {
	attester, err := NewAttester("test-only-key")
	require.NoError(t, err)
	_, err = NewAttester("changemeplease")
	require.Error(t, err)

	now := time.Now()
	claims := Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Audience:  jwt.ClaimStrings{audience},
			ID:        "test-id",
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Minute)),
		},
		Type: Unshare, SenderDomain: "peer.example", ProviderID: "remote-id", ResourceType: "file", BodyDigest: "digest",
	}
	signed := func(c Claims, algorithm jwt.SigningMethod, key []byte) string {
		t.Helper()
		token, err := jwt.NewWithClaims(algorithm, c).SignedString(key)
		require.NoError(t, err)
		return token
	}
	_, err = attester.Verify(signed(claims, jwt.SigningMethodHS256, attester.key), Unshare)
	require.NoError(t, err)
	_, err = attester.Verify(signed(claims, jwt.SigningMethodHS384, attester.key), Unshare)
	require.Error(t, err)
	_, err = attester.Verify(signed(claims, jwt.SigningMethodHS256, []byte("wrong-key")), Unshare)
	require.Error(t, err)

	expired := claims
	expired.IssuedAt = jwt.NewNumericDate(now.Add(-2 * time.Minute))
	expired.ExpiresAt = jwt.NewNumericDate(now.Add(-time.Minute))
	_, err = attester.Verify(signed(expired, jwt.SigningMethodHS256, attester.key), Unshare)
	require.Error(t, err)
	wrongAudience := claims
	wrongAudience.Audience = jwt.ClaimStrings{"other"}
	_, err = attester.Verify(signed(wrongAudience, jwt.SigningMethodHS256, attester.key), Unshare)
	require.Error(t, err)
	tooLong := claims
	tooLong.ExpiresAt = jwt.NewNumericDate(now.Add(2 * time.Minute))
	_, err = attester.Verify(signed(tooLong, jwt.SigningMethodHS256, attester.key), Unshare)
	require.Error(t, err)
}
