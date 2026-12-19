// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmshareprovider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typespb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/httpsig"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/share"
	sharejson "github.com/opencloud-eu/reva/v3/pkg/ocm/share/repository/json"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

func TestReceivedStateNotificationsFollowCommittedRecipientTransition(t *testing.T) {
	const remoteID = "creator grant bytes@issuer %2F"
	const local = "recipient.example:8443"
	repo, err := sharejson.New(map[string]any{"file": filepath.Join(t.TempDir(), "shares.json")})
	require.NoError(t, err)
	user := &userpb.User{Id: &userpb.UserId{Idp: "local-directory", OpaqueId: "recipient", TenantId: "tenant", Type: userpb.UserType_USER_TYPE_PRIMARY}}
	ctx := ctxpkg.ContextSetUser(t.Context(), user)
	mask := &fieldmaskpb.FieldMask{Paths: []string{"state"}}

	type delivery struct {
		req       *http.Request
		body      []byte
		committed ocm.ShareState
		err       error
	}
	deliveries := make(chan delivery, 12)
	discoveryUpdates := make(chan error, 1)
	var supersede, discoveryFails atomic.Bool
	var ref *ocm.ShareReference
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/ocm":
			if discoveryFails.Load() {
				http.Error(w, "redact-discovery-body", http.StatusServiceUnavailable)
				return
			}
			if supersede.Swap(false) {
				// Replace the receipt with a newer version of the same state.
				_, err := repo.UpdateReceivedShare(r.Context(), user, &ocm.ReceivedShare{Id: ref.GetId(), State: ocm.ShareState_SHARE_STATE_PENDING}, mask)
				if err == nil {
					_, err = repo.UpdateReceivedShare(r.Context(), user, &ocm.ReceivedShare{Id: ref.GetId(), State: ocm.ShareState_SHARE_STATE_ACCEPTED}, mask)
				}
				discoveryUpdates <- err
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"enabled": true, "endPoint": "https://" + r.Host + "/ocm", "capabilities": []string{"http-sig", "notifications"},
			})
		case "/ocm/notifications":
			body, err := io.ReadAll(r.Body)
			d := delivery{req: r.Clone(r.Context()), body: body, err: err}
			if err == nil {
				current, err := repo.GetReceivedShare(r.Context(), user, ref)
				d.committed, d.err = current.GetState(), err
			}
			deliveries <- d
			w.WriteHeader(http.StatusNotImplemented)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	domain := strings.TrimPrefix(server.URL, "https://")
	received, err := repo.StoreReceivedShare(ctx, &ocm.ReceivedShare{
		RemoteShareId: remoteID,
		Grantee:       &provider.Grantee{Type: provider.GranteeType_GRANTEE_TYPE_USER, Id: &provider.Grantee_UserId{UserId: user.GetId()}},
		Creator:       &userpb.UserId{Idp: domain, OpaqueId: "creator"},
		Owner:         &userpb.UserId{Idp: "unrelated-owner.example", OpaqueId: "owner"},
		ResourceType:  provider.ResourceType_RESOURCE_TYPE_CONTAINER,
		ShareType:     ocm.ShareType_SHARE_TYPE_USER,
		State:         ocm.ShareState_SHARE_STATE_PENDING,
	})
	require.NoError(t, err)
	ref = &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: received.GetId()}}
	keyPath := standardKeyFile(t)
	key, err := httpsig.LoadKey(keyPath)
	require.NoError(t, err)
	jwks, err := key.JWKS()
	require.NoError(t, err)
	s := &service{repo: repo}
	standardSender(t, s, local, domain, keyPath, &standardGateway{})

	update := func(state ocm.ShareState, explicit bool, code rpc.Code) *ocm.ReceivedShare {
		t.Helper()
		req := &ocm.UpdateReceivedOCMShareRequest{
			Share: &ocm.ReceivedShare{
				Id: received.GetId(), State: state,
				// These unmasked request fields must never select egress.
				RemoteShareId: "untrusted", Creator: &userpb.UserId{Idp: "wrong.example"},
				ResourceType: provider.ResourceType_RESOURCE_TYPE_FILE,
			},
			UpdateMask: mask,
		}
		if explicit {
			req.Opaque = utils.AppendPlainToOpaque(&typespb.Opaque{}, share.ExplicitDeclineKey, "true")
		}
		res, err := s.UpdateReceivedOCMShare(ctx, req)
		require.NoError(t, err)
		require.Equal(t, code, res.GetStatus().GetCode())
		current, err := repo.GetReceivedShare(ctx, user, ref)
		require.NoError(t, err)
		return current
	}
	expectNotice := func(event string, state ocm.ShareState) {
		t.Helper()
		var got delivery
		select {
		case got = <-deliveries:
		default:
			t.Fatal("expected a signed notice for the committed transition")
		}
		require.NoError(t, got.err)
		require.Equal(t, state, got.committed)
		require.NoError(t, httpsig.Verify(got.req, got.body, server.URL, func() ([]byte, error) { return jwks, nil }))
		want, err := json.Marshal(map[string]any{
			"notificationType": event, "senderDomain": local, "resourceType": "folder", "shareType": "user",
			"notification": map[string]any{"file": map[string]string{"providerId": remoteID}},
		})
		require.NoError(t, err)
		require.JSONEq(t, string(want), string(got.body))
		require.Empty(t, deliveries)
	}

	accepted := ocm.ShareState_SHARE_STATE_ACCEPTED
	rejected := ocm.ShareState_SHARE_STATE_REJECTED
	first := update(accepted, false, rpc.Code_CODE_OK)
	expectNotice("SHARE_ACCEPTED", accepted)
	repeat := update(accepted, false, rpc.Code_CODE_OK)
	require.True(t, proto.Equal(first, repeat))
	require.Empty(t, deliveries)
	require.Equal(t, rejected, update(rejected, false, rpc.Code_CODE_OK).GetState())
	require.Empty(t, deliveries)
	update(accepted, false, rpc.Code_CODE_OK)
	expectNotice("SHARE_ACCEPTED", accepted)
	update(rejected, true, rpc.Code_CODE_OK)
	expectNotice("SHARE_DECLINED", rejected)
	update(rejected, true, rpc.Code_CODE_OK)
	require.Empty(t, deliveries)

	// Discovery answers are reused for a minute, so a new client is needed to see the next one.
	standardSender(t, s, local, domain, keyPath, &standardGateway{})
	supersede.Store(true)
	update(accepted, false, rpc.Code_CODE_OK)
	select {
	case err := <-discoveryUpdates:
		require.NoError(t, err)
	default:
		t.Fatal("expected discovery to supersede the first version")
	}
	require.Empty(t, deliveries)

	unrelated := proto.CloneOf(user)
	unrelated.Id.TenantId = "other-tenant"
	res, err := s.UpdateReceivedOCMShare(ctxpkg.ContextSetUser(t.Context(), unrelated), &ocm.UpdateReceivedOCMShareRequest{
		Share: &ocm.ReceivedShare{Id: received.GetId(), State: rejected}, UpdateMask: mask,
	})
	require.NoError(t, err)
	require.Equal(t, rpc.Code_CODE_NOT_FOUND, res.GetStatus().GetCode())
	stillAccepted, err := repo.GetReceivedShare(ctx, user, ref)
	require.NoError(t, err)
	require.Equal(t, accepted, stillAccepted.GetState())
	require.Empty(t, deliveries)

	s.repo = unacknowledgedStateRepository{Repository: repo}
	require.Equal(t, rejected, update(rejected, true, rpc.Code_CODE_INTERNAL).GetState())
	require.Empty(t, deliveries)

	s.repo = repo
	s.notifications = nil
	require.Equal(t, accepted, update(accepted, false, rpc.Code_CODE_OK).GetState())
	require.Empty(t, deliveries)

	// Discovery answers are reused for a minute, so a new client is needed to see the failure.
	standardSender(t, s, local, domain, keyPath, &standardGateway{})
	discoveryFails.Store(true)
	var logs bytes.Buffer
	log := zerolog.New(&logs)
	ctx = appctx.WithLogger(ctx, &log)
	require.Equal(t, rejected, update(rejected, true, rpc.Code_CODE_OK).GetState())
	require.Empty(t, deliveries)
	require.Contains(t, logs.String(), `"peer":"`+domain+`"`)
	require.Equal(t, 1, strings.Count(logs.String(), "OCM notification metadata request failed"))
	require.NotContains(t, logs.String(), "redact-discovery-body")
	require.NotContains(t, logs.String(), remoteID)
}

type unacknowledgedStateRepository struct {
	share.Repository
}

func (repo unacknowledgedStateRepository) UpdateReceivedShareWithPrevious(ctx context.Context, user *userpb.User, state *ocm.ReceivedShare, mask *fieldmaskpb.FieldMask) (*ocm.ReceivedShare, *ocm.ReceivedShare, error) {
	if _, err := repo.UpdateReceivedShare(ctx, user, state, mask); err != nil {
		return nil, nil, err
	}
	return nil, nil, errors.New("test: state save not acknowledged")
}
