// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmd

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func addressShare(sender, owner, shareWith string) string {
	return `{"shareWith":"` + shareWith + `","name":"Alice file","providerId":"remote-id","owner":"` + owner + `","sender":"` + sender +
		`","shareType":"user","resourceType":"file","protocol":{"webdav":{"uri":"https://sender.example/dav","sharedSecret":"redact-share-secret","permissions":["read"]}}}`
}

// The sender, the owner and the recipient are all checked as <id>@<host[:port]>
// before the provider is approved or anything is looked up. The id is kept as
// sent; only a bad host is refused.
func TestShareAddressesAreCheckedBeforeAnyLookup(t *testing.T) {
	const sender, owner, recipient = "alice@idp.example@peer.example", "alice@idp.example@peer.example", "recipient@local.example"
	for _, tc := range []struct {
		name                     string
		sender, owner, shareWith string
		message                  string // what the refusal says, "" when the share is accepted
		wantSender               string
	}{
		{name: "plain addresses", sender: sender, owner: owner, shareWith: recipient, wantSender: "alice@idp.example"},
		{name: "mixed case host", sender: "alice@idp.example@Peer.Example:8443", owner: owner, shareWith: recipient, wantSender: "alice@idp.example"},
		{name: "qualified issuer inside the id", sender: "alice@https://idp.example@peer.example", owner: "alice@https://idp.example@peer.example", shareWith: recipient, wantSender: "alice@https://idp.example"},
		{name: "sender host with scheme", sender: "alice@https://peer.example", owner: owner, shareWith: recipient, message: "invalid OCM sender provider"},
		{name: "sender host with slash", sender: "alice@peer.example/", owner: owner, shareWith: recipient, message: "invalid OCM sender provider"},
		{name: "sender port out of range", sender: "alice@peer.example:99999", owner: owner, shareWith: recipient, message: "invalid OCM sender provider"},
		{name: "sender port not a number", sender: "alice@peer.example:abc", owner: owner, shareWith: recipient, message: "invalid OCM sender provider"},
		{name: "sender host with space", sender: "alice@peer example", owner: owner, shareWith: recipient, message: "invalid OCM sender provider"},
		{name: "sender without id", sender: "@peer.example", owner: owner, shareWith: recipient, message: "empty id"},
		{name: "owner host with scheme", sender: sender, owner: "alice@https://peer.example", shareWith: recipient, message: "invalid OCM owner provider"},
		{name: "owner host with path", sender: sender, owner: "alice@peer.example/nextcloud", shareWith: recipient, message: "invalid OCM owner provider"},
		{name: "owner port out of range", sender: sender, owner: "alice@peer.example:70000", shareWith: recipient, message: "invalid OCM owner provider"},
		{name: "owner without provider", sender: sender, owner: "alice@", shareWith: recipient, message: "empty provider"},
		{name: "recipient with scheme as Nextcloud sends it", sender: sender, owner: owner, shareWith: "recipient@https://local.example", message: "invalid OCM recipient provider"},
		{name: "recipient host with slash", sender: sender, owner: owner, shareWith: "recipient@local.example/", message: "invalid OCM recipient provider"},
		{name: "recipient port not a number", sender: sender, owner: owner, shareWith: "recipient@local.example:abc", message: "invalid OCM recipient provider"},
		{name: "recipient without provider", sender: sender, owner: owner, shareWith: "recipient", message: "not in the form"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &inboundGateway{}
			// Unsigned traffic is accepted, as the checks do not depend on the signature mode.
			handler := inboundHandler(t, "shares", g, true, "", nil)
			data := addressShare(tc.sender, tc.owner, tc.shareWith)
			r := httptest.NewRequest(http.MethodPost, "/shares", strings.NewReader(data))
			r.Header.Set("Content-Type", "application/json")
			var logs bytes.Buffer
			logger := zerolog.New(&logs)
			w := httptest.NewRecorder()
			handler(w, r.WithContext(appctx.WithLogger(r.Context(), &logger)))
			require.NotContains(t, w.Body.String(), "redact-")
			require.NotContains(t, logs.String(), "redact-")
			if tc.message == "" {
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				require.Equal(t, tc.wantSender, g.share.GetSender().GetOpaqueId())
				require.Equal(t, tc.wantSender, g.share.GetOwner().GetOpaqueId())
				return
			}
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), tc.message)
			require.Zero(t, g.authorizations.Load(), "the provider was approved for a malformed address")
			require.Zero(t, g.recipientReads, "the recipient was looked up for a malformed address")
			require.Nil(t, g.share)
		})
	}
}
