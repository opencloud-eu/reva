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
)

type notificationSender struct {
	domain  string
	peers   *peer.Client
	key     *httpsig.Key
	timeout time.Duration
	strict  bool
}

type outboundNotification struct {
	peer         string
	endpoint     *url.URL
	resourceType string // set only for the signed route
}

func newNotificationSender(c *config, log *zerolog.Logger) (*notificationSender, error) {
	switch c.NotificationsSignatureMode {
	case "", "permissive", "strict":
	default:
		return nil, errors.New("notifications_signature_mode must be permissive or strict")
	}
	strict := c.NotificationsSignatureMode == "strict"
	if !c.StandardNotifications && !strict {
		return nil, nil
	}
	sender := &notificationSender{timeout: time.Duration(c.ClientTimeout) * time.Second, strict: strict}
	if !c.StandardNotifications {
		return sender, nil
	}
	if sender.timeout <= 0 {
		return nil, errors.New("standard_notifications requires a positive client_timeout")
	}
	var err error
	sender.domain, err = providerdomain.CanonicalOCMHost(c.ProviderDomain)
	if err != nil {
		return nil, errors.New("standard_notifications requires a valid provider_domain")
	}
	if _, err := peer.ParseURL("https://" + sender.domain); err != nil {
		return nil, errors.New("standard_notifications requires a valid provider_domain")
	}
	sender.peers, err = peer.New(c.ClientInsecure, sender.timeout, c.NotificationPrivatePeers)
	if err != nil {
		return nil, err
	}
	if c.HTTPSigKeyFile != "" {
		sender.key, err = httpsig.LoadKey(c.HTTPSigKeyFile)
		if err != nil {
			return nil, errors.New("could not load OCM signing key from http_sig_key_file")
		}
		log.Info().Str("kid", sender.key.ID).Msg("Loaded OCM notification signing key")
	} else {
		log.Warn().Msg("Set ocmshareprovider.http_sig_key_file to enable standard notification delivery")
	}
	return sender, nil
}

func shareIDReference(sh *ocm.Share) *ocm.ShareReference {
	return &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: sh.GetId()}}
}

func (s *service) prepareNotification(ctx context.Context, sh *ocm.Share) (*outboundNotification, error) {
	if s.notifications.peers == nil {
		return nil, errors.New("strict OCM notification policy requires standard_notifications")
	}
	g, err := s.gatewaySelector.Next()
	if err != nil {
		return nil, errors.New("could not contact the OCM gateway")
	}
	return s.notifications.prepare(ctx, g, sh)
}

func (s *notificationSender) prepare(ctx context.Context, g gateway.GatewayAPIClient, sh *ocm.Share) (*outboundNotification, error) {
	grantee := sh.GetGrantee().GetUserId()
	domain, err := providerdomain.CanonicalOCMHost(grantee.GetIdp())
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
		resource := sh.GetResourceId()
		if resource.GetOpaqueId() == "" {
			return nil, errors.New("OCM notification requires a resource ID")
		}
		stat, err := g.Stat(ctx, &storage.StatRequest{Ref: &storage.Reference{ResourceId: resource}})
		if err != nil || stat.GetStatus().GetCode() != rpc.Code_CODE_OK {
			return nil, errors.New("could not stat the shared resource for the OCM notification")
		}
		resourceType := getResourceType(stat.GetInfo())
		if resourceType == "unknown" {
			return nil, errors.New("OCM notification requires a file or folder")
		}
		return &outboundNotification{peer: domain, endpoint: endpoint, resourceType: resourceType}, nil
	}

	if s.strict || slices.Contains(discovery.Capabilities, "http-sig") || slices.Contains(discovery.Capabilities, "http-request-signatures") ||
		slices.Contains(discovery.Criteria, "must-use-http-sig") || slices.Contains(discovery.Criteria, "http-request-signatures") {
		return nil, errors.New("OCM peer has no usable signed notification endpoint")
	}
	// Use directory entries directly, as GetInfoByDomain can synthesize
	// an entry from a regex match.
	info, err := g.ListAllProviders(ctx, &ocmprovider.ListAllProvidersRequest{})
	if err != nil || info.GetStatus().GetCode() != rpc.Code_CODE_OK {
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

// notificationPermissions projects the stored WebDAV methods onto one standard snapshot.
func notificationPermissions(sh *ocm.Share) ([]string, error) {
	var perms []string
	for _, method := range sh.GetAccessMethods() {
		if webdav := method.GetWebdavOptions(); webdav != nil {
			current := webDAVPermissions(webdav.GetPermissions())
			if current == nil {
				current = []string{}
			}
			if perms != nil && !slices.Equal(perms, current) {
				return nil, errors.New("OCM notification cannot represent conflicting WebDAV permissions")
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
	if notice.resourceType == "" {
		outcome, err = client.NotifyLegacyPeer(ctx, hc, notice.endpoint, s.legacyNotification(ctx, kind, sh))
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

func (s *service) updateWithNotification(ctx context.Context, user *userpb.User, req *ocm.UpdateOCMShareRequest, repository share.VersionedRepository) (*ocm.UpdateOCMShareResponse, error) {
	if req.GetRef().GetToken() != "" {
		return &ocm.UpdateOCMShareResponse{Status: status.NewNotFound(ctx, "share does not exist")}, nil
	}
	current, err := s.repo.GetShare(ctx, user, req.Ref)
	if err != nil {
		return shareUpdateError(ctx, err), nil
	}
	noticeCtx, cancel := context.WithTimeout(ctx, s.notifications.timeout)
	defer cancel()

	notice, err := s.prepareNotification(noticeCtx, current)
	if err != nil {
		return &ocm.UpdateOCMShareResponse{Status: status.NewInternal(ctx, err.Error())}, nil
	}

	previous, written, err := repository.UpdateShareWithPrevious(noticeCtx, user, shareIDReference(current), req.Field...)
	if err != nil {
		return shareUpdateError(ctx, err), nil
	}
	var permissions *[]string
	if notice.resourceType != "" {
		perms, err := notificationPermissions(written)
		if err != nil {
			appctx.GetLogger(ctx).Warn().Str("share_id", written.GetId().GetOpaqueId()).Msg(err.Error())
			return finishVersionedShareUpdate(ctx, user, repository, written, previous, client.DeliveryNotSent), nil
		}
		if perms == nil {
			return shareUpdateWarning(ctx, written, "OCM standard notifications cannot convey a Webapp permission change"), nil
		}
		permissions = &perms
	}
	outcome := s.sendNotification(noticeCtx, notice, client.SHARE_CHANGE_PERMISSION, written, permissions)
	return finishVersionedShareUpdate(ctx, user, repository, written, previous, outcome), nil
}
