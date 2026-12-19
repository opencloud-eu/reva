// Copyright 2018-2023 CERN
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

package share

import (
	"context"
	"errors"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/errtypes"
	"google.golang.org/genproto/protobuf/field_mask"
)

// Repository is the interface that manipulates the OCM shares repository.
type Repository interface {
	// StoreShare stores a share.
	StoreShare(ctx context.Context, share *ocm.Share) (*ocm.Share, error)

	// GetShare gets the information for a share by the given ref.
	GetShare(ctx context.Context, user *userpb.User, ref *ocm.ShareReference) (*ocm.Share, error)

	// DeleteShare deletes the share pointed by ref.
	DeleteShare(ctx context.Context, user *userpb.User, ref *ocm.ShareReference) error

	// UpdateShare updates the mode of the given share.
	UpdateShare(ctx context.Context, user *userpb.User, ref *ocm.ShareReference, f ...*ocm.UpdateOCMShareRequest_UpdateField) (*ocm.Share, error)

	// ListShares returns the shares created by the user. If md is provided is not nil,
	// it returns only shares attached to the given resource.
	ListShares(ctx context.Context, user *userpb.User, filters []*ocm.ListOCMSharesRequest_Filter) ([]*ocm.Share, error)

	// StoreReceivedShare stores a received share.
	StoreReceivedShare(ctx context.Context, share *ocm.ReceivedShare) (*ocm.ReceivedShare, error)

	// ListReceivedShares returns the list of shares the user has access.
	ListReceivedShares(ctx context.Context, user *userpb.User) ([]*ocm.ReceivedShare, error)

	// GetReceivedShare returns the information for a received share the user has access.
	GetReceivedShare(ctx context.Context, user *userpb.User, ref *ocm.ShareReference) (*ocm.ReceivedShare, error)

	// DeleteReceivedShare deletes the share pointed by ref.
	DeleteReceivedShare(ctx context.Context, user *userpb.User, ref *ocm.ShareReference) error

	// UpdateReceivedShare updates the received share with share state.
	UpdateReceivedShare(ctx context.Context, user *userpb.User, share *ocm.ReceivedShare, fieldMask *field_mask.FieldMask) (*ocm.ReceivedShare, error)
}

// ExplicitDeclineKey carries recipient intent through the authenticated CS3 update
// used by the OCS decline action.
const ExplicitDeclineKey = "ocm-explicit-decline"

// ReceivedVersionedRepository returns the persisted versions of an update to an
// exact recipient share. A failed or unconfirmed save must return an error.
type ReceivedVersionedRepository interface {
	UpdateReceivedShareWithPrevious(context.Context, *userpb.User, *ocm.ReceivedShare, *field_mask.FieldMask) (before, written *ocm.ReceivedShare, err error)
}

// LockingRepository orders all changes of one outgoing share, including those of
// other handles and processes, and keeps an update away from every reader until
// its delivery is resolved.
type LockingRepository interface {
	// LockShare waits a bounded time for other writers of the share. It returns
	// ErrShareNotFound unless the user owns or created it.
	LockShare(ctx context.Context, user *userpb.User, ref *ocm.ShareReference) (LockedShare, error)
}

// LockedShare is an outgoing share that no other writer can change. Every method
// that writes returns ErrShareNotFound if the share is gone, and all but Delete
// return ErrShareChanged, and keep what is stored, if it is not the version that
// was locked.
type LockedShare interface {
	// Current returns the last finalized version.
	Current() *ocm.Share
	// Interrupted reports that the outcome of an earlier update is unknown.
	Interrupted() bool
	// Candidate applies fields to the last finalized version without storing it.
	Candidate(fields ...*ocm.UpdateOCMShareRequest_UpdateField) (*ocm.Share, error)
	// Save finalizes a candidate that the peer does not need to know about. It
	// does not resolve an interrupted update.
	Save(ctx context.Context, candidate *ocm.Share) error
	// Stage records that a candidate is about to be sent. Readers still get the
	// finalized version. If the process stops now, the update is interrupted.
	Stage(ctx context.Context, candidate *ocm.Share) error
	// Commit finalizes the staged candidate once the peer has it or may have it.
	// After an error the update is interrupted unless the share is gone.
	Commit(ctx context.Context) error
	// Discard drops the staged candidate, which must not have been sent. An
	// earlier interrupted update stays interrupted.
	Discard(ctx context.Context) error
	Delete(ctx context.Context) error
	// Unlock must always be called, also after an error.
	Unlock()
}

// ErrShareChanged is returned if a stored share is not the expected version.
var ErrShareChanged = errors.New("share has changed")

// InterruptedUpdateError is returned instead of a share if the peer may know
// other rights than the stored ones. Saving the rights again or deleting the
// share resolves it.
type InterruptedUpdateError struct {
	ShareID string
}

func (e *InterruptedUpdateError) Error() string {
	return "an update of OCM share " + e.ShareID + " was interrupted"
}

// ResourceIDFilter is an abstraction for creating filter by resource id.
func ResourceIDFilter(id *provider.ResourceId) *ocm.ListOCMSharesRequest_Filter {
	return &ocm.ListOCMSharesRequest_Filter{
		Type: ocm.ListOCMSharesRequest_Filter_TYPE_RESOURCE_ID,
		Term: &ocm.ListOCMSharesRequest_Filter_ResourceId{
			ResourceId: id,
		},
	}
}

// ErrShareAlreadyExisting is the error returned when the share already exists
// for the 3-tuple consisting of (owner, resource, grantee).
var ErrShareAlreadyExisting = errtypes.AlreadyExists("share already exists")

// ErrShareNotFound is the error returned where the share does not exist.
var ErrShareNotFound = errtypes.NotFound("share not found")

// RemoteShare identifies a received share using the provider's identity and ID.
type RemoteShare struct {
	SenderDomain string
	ProviderID   string
	ResourceType provider.ResourceType
	ShareType    ocm.ShareType
}

// ReceivedPermissionUpdate is the acknowledged result of a remote permission update.
type ReceivedPermissionUpdate struct {
	Changed bool
	Share   *ocm.ReceivedShare
}

// RemotePermissionReceiptRepository provides the stored recipient and snapshot
// from the same transaction that applied the permissions.
type RemotePermissionReceiptRepository interface {
	UpdateReceivedShareByRemoteWithReceipt(context.Context, RemoteShare, func(*ocm.ReceivedShare) ([]*ocm.Protocol, error)) (*ReceivedPermissionUpdate, error)
}

// RemoteRepository supports operations that select and mutate a received share
// by its remote identity within one repository transaction.
type RemoteRepository interface {
	GetReceivedShareByRemote(context.Context, RemoteShare) (*ocm.ReceivedShare, error)
	// UpdateReceivedShareByRemote saves the protocols returned by the callback. A nil list or an error leaves the share unchanged.
	UpdateReceivedShareByRemote(context.Context, RemoteShare, func(*ocm.ReceivedShare) ([]*ocm.Protocol, error)) error
	DeleteReceivedShareByRemote(context.Context, RemoteShare) (*ocm.ReceivedShare, error)
}
