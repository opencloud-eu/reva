package json_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	ocmprovider "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opencloud-eu/reva/v3/pkg/errtypes"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/provider/authorizer/json"
)

func TestAuthorizer_GetInfoByDomain(t *testing.T) {
	authorizer, err := json.New(map[string]interface{}{
		"providers": "./testdata/providers.json",
	})
	assert.NotNil(t, authorizer)
	assert.Nil(t, err)

	{ // implicit normalizeDomain
		for name, env := range map[string]struct {
			givenDomain    string
			expectedDomain string
			expectedError  error
		}{
			"domain only":                     {givenDomain: "server-one", expectedDomain: "server-one"},
			"domain with port":                {givenDomain: "server-two:9200", expectedDomain: "server-two:9200"},
			"domain only with port in result": {givenDomain: "server-two", expectedDomain: "server-two:9200"},
			"unknown domain":                  {givenDomain: "unknown-domain", expectedError: errtypes.NotFound("unknown-domain")},
			"domain in another case":          {givenDomain: "Server-One", expectedDomain: "server-one"},
			"domain with any port":            {givenDomain: "server-one:9200", expectedDomain: "server-one"},
			"domain with another port":        {givenDomain: "server-two:1234", expectedError: errtypes.NotFound("server-two:1234")},
			"part of a domain":                {givenDomain: "server", expectedError: errtypes.NotFound("server")},
			"domain inside another domain":    {givenDomain: "server-one.attacker.example", expectedError: errtypes.NotFound("server-one.attacker.example")},
			"dot as any character":            {givenDomain: "subxserver.prv", expectedError: errtypes.NotFound("subxserver.prv")},
			"subdomain":                       {givenDomain: "sub.server.prv", expectedDomain: "sub.server.prv"},
			"wildcard":                        {givenDomain: "s1.wild.server.prv", expectedDomain: "s1.wild.server.prv"},
			"wildcard with port":              {givenDomain: "s1.wild.server.prv:443", expectedDomain: "s1.wild.server.prv:443"},
			"exact before wildcard":           {givenDomain: "exact.wild.server.prv", expectedDomain: "exact.wild.server.prv"},
			"below the wildcard label":        {givenDomain: "a.s1.wild.server.prv", expectedError: errtypes.NotFound("a.s1.wild.server.prv")},
			"the wildcard domain itself":      {givenDomain: "wild.server.prv", expectedError: errtypes.NotFound("wild.server.prv")},
			"wildcard for a top level domain": {givenDomain: "example.org", expectedError: errtypes.NotFound("example.org")},
		} {
			t.Run(name, func(t *testing.T) {
				info, err := authorizer.GetInfoByDomain(context.Background(), env.givenDomain)
				assert.ErrorIs(t, err, env.expectedError)
				assert.Equal(t, info.GetDomain(), env.expectedDomain)
			})
		}
	}
}

func TestAuthorizer_IsProviderAllowed(t *testing.T) {
	{ // implicit normalizeDomain
		for name, env := range map[string]struct {
			providerInfo          *ocmprovider.ProviderInfo
			verifyRequestHostname bool
			expectedError         error
		}{
			"not authorized": {
				providerInfo: &ocmprovider.ProviderInfo{
					Domain: "some.unknown.domain",
				},
				expectedError: errtypes.NotFound("some.unknown.domain"),
			},
			"authorized without host name verification": {
				providerInfo: &ocmprovider.ProviderInfo{
					Domain: "server-one",
				},
			},
			"no services and host name verification enabled": {
				providerInfo:          &ocmprovider.ProviderInfo{},
				verifyRequestHostname: true,
				expectedError:         json.ErrNoIP,
			},
			"fails if the domain contains a port": {
				providerInfo: &ocmprovider.ProviderInfo{
					Domain: "server-two",
				},
				expectedError: error(errtypes.NotFound("server-two")),
			},
			"authorized with the configured port": {
				providerInfo: &ocmprovider.ProviderInfo{Domain: "server-two:9200"},
			},
			"fails with another port": {
				providerInfo:  &ocmprovider.ProviderInfo{Domain: "server-two:1234"},
				expectedError: errtypes.NotFound("server-two:1234"),
			},
			"authorized on any port if none is configured": {
				providerInfo: &ocmprovider.ProviderInfo{Domain: "server-one:9200"},
			},
			"fails for a domain inside another domain": {
				providerInfo:  &ocmprovider.ProviderInfo{Domain: "server-one.attacker.example"},
				expectedError: errtypes.NotFound("server-one.attacker.example"),
			},
			"fails if a dot is any character": {
				providerInfo:  &ocmprovider.ProviderInfo{Domain: "server-oneXexample"},
				expectedError: errtypes.NotFound("server-oneXexample"),
			},
			"authorized by a wildcard": {
				providerInfo: &ocmprovider.ProviderInfo{Domain: "s1.wild.server.prv"},
			},
			"fails below the wildcard label": {
				providerInfo:  &ocmprovider.ProviderInfo{Domain: "a.s1.wild.server.prv"},
				expectedError: errtypes.NotFound("a.s1.wild.server.prv"),
			},
			"fails for a wildcard for a top level domain": {
				providerInfo:  &ocmprovider.ProviderInfo{Domain: "example.org"},
				expectedError: errtypes.NotFound("example.org"),
			},
		} {
			t.Run(name, func(t *testing.T) {
				authorizer, err := json.New(map[string]interface{}{
					"providers":               "./testdata/providers.json",
					"verify_request_hostname": env.verifyRequestHostname,
				})
				assert.NotNil(t, authorizer)
				assert.Nil(t, err)

				err = authorizer.IsProviderAllowed(context.Background(), env.providerInfo)
				assert.ErrorIs(t, err, env.expectedError)
			})
		}
	}
}

func TestAuthorizer_GetInfoByDomainWildcard(t *testing.T) {
	providers := filepath.Join(t.TempDir(), "providers.json")
	err := os.WriteFile(providers, []byte(`[{
		"domain": "*.example.org",
		"services": [{
			"endpoint": {"type": {"name": "OCM"}, "path": "https://*.example.org/ocm/"},
			"host": "https://*.example.org"
		}]
	}]`), 0600)
	assert.Nil(t, err)

	authorizer, err := json.New(map[string]interface{}{
		"providers": providers,
	})
	assert.Nil(t, err)

	// every lookup must resolve the wildcard on its own, the first must not
	// overwrite the configured provider for the following ones
	for _, domain := range []string{"one.example.org", "two.example.org", "one.example.org"} {
		info, err := authorizer.GetInfoByDomain(context.Background(), domain)
		require.NoError(t, err)
		assert.Equal(t, domain, info.GetDomain())
		assert.Equal(t, "https://"+domain, info.GetServices()[0].GetHost())
		assert.Equal(t, "https://"+domain+"/ocm/", info.GetServices()[0].GetEndpoint().GetPath())
	}
}
