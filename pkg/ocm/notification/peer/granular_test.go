// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package peer

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDiscoveryReportsFileGranularPermissions(t *testing.T) {
	const flag = `"granular-permissions": true`
	for _, tc := range []struct {
		name          string
		resourceTypes string
		want          bool
	}{
		{"flag on the file WebDAV receiver", `[{"name":"file","protocols":{"webdav-receive":{"uri":"absolute",` + flag + `}}}]`, true},
		{"mixed protocol values as in the spec example", `[{"name":"file","protocols":{"webdav":"/dav/","webdav-receive":{` + flag + `},"webapp":{},"talk":"/spreed/"}},{"name":"folder","protocols":{"webdav":"/dav/"}}]`, true},
		{"flag on the second entry", `[{"name":"folder","protocols":{"webdav":"/dav/"}},{"name":"file","protocols":{"webdav-receive":{` + flag + `}}}]`, true},
		{"flag absent", `[{"name":"file","protocols":{"webdav-receive":{"uri":"absolute"}}}]`, false},
		{"flag false", `[{"name":"file","protocols":{"webdav-receive":{"granular-permissions":false}}}]`, false},
		{"flag as a string", `[{"name":"file","protocols":{"webdav-receive":{"granular-permissions":"true"}}}]`, false},
		{"flag as a number", `[{"name":"file","protocols":{"webdav-receive":{"granular-permissions":1}}}]`, false},
		{"flag only for folders", `[{"name":"file","protocols":{"webdav-receive":{"uri":"absolute"}}},{"name":"folder","protocols":{"webdav-receive":{` + flag + `}}}]`, false},
		{"flag only for the web app receiver", `[{"name":"file","protocols":{"webdav-receive":{"uri":"absolute"},"webapp-receive":{` + flag + `}}}]`, false},
		{"flag on the sending side protocol", `[{"name":"file","protocols":{"webdav":{` + flag + `}}}]`, false},
		{"flag on an unrelated resource type", `[{"name":"calendar","protocols":{"webdav-receive":{` + flag + `}}}]`, false},
		{"receiver value is not an object", `[{"name":"file","protocols":{"webdav-receive":"yes"}}]`, false},
		{"no resource types", `[]`, false},
		{"resource types missing", ``, false},
		{"resource types not a list", `{"name":"file"}`, false},
		{"resource type name is not a string", `[{"name":1,"protocols":{"webdav-receive":{` + flag + `}}}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, r *http.Request) {
				body := `{"enabled":true,"endPoint":"https://` + r.Host + `/ocm","capabilities":["notifications"]`
				if tc.resourceTypes != "" {
					body += `,"resourceTypes":` + tc.resourceTypes
				}
				_, _ = io.WriteString(w, body+`}`)
			})
			server := httptest.NewTLSServer(mux)
			defer server.Close()
			domain := strings.TrimPrefix(server.URL, "https://")
			c, err := New(true, time.Second, map[string][]string{domain: {domain}})
			require.NoError(t, err)

			metadata, err := c.Discover(t.Context(), domain)
			require.NoError(t, err, "unexpected resource type values must not break notification discovery")
			require.Equal(t, tc.want, metadata.FileGranularPermissions())
		})
	}
}
