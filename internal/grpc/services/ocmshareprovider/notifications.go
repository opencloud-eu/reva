// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmshareprovider

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"time"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	storage "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	typespb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/client"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/httpsig"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/notification/peer"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/providerdomain"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/share"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/status"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/rs/zerolog"
	"google.golang.org/protobuf/proto"
)

type notificationSender struct {
	domain  string
	peers   *peer.Client
	key     *httpsig.Key
	timeout time.Duration
}

type outboundNotification struct {
	peer         string
	endpoint     *url.URL
	standard     bool
	resourceType string
	// fileUpdate is set when the peer says it grants a file's update right
	// without delete, so that the right can go on the wire as "update".
	fileUpdate bool
}

func newNotificationSender(c *config, log *zerolog.Logger) (*notificationSender, error) {
	if c.SigningKey == "" {
		return nil, nil
	}
	timeout := time.Duration(c.ClientTimeout) * time.Second
	if timeout <= 0 {
		return nil, errors.New("signing_key requires a positive client_timeout")
	}
	domain, err := providerdomain.CanonicalOCMHost(c.ProviderDomain)
	if err != nil {
		return nil, errors.New("signing_key requires a valid provider_domain")
	}
	if _, err := peer.ParseURL("https://" + domain); err != nil {
		return nil, errors.New("signing_key requires a valid provider_domain")
	}
	peers, err := peer.New(c.ClientInsecure, timeout, c.HTTPSigPrivatePeers)
	if err != nil {
		return nil, err
	}
	key, err := httpsig.LoadKey(c.SigningKey)
	if err != nil {
		return nil, errors.New("could not load OCM signing key from ocmshareprovider.signing_key")
	}
	log.Info().Str("kid", key.ID).Msg("Loaded OCM notification signing key")
	return &notificationSender{domain: domain, peers: peers, key: key, timeout: timeout}, nil
}

func shareIDReference(sh *ocm.Share) *ocm.ShareReference {
	return &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: sh.GetId()}}
}

func (s *service) prepareNotification(ctx context.Context, sh *ocm.Share, needResourceType bool) (*outboundNotification, error) {
	g, err := s.gatewaySelector.Next()
	if err != nil {
		domain, _ := providerdomain.CanonicalOCMHost(sh.GetGrantee().GetUserId().GetIdp())
		appctx.GetLogger(ctx).Warn().Err(err).Str("share_id", sh.GetId().GetOpaqueId()).
			Str("peer", domain).Msg("could not contact the OCM gateway")
		return nil, errors.New("could not contact the OCM gateway")
	}
	return s.notifications.prepare(ctx, g, sh, needResourceType)
}

func (s *notificationSender) prepare(ctx context.Context, g gateway.GatewayAPIClient, sh *ocm.Share, needResourceType bool) (_ *outboundNotification, failure error) {
	grantee := sh.GetGrantee().GetUserId()
	domain, err := providerdomain.CanonicalOCMHost(grantee.GetIdp())
	// Only the fixed failure message goes into the update response.
	defer func() {
		if failure != nil {
			appctx.GetLogger(ctx).Warn().Err(err).Str("share_id", sh.GetId().GetOpaqueId()).Str("peer", domain).Msg(failure.Error())
		}
	}()
	if err != nil || grantee.GetOpaqueId() == "" || sh.GetId().GetOpaqueId() == "" {
		return nil, errors.New("OCM notification requires a user grantee and share ID")
	}
	discovery, err := s.peers.Discover(ctx, domain)
	if err != nil {
		return nil, errors.New("could not discover the OCM notification peer over HTTPS")
	}
	endpoint, err := s.peers.Endpoint(ctx, domain, discovery.Endpoint, g)
	if err != nil {
		return nil, errors.New("OCM discovery advertised an unauthorized notification endpoint")
	}
	if s.key == nil {
		return nil, errors.New("OCM notification signing key is unavailable")
	}
	if slices.Contains(discovery.Capabilities, "notifications") {
		notice := &outboundNotification{peer: domain, endpoint: endpoint, standard: true}
		if !needResourceType {
			return notice, nil
		}
		resource := sh.GetResourceId()
		if resource.GetOpaqueId() == "" {
			return nil, errors.New("OCM notification requires a resource ID")
		}
		var stat *storage.StatResponse
		stat, err = g.Stat(ctx, &storage.StatRequest{Ref: &storage.Reference{ResourceId: resource}})
		if err == nil && stat.GetStatus().GetCode() != rpc.Code_CODE_OK {
			err = status.NewErrorFromCode(stat.GetStatus().GetCode(), "Stat")
		}
		if err != nil {
			return nil, errors.New("could not stat the shared resource for the OCM notification")
		}
		resourceType := getResourceType(stat.GetInfo())
		if resourceType == "unknown" {
			return nil, errors.New("OCM notification requires a file or folder")
		}
		notice.resourceType = resourceType
		notice.fileUpdate = resourceType == "file" && discovery.FileGranularPermissions()
		return notice, nil
	}

	// Use directory entries directly, as GetInfoByDomain can synthesize
	// an entry from a regex match.
	info, err := g.ListAllProviders(ctx, &ocmprovider.ListAllProvidersRequest{})
	if err == nil && info.GetStatus().GetCode() != rpc.Code_CODE_OK {
		err = status.NewErrorFromCode(info.GetStatus().GetCode(), "ListAllProviders")
	}
	if err != nil {
		return nil, errors.New("could not read the OCM provider directory")
	}
	var listed *ocmprovider.ProviderInfo
	for _, entry := range info.GetProviders() {
		entryDomain, _ := providerdomain.CanonicalOCMHost(entry.GetDomain())
		if entryDomain == domain {
			if listed != nil {
				return nil, errors.New("OCM peer has ambiguous legacy notification routes")
			}
			listed = entry
		}
	}
	legacyEndpoint, err := getOCMEndpoint(listed)
	if err != nil {
		return nil, errors.New("OCM peer has no configured legacy notification endpoint")
	}
	endpoint, err = s.peers.Endpoint(ctx, domain, legacyEndpoint, g)
	if err != nil {
		return nil, errors.New("OCM peer has no authorized HTTPS legacy notification endpoint")
	}
	return &outboundNotification{peer: domain, endpoint: endpoint}, nil
}

// fileUpdate names the upload right of a file "update" instead of "write", for
// a peer that says it grants it without delete. Peers that do not say so keep
// "write". The owner enforces the share's rights either way.
func fileUpdate(permissions []string) []string {
	named := slices.Clone(permissions)
	for i, p := range named {
		if p == "write" {
			named[i] = "update"
		}
	}
	return named
}

func webDAVPermissions(permissions *storage.ResourcePermissions) []string {
	var perms []string
	if permissions.GetInitiateFileDownload() {
		perms = append(perms, "read")
	}
	if permissions.GetInitiateFileUpload() {
		perms = append(perms, "write")
	}
	return perms
}

var errUnrepresentablePermissions = errors.New("this WebDAV permission set cannot be conveyed to the federated peer")

// standardWebDAVPermissions accepts only snapshots whose read and write
// operations can be represented by the common OCM WebDAV vocabulary.
func standardWebDAVPermissions(native *storage.ResourcePermissions, resourceType string) ([]string, error) {
	if resourceType != "file" && resourceType != "folder" {
		return nil, errUnrepresentablePermissions
	}
	// Upload-only grants have no supported snapshot. For files the decoder
	// below maps read and write to the native File Editor permissions.
	if native.GetInitiateFileUpload() && !native.GetInitiateFileDownload() {
		return nil, errUnrepresentablePermissions
	}
	permissions := append([]string{}, webDAVPermissions(native)...)

	comparable := &storage.ResourcePermissions{}
	if native != nil {
		comparable = proto.CloneOf(native)
		// Listing grants and reading/restoring versions are sender-local role options.
		comparable.ListGrants = false
		comparable.ListFileVersions = false
		comparable.RestoreFileVersion = false
	}
	decoded, err := share.WebDAVPermissions(permissions, resourceType == "folder")
	if err != nil || !proto.Equal(decoded.GetPermissions(), comparable) {
		return nil, errUnrepresentablePermissions
	}
	return permissions, nil
}

// notificationPermissions projects the candidate WebDAV methods onto one standard snapshot.
func notificationPermissions(sh *ocm.Share, resourceType string) ([]string, error) {
	var perms []string
	for _, method := range sh.GetAccessMethods() {
		if webdav := method.GetWebdavOptions(); webdav != nil {
			current, err := standardWebDAVPermissions(webdav.GetPermissions(), resourceType)
			if err != nil || (perms != nil && !slices.Equal(perms, current)) {
				return nil, errUnrepresentablePermissions
			}
			perms = current
		}
	}
	return perms, nil
}

func (s *service) sendNotification(ctx context.Context, notice *outboundNotification, kind string, sh *ocm.Share, permissions *[]string) client.DeliveryOutcome {
	sender := s.notifications
	hc := sender.peers.HTTPClient(notice.peer)
	defer hc.CloseIdleConnections()

	var outcome client.DeliveryOutcome
	var err error
	if !notice.standard {
		outcome, err = client.NotifySignedLegacyPeer(ctx, hc, notice.endpoint, sender.key, s.legacyNotification(ctx, kind, sh))
	} else {
		file := client.StandardNotificationFile{ProviderID: sh.GetId().GetOpaqueId(), Permissions: permissions}
		outcome, err = client.NotifySignedPeer(ctx, hc, notice.endpoint, sender.key, client.StandardNotification{
			NotificationType: kind,
			SenderDomain:     sender.domain,
			ResourceType:     notice.resourceType,
			ShareType:        "user",
			Notification:     client.StandardNotificationPayload{File: file},
		})
	}
	if err != nil {
		appctx.GetLogger(ctx).Warn().Str("share_id", sh.GetId().GetOpaqueId()).
			Str("peer", notice.peer).Str("outcome", string(outcome)).Msg(err.Error())
	}
	return outcome
}

func shareUpdateWarning(ctx context.Context, sh *ocm.Share, warning string) *ocm.UpdateOCMShareResponse {
	appctx.GetLogger(ctx).Warn().Str("share_id", sh.GetId().GetOpaqueId()).Msg(warning)
	return &ocm.UpdateOCMShareResponse{
		Status: status.NewOK(ctx),
		Opaque: utils.AppendPlainToOpaque(&typespb.Opaque{}, client.NotificationWarningKey, warning),
	}
}

const webappNotConveyed = "OCM standard notifications cannot convey a Webapp permission change"

func updatesPermissions(req *ocm.UpdateOCMShareRequest) bool {
	return slices.ContainsFunc(req.GetField(), func(field *ocm.UpdateOCMShareRequest_UpdateField) bool {
		return field.GetAccessMethods() != nil
	})
}

// permissionSnapshot returns what a standard notification has to say about the
// candidate, or nil if neither version has WebDAV rights to convey.
func permissionSnapshot(before, candidate *ocm.Share, resourceType string) (*[]string, error) {
	perms, err := notificationPermissions(candidate, resourceType)
	if err != nil {
		return nil, err
	}
	if perms != nil {
		return &perms, nil
	}
	if slices.ContainsFunc(before.GetAccessMethods(), func(method *ocm.AccessMethod) bool {
		return method.GetWebdavOptions() != nil
	}) {
		return nil, errUnrepresentablePermissions
	}
	return nil, nil
}

// updateLockedWithNotification looks the peer up and checks the rights after it
// has locked the share, so that a wait for another writer cannot outdate them.
func (s *service) updateLockedWithNotification(ctx context.Context, user *userpb.User, req *ocm.UpdateOCMShareRequest, repository share.LockingRepository) (*ocm.UpdateOCMShareResponse, error) {
	if req.GetRef().GetToken() != "" {
		return &ocm.UpdateOCMShareResponse{Status: status.NewNotFound(ctx, "share does not exist")}, nil
	}
	locked, err := repository.LockShare(ctx, user, req.Ref)
	if err != nil {
		return shareUpdateError(ctx, err), nil
	}
	defer locked.Unlock()
	noticeCtx, cancel := context.WithTimeout(ctx, s.notifications.timeout)
	defer cancel()

	current := locked.Current()
	permissionUpdate := updatesPermissions(req)
	notice, err := s.prepareNotification(noticeCtx, current, permissionUpdate)
	if err != nil {
		return &ocm.UpdateOCMShareResponse{Status: status.NewInternal(ctx, err.Error())}, nil
	}
	candidate, err := locked.Candidate(req.Field...)
	if err != nil {
		return shareUpdateError(ctx, err), nil
	}
	var permissions *[]string
	if notice.standard && permissionUpdate {
		permissions, err = permissionSnapshot(current, candidate, notice.resourceType)
		if err != nil {
			return &ocm.UpdateOCMShareResponse{Status: status.NewInvalidArg(ctx, err.Error())}, nil
		}
		if notice.fileUpdate && permissions != nil {
			named := fileUpdate(*permissions)
			permissions = &named
		}
	}
	if notice.standard && permissions == nil {
		// Standard notifications carry permission snapshots. Expiry and Webapp
		// rights are local, so there is no delivery to wait for.
		if err := locked.Save(noticeCtx, candidate); err != nil {
			return shareUpdateError(ctx, err), nil
		}
		if locked.Interrupted() {
			logInterruptedUpdate(ctx, candidate.GetId().GetOpaqueId())
		}
		res := &ocm.UpdateOCMShareResponse{Status: status.NewOK(ctx)}
		if permissionUpdate {
			res = shareUpdateWarning(ctx, candidate, webappNotConveyed)
		}
		return withFinalizedVersion(ctx, res, candidate), nil
	}
	if err := locked.Stage(noticeCtx, candidate); err != nil {
		return shareUpdateError(ctx, err), nil
	}
	outcome := s.sendNotification(noticeCtx, notice, client.SHARE_CHANGE_PERMISSION, candidate, permissions)
	return finishLockedShareUpdate(ctx, locked, candidate, outcome), nil
}

// unsignedNoticeTimeout covers the directory lookup and the delivery together.
func (s *service) unsignedNoticeTimeout() time.Duration {
	if s.conf.ClientTimeout <= 0 {
		return defaultClientTimeout * time.Second
	}
	return time.Duration(s.conf.ClientTimeout) * time.Second
}

// updateLockedShare updates a share and sends the unsigned legacy notification.
func (s *service) updateLockedShare(ctx context.Context, user *userpb.User, req *ocm.UpdateOCMShareRequest, repository share.LockingRepository) (*ocm.UpdateOCMShareResponse, error) {
	locked, err := repository.LockShare(ctx, user, req.Ref)
	if err != nil {
		return shareUpdateError(ctx, err), nil
	}
	defer locked.Unlock()
	// The directory lookup has no deadline of its own, and the share is locked.
	noticeCtx, cancel := context.WithTimeout(ctx, s.unsignedNoticeTimeout())
	defer cancel()
	candidate, err := locked.Candidate(req.Field...)
	if err != nil {
		return shareUpdateError(ctx, err), nil
	}
	if err := locked.Stage(noticeCtx, candidate); err != nil {
		return shareUpdateError(ctx, err), nil
	}
	outcome := s.notify(noticeCtx, client.SHARE_CHANGE_PERMISSION, candidate)
	return finishLockedShareUpdate(ctx, locked, candidate, outcome), nil
}

func finishLockedShareUpdate(ctx context.Context, locked share.LockedShare, written *ocm.Share, outcome client.DeliveryOutcome) *ocm.UpdateOCMShareResponse {
	// The outcome is known now, even if the caller has gone.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	id := written.GetId().GetOpaqueId()
	log := appctx.GetLogger(ctx)
	resolved := func(err error) bool {
		return err == nil || errors.Is(err, share.ErrShareNotFound) || errors.Is(err, share.ErrShareChanged)
	}
	if outcome == client.DeliveryNotSent {
		if err := locked.Discard(cleanup); !resolved(err) {
			log.Error().Err(err).Str("share_id", id).Msg("error discarding an OCM share update that was not sent")
			logInterruptedUpdate(ctx, id)
		} else if err != nil {
			log.Warn().Err(err).Str("share_id", id).Msg("concurrent change; not restored")
		}
		return &ocm.UpdateOCMShareResponse{Status: status.NewInternal(ctx, "OCM permission notification was not delivered")}
	}
	if err := locked.Commit(cleanup); err != nil {
		log.Error().Err(err).Str("share_id", id).Str("outcome", string(outcome)).Bool("concurrent_change", resolved(err)).
			Msg("the OCM peer was notified of an update that could not be stored")
		if !errors.Is(err, share.ErrShareNotFound) {
			logInterruptedUpdate(ctx, id)
		}
		return &ocm.UpdateOCMShareResponse{Status: status.NewInternal(ctx, "the OCM peer was notified but the share could not be updated")}
	}
	res := &ocm.UpdateOCMShareResponse{Status: status.NewOK(ctx)}
	if outcome != client.DeliveryDelivered {
		res = shareUpdateWarning(ctx, written, "Remote OCM notification delivery is unconfirmed")
	}
	return withFinalizedVersion(ctx, res, written)
}

func withFinalizedVersion(ctx context.Context, res *ocm.UpdateOCMShareResponse, written *ocm.Share) *ocm.UpdateOCMShareResponse {
	if err := share.SetFinalizedVersion(res, written); err != nil {
		appctx.GetLogger(ctx).Error().Err(err).Str("share_id", written.GetId().GetOpaqueId()).Msg("could not encode the finalized OCM share version")
	}
	return res
}

func logInterruptedUpdate(ctx context.Context, id string) {
	appctx.GetLogger(ctx).Error().Str("share_id", id).
		Msg("An update of this OCM share was interrupted, so access through it is blocked. Save its permissions again or delete the share. If the peer no longer answers, only deleting the share helps.")
}
