// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmshareprovider

import (
	"bytes"
	"net/http"
	"testing"
	"time"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/share"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// The peer has the new rights, but a version that bypassed the lock is stored.
func TestPermissionNotificationDeliveredOverLaterVersion(t *testing.T) {
	forEachPendingRoute(t, func(t *testing.T, p *pendingPeer) {
		s, ctx := p.open(t, p.File)
		before := p.store(t, s, ctx, "resource", false)
		var later *ocm.Share
		p.set(nil, func(w http.ResponseWriter) {
			injectStoredShare(t, p.File, before.GetId(), func(sh *ocm.Share) *ocm.Share {
				sh.Expiration, sh.Mtime = pendingExpiry(7), utils.TimeToTS(time.Now().Add(time.Hour))
				later = proto.CloneOf(sh)
				return sh
			})
			w.WriteHeader(http.StatusCreated)
		})
		logs := &bytes.Buffer{}
		log := zerolog.New(logs)
		ctx = appctx.WithLogger(ctx, &log)
		require.Equal(t, rpc.Code_CODE_INTERNAL, pendingUpdate(s, ctx, shareIDReference(before), rightsField(true)))
		require.Equal(t, []string{"editor"}, p.received())
		require.Contains(t, logs.String(), share.ErrShareChanged.Error())
		require.NotContains(t, logs.String(), before.GetToken())

		reopened, _ := p.open(t, p.File)
		assertOwnerReads(t, reopened, ctx, later)
		logs.Reset()
		res, err := reopened.GetOCMShareByToken(ctx, &ocm.GetOCMShareByTokenRequest{Token: before.GetToken()})
		require.NoError(t, err)
		require.Equal(t, rpc.Code_CODE_INTERNAL, res.GetStatus().GetCode())
		require.Nil(t, res.GetShare())
		require.Contains(t, logs.String(), before.GetId().GetOpaqueId())
		require.Contains(t, logs.String(), "Save its permissions again or delete the share")
		require.NotContains(t, logs.String()+res.GetStatus().GetMessage(), before.GetToken())
		require.Equal(t, "refused", pendingRole(t, reopened, before))

		p.set(nil, nil)
		require.Equal(t, rpc.Code_CODE_OK, pendingUpdate(reopened, ctx, shareIDReference(before), rightsField(true)))
		require.Equal(t, "editor", pendingRole(t, s, before))
	})
}

// A peer can log in while it handles the notice. That must not block, and it
// still gets the last finalized role.
func TestPermissionNotificationLoginInsideNotice(t *testing.T) {
	forEachPendingRoute(t, func(t *testing.T, p *pendingPeer) {
		s, ctx := p.open(t, p.File)
		before := p.store(t, s, ctx, "resource", false)
		var role string
		var took time.Duration
		p.set(nil, func(w http.ResponseWriter) {
			began := time.Now()
			role = pendingRole(t, s, before)
			took = time.Since(began)
			w.WriteHeader(http.StatusCreated)
		})
		require.Equal(t, rpc.Code_CODE_OK, pendingUpdate(s, ctx, shareIDReference(before), rightsField(true)))
		require.Equal(t, "viewer", role)
		require.Less(t, took, time.Second)
		t.Logf("login inside the notice took %s and got %s", took.Round(time.Millisecond), role)
		require.Equal(t, "editor", pendingRole(t, s, before))
	})
}
