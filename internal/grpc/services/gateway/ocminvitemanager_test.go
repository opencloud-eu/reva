// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"strings"
	"testing"

	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	typespb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/notification"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type contactInviteClient struct {
	invitepb.InviteAPIClient
	forwarded *invitepb.DeleteAcceptedUserRequest
}

func (c *contactInviteClient) DeleteAcceptedUser(_ context.Context, req *invitepb.DeleteAcceptedUserRequest, _ ...grpc.CallOption) (*invitepb.DeleteAcceptedUserResponse, error) {
	c.forwarded = req
	return &invitepb.DeleteAcceptedUserResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}}, nil
}

func TestDeleteAcceptedUserGatewayRequiresExclusiveCredential(t *testing.T) {
	attester, err := notification.NewContactAttester("gateway-contact-test-secret")
	require.NoError(t, err)
	client := &contactInviteClient{}
	endpoint := "passthrough:///gateway-contact-invite"
	pool.GetSelector("OCMInviteSelector", endpoint, func(grpc.ClientConnInterface) invitepb.InviteAPIClient { return client })
	t.Cleanup(func() { pool.RemoveSelector("OCMInviteSelector" + endpoint) })
	s := &svc{c: &config{OCMInviteManagerEndpoint: endpoint}, contactAttester: attester}

	claims := notification.ContactClaims{
		SenderDomain: "peer.example", TargetDomain: "local.example",
		ActorID: "actor", TargetID: "target", BodyDigest: strings.Repeat("0", 64),
	}
	credential, err := attester.Sign(claims)
	require.NoError(t, err)
	makeRequest := func(value string) *invitepb.DeleteAcceptedUserRequest {
		return &invitepb.DeleteAcceptedUserRequest{
			RemoteUserId: claims.Actor(),
			Opaque:       utils.AppendPlainToOpaque(&typespb.Opaque{}, notification.ContactAttestationKey, value),
		}
	}
	ctx := t.Context()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		req  *invitepb.DeleteAcceptedUserRequest
	}{
		{"missing", ctx, &invitepb.DeleteAcceptedUserRequest{RemoteUserId: claims.Actor()}},
		{"invalid", ctx, makeRequest("invalid")},
		{"mixed", metadata.NewIncomingContext(ctx, metadata.Pairs(ctxpkg.TokenHeader, "user-token")), makeRequest(credential)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := s.DeleteAcceptedUser(tc.ctx, tc.req)
			require.NoError(t, err)
			require.Equal(t, rpc.Code_CODE_PERMISSION_DENIED, res.GetStatus().GetCode())
			require.Nil(t, client.forwarded)
		})
	}
	req := makeRequest(credential)
	res, err := s.DeleteAcceptedUser(ctx, req)
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode())
	require.Same(t, req, client.forwarded)
}
