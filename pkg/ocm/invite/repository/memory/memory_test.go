package memory

import (
	"context"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/errtypes"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/invite"
	"github.com/stretchr/testify/assert"
)

func TestAddRemoteUser(t *testing.T) {
	mgr, err := New(nil)
	assert.NoError(t, err)
	ctx := context.Background()

	initiator := &userpb.UserId{OpaqueId: "user1"}
	remoteUser := &userpb.User{Id: &userpb.UserId{OpaqueId: "remoteUser1"}}

	assert.NoError(t, mgr.AddRemoteUser(ctx, initiator, remoteUser))

	storedUser, err := mgr.GetRemoteUser(ctx, initiator, remoteUser.Id)
	assert.NoError(t, err)
	assert.Equal(t, remoteUser, storedUser)
}

func TestGetRemoteUser_NotFound(t *testing.T) {
	mgr, err := New(nil)
	assert.NoError(t, err)

	_, err = mgr.GetRemoteUser(context.Background(), &userpb.UserId{OpaqueId: "user1"}, &userpb.UserId{OpaqueId: "non-existent"})
	assert.Error(t, err)
	var notFound errtypes.NotFound
	assert.ErrorAs(t, err, &notFound)
}

func TestGetRemoteUser_LegacyAndCanonicalLookup(t *testing.T) {
	const (
		uuid = "056fc874-dd7f-11ef-ba84-af6fca4b7289"
		idp  = "cloud2.opencloud.test:10200"
	)
	legacyOpaque := uuid + "@https://" + idp
	ctx := context.Background()
	initiator := &userpb.UserId{OpaqueId: "alan"}

	t.Run("legacy stored found by canonical query", func(t *testing.T) {
		mgr, err := New(nil)
		assert.NoError(t, err)
		assert.NoError(t, mgr.AddRemoteUser(ctx, initiator, &userpb.User{
			Id:          &userpb.UserId{OpaqueId: legacyOpaque, Idp: idp},
			DisplayName: "Mary",
		}))

		user, err := mgr.GetRemoteUser(ctx, initiator, &userpb.UserId{OpaqueId: uuid, Idp: idp})
		assert.NoError(t, err)
		assert.Equal(t, legacyOpaque, user.Id.OpaqueId)
	})

	t.Run("canonical stored found by qualified query", func(t *testing.T) {
		mgr, err := New(nil)
		assert.NoError(t, err)
		assert.NoError(t, mgr.AddRemoteUser(ctx, initiator, &userpb.User{
			Id:          &userpb.UserId{OpaqueId: uuid, Idp: idp},
			DisplayName: "Mary",
		}))

		user, err := mgr.GetRemoteUser(ctx, initiator, &userpb.UserId{OpaqueId: uuid + "@" + idp, Idp: idp})
		assert.NoError(t, err)
		assert.Equal(t, uuid, user.Id.OpaqueId)
	})
}

func TestAddRemoteUser_LegacyDedup(t *testing.T) {
	const (
		uuid = "056fc874-dd7f-11ef-ba84-af6fca4b7289"
		idp  = "cloud2.opencloud.test:10200"
	)
	legacyOpaque := uuid + "@https://" + idp
	ctx := context.Background()
	initiator := &userpb.UserId{OpaqueId: "alan"}

	mgr, err := New(nil)
	assert.NoError(t, err)
	assert.NoError(t, mgr.AddRemoteUser(ctx, initiator, &userpb.User{
		Id:          &userpb.UserId{OpaqueId: legacyOpaque, Idp: idp},
		DisplayName: "Mary",
	}))

	err = mgr.AddRemoteUser(ctx, initiator, &userpb.User{
		Id:          &userpb.UserId{OpaqueId: uuid, Idp: idp},
		DisplayName: "Mary",
	})
	assert.ErrorIs(t, err, invite.ErrUserAlreadyAccepted)

	users, err := mgr.FindRemoteUsers(ctx, initiator, "")
	assert.NoError(t, err)
	assert.Len(t, users, 1)
	assert.Equal(t, legacyOpaque, users[0].Id.OpaqueId)
}

func TestDeleteRemoteUser_LegacyFallback(t *testing.T) {
	const (
		uuid = "056fc874-dd7f-11ef-ba84-af6fca4b7289"
		idp  = "cloud2.opencloud.test:10200"
	)
	ctx := context.Background()
	initiator := &userpb.UserId{OpaqueId: "alan"}

	mgr, err := New(nil)
	assert.NoError(t, err)
	assert.NoError(t, mgr.AddRemoteUser(ctx, initiator, &userpb.User{
		Id:          &userpb.UserId{OpaqueId: uuid + "@https://" + idp, Idp: idp},
		DisplayName: "Mary",
	}))

	assert.NoError(t, mgr.DeleteRemoteUser(ctx, initiator, &userpb.UserId{OpaqueId: uuid, Idp: idp}))

	_, err = mgr.GetRemoteUser(ctx, initiator, &userpb.UserId{OpaqueId: uuid, Idp: idp})
	assert.Error(t, err)
	var notFound errtypes.NotFound
	assert.ErrorAs(t, err, &notFound)
}
