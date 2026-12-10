// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package decomposedfs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/mock"
	"google.golang.org/protobuf/proto"

	"github.com/opencloud-eu/reva/v3/pkg/audit"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/storage/pkg/decomposedfs/metadata/prefixes"
	"github.com/opencloud-eu/reva/v3/pkg/storage/pkg/decomposedfs/node"
	"github.com/opencloud-eu/reva/v3/pkg/storage/pkg/decomposedfs/revisioncleanup"
	helpers "github.com/opencloud-eu/reva/v3/pkg/storage/pkg/decomposedfs/testhelpers"
	"github.com/opencloud-eu/reva/v3/pkg/storagespace"
	uploadcoordinator "github.com/opencloud-eu/reva/v3/pkg/upload"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Tests for the audit records of the versions the revision cleanup deletes, see
// revisioncleanup.Service.recordCleanup. The records go to a NATS server of the test, like
// they would to the one of OpenCloud.
var _ = Describe("Revision cleanup audit records", func() {
	const (
		mountID     = "storage-users-1"
		spaceTenant = "space-tenant"
		userTenant  = "user-tenant"
	)
	var (
		env     *helpers.DecomposedTestEnv
		file    *node.Node
		fileRef *provider.Reference
		js      jetstream.JetStream
		natsURL string
	)

	BeforeEach(func() {
		server, err := natsserver.NewServer(&natsserver.Options{
			Host:      "127.0.0.1",
			Port:      -1,
			JetStream: true,
			StoreDir:  GinkgoT().TempDir(),
		})
		Expect(err).ToNot(HaveOccurred())
		server.Start()
		Expect(server.ReadyForConnections(5 * time.Second)).To(BeTrue())
		DeferCleanup(server.Shutdown)
		natsURL = server.ClientURL()

		nc, err := nats.Connect(natsURL)
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(nc.Close)
		js, err = jetstream.New(nc)
		Expect(err).ToNot(HaveOccurred())
	})

	AfterEach(func() {
		if env != nil {
			env.Cleanup()
			env = nil
		}
	})

	newEnvWith := func(strategy string, async bool) {
		var err error
		env, err = helpers.NewTestEnv(map[string]any{
			"revisions_cleanup_strategy": strategy,
			"revisions_cleanup_async":    async,
			"mount_id":                   mountID,
			"audit": map[string]any{
				"enabled":         true,
				"address":         natsURL,
				"service":         "storage-users",
				"service_version": "1.2.3",
			},
		})
		Expect(err).ToNot(HaveOccurred())
		env.Permissions.On("AssemblePermissions", mock.Anything, mock.Anything).Unset()
		env.Permissions.On("AssemblePermissions", mock.Anything, mock.Anything).Return(&provider.ResourcePermissions{
			Stat:               true,
			GetQuota:           true,
			InitiateFileUpload: true,
			ListContainer:      true,
			ListFileVersions:   true,
			RestoreFileVersion: true,
		}, nil)
		env.Blobstore.On("Upload", mock.Anything, mock.Anything, mock.Anything).Return(nil)

		fileRef = &provider.Reference{ResourceId: env.SpaceRootRes, Path: "/dir1/file1"}
		file, err = env.Lookup.NodeFromResource(env.Ctx, fileRef)
		Expect(err).ToNot(HaveOccurred())
		// the space has a tenant, which the records have when no user triggered the cleanup
		Expect(env.Lookup.MetadataBackend().Set(env.Ctx, file.SpaceRoot, prefixes.SpaceTenantIDAttr, []byte(spaceTenant))).To(Succeed())
		file, err = env.Lookup.NodeFromResource(env.Ctx, fileRef)
		Expect(err).ToNot(HaveOccurred())
		Expect(file.Owner().GetTenantId()).To(Equal(spaceTenant))
	}
	// userCtx is the context of the owner of the space, with a tenant of its own
	userCtx := func() context.Context {
		u := proto.Clone(env.Owner).(*userpb.User)
		u.Id.TenantId = userTenant
		return ctxpkg.ContextSetUser(env.Ctx, u)
	}
	// the cleanup runs right away, the records still arrive asynchronously
	newEnv := func(strategy string) { newEnvWith(strategy, false) }
	blobDeletes := func(err error) {
		env.Blobstore.On("Delete", mock.Anything).Return(err)
	}

	// records returns all audit records in the stream so far
	records := func() []audit.Record {
		ctx := context.Background()
		stream, err := js.Stream(ctx, audit.StreamName)
		if errors.Is(err, jetstream.ErrStreamNotFound) {
			return nil
		}
		Expect(err).ToNot(HaveOccurred())
		consumer, err := stream.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{})
		Expect(err).ToNot(HaveOccurred())
		batch, err := consumer.Fetch(1000, jetstream.FetchMaxWait(200*time.Millisecond))
		Expect(err).ToNot(HaveOccurred())
		var recs []audit.Record
		for msg := range batch.Messages() {
			var rec audit.Record
			Expect(json.Unmarshal(msg.Data(), &rec)).To(Succeed())
			recs = append(recs, rec)
		}
		return recs
	}
	// the records arrive asynchronously, the emitter is best effort
	eventuallyRecords := func(count int) []audit.Record {
		var recs []audit.Record
		Eventually(func() []audit.Record {
			recs = records()
			return recs
		}).WithTimeout(5 * time.Second).Should(HaveLen(count))
		Consistently(records).WithTimeout(300 * time.Millisecond).Should(HaveLen(count))
		return recs
	}

	// addRevision gives n a revision with a blob of its own
	addRevision := func(n *node.Node, version, blobID string) {
		_, err := env.Tree.CreateRevision(env.Ctx, n, version)
		Expect(err).ToNot(HaveOccurred())
		rev := node.NewBaseNode(n.SpaceID, n.ID+node.RevisionIDDelimiter+version, env.Lookup)
		Expect(env.Lookup.MetadataBackend().Set(env.Ctx, rev, prefixes.BlobIDAttr, []byte(blobID))).To(Succeed())
		Expect(env.Lookup.MetadataBackend().Set(env.Ctx, rev, prefixes.BlobsizeAttr, []byte("10"))).To(Succeed())
	}

	// uploadWith uploads content, initiated with initCtx and sent with ctx
	uploadWith := func(initCtx, ctx context.Context, content []byte) {
		sessionStore := uploadcoordinator.NewFileStore(env.Options.UploadDirectory, uploadcoordinator.TokenOptions{
			DownloadEndpoint:     "http://localhost/data",
			TransferSharedSecret: "transfer-secret",
			TransferExpires:      60,
		}, &zerolog.Logger{})
		Expect(sessionStore.Setup()).To(Succeed())
		coord := uploadcoordinator.NewCoordinator(env.Fs, sessionStore, "", nil)
		uploadIds, err := coord.InitiateUpload(initCtx, fileRef, int64(len(content)), map[string]string{})
		Expect(err).ToNot(HaveOccurred())
		_, err = coord.Upload(ctx, uploadcoordinator.Request{
			Ref:    &provider.Reference{Path: "/" + uploadIds["simple"]},
			Body:   io.NopCloser(bytes.NewReader(content)),
			Length: int64(len(content)),
		}, nil)
		Expect(err).ToNot(HaveOccurred())
	}

	uploadAs := func(ctx context.Context, content []byte) { uploadWith(ctx, ctx, content) }
	upload := func(content []byte) { uploadAs(env.Ctx, content) }
	withRequest := func(ctx context.Context) context.Context {
		return audit.ContextSetRequest(ctx, audit.RequestContext{ClientAddress: "192.0.2.1", SessionID: "session", UserAgent: "client"})
	}

	fileID := func() string {
		return storagespace.FormatResourceID(&provider.ResourceId{StorageId: mountID, SpaceId: file.SpaceID, OpaqueId: file.ID})
	}
	versionsOf := func(rec audit.Record) []any {
		versions, ok := rec.ChangeBefore["versions"].([]any)
		Expect(ok).To(BeTrue(), "change.before.versions: %v", rec.ChangeBefore)
		return versions
	}

	It("records the versions the cleanup after an upload deletes, as the system, with the user who uploaded", func() {
		// "0" deletes all revisions, including the one this upload creates
		newEnv("0")
		blobDeletes(nil)

		// the request is described with its trigger, not as the request of the system, also
		// when the cleanup runs within the request
		uploadAs(withRequest(userCtx()), []byte("new content"))

		recs := eventuallyRecords(1)
		rec := recs[0]
		Expect(rec.ClientAddress).To(BeEmpty())
		Expect(rec.SessionID).To(BeEmpty())
		Expect(rec.EventName).To(Equal(audit.FileVersionDelete.Name))
		Expect(rec.Outcome).To(Equal(audit.OutcomeSuccess))
		Expect(rec.ActorType).To(Equal(audit.ActorSystem))
		Expect(rec.ActorID).To(BeEmpty())
		// the upload session doesn't keep the tenant of the user who uploaded: the record has the
		// one of the space, see the restore below for the tenant of the user
		Expect(rec.TenantID).To(Equal(spaceTenant))
		Expect(rec.TargetID).To(Equal(fileID()))
		Expect(rec.TargetSpaceID).To(Equal(storagespace.FormatStorageID(mountID, file.SpaceID)))
		Expect(rec.TargetName).To(Equal("file1"))
		Expect(rec.TargetPath).To(Equal("./dir1/file1"))
		Expect(rec.ServiceName).To(Equal("storage-users"))
		Expect(rec.ServiceVersion).To(Equal("1.2.3"))

		Expect(versionsOf(rec)).To(HaveLen(1))
		Expect(rec.ChangeBefore["count"]).To(BeNumerically("==", 1))
		Expect(rec.ChangeAfter["strategy"]).To(Equal("0"))
		Expect(rec.ChangeAfter["strategy_source"]).To(Equal(string(revisioncleanup.SourceDefault)))
		Expect(rec.ChangeAfter["triggered_by"]).To(ConsistOf(SatisfyAll(
			HaveKeyWithValue("trigger", string(revisioncleanup.TriggerUpload)),
			HaveKeyWithValue("user_id", env.Owner.GetId().GetOpaqueId()),
			// the owner of the test has no display name, the user name stands in for it
			HaveKeyWithValue("user_name", env.Owner.GetUsername()),
			HaveKeyWithValue("client_address", "192.0.2.1"),
			HaveKeyWithValue("session_id", "session"),
			HaveKeyWithValue("user_agent", "client"),
		)))
	})

	It("keeps the user who uploaded when the cleanup runs in the background", func() {
		newEnvWith("0", true)
		blobDeletes(nil)

		// the request that sends the data doesn't tell, e.g. one with a transfer token: the
		// request that created the upload stands in for it
		uploadWith(withRequest(userCtx()), userCtx(), []byte("new content"))

		recs := eventuallyRecords(1)
		Expect(recs[0].ActorType).To(Equal(audit.ActorSystem))
		Expect(recs[0].ClientAddress).To(BeEmpty())
		Expect(recs[0].ChangeAfter["triggered_by"]).To(ConsistOf(SatisfyAll(
			HaveKeyWithValue("trigger", string(revisioncleanup.TriggerUpload)),
			HaveKeyWithValue("user_id", env.Owner.GetId().GetOpaqueId()),
			HaveKeyWithValue("client_address", "192.0.2.1"),
			HaveKeyWithValue("session_id", "session"),
		)))
	})

	It("records the trigger of a restore", func() {
		// keeps the newest revision: the one the restore creates of the content it replaces
		newEnv("1")
		blobDeletes(nil)
		addRevision(file, "2024-01-01T00:00:00Z", "rev1-blobid")
		file.BlobID = "rev2-content-blobid"
		Expect(file.SetXattrs(file.NodeMetadata(env.Ctx))).To(Succeed())
		addRevision(file, "2024-06-01T00:00:00Z", "rev2-blobid")

		_, err := env.Fs.RestoreRevision(userCtx(), fileRef, file.ID+node.RevisionIDDelimiter+"2024-01-01T00:00:00Z")
		Expect(err).ToNot(HaveOccurred())

		recs := eventuallyRecords(1)
		Expect(recs[0].ActorType).To(Equal(audit.ActorSystem))
		Expect(recs[0].TenantID).To(Equal(userTenant), "the tenant of the user who restored")
		Expect(versionsOf(recs[0])).To(ConsistOf(HaveKeyWithValue("key", file.ID+node.RevisionIDDelimiter+"2024-06-01T00:00:00Z")))
		Expect(recs[0].ChangeAfter["triggered_by"]).To(ConsistOf(HaveKeyWithValue("trigger", string(revisioncleanup.TriggerRestore))))
	})

	It("records the versions it failed to delete as a failure", func() {
		newEnv("0")
		blobDeletes(errors.New("blobstore down"))

		upload([]byte("new content"))

		recs := eventuallyRecords(1)
		Expect(recs[0].Outcome).To(Equal(audit.OutcomeFailure))
		Expect(recs[0].OutcomeReason).To(Equal("purge_failed"))
		Expect(versionsOf(recs[0])).To(HaveLen(1))
	})

	It("records nothing when nothing is deleted", func() {
		newEnv("10")
		blobDeletes(nil)

		upload([]byte("new content"))

		Consistently(records).WithTimeout(500 * time.Millisecond).Should(BeEmpty())
	})

	Describe("on demand", func() {
		BeforeEach(func() {
			// no strategy configured, the requests give one
			newEnv("")
			blobDeletes(nil)
			addRevision(file, "2024-01-01T00:00:00Z", "rev1-blobid")
			addRevision(file, "2024-06-01T00:00:00Z", "rev2-blobid")
		})

		It("records the deleted versions as the actor of the request, with the host", func() {
			actor := &audit.Actor{Type: audit.ActorCLI, ID: "1000", Name: "admin"}
			Expect(env.Fs.CleanupRevisionsUnchecked(context.Background(), revisioncleanup.Request{
				SpaceIDs: []string{file.SpaceID}, Strategy: "0", AuditActor: actor,
			}, nil)).To(Succeed())

			// the run flushes its records before it returns
			recs := records()
			Expect(recs).To(HaveLen(1))
			rec := recs[0]
			Expect(rec.ActorType).To(Equal(audit.ActorCLI))
			Expect(rec.ActorID).To(Equal("1000"))
			Expect(rec.ActorName).To(Equal("admin"))
			Expect(rec.TenantID).To(Equal(spaceTenant), "no user triggered it: the tenant of the space")
			host, _ := os.Hostname()
			Expect(rec.ServiceInstanceID).To(Equal(host))
			Expect(rec.TargetID).To(Equal(fileID()))
			Expect(versionsOf(rec)).To(HaveLen(2))
			Expect(rec.ChangeAfter["strategy_source"]).To(Equal(string(revisioncleanup.SourceForced)))
			Expect(rec.ChangeAfter["triggered_by"]).To(Equal([]any{map[string]any{"trigger": string(revisioncleanup.TriggerOnDemand)}}))
		})

		It("records the CLI as the actor without one in the request", func() {
			Expect(env.Fs.CleanupRevisionsUnchecked(context.Background(), revisioncleanup.Request{
				SpaceIDs: []string{file.SpaceID}, Strategy: "0",
			}, nil)).To(Succeed())

			recs := records()
			Expect(recs).To(HaveLen(1))
			Expect(recs[0].ActorType).To(Equal(audit.ActorCLI))
			Expect(recs[0].ActorID).To(BeEmpty())
		})

		It("records the versions it deleted and the ones it failed to delete separately", func() {
			env.Blobstore.ExpectedCalls = nil
			env.Blobstore.On("Delete", mock.MatchedBy(func(n *node.Node) bool { return n.BlobID == "rev1-blobid" })).Return(errors.New("blobstore down"))
			env.Blobstore.On("Delete", mock.Anything).Return(nil)

			Expect(env.Fs.CleanupRevisionsUnchecked(context.Background(), revisioncleanup.Request{
				SpaceIDs: []string{file.SpaceID}, Strategy: "0",
			}, nil)).To(Succeed())

			recs := records()
			Expect(recs).To(HaveLen(2))
			byOutcome := map[audit.Outcome]audit.Record{}
			for _, rec := range recs {
				byOutcome[rec.Outcome] = rec
			}
			Expect(versionsOf(byOutcome[audit.OutcomeSuccess])).To(ConsistOf(HaveKeyWithValue("key", file.ID+node.RevisionIDDelimiter+"2024-06-01T00:00:00Z")))
			Expect(versionsOf(byOutcome[audit.OutcomeFailure])).To(ConsistOf(HaveKeyWithValue("key", file.ID+node.RevisionIDDelimiter+"2024-01-01T00:00:00Z")))
			Expect(byOutcome[audit.OutcomeFailure].OutcomeReason).To(Equal("purge_failed"))
		})

		It("records nothing in a dry run", func() {
			Expect(env.Fs.CleanupRevisionsUnchecked(context.Background(), revisioncleanup.Request{
				SpaceIDs: []string{file.SpaceID}, Strategy: "0", DryRun: true,
			}, nil)).To(Succeed())

			Expect(records()).To(BeEmpty())
		})
	})
})
