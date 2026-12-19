// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	user "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invite "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	directory "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	storage "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/opencloud-eu/reva/v3/internal/http/services/datagateway"
	"github.com/opencloud-eu/reva/v3/internal/http/services/wellknown"
	"github.com/opencloud-eu/reva/v3/pkg/conversions"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	ocmclient "github.com/opencloud-eu/reva/v3/pkg/ocm/client"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/httpsig"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/share"
	ocmuser "github.com/opencloud-eu/reva/v3/pkg/ocm/user"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/opencloud-eu/reva/v3/pkg/rhttp"
	"github.com/opencloud-eu/reva/v3/pkg/token/manager/jwt"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/studio-b12/gowebdav"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const signedInvitePath = "/ocm/invite-accepted"
const signedSharesPath = "/ocm/shares"
const signedDiscoveryPath = "/.well-known/ocm"
const signedNotificationsPath = "/ocm/notifications"
const signedJWKSPath = "/.well-known/jwks.json"
const signedMoveTarget = "file-editor-move.txt"
const signedCollection = "file-editor-collection"

type signedOCMPeer struct {
	name      string
	daemon    *Revad
	gateway   gateway.GatewayAPIClient
	storage   storage.ProviderAPIClient
	public    storage.ProviderAPIClient
	owner     *user.User
	ctx       context.Context
	transport http.RoundTripper
}

func (p signedOCMPeer) origin() string {
	return "https://" + p.daemon.ExtraAddress
}

var _ = Describe("ocm share signed notifications", Label("ocm-signed-notifications"), func() {
	It("updates and withdraws a grant in both directions between independent revad peers", func() {
		a, b := startSignedOCMPeers()
		for _, pair := range [][2]signedOCMPeer{{a, b}, {b, a}} {
			issuer, receiver := pair[0], pair[1]
			By(issuer.name + " sending a folder Editor snapshot to " + receiver.name)
			folder, sent, received := createSignedOCMShare(issuer, receiver, "signed-folder", true)
			editor := conversions.NewEditorRole().CS3ResourcePermissions()
			viewer := conversions.NewViewerRole().CS3ResourcePermissions()
			requireSignedGrant(issuer, receiver, sent, received, viewer, viewer)

			checkPost := recordSignedPost(issuer, receiver, signedNotificationsPath, http.StatusCreated)
			response := updateSignedOCMShare(issuer, sent, editor)
			Expect(utils.ReadPlainFromOpaque(response.GetOpaque(), ocmclient.NotificationWarningKey)).To(BeEmpty())
			remote := requireSignedGrant(issuer, receiver, sent, received, editor, editor)
			checkPost()

			By("using the shared credential to upload as a folder Editor")
			dav := newWebDAVClient(remote.GetProtocols()[0].GetWebdavOptions())
			dav.SetTransport(issuer.transport)
			Expect(dav.Write("editor-created.txt", []byte("signed notification test"), 0)).To(Succeed())
			info, err := stat(issuer.ctx, issuer.gateway, &storage.Reference{Path: path.Join(folder.Path, "editor-created.txt")})
			Expect(err).NotTo(HaveOccurred())
			Expect(info.GetSize()).To(Equal(uint64(len("signed notification test"))))

			By("downgrading to Viewer and refusing an upload with the same shared credential")
			response = updateSignedOCMShare(issuer, sent, viewer)
			Expect(utils.ReadPlainFromOpaque(response.GetOpaque(), ocmclient.NotificationWarningKey)).To(BeEmpty())
			requireSignedGrant(issuer, receiver, sent, received, viewer, viewer)
			denied := dav.Write("viewer-must-not-create.txt", []byte("unexpected"), 0)
			var statusErr gowebdav.StatusError
			Expect(errors.As(denied, &statusErr)).To(BeTrue(), "viewer upload should receive an HTTP refusal")
			Expect(statusErr.Status).To(BeElementOf(http.StatusForbidden, http.StatusNotFound))
			result, err := issuer.gateway.Stat(issuer.ctx, &storage.StatRequest{Ref: &storage.Reference{Path: path.Join(folder.Path, "viewer-must-not-create.txt")}})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.GetStatus().GetCode()).To(Equal(rpc.Code_CODE_NOT_FOUND))

			By("using a folder Editor grant as the authorized control for move, delete and collection creation")
			updateSignedOCMShare(issuer, sent, editor)
			control := requireSignedGrant(issuer, receiver, sent, received, editor, editor).GetProtocols()[0].GetWebdavOptions()
			source := signedDAVJoin(control.GetUri(), "editor-created.txt")
			destination := signedDAVJoin(control.GetUri(), signedMoveTarget)
			moved := &storage.Reference{Path: path.Join(folder.Path, signedMoveTarget)}
			status := signedDAVRequest(issuer, control, "MOVE", source, destination, "")
			Expect(status).To(Equal(http.StatusCreated))
			Expect(signedOwnerContent(issuer, moved)).To(Equal("signed notification test"))
			requireSignedOwnerAbsent(issuer, &storage.Reference{Path: path.Join(folder.Path, "editor-created.txt")})
			status = signedDAVRequest(issuer, control, "MOVE", destination, source, "")
			Expect(status).To(Equal(http.StatusCreated))
			Expect(signedOwnerContent(issuer, &storage.Reference{Path: path.Join(folder.Path, "editor-created.txt")})).To(Equal("signed notification test"))
			requireSignedOwnerAbsent(issuer, moved)
			collection := signedDAVJoin(control.GetUri(), signedCollection)
			status = signedDAVRequest(issuer, control, "MKCOL", collection, "", "")
			Expect(status).To(Equal(http.StatusCreated))
			collectionRef := &storage.Reference{Path: path.Join(folder.Path, signedCollection)}
			info, err = stat(issuer.ctx, issuer.gateway, collectionRef)
			Expect(err).NotTo(HaveOccurred())
			Expect(info.GetType()).To(Equal(storage.ResourceType_RESOURCE_TYPE_CONTAINER))
			status = signedDAVRequest(issuer, control, http.MethodDelete, collection, "", "")
			Expect(status).To(Equal(http.StatusNoContent))
			requireSignedOwnerAbsent(issuer, collectionRef)

			By("withdrawing the folder grant and invalidating new authentication")
			withdrawSignedOCMShare(issuer, receiver, sent, received)

			By(issuer.name + " sending a File Editor snapshot to " + receiver.name)
			proveSignedFileEditor(issuer, receiver)
		}
	})

	It("rejects a signature from a key the issuer does not publish", func() {
		issuer, receiver := startSignedOCMPeers()
		_, sent, received := createSignedOCMShare(issuer, receiver, "wrong-key-folder", true)
		viewer := conversions.NewViewerRole().CS3ResourcePermissions()
		editor := conversions.NewEditorRole().CS3ResourcePermissions()
		before := requireSignedGrant(issuer, receiver, sent, received, viewer, viewer)
		published, err := httpsig.LoadKey(filepath.Join(issuer.daemon.TmpRoot, "ocm.key"))
		Expect(err).NotTo(HaveOccurred())
		_, _, wrongPEM := signedEd25519Key()
		wrongPath := filepath.Join(GinkgoT().TempDir(), "unpublished.key")
		Expect(os.WriteFile(wrongPath, []byte(wrongPEM), 0600)).To(Succeed())
		wrong, err := httpsig.LoadKey(wrongPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(wrong.ID).NotTo(Equal(published.ID))

		permissions := []string{"read", "write"}
		notice := ocmclient.StandardNotification{
			NotificationType: ocmclient.SHARE_CHANGE_PERMISSION,
			SenderDomain:     issuer.daemon.ExtraAddress,
			ResourceType:     "folder",
			ShareType:        "user",
			Notification: ocmclient.StandardNotificationPayload{
				File: ocmclient.StandardNotificationFile{ProviderID: sent.GetId().GetOpaqueId(), Permissions: &permissions},
			},
		}
		endpoint, err := url.Parse(receiver.origin() + "/ocm")
		Expect(err).NotTo(HaveOccurred())
		hc := &http.Client{Transport: receiver.transport, Timeout: 5 * time.Second}

		By("rejecting the notification signed with the unpublished key")
		checkRejected := recordSignedPost(issuer, receiver, signedNotificationsPath, http.StatusUnauthorized)
		outcome, err := ocmclient.NotifySignedPeer(issuer.ctx, hc, endpoint, wrong, notice)
		Expect(err).To(MatchError(ocmclient.ErrServiceNotTrusted))
		Expect(outcome).To(Equal(ocmclient.DeliveryUnknown))
		checkRejected()
		after := requireSignedGrant(issuer, receiver, sent, received, viewer, viewer)
		Expect(proto.Equal(before, after)).To(BeTrue(), "a rejected signature must leave the entire received record unchanged")

		By("applying the same notification signed with the published key")
		checkAccepted := recordSignedPost(issuer, receiver, signedNotificationsPath, http.StatusCreated)
		outcome, err = ocmclient.NotifySignedPeer(issuer.ctx, hc, endpoint, published, notice)
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(ocmclient.DeliveryDelivered))
		checkAccepted()
		requireSignedGrant(issuer, receiver, sent, received, viewer, editor)
	})
})

func signedRPCOK[T interface{ GetStatus() *rpc.Status }](reply T, err error) T {
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	ExpectWithOffset(1, reply.GetStatus().GetCode()).To(Equal(rpc.Code_CODE_OK), reply.GetStatus().GetMessage())
	return reply
}

func signedEd25519Key() (ed25519.PublicKey, ed25519.PrivateKey, string) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	der, err := x509.MarshalPKCS8PrivateKey(private)
	Expect(err).NotTo(HaveOccurred())
	return public, private, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func signedPeerCertificate(serial int64) (string, string) {
	public, private, key := signedEd25519Key()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	Expect(err).NotTo(HaveOccurred())
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), key
}

func startSignedOCMPeers() (signedOCMPeer, signedOCMPeer) {
	var configs []RevadConfig
	var authorities string
	for i, name := range []string{"signed-a", "signed-b"} {
		cert, tlsKey := signedPeerCertificate(int64(i + 1))
		authorities += cert
		_, _, publishedKey := signedEd25519Key()
		resources := map[string]Resource{
			"shares.json": File{Content: "{}"}, "invites.json": File{Content: "{}"},
			"tls.crt": File{Content: cert}, "tls.key": File{Content: tlsKey},
			"ocm.key": File{Content: publishedKey},
		}
		configs = append(configs, RevadConfig{
			Name: name, Config: "ocm-share/ocm-signed-peer.toml",
			Files: map[string]string{"providers": "ocm-signed-providers.json"}, Resources: resources,
			Variables: map[string]string{
				"public_address":      "{{" + name + "-public_address}}",
				"public_http_address": "{{" + name + "-public+1_address}}",
				"machine_address":     "{{" + name + "-machine_address}}",
			},
		})
		for _, auxiliary := range []string{"public", "machine"} {
			config := RevadConfig{
				Name: name + "-" + auxiliary, Config: "ocm-share/ocm-signed-" + auxiliary + ".toml",
				Variables: map[string]string{"issuer_address": "{{" + name + "_address}}", "issuer_id": "{{" + name + "_id}}"},
			}
			if auxiliary == "public" {
				config.Resources = map[string]Resource{"tls.crt": File{Content: cert}, "tls.key": File{Content: tlsKey}}
			}
			configs = append(configs, config)
		}
	}

	bundle := filepath.Join(GinkgoT().TempDir(), "peer-ca.pem")
	Expect(os.WriteFile(bundle, []byte(authorities), 0600)).To(Succeed())
	GinkgoT().Setenv("SSL_CERT_FILE", bundle)
	roots := x509.NewCertPool()
	Expect(roots.AppendCertsFromPEM([]byte(authorities))).To(BeTrue())
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}, ForceAttemptHTTP2: true}
	DeferCleanup(transport.CloseIdleConnections)
	hc := &http.Client{Transport: transport, Timeout: 5 * time.Second}

	processes, err := startRevads(configs, nil)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() {
		for _, config := range configs {
			Expect(processes[config.Name].Cleanup(CurrentSpecReport().Failed())).To(Succeed())
		}
	})

	startPeer := func(name string, owner *user.User) (signedOCMPeer, string) {
		daemon := processes[name]
		gatewayClient, err := pool.GetGatewayServiceClient(daemon.GrpcAddress)
		Expect(err).NotTo(HaveOccurred())
		storageClient, err := pool.GetStorageProviderServiceClient(daemon.GrpcAddress)
		Expect(err).NotTo(HaveOccurred())
		publicClient, err := pool.GetStorageProviderServiceClient(processes[name+"-public"].GrpcAddress)
		Expect(err).NotTo(HaveOccurred())
		tokenManager, err := jwt.New(map[string]any{"secret": daemon.ID})
		Expect(err).NotTo(HaveOccurred())
		peer := signedOCMPeer{name: name, daemon: daemon, gateway: gatewayClient, storage: storageClient, public: publicClient, owner: owner, ctx: ctxWithAuthToken(tokenManager, owner), transport: transport}
		signedRPCOK(peer.gateway.CreateHome(peer.ctx, &storage.CreateHomeRequest{}))

		var metadata wellknown.OcmDiscoveryData
		readSignedPeerMetadata(hc, peer.origin()+signedDiscoveryPath, &metadata)
		Expect(metadata.Enabled).To(BeTrue())
		Expect(metadata.Endpoint).To(Equal(peer.origin() + "/ocm"))
		Expect(metadata.Capabilities).To(ContainElements("notifications", "http-sig"))
		Expect(metadata.Criteria).To(Equal([]string{"must-use-http-sig"}))
		Expect(metadata.JWKSURI).To(Equal(peer.origin() + signedJWKSPath))
		var jwks struct {
			Keys []struct {
				ID string `json:"kid"`
			} `json:"keys"`
		}
		readSignedPeerMetadata(hc, metadata.JWKSURI, &jwks)
		Expect(jwks.Keys).To(HaveLen(1))
		key, err := httpsig.LoadKey(filepath.Join(daemon.TmpRoot, "ocm.key"))
		Expect(err).NotTo(HaveOccurred())
		Expect(jwks.Keys[0].ID).To(Equal(key.ID))
		GinkgoWriter.Printf("%s publishes OCM kid %s\n", name, key.ID)
		return peer, key.ID
	}

	a, kidA := startPeer("signed-a", &user.User{
		Id:       &user.UserId{Idp: "https://cernbox.cern.ch", OpaqueId: "4c510ada-c86b-4815-8820-42cdf82c3d51", Type: user.UserType_USER_TYPE_PRIMARY},
		Username: "einstein", DisplayName: "Albert Einstein", Mail: "einstein@cern.ch",
	})
	b, kidB := startPeer("signed-b", &user.User{
		Id:       &user.UserId{Idp: "https://cesnet.cz", OpaqueId: "f7fbf8c8-139b-4376-b307-cf0a8c2d0d9c", Type: user.UserType_USER_TYPE_PRIMARY},
		Username: "marie", DisplayName: "Marie Curie", Mail: "marie@cesnet.cz",
	})
	Expect(kidA).NotTo(Equal(kidB))
	token := signedRPCOK(a.gateway.GenerateInviteToken(a.ctx, &invite.GenerateInviteTokenRequest{})).GetInviteToken()
	By("refusing an unsigned callback for a valid invite in strict mode")
	unsignedBody, err := json.Marshal(ocmclient.InviteAcceptedRequest{
		Token: token.GetToken(), RecipientProvider: b.daemon.ExtraAddress,
		UserID: ocmuser.FormatOCMUser(b.owner.GetId()), Email: b.owner.GetMail(), Name: b.owner.GetDisplayName(),
	})
	Expect(err).NotTo(HaveOccurred())
	refused, err := hc.Post(a.origin()+signedInvitePath, "application/json", bytes.NewReader(unsignedBody))
	Expect(err).NotTo(HaveOccurred())
	Expect(refused.Body.Close()).To(Succeed())
	Expect(refused.StatusCode).To(Equal(http.StatusForbidden))
	Expect(signedPeerContacts(a)).To(BeEmpty())

	By("verifying the signed invite callback and storing both contacts")
	checkPost := recordSignedPost(b, a, signedInvitePath, http.StatusOK)
	signedRPCOK(b.gateway.ForwardInvite(b.ctx, &invite.ForwardInviteRequest{
		InviteToken: token, OriginSystemProvider: signedPeerForCreation(b, a),
	}))
	checkPost()
	for _, pair := range [][2]signedOCMPeer{{a, b}, {b, a}} {
		local, remote := pair[0], pair[1]
		contacts := signedPeerContacts(local)
		Expect(contacts).To(HaveLen(1))
		Expect(proto.Equal(contacts[0].GetId(), ocmuser.LocalUserFederatedID(remote.owner.GetId(), remote.daemon.ExtraAddress))).To(BeTrue())
		Expect(contacts[0].GetMail()).To(Equal(remote.owner.GetMail()))
		Expect(contacts[0].GetDisplayName()).To(Equal(remote.owner.GetDisplayName()))
	}
	return a, b
}

func signedPeerContacts(peer signedOCMPeer) []*user.User {
	return signedRPCOK(peer.gateway.FindAcceptedUsers(peer.ctx, &invite.FindAcceptedUsersRequest{})).GetAcceptedUsers()
}

// signedContacts remembers when the sender's lookups were last fetched for a receiver, per route and over all
// routes. Peers are told apart by their daemon's temporary root, which is unique per started peer, not by port.
// Each OCM route of a receiver (invite callback, shares, notifications) may keep its own cache of the
// sender's discovery and published keys. The time moves only on a POST that fetched, because that is when
// the cache entry starts to age.
var signedContacts = map[string]time.Time{}

// signedCacheAge is how long the cache keeps what it fetched (metadataTTL is one minute). The checks that
// expect reuse only hold while the fetch is younger than this, with a margin for slow runs.
const signedCacheAge = 45 * time.Second

// recordSignedPost checks what a signed POST costs the sender in lookups:
//   - the first POST a receiver gets from a sender, on any route, fetches the sender's discovery and JWKS
//     exactly once, even when its signature is refused: the refetch that a key rotation would allow is held
//     back right after the first fetch;
//   - the first POST on another route fetches at most once more, depending on whether that route shares the
//     first one's cache;
//   - a repeated POST on a route reuses both, so it fetches nothing, as long as the last fetch for that route
//     is younger than the cache age. After that it may fetch once more.
func recordSignedPost(sender, receiver signedOCMPeer, route string, status int) func() {
	discovery := func() int { return sender.requestCount(http.MethodGet, signedDiscoveryPath, http.StatusOK) }
	jwks := func() int { return sender.requestCount(http.MethodGet, signedJWKSPath, http.StatusOK) }
	post := func() int { return receiver.requestCount(http.MethodPost, route, status) }
	anyRoute := receiver.daemon.TmpRoot + " from " + sender.daemon.TmpRoot
	thisRoute := anyRoute + " on " + route
	_, seenSender := signedContacts[anyRoute]
	fetched, seenRoute := signedContacts[thisRoute]
	now := time.Now()
	beforeDiscovery, beforeJWKS, beforePost := discovery(), jwks(), post()
	return func() {
		Eventually(post).Should(Equal(beforePost+1), "%s POST %s (%d)", receiver.name, route, status)
		switch {
		case !seenSender:
			Eventually(discovery).Should(Equal(beforeDiscovery+1), "%s discovery for the first POST %s", sender.name, route)
			Eventually(jwks).Should(Equal(beforeJWKS+1), "%s JWKS for the first POST %s", sender.name, route)
		case !seenRoute || now.Sub(fetched) > signedCacheAge:
			Consistently(discovery).Should(BeNumerically("<=", beforeDiscovery+1), "%s discovery for POST %s", sender.name, route)
			Consistently(jwks).Should(BeNumerically("<=", beforeJWKS+1), "%s JWKS for POST %s", sender.name, route)
		default:
			Consistently(discovery).Should(Equal(beforeDiscovery), "%s discovery for a repeated POST %s is cached", sender.name, route)
			Consistently(jwks).Should(Equal(beforeJWKS), "%s JWKS for a repeated POST %s is cached", sender.name, route)
		}
		switch {
		case discovery() > beforeDiscovery:
			signedContacts[thisRoute], signedContacts[anyRoute] = now, now
		case !seenRoute:
			// no fetch: this route reused what the sender's other route fetched
			signedContacts[thisRoute] = signedContacts[anyRoute]
		}
	}
}

func readSignedPeerMetadata(hc *http.Client, target string, data any) {
	response, err := hc.Get(target)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	defer response.Body.Close()
	ExpectWithOffset(1, response.StatusCode).To(Equal(http.StatusOK))
	ExpectWithOffset(1, json.NewDecoder(response.Body).Decode(data)).To(Succeed())
}

func signedPeerForCreation(local, remote signedOCMPeer) *directory.ProviderInfo {
	info := signedRPCOK(local.gateway.GetInfoByDomain(local.ctx, &directory.GetInfoByDomainRequest{Domain: remote.daemon.ExtraAddress})).GetProviderInfo()
	Expect(info.GetServices()).To(HaveLen(1))
	endpoint := info.GetServices()[0].GetEndpoint()
	Expect(endpoint.GetPath()).To(Equal(remote.origin() + "/directory-only"))
	// CreateShare and ForwardInvite take an explicit endpoint. Notifications
	// must select the production discovery route even with a different directory path.
	endpoint.Path = remote.origin() + "/ocm"
	return info
}

func createSignedOCMShare(issuer, receiver signedOCMPeer, name string, folder bool) (*storage.Reference, *ocm.Share, *ocm.ShareReference) {
	home := signedRPCOK(issuer.gateway.GetHome(issuer.ctx, &storage.GetHomeRequest{}))
	resource := &storage.Reference{Path: path.Join(home.GetPath(), name)}
	initial := conversions.NewViewerRole().CS3ResourcePermissions()
	if folder {
		signedRPCOK(issuer.gateway.CreateContainer(issuer.ctx, &storage.CreateContainerRequest{Ref: resource}))
	}
	info, err := stat(issuer.ctx, issuer.gateway, resource)
	Expect(err).NotTo(HaveOccurred())
	checkPost := recordSignedPost(issuer, receiver, signedSharesPath, http.StatusCreated)
	sent := signedRPCOK(issuer.gateway.CreateOCMShare(issuer.ctx, &ocm.CreateOCMShareRequest{
		ResourceId: info.GetId(),
		Grantee: &storage.Grantee{Type: storage.GranteeType_GRANTEE_TYPE_USER, Id: &storage.Grantee_UserId{
			UserId: ocmuser.LocalUserFederatedID(receiver.owner.GetId(), receiver.daemon.ExtraAddress),
		}},
		AccessMethods:         []*ocm.AccessMethod{share.NewWebDavAccessMethod(initial)},
		RecipientMeshProvider: signedPeerForCreation(issuer, receiver),
	})).GetShare()
	checkPost()
	listed := signedRPCOK(receiver.gateway.ListReceivedOCMShares(receiver.ctx, &ocm.ListReceivedOCMSharesRequest{}))
	Expect(listed.GetShares()).To(HaveLen(1))
	incoming := listed.GetShares()[0]
	Expect(incoming.GetRemoteShareId()).To(Equal(sent.GetId().GetOpaqueId()))
	Expect(incoming.GetCreator().GetIdp()).To(Equal(issuer.daemon.ExtraAddress))
	Expect(incoming.GetResourceType()).To(Equal(info.GetType())) //nolint:staticcheck // CS3 compatibility field used by the receiver selector.
	return resource, sent, signedOCMShareRef(incoming.GetId())
}

func proveSignedFileEditor(issuer, receiver signedOCMPeer) {
	const overwritten = "file overwritten after a signed File Editor update"
	viewer := conversions.NewViewerRole().CS3ResourcePermissions()
	editor := conversions.NewFileEditorRole().CS3ResourcePermissions()
	file, sent, received := createSignedOCMShare(issuer, receiver, "signed-folder/editor-created.txt", false)
	requireSignedGrant(issuer, receiver, sent, received, viewer, viewer)
	before := receiver.requestCount(http.MethodPost, signedNotificationsPath, http.StatusCreated)
	result := updateSignedOCMShare(issuer, sent, editor)
	Expect(utils.ReadPlainFromOpaque(result.GetOpaque(), ocmclient.NotificationWarningKey)).To(BeEmpty())
	Eventually(func() int { return receiver.requestCount(http.MethodPost, signedNotificationsPath, http.StatusCreated) }).Should(Equal(before + 1))
	dav := requireSignedGrant(issuer, receiver, sent, received, editor, editor).GetProtocols()[0].GetWebdavOptions()

	status := signedDAVRequest(issuer, dav, http.MethodPut, dav.GetUri(), "", overwritten)
	Expect(status).To(BeNumerically(">=", http.StatusOK))
	Expect(status).To(BeNumerically("<", http.StatusMultipleChoices))
	Expect(signedOwnerContent(issuer, file)).To(Equal(overwritten))

	status = signedDAVRequest(issuer, dav, http.MethodDelete, dav.GetUri(), "", "")
	Expect(status).To(Equal(http.StatusForbidden))
	Expect(signedOwnerContent(issuer, file)).To(Equal(overwritten))

	// A file URI is itself a share root. HTTP may refuse a move or MKCOL
	// during path validation, so also check the public storage permission
	// errors using the real credential and provider, below the DAV routing.
	moveTarget := &storage.Reference{Path: path.Join(path.Dir(file.Path), signedMoveTarget)}
	status = signedDAVRequest(issuer, dav, "MOVE", dav.GetUri(), signedDAVJoin(dav.GetUri(), signedMoveTarget), "")
	GinkgoWriter.Printf("%s file share DAV MOVE returned %d\n", issuer.name, status)
	Expect(status).To(BeElementOf(http.StatusForbidden, http.StatusNotFound, http.StatusConflict))
	Expect(signedOwnerContent(issuer, file)).To(Equal(overwritten))
	requireSignedOwnerAbsent(issuer, moveTarget)

	status = signedDAVRequest(issuer, dav, "MKCOL", signedDAVJoin(dav.GetUri(), signedCollection), "", "")
	GinkgoWriter.Printf("%s file share DAV MKCOL returned %d\n", issuer.name, status)
	Expect(status).To(BeElementOf(http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusConflict))
	collection := &storage.Reference{Path: path.Join(path.Dir(file.Path), signedCollection)}
	Expect(signedOwnerContent(issuer, file)).To(Equal(overwritten))
	requireSignedOwnerAbsent(issuer, collection)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	auth := signedRPCOK(issuer.gateway.Authenticate(ctx, &gateway.AuthenticateRequest{
		Type: "ocmshares", ClientId: sent.GetId().GetOpaqueId(), ClientSecret: dav.GetSharedSecret(),
	}))
	shareCtx := metadata.AppendToOutgoingContext(ctx, ctxpkg.TokenHeader, auth.GetToken())
	src := &storage.Reference{ResourceId: sent.GetResourceId(), Path: "."}
	remove, err := issuer.public.Delete(shareCtx, &storage.DeleteRequest{Ref: src})
	Expect(err).NotTo(HaveOccurred())
	Expect(remove.GetStatus().GetCode()).To(Equal(rpc.Code_CODE_PERMISSION_DENIED))
	Expect(remove.GetStatus().GetMessage()).To(Equal("share does not grant Delete permission"))
	Expect(signedOwnerContent(issuer, file)).To(Equal(overwritten))
	move, err := issuer.public.Move(shareCtx, &storage.MoveRequest{
		Source: src, Destination: &storage.Reference{ResourceId: sent.GetResourceId(), Path: signedMoveTarget},
	})
	Expect(err).NotTo(HaveOccurred())
	Expect(move.GetStatus().GetCode()).To(Equal(rpc.Code_CODE_PERMISSION_DENIED))
	Expect(move.GetStatus().GetMessage()).To(Equal("share does not grant Move permission"))
	Expect(signedOwnerContent(issuer, file)).To(Equal(overwritten))
	requireSignedOwnerAbsent(issuer, moveTarget)
	mkdir, err := issuer.public.CreateContainer(shareCtx, &storage.CreateContainerRequest{
		Ref: &storage.Reference{ResourceId: sent.GetResourceId(), Path: signedCollection},
	})
	Expect(err).NotTo(HaveOccurred())
	Expect(mkdir.GetStatus().GetCode()).To(Equal(rpc.Code_CODE_PERMISSION_DENIED))
	Expect(mkdir.GetStatus().GetMessage()).To(Equal("share does not grant CreateContainer permission"))
	Expect(signedOwnerContent(issuer, file)).To(Equal(overwritten))
	requireSignedOwnerAbsent(issuer, collection)
	cancel()

	result = updateSignedOCMShare(issuer, sent, viewer)
	Expect(utils.ReadPlainFromOpaque(result.GetOpaque(), ocmclient.NotificationWarningKey)).To(BeEmpty())
	requireSignedGrant(issuer, receiver, sent, received, viewer, viewer)
	status = signedDAVRequest(issuer, dav, http.MethodPut, dav.GetUri(), "", "Viewer must not overwrite")
	Expect(status).To(BeElementOf(http.StatusForbidden, http.StatusNotFound))
	Expect(signedOwnerContent(issuer, file)).To(Equal(overwritten))
	withdrawSignedOCMShare(issuer, receiver, sent, received)
}

func signedDAVJoin(base, name string) string {
	target, err := url.JoinPath(base, name)
	Expect(err).NotTo(HaveOccurred())
	return target
}

func signedDAVRequest(issuer signedOCMPeer, dav *ocm.WebDAVProtocol, method, target, destination, body string) int {
	client := &http.Client{Transport: issuer.transport, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	req, err := http.NewRequest(method, target, strings.NewReader(body))
	Expect(err).NotTo(HaveOccurred(), "%s request construction", method)
	req.Header.Set("Authorization", "Bearer "+dav.GetSharedSecret())
	if destination != "" {
		req.Header.Set("Destination", destination)
		req.Header.Set("Overwrite", "F")
	}
	resp, err := client.Do(req)
	Expect(err).NotTo(HaveOccurred(), "%s request", method)
	defer resp.Body.Close()
	_, err = io.Copy(io.Discard, resp.Body)
	Expect(err).NotTo(HaveOccurred(), "%s response body", method)
	return resp.StatusCode
}

func signedOwnerContent(issuer signedOCMPeer, ref *storage.Reference) string {
	ctx, cancel := context.WithTimeout(issuer.ctx, 5*time.Second)
	defer cancel()
	init := signedRPCOK(issuer.gateway.InitiateFileDownload(ctx, &storage.InitiateFileDownloadRequest{Ref: ref}))
	Expect(init.GetProtocols()).NotTo(BeEmpty())
	protocol := init.GetProtocols()[len(init.GetProtocols())-1]
	request, err := rhttp.NewRequest(ctx, http.MethodGet, protocol.GetDownloadEndpoint(), nil)
	Expect(err).NotTo(HaveOccurred())
	request.Header.Set(datagateway.TokenTransportHeader, protocol.GetToken())
	client := &http.Client{Transport: issuer.transport}
	response, err := client.Do(request)
	Expect(err).NotTo(HaveOccurred())
	defer response.Body.Close()
	Expect(response.StatusCode).To(Equal(http.StatusOK))
	data, err := io.ReadAll(response.Body)
	Expect(err).NotTo(HaveOccurred())
	return string(data)
}

func requireSignedOwnerAbsent(issuer signedOCMPeer, ref *storage.Reference) {
	result, err := issuer.gateway.Stat(issuer.ctx, &storage.StatRequest{Ref: ref})
	Expect(err).NotTo(HaveOccurred())
	Expect(result.GetStatus().GetCode()).To(Equal(rpc.Code_CODE_NOT_FOUND))
}

func signedOCMShareRef(id *ocm.ShareId) *ocm.ShareReference {
	return &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: id}}
}

func updateSignedOCMShare(issuer signedOCMPeer, sent *ocm.Share, perms *storage.ResourcePermissions) *ocm.UpdateOCMShareResponse {
	return signedRPCOK(issuer.gateway.UpdateOCMShare(issuer.ctx, &ocm.UpdateOCMShareRequest{
		Ref: signedOCMShareRef(sent.GetId()),
		Field: []*ocm.UpdateOCMShareRequest_UpdateField{{Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{
			AccessMethods: share.NewWebDavAccessMethod(perms),
		}}},
	}))
}

func requireSignedGrant(issuer, receiver signedOCMPeer, sent *ocm.Share, received *ocm.ShareReference, localRights, remoteRights *storage.ResourcePermissions) *ocm.ReceivedShare {
	updated := signedRPCOK(issuer.gateway.GetOCMShare(issuer.ctx, &ocm.GetOCMShareRequest{Ref: signedOCMShareRef(sent.GetId())})).GetShare()
	Expect(updated.GetAccessMethods()).To(HaveLen(1))
	Expect(proto.Equal(updated.GetAccessMethods()[0].GetWebdavOptions().GetPermissions(), localRights)).To(BeTrue(), "issuer share permissions")
	matching := issuer.grantsFor(sent)
	Expect(matching).To(HaveLen(1))
	Expect(matching[0].GetPermissions().GetInitiateFileDownload()).To(Equal(localRights.GetInitiateFileDownload()))
	Expect(matching[0].GetPermissions().GetInitiateFileUpload()).To(Equal(localRights.GetInitiateFileUpload()))

	readback := signedRPCOK(receiver.gateway.GetReceivedOCMShare(receiver.ctx, &ocm.GetReceivedOCMShareRequest{Ref: received})).GetShare()
	Expect(readback.GetRemoteShareId()).To(Equal(sent.GetId().GetOpaqueId()))
	Expect(readback.GetCreator().GetIdp()).To(Equal(issuer.daemon.ExtraAddress))
	Expect(readback.GetProtocols()).To(HaveLen(1))
	Expect(proto.Equal(readback.GetProtocols()[0].GetWebdavOptions().GetPermissions().GetPermissions(), remoteRights)).To(BeTrue(), "receiver WebDAV permissions")
	return readback
}

func (p signedOCMPeer) grantsFor(sent *ocm.Share) []*storage.Grant {
	grants := signedRPCOK(p.storage.ListGrants(p.ctx, &storage.ListGrantsRequest{Ref: &storage.Reference{ResourceId: sent.GetResourceId()}}))
	var matching []*storage.Grant
	for _, grant := range grants.GetGrants() {
		// The storage ACE returns the opaque principal, including the original IdP,
		// but does not restore the outer OCM provider authority.
		if utils.UserIDEqual(grant.GetGrantee().GetUserId(), sent.GetGrantee().GetUserId()) {
			matching = append(matching, grant)
		}
	}
	return matching
}

func withdrawSignedOCMShare(issuer, receiver signedOCMPeer, sent *ocm.Share, received *ocm.ShareReference) {
	before := receiver.requestCount(http.MethodPost, signedNotificationsPath, http.StatusCreated)
	signedRPCOK(issuer.gateway.RemoveOCMShare(issuer.ctx, &ocm.RemoveOCMShareRequest{Ref: signedOCMShareRef(sent.GetId())}))
	Eventually(func() int { return receiver.requestCount(http.MethodPost, signedNotificationsPath, http.StatusCreated) }).Should(Equal(before + 1))

	noReceived, err := receiver.gateway.GetReceivedOCMShare(receiver.ctx, &ocm.GetReceivedOCMShareRequest{Ref: received})
	Expect(err).NotTo(HaveOccurred())
	Expect(noReceived.GetStatus().GetCode()).NotTo(Equal(rpc.Code_CODE_OK))
	Expect(noReceived.GetShare()).To(BeNil())
	Expect(signedRPCOK(receiver.gateway.ListReceivedOCMShares(receiver.ctx, &ocm.ListReceivedOCMSharesRequest{})).GetShares()).To(BeEmpty())
	Expect(signedRPCOK(issuer.gateway.ListOCMShares(issuer.ctx, &ocm.ListOCMSharesRequest{})).GetShares()).To(BeEmpty())
	Expect(issuer.grantsFor(sent)).To(BeEmpty())
	auth, err := issuer.gateway.Authenticate(context.Background(), &gateway.AuthenticateRequest{
		Type: "ocmshares", ClientId: sent.GetId().GetOpaqueId(), ClientSecret: sent.GetToken(),
	})
	Expect(err).NotTo(HaveOccurred())
	Expect(auth.GetStatus().GetCode()).NotTo(Equal(rpc.Code_CODE_OK))
	Expect(auth.GetToken()).To(BeEmpty())
}

// Count access records without copying daemon logs or any request contents.
func (p signedOCMPeer) requestCount(method, uri string, status int) int {
	file, err := os.Open(filepath.Join(p.daemon.TmpRoot, p.name+"-out.log"))
	Expect(err).NotTo(HaveOccurred())
	defer file.Close()
	var count int
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		var entry struct {
			Method string `json:"method"`
			URI    string `json:"uri"`
			Status int    `json:"status"`
		}
		if json.Unmarshal(scanner.Bytes(), &entry) == nil && entry.Method == method && entry.URI == uri && entry.Status == status {
			count++
		}
	}
	Expect(scanner.Err()).NotTo(HaveOccurred())
	return count
}
