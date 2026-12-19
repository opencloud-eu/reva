// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package ocmshareprovider

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	user "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invite "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	directory "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	storage "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	types "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/opencloud-eu/reva/v3/internal/http/services/wellknown"
	"github.com/opencloud-eu/reva/v3/pkg/auth/manager/ocmshares"
	"github.com/opencloud-eu/reva/v3/pkg/conversions"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/client"
	jsonrepo "github.com/opencloud-eu/reva/v3/pkg/ocm/share/repository/json"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

const pendingJoin = 10 * time.Second

// pendingConfig describes one outgoing route. A child process can rebuild the
// same service from it.
type pendingConfig struct {
	Name             string
	Signed, Standard bool
	File             string
	Domain           string
	Endpoint         string
	Hold             string
	KeyFile          string
	Timeout          int
}

// pendingPeer records what reaches the peer. Its hold hook runs when an update
// is on its way but no request has left, so an error from it is a definite
// non-send: a failed directory lookup, or a failed TLS handshake.
type pendingPeer struct {
	pendingConfig
	mu       sync.Mutex
	attempts int
	hold     func(attempt int) error
	reply    func(http.ResponseWriter)
	posts    []string
}

func (p *pendingPeer) beforeDispatch() error {
	p.mu.Lock()
	p.attempts++
	attempt, hold := p.attempts, p.hold
	p.mu.Unlock()
	if hold == nil {
		return nil
	}
	return hold(attempt)
}

func (p *pendingPeer) set(hold func(int) error, reply func(http.ResponseWriter)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.attempts, p.hold, p.reply = 0, hold, reply
}

func (p *pendingPeer) received() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string{}, p.posts...)
}

func (p *pendingPeer) notify(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	var notice struct {
		NotificationType string `json:"notificationType"`
	}
	_ = json.Unmarshal(body, &notice)
	kind := notice.NotificationType
	if kind == client.SHARE_CHANGE_PERMISSION {
		kind = "viewer"
		if strings.Contains(string(body), `"write"`) {
			kind = "editor"
		}
	}
	p.mu.Lock()
	p.posts = append(p.posts, kind)
	reply := p.reply
	p.mu.Unlock()
	if reply != nil {
		reply(w)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func forEachPendingRoute(t *testing.T, run func(*testing.T, *pendingPeer)) {
	for _, route := range []pendingConfig{
		{Name: "unsigned", Domain: "peer.example"},
		{Name: "signed legacy", Signed: true},
		{Name: "signed standard", Signed: true, Standard: true},
	} {
		t.Run(route.Name, func(t *testing.T) { run(t, newPendingPeer(t, route)) })
	}
}

func newPendingPeer(t *testing.T, route pendingConfig) *pendingPeer {
	t.Helper()
	p := &pendingPeer{pendingConfig: route}
	p.File = filepath.Join(t.TempDir(), "shares.json")
	p.Timeout = 5
	mux := http.NewServeMux()
	mux.HandleFunc("/ocm/notifications", p.notify)
	mux.HandleFunc("/hold", func(w http.ResponseWriter, _ *http.Request) {
		if err := p.beforeDispatch(); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	delivery := httptest.NewUnstartedServer(mux)
	delivery.Config.ErrorLog = nil
	t.Cleanup(delivery.Close)
	if !route.Signed {
		delivery.Start()
		p.Endpoint, p.Hold = delivery.URL+"/ocm", delivery.URL+"/hold"
		return p
	}

	// Discovery has its own origin, so only deliveries reach the hook.
	delivery.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		return nil, p.beforeDispatch()
	}}
	delivery.StartTLS()
	p.Endpoint = delivery.URL + "/ocm"
	discovery := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		data := wellknown.OcmDiscoveryData{Enabled: true, Endpoint: p.Endpoint}
		if route.Standard {
			data.Capabilities = []string{"notifications"}
		}
		_ = json.NewEncoder(w).Encode(data)
	}))
	t.Cleanup(discovery.Close)
	p.Domain = strings.TrimPrefix(discovery.URL, "https://")
	p.KeyFile = standardKeyFile(t)
	return p
}

// open returns a service with its own repository handle on file.
func (c pendingConfig) open(t *testing.T, file string) (*service, context.Context) {
	t.Helper()
	repo, err := jsonrepo.New(map[string]any{"file": file})
	require.NoError(t, err)
	s := &service{
		conf: &config{WebDAVEndpoint: "https://local.example", ClientTimeout: c.Timeout}, repo: repo,
		client: client.New(&client.Config{Timeout: time.Duration(c.Timeout) * time.Second}),
	}
	var g gateway.GatewayAPIClient
	if c.Signed {
		host := strings.TrimSuffix(strings.TrimPrefix(c.Endpoint, "https://"), "/ocm")
		info := notificationPeer(c.Endpoint).GetProviderInfo()
		info.Domain = c.Domain
		info.Services[0].Host = host
		g = &standardGateway{
			entries: []*directory.ProviderInfo{info},
			stat: func(*storage.StatRequest) *storage.StatResponse {
				return &storage.StatResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, Info: &storage.ResourceInfo{Type: storage.ResourceType_RESOURCE_TYPE_FILE}}
			},
		}
		log := zerolog.Nop()
		s.notifications, err = newNotificationSender(&config{
			ClientInsecure: true, ClientTimeout: c.Timeout, ProviderDomain: "local.example", SigningKey: c.KeyFile,
			HTTPSigPrivatePeers: map[string][]string{c.Domain: {c.Domain, host}},
		}, &log)
		require.NoError(t, err)
	} else {
		g = testNotificationDirectory{resolve: func(ctx context.Context) (*directory.GetInfoByDomainResponse, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Hold, nil)
			if err != nil {
				return nil, err
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return nil, err
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return nil, errors.New("directory unavailable")
			}
			return notificationPeer(c.Endpoint), nil
		}}
	}
	id := fmt.Sprintf("passthrough:///pending-gateway-%p", s)
	s.gatewaySelector = pool.GetSelector("GatewaySelector", id, func(grpc.ClientConnInterface) gateway.GatewayAPIClient { return g })
	t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + id) })
	return s, ctxpkg.ContextSetUser(context.Background(), &user.User{Id: &user.UserId{Idp: "local.example", OpaqueId: "owner"}})
}

func pendingAccess(editor bool) *ocm.AccessMethod {
	role := conversions.NewViewerRole()
	if editor {
		role = conversions.NewFileEditorRole()
	}
	return &ocm.AccessMethod{Term: &ocm.AccessMethod_WebdavOptions{WebdavOptions: &ocm.WebDAVAccessMethod{Permissions: role.CS3ResourcePermissions()}}}
}

func pendingExpiry(hours int) *types.Timestamp {
	return &types.Timestamp{Seconds: uint64(time.Date(2090, 1, 1, hours, 0, 0, 0, time.UTC).Unix())}
}

func (c pendingConfig) store(t *testing.T, s *service, ctx context.Context, resource string, editor bool) *ocm.Share {
	t.Helper()
	owner := ctxpkg.ContextMustGetUser(ctx).GetId()
	created, err := s.repo.StoreShare(ctx, &ocm.Share{
		Owner: owner, Creator: owner, Token: "test-token-" + resource, Name: resource, Mtime: utils.TSNow(),
		ResourceId: &storage.ResourceId{StorageId: "local", SpaceId: "space", OpaqueId: resource},
		Grantee: &storage.Grantee{Type: storage.GranteeType_GRANTEE_TYPE_USER, Id: &storage.Grantee_UserId{
			UserId: &user.UserId{Idp: c.Domain, OpaqueId: "recipient"},
		}},
		Expiration: pendingExpiry(1), AccessMethods: []*ocm.AccessMethod{pendingAccess(editor)},
	})
	require.NoError(t, err)
	return created
}

func pendingKey(sh *ocm.Share) *ocm.ShareReference {
	return &ocm.ShareReference{Spec: &ocm.ShareReference_Key{Key: &ocm.ShareKey{
		Owner: sh.GetOwner(), ResourceId: sh.GetResourceId(), Grantee: sh.GetGrantee(),
	}}}
}

func expiryField(hours int) *ocm.UpdateOCMShareRequest_UpdateField {
	return &ocm.UpdateOCMShareRequest_UpdateField{Field: &ocm.UpdateOCMShareRequest_UpdateField_Expiration{Expiration: pendingExpiry(hours)}}
}

func rightsField(editor bool) *ocm.UpdateOCMShareRequest_UpdateField {
	return &ocm.UpdateOCMShareRequest_UpdateField{Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{AccessMethods: pendingAccess(editor)}}
}

func pendingUpdate(s *service, ctx context.Context, ref *ocm.ShareReference, fields ...*ocm.UpdateOCMShareRequest_UpdateField) rpc.Code {
	res, err := s.UpdateOCMShare(ctx, &ocm.UpdateOCMShareRequest{Ref: ref, Field: fields})
	if err != nil {
		return rpc.Code_CODE_INVALID
	}
	return res.GetStatus().GetCode()
}

func start(run func() rpc.Code) <-chan rpc.Code {
	result := make(chan rpc.Code, 1)
	go func() { result <- run() }()
	return result
}

func join(t *testing.T, writer string, result <-chan rpc.Code) rpc.Code {
	t.Helper()
	select {
	case code := <-result:
		return code
	case <-time.After(pendingJoin):
		t.Fatalf("%s did not finish", writer)
		return rpc.Code_CODE_INVALID
	}
}

// pendingPause stops one delivery attempt until it is released.
type pendingPause struct {
	reached, released chan struct{}
	once              sync.Once
	err               error
}

func newPendingPause(t *testing.T, err error) *pendingPause {
	p := &pendingPause{reached: make(chan struct{}), released: make(chan struct{}), err: err}
	t.Cleanup(p.release)
	return p
}

func (p *pendingPause) release() { p.once.Do(func() { close(p.released) }) }

func (p *pendingPause) hold() error {
	close(p.reached)
	<-p.released
	return p.err
}

func (p *pendingPause) await(t *testing.T) {
	t.Helper()
	select {
	case <-p.reached:
	case <-time.After(pendingJoin):
		t.Fatal("the update did not reach its delivery")
	}
}

type pendingLogin struct {
	gateway.GatewayAPIClient
	s *service
}

func (g pendingLogin) GetOCMShareByToken(ctx context.Context, req *ocm.GetOCMShareByTokenRequest, _ ...grpc.CallOption) (*ocm.GetOCMShareByTokenResponse, error) {
	return g.s.GetOCMShareByToken(ctx, req)
}

func (g pendingLogin) GetAcceptedUser(_ context.Context, req *invite.GetAcceptedUserRequest, _ ...grpc.CallOption) (*invite.GetAcceptedUserResponse, error) {
	return &invite.GetAcceptedUserResponse{Status: &rpc.Status{Code: rpc.Code_CODE_OK}, RemoteUser: &user.User{Id: req.GetRemoteUserId()}}, nil
}

// pendingRole logs in with the real ocmshares manager and returns the issued
// role, or "refused".
func pendingRole(t *testing.T, s *service, sh *ocm.Share) string {
	t.Helper()
	g := &pendingLogin{s: s}
	id := fmt.Sprintf("passthrough:///pending-login-%p", g)
	pool.GetSelector("GatewaySelector", id, func(grpc.ClientConnInterface) gateway.GatewayAPIClient { return g })
	defer pool.RemoveSelector("GatewaySelector" + id)
	manager, err := ocmshares.New(map[string]any{"gatewaysvc": id}, nil)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	principal, scopes, err := manager.Authenticate(ctx, sh.GetId().GetOpaqueId(), sh.GetToken())
	if err != nil {
		require.Nil(t, principal)
		require.Empty(t, scopes)
		return "refused"
	}
	role := utils.ReadPlainFromOpaque(principal.GetOpaque(), "ocm-share-role")
	require.NotEmpty(t, scopes)
	for _, scope := range scopes {
		require.Equal(t, "ROLE_"+strings.ToUpper(role), scope.GetRole().String())
	}
	return role
}

// withoutVersion drops the modification time, which can advance on a restore.
func withoutVersion(sh *ocm.Share) *ocm.Share {
	sh = proto.CloneOf(sh)
	sh.Mtime = nil
	return sh
}

func assertSameGrant(t *testing.T, reader string, want, got *ocm.Share) {
	t.Helper()
	assert.True(t, proto.Equal(withoutVersion(want), withoutVersion(got)), "%s returned rights %v until %v", reader,
		webDAVPermissions(got.GetAccessMethods()[0].GetWebdavOptions().GetPermissions()), got.GetExpiration())
}

// assertOwnerReads checks the owner's reads by ID, by key and by listing.
func assertOwnerReads(t *testing.T, s *service, ctx context.Context, want *ocm.Share) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for reader, ref := range map[string]*ocm.ShareReference{"ID": shareIDReference(want), "key": pendingKey(want)} {
		got, err := s.GetOCMShare(ctx, &ocm.GetOCMShareRequest{Ref: ref})
		require.NoError(t, err)
		if assert.Equal(t, rpc.Code_CODE_OK, got.GetStatus().GetCode(), reader) {
			assertSameGrant(t, reader, want, got.GetShare())
		}
	}
	listed, err := s.ListOCMShares(ctx, &ocm.ListOCMSharesRequest{})
	require.NoError(t, err)
	if assert.Len(t, listed.GetShares(), 1) {
		assertSameGrant(t, "listing", want, listed.GetShares()[0])
	}
}

func assertServed(t *testing.T, s *service, ctx context.Context, want *ocm.Share, role string) {
	t.Helper()
	assertOwnerReads(t, s, ctx, want)
	got, err := s.GetOCMShareByToken(ctx, &ocm.GetOCMShareByTokenRequest{Token: want.GetToken()})
	require.NoError(t, err)
	if assert.Equal(t, rpc.Code_CODE_OK, got.GetStatus().GetCode(), "token") {
		assertSameGrant(t, "token", want, got.GetShare())
	}
	assert.Equal(t, role, pendingRole(t, s, want), "login")
}

func aliasOf(t *testing.T, file string) string {
	t.Helper()
	alias := filepath.Join(t.TempDir(), "alias.json")
	require.NoError(t, os.Symlink(file, alias))
	return alias
}

func TestPermissionNotificationHidesUnsentRights(t *testing.T) {
	t.Run("upgrade", func(t *testing.T) { testUnsentRightsAreHidden(t, false, "viewer") })
	t.Run("downgrade", func(t *testing.T) { testUnsentRightsAreHidden(t, true, "editor") })
}

func testUnsentRightsAreHidden(t *testing.T, editor bool, role string) {
	forEachPendingRoute(t, func(t *testing.T, p *pendingPeer) {
		s, ctx := p.open(t, p.File)
		before := p.store(t, s, ctx, "resource", editor)
		other, _ := p.open(t, aliasOf(t, p.File))
		pause := newPendingPause(t, errors.New("not sent"))
		p.set(func(int) error { return pause.hold() }, nil)

		writer := start(func() rpc.Code {
			return pendingUpdate(s, ctx, shareIDReference(before), rightsField(!editor), expiryField(9))
		})
		pause.await(t)
		for _, reader := range []*service{s, other} {
			assertServed(t, reader, ctx, before, role)
		}
		pause.release()
		require.Equal(t, rpc.Code_CODE_INTERNAL, join(t, "writer", writer))

		reopened, _ := p.open(t, p.File)
		assertServed(t, reopened, ctx, before, role)
		require.Empty(t, p.received())
	})
}

// testBothPendingWritersFail is part of TestPermissionNotificationDoesNotRestoreOverLaterEdit.
func testBothPendingWritersFail(t *testing.T) {
	forEachPendingRoute(t, func(t *testing.T, p *pendingPeer) {
		for _, later := range []string{"first writer resolves first", "second writer resolves first where it can"} {
			t.Run(later, func(t *testing.T) {
				p.File = filepath.Join(t.TempDir(), "shares.json")
				a, ctx := p.open(t, p.File)
				b, _ := p.open(t, aliasOf(t, p.File))
				before := p.store(t, a, ctx, "resource", false)
				posts := len(p.received())
				first, second := newPendingPause(t, errors.New("not sent")), newPendingPause(t, errors.New("not sent"))
				p.set(func(attempt int) error {
					if attempt == 1 {
						return first.hold()
					}
					return second.hold()
				}, nil)

				resultA := start(func() rpc.Code {
					return pendingUpdate(a, ctx, shareIDReference(before), rightsField(true), expiryField(8))
				})
				first.await(t)
				resultB := start(func() rpc.Code {
					return pendingUpdate(b, ctx, pendingKey(before), rightsField(true), expiryField(9))
				})
				blocked := false
				select {
				case <-second.reached:
				case <-time.After(300 * time.Millisecond):
					blocked = true
				}
				var codeA, codeB rpc.Code
				if blocked || later == "first writer resolves first" {
					first.release()
					codeA = join(t, "first writer", resultA)
					second.release()
					codeB = join(t, "second writer", resultB)
				} else {
					second.release()
					codeB = join(t, "second writer", resultB)
					first.release()
					codeA = join(t, "first writer", resultA)
				}
				require.Equal(t, rpc.Code_CODE_INTERNAL, codeA)
				require.Equal(t, rpc.Code_CODE_INTERNAL, codeB)
				reopened, _ := p.open(t, p.File)
				assertServed(t, reopened, ctx, before, "viewer")
				require.Len(t, p.received(), posts)
			})
		}
	})
}

// testPendingWritersAreOrdered is part of TestPermissionNotificationDoesNotRestoreOverLaterEdit.
func testPendingWritersAreOrdered(t *testing.T) {
	notSent := errors.New("not sent")
	for _, tc := range []struct {
		name                 string
		firstErr, secondErr  error
		fields               []*ocm.UpdateOCMShareRequest_UpdateField
		wantFirst, wantAfter rpc.Code
		editor, remove       bool
		hours                int
		posts                []string
		localExpiry          bool
	}{
		{name: "later success", fields: []*ocm.UpdateOCMShareRequest_UpdateField{rightsField(false)},
			wantFirst: rpc.Code_CODE_OK, wantAfter: rpc.Code_CODE_OK, hours: 1, posts: []string{"editor", "viewer"}},
		{name: "later definite failure", secondErr: notSent, fields: []*ocm.UpdateOCMShareRequest_UpdateField{rightsField(false)},
			wantFirst: rpc.Code_CODE_OK, wantAfter: rpc.Code_CODE_INTERNAL, editor: true, hours: 1, posts: []string{"editor"}},
		{name: "same rights after a failure", firstErr: notSent, fields: []*ocm.UpdateOCMShareRequest_UpdateField{rightsField(true)},
			wantFirst: rpc.Code_CODE_INTERNAL, wantAfter: rpc.Code_CODE_OK, editor: true, hours: 1, posts: []string{"editor"}},
		{name: "expiry only after a failure", firstErr: notSent, fields: []*ocm.UpdateOCMShareRequest_UpdateField{expiryField(9)},
			wantFirst: rpc.Code_CODE_INTERNAL, wantAfter: rpc.Code_CODE_OK, hours: 9, posts: []string{"viewer"}, localExpiry: true},
		{name: "deletion", remove: true,
			wantFirst: rpc.Code_CODE_OK, wantAfter: rpc.Code_CODE_OK, posts: []string{"editor", client.SHARE_UNSHARED}},
		{name: "deletion after a failure", firstErr: notSent, remove: true,
			wantFirst: rpc.Code_CODE_INTERNAL, wantAfter: rpc.Code_CODE_OK, posts: []string{client.SHARE_UNSHARED}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachPendingRoute(t, func(t *testing.T, p *pendingPeer) {
				a, ctx := p.open(t, p.File)
				b, _ := p.open(t, aliasOf(t, p.File))
				before := p.store(t, a, ctx, "resource", false)
				pause := newPendingPause(t, tc.firstErr)
				p.set(func(attempt int) error {
					if attempt == 1 {
						return pause.hold()
					}
					return tc.secondErr
				}, nil)
				resultA := start(func() rpc.Code { return pendingUpdate(a, ctx, shareIDReference(before), rightsField(true)) })
				pause.await(t)
				resultB := start(func() rpc.Code {
					if tc.remove {
						res, err := b.RemoveOCMShare(ctx, &ocm.RemoveOCMShareRequest{Ref: pendingKey(before)})
						if err != nil {
							return rpc.Code_CODE_INVALID
						}
						return res.GetStatus().GetCode()
					}
					return pendingUpdate(b, ctx, pendingKey(before), tc.fields...)
				})
				// Never require the second writer to save before releasing the first.
				time.Sleep(300 * time.Millisecond)
				pause.release()
				require.Equal(t, tc.wantFirst, join(t, "first writer", resultA))
				require.Equal(t, tc.wantAfter, join(t, "second writer", resultB))

				posts := tc.posts
				if tc.localExpiry && p.Standard {
					posts = []string{}
				}
				assert.Equal(t, posts, p.received())
				reopened, _ := p.open(t, p.File)
				if tc.remove {
					listed, err := reopened.ListOCMShares(ctx, &ocm.ListOCMSharesRequest{})
					require.NoError(t, err)
					require.Empty(t, listed.GetShares())
					require.Equal(t, "refused", pendingRole(t, reopened, before))
					return
				}
				want, role := proto.CloneOf(before), "viewer"
				want.AccessMethods, want.Expiration = []*ocm.AccessMethod{pendingAccess(tc.editor)}, pendingExpiry(tc.hours)
				if tc.editor {
					role = "editor"
				}
				assertServed(t, reopened, ctx, want, role)
			})
		})
	}
}

func TestPermissionNotificationLetsOtherGrantsProceed(t *testing.T) {
	forEachPendingRoute(t, func(t *testing.T, p *pendingPeer) {
		a, ctx := p.open(t, p.File)
		b, _ := p.open(t, p.File)
		held, free := p.store(t, a, ctx, "held", false), p.store(t, a, ctx, "free", false)
		pause := newPendingPause(t, nil)
		p.set(func(attempt int) error {
			if attempt == 1 {
				return pause.hold()
			}
			return nil
		}, nil)
		resultA := start(func() rpc.Code { return pendingUpdate(a, ctx, shareIDReference(held), rightsField(true)) })
		pause.await(t)
		for _, handle := range []*service{a, b} {
			require.Equal(t, rpc.Code_CODE_OK, join(t, "unrelated writer", start(func() rpc.Code {
				return pendingUpdate(handle, ctx, shareIDReference(free), rightsField(true))
			})))
		}
		pause.release()
		require.Equal(t, rpc.Code_CODE_OK, join(t, "first writer", resultA))
		require.Equal(t, "editor", pendingRole(t, b, held))
		require.Equal(t, "editor", pendingRole(t, b, free))
	})
}

func TestPermissionNotificationBoundsStalledWriter(t *testing.T) {
	forEachPendingRoute(t, func(t *testing.T, p *pendingPeer) {
		p.Timeout = 1
		a, ctx := p.open(t, p.File)
		b, _ := p.open(t, p.File)
		before := p.store(t, a, ctx, "resource", true)
		pause := newPendingPause(t, errors.New("not sent"))
		p.set(func(attempt int) error {
			if attempt == 1 {
				return pause.hold()
			}
			return nil
		}, nil)
		resultA := start(func() rpc.Code {
			return pendingUpdate(a, ctx, shareIDReference(before), rightsField(true), expiryField(8))
		})
		pause.await(t)
		// The first delivery is never released. Its own deadline has to end it.
		select {
		case <-resultA:
		case <-time.After(5 * time.Second):
			t.Fatal("the stalled writer has no deadline")
		}
		require.Equal(t, rpc.Code_CODE_OK, pendingUpdate(b, ctx, shareIDReference(before), rightsField(false), expiryField(9)))
		want := proto.CloneOf(before)
		want.AccessMethods, want.Expiration = []*ocm.AccessMethod{pendingAccess(false)}, pendingExpiry(9)
		assertServed(t, b, ctx, want, "viewer")
	})
}

func TestPermissionNotificationFailedRestoreStaysHidden(t *testing.T) {
	forEachPendingRoute(t, func(t *testing.T, p *pendingPeer) {
		s, ctx := p.open(t, p.File)
		before := p.store(t, s, ctx, "resource", false)
		dir := filepath.Dir(p.File)
		t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
		p.set(func(int) error {
			// The share file cannot be replaced from here on.
			_ = os.Chmod(dir, 0500)
			return errors.New("not sent")
		}, nil)
		require.Equal(t, rpc.Code_CODE_INTERNAL, pendingUpdate(s, ctx, shareIDReference(before), rightsField(true)))
		require.NoError(t, os.Chmod(dir, 0700))
		reopened, _ := p.open(t, p.File)
		for _, reader := range []*service{s, reopened} {
			assertOwnerReads(t, reader, ctx, before)
			require.NotEqual(t, "editor", pendingRole(t, reader, before))
		}
		require.Empty(t, p.received())
	})
}

const pendingChildEnv = "OCM_PENDING_UPDATE_CHILD"

type pendingChild struct {
	Config pendingConfig
	Share  string
	Editor bool
}

// interruptUpdate starts an update of file in a separate process and kills that
// process before or after the peer has read the request.
func interruptUpdate(t *testing.T, p *pendingPeer, file string, sh *ocm.Share, editor, dispatched bool) {
	t.Helper()
	pause := newPendingPause(t, errors.New("not sent"))
	if dispatched {
		p.set(nil, func(http.ResponseWriter) { _ = pause.hold() })
	} else {
		p.set(func(int) error { return pause.hold() }, nil)
	}
	config := p.pendingConfig
	config.File = file
	encoded, err := json.Marshal(pendingChild{Config: config, Share: sh.GetId().GetOpaqueId(), Editor: editor})
	require.NoError(t, err)
	child := exec.Command(os.Args[0], "-test.run=^TestPermissionNotificationInterruptedUpdate$")
	child.Env = append(os.Environ(), pendingChildEnv+"="+string(encoded))
	require.NoError(t, child.Start())
	var once sync.Once
	kill := func() {
		once.Do(func() {
			_ = child.Process.Kill()
			_ = child.Wait()
		})
	}
	t.Cleanup(kill)
	pause.await(t)
	kill()
	pause.release()
	p.set(nil, nil)
}

// TestPermissionNotificationInterruptedUpdate kills a separate process in the
// middle of an update. The outcome is then unknown, whether or not the peer saw
// the request, so a login must not get either version until the owner acts.
func TestPermissionNotificationInterruptedUpdate(t *testing.T) {
	if encoded := os.Getenv(pendingChildEnv); encoded != "" {
		var child pendingChild
		require.NoError(t, json.Unmarshal([]byte(encoded), &child))
		s, ctx := child.Config.open(t, child.Config.File)
		ref := shareIDReference(&ocm.Share{Id: &ocm.ShareId{OpaqueId: child.Share}})
		pendingUpdate(s, ctx, ref, rightsField(child.Editor))
		t.Fatal("the update was not interrupted")
	}
	for _, tc := range []struct {
		name             string
		dispatched, from bool
	}{
		{name: "upgrade before dispatch"},
		{name: "upgrade after dispatch", dispatched: true},
		{name: "downgrade after dispatch", dispatched: true, from: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachPendingRoute(t, func(t *testing.T, p *pendingPeer) {
				p.Timeout = 30
				s, ctx := p.open(t, p.File)
				before := p.store(t, s, ctx, "resource", tc.from)
				interruptUpdate(t, p, p.File, before, !tc.from, tc.dispatched)
				posts := p.received()

				reopened, _ := p.open(t, p.File)
				require.Equal(t, "refused", pendingRole(t, reopened, before), "login after the interruption")
				assertOwnerReads(t, reopened, ctx, before)
				require.Equal(t, posts, p.received(), "an interrupted update must not be sent again")

				// Each repair starts from its own copy of the interrupted file.
				interrupted, err := os.ReadFile(p.File)
				require.NoError(t, err)
				repair := func(name string, run func(*testing.T, *service, string)) {
					t.Run(name, func(t *testing.T) {
						file := filepath.Join(t.TempDir(), "shares.json")
						require.NoError(t, os.WriteFile(file, interrupted, 0600))
						handle, _ := p.open(t, file)
						run(t, handle, file)
					})
				}
				served := func(t *testing.T, s *service, editor bool, hours int) {
					t.Helper()
					want, role := proto.CloneOf(before), "viewer"
					want.AccessMethods, want.Expiration = []*ocm.AccessMethod{pendingAccess(editor)}, pendingExpiry(hours)
					if editor {
						role = "editor"
					}
					assertServed(t, s, ctx, want, role)
				}
				repair("the same rights as before", func(t *testing.T, s *service, _ string) {
					require.Equal(t, rpc.Code_CODE_OK, pendingUpdate(s, ctx, shareIDReference(before), rightsField(tc.from)))
					served(t, s, tc.from, 1)
				})
				repair("the interrupted rights again", func(t *testing.T, s *service, _ string) {
					require.Equal(t, rpc.Code_CODE_OK, pendingUpdate(s, ctx, shareIDReference(before), rightsField(!tc.from)))
					served(t, s, !tc.from, 1)
				})
				repair("an unconfirmed delivery", func(t *testing.T, s *service, _ string) {
					p.set(nil, func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) })
					defer p.set(nil, nil)
					require.Equal(t, rpc.Code_CODE_OK, pendingUpdate(s, ctx, shareIDReference(before), rightsField(!tc.from)))
					served(t, s, !tc.from, 1)
				})
				repair("a definite failure keeps the block", func(t *testing.T, s *service, _ string) {
					p.set(func(int) error { return errors.New("not sent") }, nil)
					defer p.set(nil, nil)
					require.Equal(t, rpc.Code_CODE_INTERNAL, pendingUpdate(s, ctx, shareIDReference(before), rightsField(!tc.from)))
					require.Equal(t, "refused", pendingRole(t, s, before))
					assertOwnerReads(t, s, ctx, before)
				})
				repair("an expiry edit", func(t *testing.T, s *service, _ string) {
					require.Equal(t, rpc.Code_CODE_OK, pendingUpdate(s, ctx, shareIDReference(before), expiryField(9)))
					if !p.Standard {
						// These routes send the stored rights with every edit.
						served(t, s, tc.from, 9)
						return
					}
					want := proto.CloneOf(before)
					want.Expiration = pendingExpiry(9)
					assertOwnerReads(t, s, ctx, want)
					require.Equal(t, "refused", pendingRole(t, s, before), "an edit the peer never sees cannot clear the block")
				})
				repair("a second interruption", func(t *testing.T, _ *service, file string) {
					interruptUpdate(t, p, file, before, !tc.from, false)
					again, _ := p.open(t, file)
					require.Equal(t, "refused", pendingRole(t, again, before))
					assertOwnerReads(t, again, ctx, before)
				})
				repair("deletion", func(t *testing.T, s *service, _ string) {
					res, err := s.RemoveOCMShare(ctx, &ocm.RemoveOCMShareRequest{Ref: shareIDReference(before)})
					require.NoError(t, err)
					require.Equal(t, rpc.Code_CODE_OK, res.GetStatus().GetCode())
					require.Equal(t, "refused", pendingRole(t, s, before))
					listed, err := s.ListOCMShares(ctx, &ocm.ListOCMSharesRequest{})
					require.NoError(t, err)
					require.Empty(t, listed.GetShares())
				})
			})
		})
	}
}
