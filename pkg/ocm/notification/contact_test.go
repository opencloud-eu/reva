// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package notification

import (
	"strings"
	"testing"
	"time"

	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	typespb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/golang-jwt/jwt/v5"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
)

func TestContactAttestationIsExclusive(t *testing.T) {
	attester, err := NewContactAttester("contact-attestation-test")
	require.NoError(t, err)
	claims := ContactClaims{
		SenderDomain: "peer.example", TargetDomain: "local.example",
		ActorID: "actor", TargetID: "target", BodyDigest: strings.Repeat("0", 64),
	}
	makeRequest := func(token string) *invitepb.DeleteAcceptedUserRequest {
		return &invitepb.DeleteAcceptedUserRequest{
			RemoteUserId: claims.Actor(),
			Opaque:       utils.AppendPlainToOpaque(&typespb.Opaque{}, ContactAttestationKey, token),
		}
	}
	token, err := attester.Sign(claims)
	require.NoError(t, err)
	verified, err := attester.AuthorizeDelete(t.Context(), makeRequest(token))
	require.NoError(t, err)
	require.Equal(t, claims.TargetID, verified.TargetID)
	require.Equal(t, claims.BodyDigest, verified.BodyDigest)

	mixed := makeRequest(token)
	utils.AppendPlainToOpaque(mixed.Opaque, AttestationKey, "grant")
	_, err = attester.AuthorizeDelete(t.Context(), mixed)
	require.Error(t, err)
	changed := makeRequest(token)
	changed.RemoteUserId.Idp = "different.example"
	_, err = attester.AuthorizeDelete(t.Context(), changed)
	require.Error(t, err)
	_, err = attester.AuthorizeDelete(metadata.AppendToOutgoingContext(t.Context(), "x-access-token", ""), makeRequest(token))
	require.Error(t, err)
	_, err = attester.AuthorizeDelete(t.Context(), makeRequest("invalid"))
	require.Error(t, err)

	purposes := map[string]func(*ContactClaims){
		"expired": func(c *ContactClaims) {
			c.IssuedAt = jwt.NewNumericDate(time.Now().Add(-2 * lifetime))
			c.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-lifetime))
		},
		"oversized lifetime": func(c *ContactClaims) { c.ExpiresAt = jwt.NewNumericDate(time.Now().Add(2 * lifetime)) },
		"wrong audience":     func(c *ContactClaims) { c.Audience = jwt.ClaimStrings{"another-service"} },
		"mixed audience":     func(c *ContactClaims) { c.Audience = jwt.ClaimStrings{contactAudience, "another-service"} },
		"wrong purpose":      func(c *ContactClaims) { c.Type = Unshare },
	}
	for name, modify := range purposes {
		t.Run(name, func(t *testing.T) {
			copy := *verified
			modify(&copy)
			token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, copy).SignedString(attester.key)
			require.NoError(t, err)
			_, err = attester.AuthorizeDelete(t.Context(), makeRequest(token))
			require.Error(t, err)
		})
	}
}
