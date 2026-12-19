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

package gateway

import (
	"context"
	"time"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	incoming "github.com/cs3org/go-cs3apis/cs3/ocm/incoming/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/errtypes"
	ocmshare "github.com/opencloud-eu/reva/v3/pkg/ocm/share"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/status"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/pkg/errors"
)

// ocmProviderTimeout bounds an update or removal of an OCM share once the provider
// has been called. The provider waits up to 15 seconds for another writer, then
// its client_timeout for the peer, and up to 5 seconds to store the result. A
// client_timeout above about 95 seconds can outlast this, and the outcome is then
// unknown to the gateway.
const ocmProviderTimeout = 2 * time.Minute

// ocmStorageTimeout bounds the storage step that follows a confirmed change of an
// OCM share. It must finish without the caller, as the peer knows the change.
const ocmStorageTimeout = 30 * time.Second

// ocmStorageWrites bounds how often one update writes the storage grant.
const ocmStorageWrites = 5

// TODO(labkode): add multi-phase commit logic when commit share or commit ref is enabled.
func (s *svc) CreateOCMShare(ctx context.Context, req *ocm.CreateOCMShareRequest) (*ocm.CreateOCMShareResponse, error) {
	if len(req.AccessMethods) == 0 {
		return &ocm.CreateOCMShareResponse{
			Status: status.NewInvalidArg(ctx, "access methods cannot be empty"),
		}, nil
	}
	c, err := pool.GetOCMShareProviderClient(s.c.OCMShareProviderEndpoint)
	if err != nil {
		return &ocm.CreateOCMShareResponse{
			Status: status.NewInternal(ctx, "error getting user share provider client"),
		}, nil
	}

	// persist the OCM share in the ocm share provider
	res, err := c.CreateOCMShare(ctx, req)
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling CreateOCMShare")
	}
	if res.GetStatus().GetCode() != rpc.Code_CODE_OK {
		return res, nil
	}

	// add a grant to the storage provider so the share can efficiently be listed
	// the grant does not grant any permissions. access is granted by the OCM link token
	// that is used by the public storage provider to impersonate the resource owner
	status, err := s.addGrant(ctx, req.ResourceId, req.Grantee, req.AccessMethods[0].GetWebdavOptions().Permissions, req.Expiration, nil)
	switch {
	case err != nil:
		appctx.GetLogger(ctx).Debug().Interface("status", status).Interface("req", req).Msg(err.Error())
		return nil, errors.Wrap(err, "gateway: error adding grant to storage")
	case status.Code == rpc.Code_CODE_UNIMPLEMENTED:
		appctx.GetLogger(ctx).Debug().Interface("status", status).Interface("req", req).Msg("storing grants not supported, ignoring")
	case status.Code != rpc.Code_CODE_OK:
		appctx.GetLogger(ctx).Debug().Interface("status", status).Interface("req", req).Msg("storing grants is not successful")
		return &ocm.CreateOCMShareResponse{
			Status: status,
		}, nil
	}

	return res, nil
}

func (s *svc) RemoveOCMShare(ctx context.Context, req *ocm.RemoveOCMShareRequest) (*ocm.RemoveOCMShareResponse, error) {
	c, err := pool.GetOCMShareProviderClient(s.c.OCMShareProviderEndpoint)
	if err != nil {
		return &ocm.RemoveOCMShareResponse{
			Status: status.NewInternal(ctx, "error getting user share provider client"),
		}, nil
	}

	getShareRes, err := c.GetOCMShare(ctx, &ocm.GetOCMShareRequest{
		Ref: req.Ref,
	})
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling GetOCMShare")
	}
	if getShareRes.Status.Code != rpc.Code_CODE_OK {
		res := &ocm.RemoveOCMShareResponse{
			Status: status.NewInternal(ctx,
				"error getting ocm share when committing to the storage"),
		}
		return res, nil
	}
	share := getShareRes.Share

	callCtx, cancelCall, err := startOCMChange(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "gateway: RemoveOCMShare was not started")
	}
	defer cancelCall()
	res, err := c.RemoveOCMShare(callCtx, req)
	if err != nil {
		s.settleUnknownOCMRemoval(ctx, c, share)
		return nil, errors.Wrap(err, "gateway: error calling RemoveOCMShare")
	}
	if res.GetStatus() == nil {
		logOCMStorageGrant(ctx, share.GetId(), nil, nil, "the provider gave no status for removing the OCM share, so its storage grant was kept. Delete the share again.")
		return &ocm.RemoveOCMShareResponse{
			Status: status.NewInternal(ctx, "missing status when removing the ocm share"),
		}, nil
	}
	if res.GetStatus().GetCode() != rpc.Code_CODE_OK {
		// The share still exists, so it still needs its grant.
		return res, nil
	}

	// The share is gone, so nothing can remove the grant later.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ocmStorageTimeout)
	defer cancel()

	// remove the grant from the storage provider
	status, err := s.removeGrant(ctx, share.GetResourceId(), share.GetGrantee(), share.GetAccessMethods()[0].GetWebdavOptions().GetPermissions(), nil)
	if err != nil || status.GetCode() != rpc.Code_CODE_OK {
		logOCMStorageGrant(ctx, share.GetId(), err, status, "the OCM share was removed, but its storage grant could not be removed. Remove the grant from the storage.")
	}
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error removing grant from storage")
	}
	if status.Code != rpc.Code_CODE_OK {
		return &ocm.RemoveOCMShareResponse{
			Status: status,
		}, err
	}

	return res, nil
}

// startOCMChange returns the context for a provider call that must finish without
// the caller. The provider changes the share and notifies the peer in that call,
// so a caller that leaves must not keep the storage from following.
func startOCMChange(ctx context.Context) (context.Context, context.CancelFunc, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), ocmProviderTimeout)
	return detached, cancel, nil
}

// settleUnknownOCMRemoval removes the storage grant after a failed provider call
// only if the share is known to be gone, as nothing could remove it later.
func (s *svc) settleUnknownOCMRemoval(ctx context.Context, c ocm.OcmAPIClient, share *ocm.Share) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ocmStorageTimeout)
	defer cancel()
	res, err := c.GetOCMShare(ctx, &ocm.GetOCMShareRequest{
		Ref: &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: share.GetId()}},
	})
	if err != nil || res.GetStatus().GetCode() != rpc.Code_CODE_NOT_FOUND {
		logOCMStorageGrant(ctx, share.GetId(), err, res.GetStatus(), "the outcome of removing the OCM share is unknown, so its storage grant was kept. Delete the share again.")
		return
	}
	st, err := s.removeGrant(ctx, share.GetResourceId(), share.GetGrantee(), webdavPermissions(share.GetAccessMethods()), nil)
	if err != nil || st.GetCode() != rpc.Code_CODE_OK {
		logOCMStorageGrant(ctx, share.GetId(), err, st, "the OCM share was removed, but its storage grant could not be removed. Remove the grant from the storage.")
		return
	}
	logOCMStorageGrant(ctx, share.GetId(), nil, nil, "the provider did not confirm the removal of the OCM share, but the share and its storage grant are gone. No repair is needed.")
}

// TODO(labkode): we need to validate share state vs storage grant and storage ref
// If there are any inconsistencies, the share needs to be flag as invalid and a background process
// or active fix needs to be performed.
func (s *svc) GetOCMShare(ctx context.Context, req *ocm.GetOCMShareRequest) (*ocm.GetOCMShareResponse, error) {
	return s.getOCMShare(ctx, req)
}

func (s *svc) getOCMShare(ctx context.Context, req *ocm.GetOCMShareRequest) (*ocm.GetOCMShareResponse, error) {
	c, err := pool.GetOCMShareProviderClient(s.c.OCMShareProviderEndpoint)
	if err != nil {
		appctx.GetLogger(ctx).Error().Err(err).Msg("error calling GetOCMShareProviderClient")
		return &ocm.GetOCMShareResponse{
			Status: status.NewInternal(ctx, "error getting user share provider client"),
		}, nil
	}

	res, err := c.GetOCMShare(ctx, req)
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling GetOCMShare")
	}

	return res, nil
}

func (s *svc) GetOCMShareByToken(ctx context.Context, req *ocm.GetOCMShareByTokenRequest) (*ocm.GetOCMShareByTokenResponse, error) {
	c, err := pool.GetOCMShareProviderClient(s.c.OCMShareProviderEndpoint)
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling GetOCMShareProviderClient")
	}

	res, err := c.GetOCMShareByToken(ctx, req)
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling GetOCMShareByToken")
	}

	return res, nil
}

// TODO(labkode): read GetShare comment.
func (s *svc) ListOCMShares(ctx context.Context, req *ocm.ListOCMSharesRequest) (*ocm.ListOCMSharesResponse, error) {
	c, err := pool.GetOCMShareProviderClient(s.c.OCMShareProviderEndpoint)
	if err != nil {
		appctx.GetLogger(ctx).Error().Err(err).Msg("error calling GetOCMShareProviderClient")
		return &ocm.ListOCMSharesResponse{
			Status: status.NewInternal(ctx, "error getting user share provider client"),
		}, nil
	}

	res, err := c.ListOCMShares(ctx, req)
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling ListOCMShares")
	}

	return res, nil
}

func (s *svc) UpdateOCMShare(ctx context.Context, req *ocm.UpdateOCMShareRequest) (*ocm.UpdateOCMShareResponse, error) {
	c, err := pool.GetOCMShareProviderClient(s.c.OCMShareProviderEndpoint)
	if err != nil {
		appctx.GetLogger(ctx).Error().Err(err).Msg("error calling GetOCMShareProviderClient")
		return &ocm.UpdateOCMShareResponse{
			Status: status.NewInternal(ctx, "error getting share provider client"),
		}, nil
	}

	callCtx, cancelCall, err := startOCMChange(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "gateway: UpdateOCMShare was not started")
	}
	defer cancelCall()
	res, err := c.UpdateOCMShare(callCtx, req)
	if err != nil {
		// The provider can still finish the update, so a read now proves nothing.
		logOCMStorageGrant(ctx, req.GetRef().GetId(), err, res.GetStatus(), "the outcome of the OCM share update is unknown, so its storage grant was not changed. Save its permissions again or delete the share.")
		return nil, errors.Wrap(err, "gateway: error calling UpdateOCMShare")
	}
	// The version is for the gateway only, so take it out of every response.
	updated, entryErr := ocmshare.TakeFinalizedVersion(res)
	if res.GetStatus().GetCode() != rpc.Code_CODE_OK {
		return res, nil
	}

	if entryErr != nil {
		return nil, errors.Wrap(entryErr, "gateway: error reading the updated OCM share")
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ocmStorageTimeout)
	defer cancel()
	ref := req.Ref
	if updated != nil {
		// A key can match a newer share if this one was deleted.
		ref = &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: updated.GetId()}}
	}
	gRes, err := c.GetOCMShare(ctx, &ocm.GetOCMShareRequest{
		Ref: ref,
	})
	if err != nil || gRes.GetStatus().GetCode() != rpc.Code_CODE_OK {
		logOCMStorageGrant(ctx, ref.GetId(), err, gRes.GetStatus(), "the OCM share could not be read after its update, so its storage grant was not changed")
	}
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling GetOCMShare")
	}
	if gRes.GetStatus().GetCode() != rpc.Code_CODE_OK {
		return &ocm.UpdateOCMShareResponse{
			Status: gRes.GetStatus(),
		}, nil
	}
	current := gRes.GetShare()
	if updated != nil {
		switch utils.TSToTime(current.GetMtime()).Compare(utils.TSToTime(updated.GetMtime())) {
		case 1:
			// A later update is stored, and its caller updates the storage.
			return res, nil
		case -1:
			logOCMStorageGrant(ctx, updated.GetId(), nil, nil, "the OCM share is older than its update, so its storage grant was not changed")
			return &ocm.UpdateOCMShareResponse{
				Status: status.NewInternal(ctx, "the OCM share does not match its update"),
			}, nil
		}
		current.AccessMethods, current.Expiration = updated.GetAccessMethods(), updated.GetExpiration()
	}

	creator, ok := ctxpkg.ContextGetUser(ctx)
	if !ok {
		return nil, errors.New("gateway: user not found in context")
	}
	st, err := s.updateOCMGrant(ctx, current, creator.GetId())
	if err == nil && st.GetCode() == rpc.Code_CODE_OK && updated != nil {
		st, err = s.settleOCMGrant(ctx, c, current)
	}
	if err != nil {
		return nil, err
	}
	if st.GetCode() != rpc.Code_CODE_OK {
		return &ocm.UpdateOCMShareResponse{
			Status: st,
		}, nil
	}

	return res, nil
}

// settleOCMGrant repeats the storage write until the share is still the written
// version afterwards. Another update can finish between the read of a share and
// the write of its grant, and the older rights would then stay in the storage.
func (s *svc) settleOCMGrant(ctx context.Context, c ocm.OcmAPIClient, written *ocm.Share) (*rpc.Status, error) {
	id, deleted := written.GetId(), false
	for writes := 1; ; writes++ {
		res, err := c.GetOCMShare(ctx, &ocm.GetOCMShareRequest{
			Ref: &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: written.GetId()}},
		})
		if err == nil && res.GetStatus().GetCode() == rpc.Code_CODE_NOT_FOUND {
			// Removing the share removes its grant, so never do that here. But the
			// storage knows only the recipient, and a newer share can own the grant.
			deleted = true
			res, err = c.GetOCMShare(ctx, &ocm.GetOCMShareRequest{
				Ref: &ocm.ShareReference{Spec: &ocm.ShareReference_Key{Key: &ocm.ShareKey{
					Owner: written.GetOwner(), ResourceId: written.GetResourceId(), Grantee: written.GetGrantee(),
				}}},
			})
		}
		if err != nil || res.GetStatus().GetCode() != rpc.Code_CODE_OK {
			logOCMStorageGrant(ctx, id, err, res.GetStatus(), "the OCM share could not be read after its storage grant was updated, so the grant may be outdated")
			return res.GetStatus(), errors.Wrap(err, "gateway: error calling GetOCMShare")
		}

		latest := res.GetShare()
		if latest.GetId().GetOpaqueId() == written.GetId().GetOpaqueId() &&
			utils.TSToTime(latest.GetMtime()).Equal(utils.TSToTime(written.GetMtime())) {
			if deleted {
				logOCMStorageGrant(ctx, id, nil, nil, "the OCM share was removed during its update")
				return status.NewNotFound(ctx, "share does not exist"), nil
			}
			return status.NewOK(ctx), nil
		}
		if writes == ocmStorageWrites {
			logOCMStorageGrant(ctx, id, nil, nil, "the OCM share kept changing, so its storage grant may be outdated")
			return status.NewInternal(ctx, "the OCM share kept changing while its storage grant was updated"), nil
		}
		st, err := s.updateOCMGrant(ctx, latest, latest.GetCreator())
		if err != nil || st.GetCode() != rpc.Code_CODE_OK {
			return st, err
		}
		written = latest
	}
}

func (s *svc) updateOCMGrant(ctx context.Context, share *ocm.Share, creator *userpb.UserId) (*rpc.Status, error) {
	// only webdav access methods carry permissions for the storage grant
	perms := webdavPermissions(share.GetAccessMethods())
	if perms == nil {
		return status.NewOK(ctx), nil
	}

	st, err := s.updateGrant(ctx, share.GetResourceId(), &provider.Grant{
		Grantee:     share.GetGrantee(),
		Permissions: perms,
		Expiration:  share.GetExpiration(),
		Creator:     creator,
	}, nil)
	if err != nil || st.GetCode() != rpc.Code_CODE_OK {
		// NOT_FOUND can mean a missing grant, a missing file or missing access.
		logOCMStorageGrant(ctx, share.GetId(), err, st, "the storage grant of the OCM share could not be updated and may hold earlier rights")
	}
	return st, errors.Wrap(err, "gateway: error calling updateGrant")
}

func logOCMStorageGrant(ctx context.Context, id *ocm.ShareId, err error, st *rpc.Status, msg string) {
	event := appctx.GetLogger(ctx).Error().Err(err).Str("share_id", id.GetOpaqueId())
	if st != nil {
		event.Str("code", st.GetCode().String())
	}
	event.Msg(msg)
}

// webdavPermissions returns the permissions of the first webdav access method.
func webdavPermissions(ams []*ocm.AccessMethod) *provider.ResourcePermissions {
	for _, am := range ams {
		if perms := am.GetWebdavOptions().GetPermissions(); perms != nil {
			return perms
		}
	}
	return nil
}

func (s *svc) ListReceivedOCMShares(ctx context.Context, req *ocm.ListReceivedOCMSharesRequest) (*ocm.ListReceivedOCMSharesResponse, error) {
	c, err := pool.GetOCMShareProviderClient(s.c.OCMShareProviderEndpoint)
	if err != nil {
		appctx.GetLogger(ctx).Error().Err(err).Msg("error calling GetOCMShareProviderClient")
		return &ocm.ListReceivedOCMSharesResponse{
			Status: status.NewInternal(ctx, "error getting share provider client"),
		}, nil
	}

	res, err := c.ListReceivedOCMShares(ctx, req)
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling ListReceivedOCMShares")
	}

	return res, nil
}

func (s *svc) UpdateReceivedOCMShare(ctx context.Context, req *ocm.UpdateReceivedOCMShareRequest) (*ocm.UpdateReceivedOCMShareResponse, error) {
	log := appctx.GetLogger(ctx)
	c, err := pool.GetOCMShareProviderClient(s.c.OCMShareProviderEndpoint)
	if err != nil {
		appctx.GetLogger(ctx).Error().Err(err).Msg("error calling GetOCMShareProviderClient")
		return &ocm.UpdateReceivedOCMShareResponse{
			Status: status.NewInternal(ctx, "error getting share provider client"),
		}, nil
	}

	// retrieve the current received share
	getShareReq := &ocm.GetReceivedOCMShareRequest{
		Ref: &ocm.ShareReference{
			Spec: &ocm.ShareReference_Id{
				Id: req.Share.Id,
			},
		},
	}
	getShareRes, err := s.GetReceivedOCMShare(ctx, getShareReq)
	if err != nil {
		log.Error().Err(err).Msg("gateway: error calling GetReceivedOCMShare")
		return &ocm.UpdateReceivedOCMShareResponse{
			Status: &rpc.Status{
				Code: rpc.Code_CODE_INTERNAL,
			},
		}, nil
	}
	if getShareRes.Status.Code != rpc.Code_CODE_OK {
		log.Error().Msg("gateway: error calling GetReceivedOCMShare")
		return &ocm.UpdateReceivedOCMShareResponse{
			Status: &rpc.Status{
				Code:    rpc.Code_CODE_INTERNAL,
				Message: "gateway: error calling GetReceivedOCMShare",
			},
		}, nil
	}
	share := getShareRes.Share
	if share == nil {
		log.Error().Err(err).Msg("gateway: got a nil share from GetReceivedOCMShare")
		return &ocm.UpdateReceivedOCMShareResponse{
			Status: &rpc.Status{
				Code:    rpc.Code_CODE_INTERNAL,
				Message: "gateway: got a nil share from GetReceivedOCMShare",
			},
		}, nil
	}

	res, err := c.UpdateReceivedOCMShare(ctx, req)
	if err != nil {
		log.Err(err).Msg("gateway: error calling UpdateReceivedOCMShare")
		return &ocm.UpdateReceivedOCMShareResponse{
			Status: &rpc.Status{
				Code: rpc.Code_CODE_INTERNAL,
			},
		}, nil
	}

	for i := range req.UpdateMask.Paths {
		switch req.UpdateMask.Paths[i] {
		case "state":
			switch req.GetShare().GetState() {
			case ocm.ShareState_SHARE_STATE_ACCEPTED:
				// currently no consequences
			case ocm.ShareState_SHARE_STATE_PENDING:
				// currently no consequences
			case ocm.ShareState_SHARE_STATE_REJECTED:
				// TODO
				return res, nil
			}
		case "mount_point":
			// TODO(labkode): implementing updating mount point
			err = errtypes.NotSupported("gateway: update of mount point is not yet implemented")
			return &ocm.UpdateReceivedOCMShareResponse{
				Status: status.NewUnimplemented(ctx, err, "error updating received share"),
			}, nil
		default:
			return nil, errtypes.NotSupported("updating " + req.UpdateMask.Paths[i] + " is not supported")
		}
	}
	return res, nil
}

func (s *svc) GetReceivedOCMShare(ctx context.Context, req *ocm.GetReceivedOCMShareRequest) (*ocm.GetReceivedOCMShareResponse, error) {
	c, err := pool.GetOCMShareProviderClient(s.c.OCMShareProviderEndpoint)
	if err != nil {
		appctx.GetLogger(ctx).Error().Err(err).Msg("error calling GetOCMShareProviderClient")
		return &ocm.GetReceivedOCMShareResponse{
			Status: status.NewInternal(ctx, "error getting share provider client"),
		}, nil
	}

	res, err := c.GetReceivedOCMShare(ctx, req)
	if err != nil {
		return nil, errors.Wrap(err, "gateway: error calling GetReceivedOCMShare")
	}

	return res, nil
}

func (s *svc) CreateOCMIncomingShare(context.Context, *incoming.CreateOCMIncomingShareRequest) (*incoming.CreateOCMIncomingShareResponse, error) {
	return nil, errtypes.NotSupported("gateway: CreateOCMIncomingShare is not supported")
}

func (s *svc) UpdateOCMIncomingShare(context.Context, *incoming.UpdateOCMIncomingShareRequest) (*incoming.UpdateOCMIncomingShareResponse, error) {
	return nil, errtypes.NotSupported("gateway: UpdateOCMIncomingShare is not supported")
}

func (s *svc) DeleteOCMIncomingShare(context.Context, *incoming.DeleteOCMIncomingShareRequest) (*incoming.DeleteOCMIncomingShareResponse, error) {
	return nil, errtypes.NotSupported("gateway: DeleteOCMIncomingShare is not supported")
}

func (s *svc) ListExistingOCMShares(context.Context, *ocm.ListOCMSharesRequest) (*gateway.ListExistingOCMSharesResponse, error) {
	return nil, errtypes.NotSupported("gateway: ListExistingOCMShares is not supported")
}
