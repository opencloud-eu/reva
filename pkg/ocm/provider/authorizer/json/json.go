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

package json

import (
	"context"
	"encoding/json"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"

	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	"github.com/pkg/errors"

	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/opencloud-eu/reva/v3/pkg/errtypes"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/provider"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/provider/authorizer/registry"
	"github.com/opencloud-eu/reva/v3/pkg/utils/cfg"
)

func init() {
	registry.Register("json", New)
}

var (
	ErrNoIP = errtypes.NotSupported("No IP provided")
)

// New returns a new authorizer object.
func New(m map[string]interface{}) (provider.Authorizer, error) {
	var c config
	if err := cfg.Decode(m, &c); err != nil {
		return nil, err
	}

	providers := []*ocmprovider.ProviderInfo{}
	f, err := os.ReadFile(c.Providers)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
	} else {
		err = json.Unmarshal(f, &providers)
		if err != nil {
			return nil, err
		}
	}

	a := &authorizer{
		providerIPs: sync.Map{},
		conf:        &c,
	}
	a.providers = a.getOCMProviders(providers)

	return a, nil
}

type config struct {
	Providers             string `mapstructure:"providers"`
	VerifyRequestHostname bool   `mapstructure:"verify_request_hostname"`
}

func (c *config) ApplyTemplates() {
	if c.Providers == "" {
		c.Providers = "/etc/revad/ocm-providers.json"
	}
}

type authorizer struct {
	providers   []*ocmprovider.ProviderInfo
	providerIPs sync.Map
	conf        *config
}

func normalizeDomain(d string) (string, error) {
	var urlString string
	if strings.Contains(d, "://") {
		urlString = d
	} else {
		urlString = "https://" + d
	}

	u, err := url.Parse(urlString)
	if err != nil {
		return "", err
	}

	return u.Host, nil
}

// splitHostPort splits an optional port off a normalized domain.
func splitHostPort(domain string) (host, port string) {
	if h, p, err := net.SplitHostPort(domain); err == nil {
		return h, p
	}
	return domain, ""
}

// matchWildcard reports whether pattern is a wildcard domain like
// "*.example.org" that covers host. The wildcard stands for exactly one
// label: "*.example.org" covers "cloud.example.org", but neither
// "example.org" nor "a.cloud.example.org". It must be followed by at least
// two labels, so "*.org" covers nothing. Only a leading "*." is a wildcard,
// any other "*" is compared as it is.
func matchWildcard(pattern, host string) bool {
	suffix, ok := strings.CutPrefix(pattern, "*.")
	if !ok || !strings.Contains(suffix, ".") {
		return false
	}
	label, rest, ok := strings.Cut(host, ".")
	return ok && label != "" && rest == suffix
}

// matchDomain reports whether the configured domain of a provider matches
// domain, and whether it did so as a wildcard. Domains are compared without
// regard to case. A configured port must match, a configured domain without a
// port matches the host on any port. With portOptional a domain without a port
// also matches a configured domain with one, e.g. "server" matches
// "server:9200": a lookup may leave out the port, a peer that presents itself
// without the configured port may not.
func matchDomain(configured, domain string, portOptional bool) (matched, wildcard bool) {
	configuredHost, configuredPort := splitHostPort(strings.ToLower(configured))
	host, port := splitHostPort(strings.ToLower(domain))
	switch {
	case configuredPort == port:
	case configuredPort == "":
	case port == "" && portOptional:
	default:
		return false, false
	}
	if configuredHost == host {
		return true, false
	}
	if matchWildcard(configuredHost, host) {
		return true, true
	}
	return false, false
}

// findProvider returns the provider configured for the normalized domain, or
// nil, see matchDomain for portOptional. An exact match wins over a wildcard,
// wherever it is in the list. For a wildcard the hosts and paths of the
// services are rewritten to the domain.
func (a *authorizer) findProvider(normalizedDomain string, portOptional bool) *ocmprovider.ProviderInfo {
	var wildcardMatch *ocmprovider.ProviderInfo
	for _, p := range a.providers {
		matched, wildcard := matchDomain(p.Domain, normalizedDomain, portOptional)
		switch {
		case !matched:
		case !wildcard:
			return p
		case wildcardMatch == nil:
			wildcardMatch = p
		}
	}
	if wildcardMatch == nil {
		return nil
	}
	return resolveWildcard(wildcardMatch, normalizedDomain)
}

// resolveWildcard returns a copy of the wildcard provider p with the wildcard
// host replaced by the host of the normalized domain, keeping the ports of the
// configured services.
func resolveWildcard(p *ocmprovider.ProviderInfo, normalizedDomain string) *ocmprovider.ProviderInfo {
	pattern, _ := splitHostPort(p.Domain)
	host, _ := splitHostPort(normalizedDomain)
	services := make([]*ocmprovider.Service, 0, len(p.Services))
	for _, s := range p.Services {
		services = append(services, &ocmprovider.Service{
			Host: strings.ReplaceAll(s.Host, pattern, host),
			Endpoint: &ocmprovider.ServiceEndpoint{
				Type:        s.Endpoint.Type,
				Name:        s.Endpoint.Name,
				Path:        strings.ReplaceAll(s.Endpoint.Path, pattern, host),
				IsMonitored: s.Endpoint.IsMonitored,
				Properties:  s.Endpoint.Properties,
			},
			ApiVersion:          s.ApiVersion,
			AdditionalEndpoints: s.AdditionalEndpoints,
		})
	}
	return &ocmprovider.ProviderInfo{
		Name:         p.Name,
		FullName:     p.FullName,
		Description:  p.Description,
		Organization: p.Organization,
		Domain:       normalizedDomain,
		Homepage:     p.Homepage,
		Email:        p.Email,
		Services:     services,
		Properties:   p.Properties,
	}
}

func (a *authorizer) GetInfoByDomain(_ context.Context, domain string) (*ocmprovider.ProviderInfo, error) {
	normalizedDomain, err := normalizeDomain(domain)
	if err != nil {
		return nil, err
	}
	if p := a.findProvider(normalizedDomain, true); p != nil {
		return p, nil
	}
	return nil, errtypes.NotFound(domain)
}

func (a *authorizer) IsProviderAllowed(ctx context.Context, pi *ocmprovider.ProviderInfo) error {
	log := appctx.GetLogger(ctx)
	normalizedDomain, err := normalizeDomain(pi.Domain)
	if err != nil {
		return err
	}
	var p *ocmprovider.ProviderInfo
	if normalizedDomain != "" {
		if p = a.findProvider(normalizedDomain, false); p == nil {
			return errtypes.NotFound(pi.GetDomain())
		}
	}

	switch {
	case !a.conf.VerifyRequestHostname:
		return nil
	case len(pi.Services) == 0:
		return ErrNoIP
	case p == nil:
		return errtypes.InternalError("json: ocm host not specified for mesh provider")
	}

	log.Debug().Str("domain", normalizedDomain).Str("provider", p.Domain).Msg("verifying the request hostname of the ocm provider")
	ocmHost, err := a.getOCMHost(p)
	if err != nil {
		return err
	}

	var ipList []string
	if hostIPs, ok := a.providerIPs.Load(ocmHost); ok {
		ipList = hostIPs.([]string)
	} else {
		host, _, err := net.SplitHostPort(ocmHost)
		if err != nil {
			return errors.Wrap(err, "json: error looking up client IP")
		}
		addr, err := net.LookupIP(host)
		if err != nil {
			return errors.Wrap(err, "json: error looking up client IP")
		}
		for _, a := range addr {
			ipList = append(ipList, a.String())
		}
		a.providerIPs.Store(ocmHost, ipList)
	}

	for _, ip := range ipList {
		if ip == pi.Services[0].Host {
			return nil
		}
	}
	return errtypes.NotFound("OCM Host")
}

func (a *authorizer) ListAllProviders(ctx context.Context) ([]*ocmprovider.ProviderInfo, error) {
	return a.providers, nil
}

func (a *authorizer) getOCMProviders(providers []*ocmprovider.ProviderInfo) (po []*ocmprovider.ProviderInfo) {
	for _, p := range providers {
		_, err := a.getOCMHost(p)
		if err == nil {
			po = append(po, p)
		}
	}
	return
}

func (a *authorizer) getOCMHost(pi *ocmprovider.ProviderInfo) (string, error) {
	for _, s := range pi.Services {
		if s.Endpoint.Type.Name == "OCM" {
			return s.Host, nil
		}
	}
	return "", errtypes.NotFound("OCM Host")
}
