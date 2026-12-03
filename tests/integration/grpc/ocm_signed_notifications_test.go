// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"time"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	user "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invite "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	directory "github.com/cs3org/go-cs3apis/cs3/ocm/provider/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	storage "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/opencloud-eu/reva/v3/internal/http/services/wellknown"
	"github.com/opencloud-eu/reva/v3/pkg/conversions"
	ocmclient "github.com/opencloud-eu/reva/v3/pkg/ocm/client"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/httpsig"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/share"
	ocmuser "github.com/opencloud-eu/reva/v3/pkg/ocm/user"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	"github.com/opencloud-eu/reva/v3/pkg/token/manager/jwt"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/studio-b12/gowebdav"
	"google.golang.org/protobuf/proto"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const signedNotificationsPath = "/ocm/notifications"
const signedJWKSPath = "/.well-known/jwks.json"

type signedOCMPeer struct {
	name      string
	daemon    *Revad
	gateway   gateway.GatewayAPIClient
	storage   storage.ProviderAPIClient
	owner     *user.User
	ctx       context.Context
	transport http.RoundTripper
}

func (p signedOCMPeer) origin() string {
	return "https://" + p.daemon.ExtraAddress
}

var _ = Describe("ocm share signed notifications", Label("ocm-signed-notifications"), func() {
	It("updates and withdraws a grant in both directions between independent revad peers", func() {
		a, b := startSignedOCMPeers(false)
		for _, pair := range [][2]signedOCMPeer{{a, b}, {b, a}} {
			issuer, receiver := pair[0], pair[1]
			By(issuer.name + " sending a folder Editor snapshot to " + receiver.name)
			folder, sent, received := createSignedOCMShare(issuer, receiver, "signed-folder", true)
			editor := conversions.NewEditorRole().CS3ResourcePermissions()
			viewer := conversions.NewViewerRole().CS3ResourcePermissions()
			requireSignedGrant(issuer, receiver, sent, received, viewer, viewer)

			beforeDiscovery := issuer.requestCount(http.MethodGet, "/.well-known/ocm", http.StatusOK)
			beforeJWKS := issuer.requestCount(http.MethodGet, signedJWKSPath, http.StatusOK)
			beforePosts := receiver.requestCount(http.MethodPost, signedNotificationsPath, http.StatusCreated)
			response := updateSignedOCMShare(issuer, sent, editor)
			Expect(utils.ReadPlainFromOpaque(response.GetOpaque(), ocmclient.NotificationWarningKey)).To(BeEmpty())
			remote := requireSignedGrant(issuer, receiver, sent, received, editor, editor)
			Eventually(func() int { return issuer.requestCount(http.MethodGet, "/.well-known/ocm", http.StatusOK) }).Should(Equal(beforeDiscovery + 1))
			Eventually(func() int { return issuer.requestCount(http.MethodGet, signedJWKSPath, http.StatusOK) }).Should(Equal(beforeJWKS + 1))
			Eventually(func() int { return receiver.requestCount(http.MethodPost, signedNotificationsPath, http.StatusCreated) }).Should(Equal(beforePosts + 1))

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

			By("withdrawing the folder grant and invalidating new authentication")
			withdrawSignedOCMShare(issuer, receiver, sent, received)

			By("delivering a file Viewer snapshot without broadening the file grant")
			_, sent, received = createSignedOCMShare(issuer, receiver, "signed-folder/editor-created.txt", false)
			response = updateSignedOCMShare(issuer, sent, viewer)
			Expect(utils.ReadPlainFromOpaque(response.GetOpaque(), ocmclient.NotificationWarningKey)).To(BeEmpty())
			requireSignedGrant(issuer, receiver, sent, received, viewer, viewer)
			withdrawSignedOCMShare(issuer, receiver, sent, received)
		}
	})

	It("rejects a signature from a key the issuer does not publish", func() {
		issuer, receiver := startSignedOCMPeers(true)
		_, sent, received := createSignedOCMShare(issuer, receiver, "wrong-key-folder", true)
		viewer := conversions.NewViewerRole().CS3ResourcePermissions()
		editor := conversions.NewEditorRole().CS3ResourcePermissions()
		before := requireSignedGrant(issuer, receiver, sent, received, viewer, viewer)
		beforeJWKS := issuer.requestCount(http.MethodGet, signedJWKSPath, http.StatusOK)
		response := updateSignedOCMShare(issuer, sent, editor)
		Expect(utils.ReadPlainFromOpaque(response.GetOpaque(), ocmclient.NotificationWarningKey)).NotTo(BeEmpty())
		after := requireSignedGrant(issuer, receiver, sent, received, editor, viewer)
		Expect(proto.Equal(before, after)).To(BeTrue(), "a rejected signature must leave the entire received record unchanged")
		Eventually(func() int {
			return receiver.requestCount(http.MethodPost, signedNotificationsPath, http.StatusUnauthorized)
		}).Should(Equal(1))
		Eventually(func() int { return issuer.requestCount(http.MethodGet, signedJWKSPath, http.StatusOK) }).Should(Equal(beforeJWKS + 1))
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

func startSignedOCMPeers(wrongSigningKey bool) (signedOCMPeer, signedOCMPeer) {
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
		signingFile := "ocm.key"
		if wrongSigningKey && i == 0 {
			signingFile = "unpublished.key"
			_, _, wrongKey := signedEd25519Key()
			resources[signingFile] = File{Content: wrongKey}
		}
		configs = append(configs, RevadConfig{
			Name: name, Config: "ocm-share/ocm-signed-peer.toml",
			Files: map[string]string{"providers": "ocm-signed-providers.json"}, Resources: resources,
			Variables: map[string]string{
				"public_address":      "{{" + name + "-public_address}}",
				"public_http_address": "{{" + name + "-public+1_address}}",
				"machine_address":     "{{" + name + "-machine_address}}",
				"signing_file":        signingFile,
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
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, ForceAttemptHTTP2: true}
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
		tokenManager, err := jwt.New(map[string]any{"secret": daemon.ID})
		Expect(err).NotTo(HaveOccurred())
		peer := signedOCMPeer{name: name, daemon: daemon, gateway: gatewayClient, storage: storageClient, owner: owner, ctx: ctxWithAuthToken(tokenManager, owner), transport: transport}
		signedRPCOK(peer.gateway.CreateHome(peer.ctx, &storage.CreateHomeRequest{}))

		var metadata wellknown.OcmDiscoveryData
		readSignedPeerMetadata(hc, peer.origin()+"/.well-known/ocm", &metadata)
		Expect(metadata.Enabled).To(BeTrue())
		Expect(metadata.Endpoint).To(Equal(peer.origin() + "/ocm"))
		Expect(metadata.Capabilities).To(ContainElement("notifications"))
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
	if wrongSigningKey {
		wrong, err := httpsig.LoadKey(filepath.Join(a.daemon.TmpRoot, "unpublished.key"))
		Expect(err).NotTo(HaveOccurred())
		Expect(wrong.ID).NotTo(BeElementOf(kidA, kidB))
		GinkgoWriter.Printf("%s wrong-key control signs with unpublished kid %s\n", a.name, wrong.ID)
	}
	token := signedRPCOK(a.gateway.GenerateInviteToken(a.ctx, &invite.GenerateInviteTokenRequest{}))
	signedRPCOK(b.gateway.ForwardInvite(b.ctx, &invite.ForwardInviteRequest{
		InviteToken: token.GetInviteToken(), OriginSystemProvider: signedPeerForCreation(b, a),
	}))
	return a, b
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
	} else {
		// Reuse the file written through the folder grant. Begin at File Editor
		// through share creation so the signed Viewer snapshot changes its rights.
		initial = conversions.NewFileEditorRole().CS3ResourcePermissions()
	}
	info, err := stat(issuer.ctx, issuer.gateway, resource)
	Expect(err).NotTo(HaveOccurred())
	sent := signedRPCOK(issuer.gateway.CreateOCMShare(issuer.ctx, &ocm.CreateOCMShareRequest{
		ResourceId: info.GetId(),
		Grantee: &storage.Grantee{Type: storage.GranteeType_GRANTEE_TYPE_USER, Id: &storage.Grantee_UserId{
			UserId: ocmuser.LocalUserFederatedID(receiver.owner.GetId(), receiver.daemon.ExtraAddress),
		}},
		AccessMethods:         []*ocm.AccessMethod{share.NewWebDavAccessMethod(initial)},
		RecipientMeshProvider: signedPeerForCreation(issuer, receiver),
	})).GetShare()
	listed := signedRPCOK(receiver.gateway.ListReceivedOCMShares(receiver.ctx, &ocm.ListReceivedOCMSharesRequest{}))
	Expect(listed.GetShares()).To(HaveLen(1))
	incoming := listed.GetShares()[0]
	Expect(incoming.GetRemoteShareId()).To(Equal(sent.GetId().GetOpaqueId()))
	Expect(incoming.GetCreator().GetIdp()).To(Equal(issuer.daemon.ExtraAddress))
	Expect(incoming.GetResourceType()).To(Equal(info.GetType())) //nolint:staticcheck // CS3 compatibility field used by the receiver selector.
	return resource, sent, signedOCMShareRef(incoming.GetId())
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
