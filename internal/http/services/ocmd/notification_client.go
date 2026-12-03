// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/opencloud-eu/reva/v3/internal/http/services/wellknown"
	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/providerdomain"
	"google.golang.org/grpc"
)

const notificationFetchTimeout = 5 * time.Second

var errNotificationDestination = errors.New("invalid OCM notification destination")

type notificationProviderLookup interface {
	ListAllProviders(context.Context, *ocmprovider.ListAllProvidersRequest, ...grpc.CallOption) (*ocmprovider.ListAllProvidersResponse, error)
}

type notificationClient struct {
	insecure     bool
	privatePeers map[string][]netip.AddrPort
}

func parseNotificationURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || strings.Contains(raw, "#") ||
		strings.HasSuffix(u.Host, ":") {
		return nil, errNotificationDestination
	}
	if _, err := providerdomain.CanonicalOCMHost(u.Host); err != nil {
		return nil, errNotificationDestination
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, errNotificationDestination
		}
	}
	return u, nil
}

func (c notificationClient) jwks(ctx context.Context, sender string, providers notificationProviderLookup) ([]byte, error) {
	discoveryURL, err := parseNotificationURL("https://" + sender + "/.well-known/ocm")
	if err != nil {
		return nil, err
	}
	data, err := c.get(ctx, discoveryURL, c.privatePeers[sender])
	if err != nil {
		return nil, err
	}
	var discovery wellknown.OcmDiscoveryData
	if err := json.Unmarshal(data, &discovery); err != nil || !discovery.Enabled {
		return nil, errors.New("invalid OCM discovery response")
	}
	target, private, err := c.jwksTarget(ctx, sender, discovery, providers)
	if err != nil {
		return nil, err
	}
	return c.get(ctx, target, private)
}

func (c notificationClient) jwksTarget(ctx context.Context, sender string, discovery wellknown.OcmDiscoveryData, providers notificationProviderLookup) (*url.URL, []netip.AddrPort, error) {
	target, err := parseNotificationURL(discovery.JWKSURI)
	if err != nil {
		return nil, nil, err
	}

	authority, _ := providerdomain.CanonicalOCMHost(target.Host)
	if authority == sender {
		return target, c.privatePeers[sender], nil
	}

	// ListAllProviders is already available to unauthenticated OCM requests.
	// Use exact entries from the configured directory to authorize an alternate host.
	info, err := providers.ListAllProviders(ctx, &ocmprovider.ListAllProvidersRequest{})
	if err == nil && info.GetStatus().GetCode() == rpc.Code_CODE_OK {
		for _, provider := range info.GetProviders() {
			if !strings.EqualFold(provider.GetDomain(), sender) {
				continue
			}
			for _, service := range provider.GetServices() {
				if host, err := providerdomain.CanonicalOCMHost(service.GetHost()); err == nil && host == authority {
					return target, c.privatePeers[sender], nil
				}
			}
		}
	}

	if endpoint, err := parseNotificationURL(discovery.Endpoint); err == nil && strings.EqualFold(endpoint.Host, target.Host) {
		// Discovery may authorize a public origin only. Private destinations
		// require a locally configured provider authority and address.
		return target, nil, nil
	}
	appctx.GetLogger(ctx).Warn().Str("host", authority).Msg("OCM JWKS host is outside the provider allowlist")
	return nil, nil, errNotificationDestination
}

func (c notificationClient) get(ctx context.Context, endpoint *url.URL, private []netip.AddrPort) ([]byte, error) {
	transport := newOCMTransport(c.insecure)
	defer transport.CloseIdleConnections()
	transport.Proxy = nil
	// A custom default transport may define a TLS dialer that bypasses DialContext.
	transport.DialTLSContext = nil
	transport.DialTLS = nil //nolint:staticcheck // A cloned transport can still use the legacy custom TLS dialer.
	dialer := net.Dialer{
		Timeout: notificationFetchTimeout,
		Control: func(_, address string, _ syscall.RawConn) error {
			return checkNotificationAddress(address, private)
		},
	}
	transport.DialContext = dialer.DialContext
	client := &http.Client{
		Transport:     transport,
		Timeout:       notificationFetchTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, errNotificationDestination
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("OCM notification metadata request failed")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxNotificationBytes+1))
	if err != nil || len(data) > maxNotificationBytes {
		return nil, errors.New("invalid OCM notification metadata size")
	}
	return data, nil
}

func checkNotificationAddress(address string, private []netip.AddrPort) error {
	socket, err := netip.ParseAddrPort(address)
	if err != nil || socket.Addr().Zone() != "" {
		return errNotificationDestination
	}
	ip := socket.Addr().Unmap()
	if slices.Contains(private, netip.AddrPortFrom(ip, socket.Port())) ||
		(ip.IsGlobalUnicast() && isPublicIP(ip.AsSlice())) {
		return nil
	}
	return errNotificationDestination
}
