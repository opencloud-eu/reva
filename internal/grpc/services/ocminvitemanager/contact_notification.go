// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocminvitemanager

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/opencloud-eu/reva/v3/pkg/errtypes"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/client"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/httpsig"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/invite"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/notification"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/notification/peer"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/providerdomain"
	ocmuser "github.com/opencloud-eu/reva/v3/pkg/ocm/user"
	"google.golang.org/protobuf/proto"
)

const defaultContactTimeout = 5 * time.Second

type contactNotifier struct {
	local   string
	timeout time.Duration
	key     *httpsig.Key
	peers   *peer.Client
}

func newContactNotifier(c *config, key *httpsig.Key) (*contactNotifier, error) {
	if key == nil {
		return nil, nil
	}
	local, err := providerdomain.CanonicalOCMHost(c.ProviderDomain)
	if err != nil {
		return nil, errors.New("ocminvitemanager.signing_key requires a valid provider_domain")
	}
	if _, err := peer.ParseURL("https://" + local); err != nil {
		return nil, errors.New("ocminvitemanager.signing_key requires a valid provider_domain")
	}
	timeout := time.Duration(c.OCMClientTimeout) * time.Second
	if timeout <= 0 {
		timeout = defaultContactTimeout
	}
	peers, err := peer.New(false, timeout, c.HTTPSigPrivatePeers)
	if err != nil {
		return nil, err
	}
	return &contactNotifier{local: local, timeout: timeout, key: key, peers: peers}, nil
}

func (s *service) deleteLocalContact(ctx context.Context, owner, actor *userpb.UserId) error {
	remover, ok := s.repo.(invite.VerifiedContactRepository)
	if !ok {
		if s.contactNotifier == nil {
			return s.repo.DeleteRemoteUser(ctx, owner, actor)
		}
		return errtypes.NotSupported("contact repository cannot verify an exact removal")
	}
	timeout := defaultContactTimeout
	options := invite.ContactRemovalOptions{}
	if s.contactNotifier != nil {
		timeout = s.contactNotifier.timeout
		options.CheckUnboundOwner = func() error {
			checkCtx, cancel := context.WithTimeout(ctx, s.contactNotifier.timeout)
			defer cancel()
			resolved, err := s.resolveHistoricalOwner(checkCtx, owner.GetOpaqueId())
			if err != nil || !proto.Equal(resolved, owner) {
				return invite.ErrContactIdentityConflict
			}
			return nil
		}
	}
	if s.gatewaySelector != nil {
		options.ResolveLocalOwner = func() (*userpb.UserId, error) {
			lookupCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			resolved, err := s.getUserInfo(lookupCtx, proto.CloneOf(owner))
			if err != nil {
				return nil, err
			}
			return resolved.GetId(), nil
		}
	}
	receipt, err := remover.DeleteVerifiedRemoteUser(ctx, owner, actor, options)
	if err != nil || receipt == nil || !receipt.Changed || s.contactNotifier == nil {
		return err
	}

	noticeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.contactNotifier.timeout)
	defer cancel()
	// The peer is told once the contact is gone, not while another spelling
	// of it remains or after it was invited again.
	if s.contactStillLinked(noticeCtx, receipt) {
		return nil
	}
	if err := s.notifyContactRemoval(noticeCtx, receipt); err != nil {
		domain, _ := invite.ContactProvider(receipt.RemoteUser.GetIdp())
		appctx.GetLogger(ctx).Warn().Err(err).Str("peer", domain).Msg("could not notify peer after local contact removal")
	}
	return nil
}

// contactStillLinked reports whether the owner still has the removed contact
// at the same provider, under the same or an aliased ID, as ContactIndex would
// match it. When that cannot be read the notice goes out as before.
func (s *service) contactStillLinked(ctx context.Context, receipt *invite.RemoteUserRemoval) bool {
	removed := receipt.RemoteUser
	host, err := invite.ContactProvider(removed.GetIdp())
	if err != nil {
		return false
	}
	contacts, err := s.repo.FindRemoteUsers(ctx, receipt.Initiator, "")
	if err != nil {
		return false
	}
	return slices.ContainsFunc(contacts, func(u *userpb.User) bool {
		id := u.GetId()
		other, err := invite.ContactProvider(id.GetIdp())
		return err == nil && other == host && (id.GetOpaqueId() == removed.GetOpaqueId() ||
			invite.ContactAlias(id.GetOpaqueId(), removed.GetOpaqueId(), host) ||
			invite.ContactAlias(removed.GetOpaqueId(), id.GetOpaqueId(), host))
	})
}

func (s *service) notifyContactRemoval(ctx context.Context, receipt *invite.RemoteUserRemoval) error {
	owner, remote := receipt.Initiator, receipt.RemoteUser
	if err := invite.ValidateContact(owner, remote); err != nil {
		return err
	}

	notifier := s.contactNotifier
	domain, err := invite.ContactProvider(remote.GetIdp())
	if err != nil || domain == notifier.local {
		return errors.New("contact has no verified remote provider")
	}
	discovery, err := notifier.peers.Discover(ctx, domain)
	if err != nil {
		return fmt.Errorf("could not discover the OCM contact peer over HTTPS: %w", err)
	}
	if !slices.Contains(discovery.Capabilities, "notifications") {
		return errors.New("OCM peer does not advertise notifications")
	}
	directory, err := s.gatewaySelector.Next()
	if err != nil {
		return fmt.Errorf("could not contact the OCM provider directory: %w", err)
	}
	endpoint, err := notifier.peers.Endpoint(ctx, domain, discovery.Endpoint, directory)
	if err != nil {
		return fmt.Errorf("OCM peer advertised an unauthorized notification endpoint: %w", err)
	}

	// The local OCM authority already qualifies the owner when its IdP
	// is the same server. An unrelated IdP is part of the advertised ID.
	actor := ocmuser.FormatOCMUser(owner)
	if invite.ContactAlias(actor, owner.GetOpaqueId(), notifier.local) {
		actor = owner.GetOpaqueId()
	}
	hc := notifier.peers.HTTPClient(domain)
	defer hc.CloseIdleConnections()
	_, err = client.NotifySignedPeer(ctx, hc, endpoint, notifier.key, client.StandardNotification{
		NotificationType: notification.ContactRemoved,
		SenderDomain:     notifier.local,
		ShareType:        "user",
		Notification: client.StandardNotificationPayload{User: &client.StandardNotificationUser{
			UserID:       actor + "@" + notifier.local,
			TargetUserID: remote.GetOpaqueId() + "@" + domain,
		}},
	})
	return err
}
