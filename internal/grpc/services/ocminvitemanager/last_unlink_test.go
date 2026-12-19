// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocminvitemanager

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/auth/scope"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/invite"
	invitejson "github.com/opencloud-eu/reva/v3/pkg/ocm/invite/repository/json"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/invite/repository/memory"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// removalPeer records the target of every signed contact removal it receives.
type removalPeer struct {
	domain  string
	mu      sync.Mutex
	targets []string
}

func (p *removalPeer) received() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.targets...)
}

func newRemovalPeer(t *testing.T) *removalPeer {
	t.Helper()
	p := &removalPeer{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/ocm":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"enabled": true, "endPoint": "https://" + r.Host + "/ocm", "capabilities": []string{"http-sig", "notifications"},
			})
		case "/ocm/notifications":
			body, _ := io.ReadAll(r.Body)
			var notice struct {
				Notification struct {
					User struct {
						TargetUserID string `json:"targetUserId"`
					} `json:"user"`
				} `json:"notification"`
			}
			_ = json.Unmarshal(body, &notice)
			p.mu.Lock()
			p.targets = append(p.targets, notice.Notification.User.TargetUserID)
			p.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600))
	t.Setenv("SSL_CERT_FILE", ca)
	p.domain = strings.TrimPrefix(server.URL, "https://")
	return p
}

// reinviteAfterRemoval stores the contact again once the repository has removed it,
// as an invitation accepted between the unlink and its notice would.
type reinviteAfterRemoval struct {
	invite.Repository
	verified invite.VerifiedContactRepository
	owner    *userpb.UserId
	again    *userpb.User
}

func (f reinviteAfterRemoval) DeleteVerifiedRemoteUser(ctx context.Context, owner, actor *userpb.UserId, options invite.ContactRemovalOptions) (*invite.RemoteUserRemoval, error) {
	receipt, err := f.verified.DeleteVerifiedRemoteUser(ctx, owner, actor, options)
	if err == nil && receipt.Changed {
		err = f.Repository.AddRemoteUser(ctx, f.owner, f.again)
	}
	return receipt, err
}

func TestContactRemovalNoticeWaitsForLastUnlink(t *testing.T) {
	keyFile := inviteSigningKeyFile(t)
	scopes, err := scope.AddOwnerScope(nil)
	require.NoError(t, err)
	owner := &userpb.UserId{OpaqueId: "owner", Idp: "owner-directory", TenantId: "tenant", Type: userpb.UserType_USER_TYPE_PRIMARY}

	for _, scenario := range []string{"two spellings of one contact", "same ID at another provider", "re-invite before the notice"} {
		for _, driver := range []string{"memory", "json"} {
			t.Run(scenario+"/"+driver, func(t *testing.T) {
				peer := newRemovalPeer(t)
				file := filepath.Join(t.TempDir(), "invites.json")
				gatewayID := "passthrough:///" + t.Name()
				pool.GetSelector("GatewaySelector", gatewayID, func(grpc.ClientConnInterface) gateway.GatewayAPIClient {
					return &contactDirectory{}
				})
				t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + gatewayID) })
				log := zerolog.Nop()
				instance, err := New(map[string]any{
					"driver": "json", "gatewaysvc": gatewayID, "provider_domain": "local.example:8443",
					"signing_key": keyFile, "ocm_timeout": 5,
					"http_sig_private_peers": map[string][]string{peer.domain: {peer.domain}},
					"drivers":                map[string]any{"json": map[string]any{"file": file}},
				}, nil, &log)
				require.NoError(t, err)
				m := instance.(*service)
				if driver == "memory" {
					repo, err := memory.New(nil)
					require.NoError(t, err)
					m.repo = repo
				}
				reopen := func(t *testing.T) {
					t.Helper()
					if driver == "json" {
						repo, err := invitejson.New(map[string]any{"file": file})
						require.NoError(t, err)
						m.repo = repo
					}
				}
				ctx := ctxpkg.ContextSetUser(t.Context(), &userpb.User{Id: owner})
				ctx = ctxpkg.ContextSetScopes(ctxpkg.ContextSetToken(ctx, "local-test-token"), scopes)
				unlink := func(opaque string) {
					t.Helper()
					res, err := m.DeleteAcceptedUser(ctx, &invitepb.DeleteAcceptedUserRequest{
						RemoteUserId: &userpb.UserId{OpaqueId: opaque, Idp: peer.domain, Type: userpb.UserType_USER_TYPE_FEDERATED},
					})
					require.NoError(t, err)
					require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode(), res.GetStatus().GetMessage())
					reopen(t)
				}
				contacts := func() int {
					t.Helper()
					found, err := m.repo.FindRemoteUsers(t.Context(), owner, "")
					require.NoError(t, err)
					return len(found)
				}

				if scenario == "two spellings of one contact" {
					short := &userpb.UserId{OpaqueId: "actor", Idp: "https://" + peer.domain + "/ocm"}
					qualified := &userpb.UserId{OpaqueId: "actor@" + peer.domain, Idp: peer.domain}
					require.NoError(t, m.repo.AddRemoteUser(ctx, owner, &userpb.User{Id: short}))
					require.NoError(t, m.repo.AddRemoteUser(ctx, owner, &userpb.User{Id: qualified}))
					reopen(t)
					unlink("actor")
					require.Equal(t, 1, contacts(), "the other spelling stays")
					require.Empty(t, peer.received(), "the contact is still linked under its other spelling")
					unlink("actor@" + peer.domain)
					require.Zero(t, contacts())
					require.Len(t, peer.received(), 1, "one notice, for the last unlink")
					unlink("actor@" + peer.domain)
					require.Len(t, peer.received(), 1, "a repeated unlink sends nothing")
					return
				}

				if scenario == "same ID at another provider" {
					require.NoError(t, m.repo.AddRemoteUser(ctx, owner, &userpb.User{Id: &userpb.UserId{OpaqueId: "actor", Idp: peer.domain}}))
					require.NoError(t, m.repo.AddRemoteUser(ctx, owner, &userpb.User{Id: &userpb.UserId{OpaqueId: "actor", Idp: "other.example"}}))
					reopen(t)
					unlink("actor")
					require.Equal(t, 1, contacts(), "the contact at the other provider stays")
					require.Len(t, peer.received(), 1, "another provider's contact does not keep this one linked")
					return
				}

				{
					before := len(peer.received())
					actor := &userpb.User{Id: &userpb.UserId{OpaqueId: "again", Idp: peer.domain}}
					require.NoError(t, m.repo.AddRemoteUser(ctx, owner, actor))
					reopen(t)
					m.repo = reinviteAfterRemoval{
						Repository: m.repo, verified: m.repo.(invite.VerifiedContactRepository), owner: owner, again: actor,
					}
					unlink("again")
					require.Equal(t, 1, contacts(), "the contact was invited again")
					require.Len(t, peer.received(), before, "a notice would remove the new contact at the peer")
				}
			})
		}
	}
}
