// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package revisioncleanup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	"github.com/opencloud-eu/reva/v3/pkg/audit"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
)

// capturedRecords is an audit.Publisher that keeps the records an audit.NatsEmitter publishes.
type capturedRecords struct {
	mu   sync.Mutex
	recs []audit.Record
}

func (c *capturedRecords) Publish(_ context.Context, msg *nats.Msg) error {
	var rec audit.Record
	if err := json.Unmarshal(msg.Data, &rec); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.recs = append(c.recs, rec)
	return nil
}

func (c *capturedRecords) records() []audit.Record {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.recs)
}

// triggeredByUsers returns the user names in change.after.triggered_by of rec.
func triggeredByUsers(t *testing.T, rec audit.Record) []string {
	t.Helper()
	list, ok := rec.ChangeAfter["triggered_by"].([]any)
	require.True(t, ok, "triggered_by: %v", rec.ChangeAfter)
	var names []string
	for _, e := range list {
		names = append(names, e.(map[string]any)["user_name"].(string))
	}
	return names
}

func userCtx(name string) context.Context {
	return ctxpkg.ContextSetUser(context.Background(), &userpb.User{
		Id:       &userpb.UserId{OpaqueId: name + "-id", TenantId: "tenant"},
		Username: name,
	})
}

func TestNewTriggers(t *testing.T) {
	ts := newTriggers(userCtx("alice"), TriggerUpload)
	require.Equal(t, []triggeredBy{{trigger: TriggerUpload, userID: "alice-id", userName: "alice", tenantID: "tenant"}}, ts.list)
	require.Equal(t, "tenant", ts.tenant())

	// without a user, e.g. a change on disk
	ts = newTriggers(context.Background(), TriggerChangeOnDisk)
	require.Equal(t, []recordedTrigger{{Trigger: TriggerChangeOnDisk}}, ts.value())
	require.Empty(t, ts.tenant())
}

// The requests of a client that uploads a file again and again are one trigger, whatever their
// traces; another client of the same user is another one.
func TestTriggersMergeRequests(t *testing.T) {
	request := func(trace byte, client string) *triggers {
		ctx := audit.ContextSetRequest(userCtx("alice"), audit.RequestContext{ClientAddress: client, SessionID: "session"})
		ctx = traceCtx(ctx, trace)
		return newTriggers(ctx, TriggerUpload)
	}
	ts := request(1, "192.0.2.1")
	ts.merge(request(2, "192.0.2.1"))
	ts.merge(request(3, "192.0.2.1"))
	require.Len(t, ts.list, 1)
	require.Equal(t, trace.TraceID{1}.String(), ts.list[0].traceID, "the first request's trace")
	ts.merge(request(4, "198.51.100.7"))
	require.Len(t, ts.list, 2)
}

func traceCtx(ctx context.Context, id byte) context.Context {
	return trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{id}, SpanID: trace.SpanID{id}}))
}

func TestTriggersMerge(t *testing.T) {
	ts := newTriggers(userCtx("alice"), TriggerUpload)
	// the same trigger again is recorded once
	ts.merge(newTriggers(userCtx("alice"), TriggerUpload))
	require.Len(t, ts.list, 1)
	ts.merge(newTriggers(userCtx("alice"), TriggerRestore))
	require.Len(t, ts.list, 2)

	// beyond maxTriggers, they are only counted
	for i := range maxTriggers {
		ts.merge(newTriggers(userCtx(fmt.Sprintf("user%d", i)), TriggerUpload))
	}
	require.Len(t, ts.list, maxTriggers)
	require.Equal(t, 2, ts.more)

	// merging a nil or into nil is harmless
	ts.merge(nil)
	var none *triggers
	none.merge(ts)
	require.Nil(t, none.value())
}

func TestVersionsValueLimit(t *testing.T) {
	revs := make([]RevisionResult, maxRecordedVersions+5)
	for i := range revs {
		revs[i] = RevisionResult{Key: fmt.Sprintf("n.REV.%d", i), Size: 2}
	}
	v := versionsValue(revs)
	require.Len(t, v.Versions, maxRecordedVersions)
	require.Equal(t, maxRecordedVersions+5, v.Count)
	require.Equal(t, uint64(2*(maxRecordedVersions+5)), v.Bytes)
	require.Equal(t, 5, v.Omitted)

	m, err := changeValue(versionsValue(revs[:1]))
	require.NoError(t, err)
	require.NotContains(t, m, "omitted")
}

// The attributes of the records are the json tags of the recorded types, and their numbers stay
// exact, also beyond the precision of a float64.
func TestChangeValue(t *testing.T) {
	m, err := changeValue(recordedVersions{
		Versions: []recordedVersion{{Key: "n.REV.1", Time: "2026-11-02T10:15:03.120Z", Size: 1<<53 + 1}},
		Count:    1,
		Bytes:    1<<53 + 1,
	})
	require.NoError(t, err)
	b, err := json.Marshal(m)
	require.NoError(t, err)
	require.JSONEq(t, `{"versions":[{"key":"n.REV.1","time":"2026-11-02T10:15:03.120Z","size":9007199254740993}],"count":1,"bytes":9007199254740993}`, string(b))
	require.Contains(t, string(b), "9007199254740993")

	m, err = changeValue(recordedCleanup{Strategy: "0", StrategySource: SourceDefault, TriggeredBy: []recordedTrigger{{Trigger: TriggerUpload, UserID: "u"}}})
	require.NoError(t, err)
	b, err = json.Marshal(m)
	require.NoError(t, err)
	require.JSONEq(t, `{"strategy":"0","strategy_source":"default","triggered_by":[{"trigger":"upload","user_id":"u"}]}`, string(b))
}

// The requests for a node that is waiting in the queue or being cleaned up are merged, and so
// are their triggers: the audit record names everyone who triggered the cleanup.
func TestMergedRequestsKeepTheirTriggers(t *testing.T) {
	ts := newTestService(t, 1, 10, QueueFullBlock)
	pub := &capturedRecords{}
	emitter := audit.NewEmitter(pub, audit.Options{})
	ts.emitter = emitter
	// every cleanup deletes one version, so that it is recorded
	ts.afterRelease = func(ctx context.Context, nodeID string) {
		n := testNode(nodeID)
		n.Name = nodeID
		ts.recordCleanup(ctx, n, Result{Strategy: "1", Revisions: []RevisionResult{{Key: nodeID + ".REV.1", Decision: Deleted}}})
	}
	triggersOf := func(r *request) []string {
		ts.Service.mu.Lock()
		defer ts.Service.mu.Unlock()
		var names []string
		for _, t := range r.triggers.list {
			names = append(names, t.userName)
		}
		return names
	}

	// a is being cleaned up, b waits in the queue
	ts.HandleRevisionCreated(userCtx("alice"), testNode("a"), TriggerUpload)
	ts.waitStarted("a")
	ts.HandleRevisionCreated(userCtx("bob"), testNode("b"), TriggerUpload)
	ts.waitWaiting("b")

	// merged into the waiting request of b
	ts.HandleRevisionCreated(userCtx("carol"), testNode("b"), TriggerUpload)
	ts.Service.mu.Lock()
	queuedB := ts.queued["space/b"]
	ts.Service.mu.Unlock()
	require.Equal(t, []string{"bob", "carol"}, triggersOf(queuedB))
	require.Same(t, queuedB.triggers, triggersFrom(queuedB.ctx), "the worker reads them from the context")

	// a is queued once more when its cleanup is done, with the triggers since it started
	ts.HandleRevisionCreated(userCtx("dave"), testNode("a"), TriggerUpload)
	ts.HandleRevisionCreated(userCtx("erin"), testNode("a"), TriggerRestore)
	ts.Service.mu.Lock()
	again := ts.running["space/a"]
	ts.Service.mu.Unlock()
	require.Equal(t, []string{"dave", "erin"}, triggersOf(again))

	for range 3 {
		ts.releaseOne()
	}
	require.NoError(t, ts.Wait(context.Background()))

	// the records name everyone whose request the cleanup was, per cleanup
	emitter.Close()
	byNode := map[string][][]string{}
	for _, rec := range pub.records() {
		byNode[rec.TargetName] = append(byNode[rec.TargetName], triggeredByUsers(t, rec))
	}
	require.Equal(t, map[string][][]string{
		"a": {{"alice"}, {"dave", "erin"}},
		"b": {{"bob", "carol"}},
	}, byNode)
}

// The records of a cleanup carry nothing of the request that triggered it, also when the
// cleanup runs within that request, but the span of the cleanup. Versions that could not be
// deleted get a record of their own.
func TestRecordCleanup(t *testing.T) {
	pub := &capturedRecords{}
	emitter := audit.NewEmitter(pub, audit.Options{})
	s := &Service{emitter: emitter, actor: &audit.Actor{Type: audit.ActorSystem}}

	ctx := audit.ContextSetRequest(userCtx("alice"), audit.RequestContext{
		ClientAddress: "192.0.2.1", SessionID: "session", AuthMethod: "oidc", UserAgent: "client",
	})
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}, TraceFlags: trace.FlagsSampled})
	ctx = trace.ContextWithSpanContext(ctx, sc)
	ctx = withTriggers(ctx, newTriggers(ctx, TriggerRestore))

	n := testNode("a")
	n.Name = "file"
	s.recordCleanup(ctx, n, Result{Strategy: "1", StrategySource: SourceDefault, Revisions: []RevisionResult{
		{Key: "a.REV.3", Decision: Kept},
		{Key: "a.REV.2", Decision: Deleted, Size: 3},
		{Key: "a.REV.1", Decision: Deleted, Size: 4, Err: errors.New("blobstore down")},
	}})
	emitter.Close()

	recs := pub.records()
	require.Len(t, recs, 2)
	byOutcome := map[audit.Outcome]audit.Record{}
	for _, rec := range recs {
		byOutcome[rec.Outcome] = rec
	}
	for _, rec := range recs {
		require.Equal(t, audit.ActorSystem, rec.ActorType)
		// the request is described with its trigger, not as the request of the system
		require.Equal(t, []any{map[string]any{
			"trigger":        string(TriggerRestore),
			"user_id":        "alice-id",
			"user_name":      "alice",
			"client_address": "192.0.2.1",
			"session_id":     "session",
			"auth_method":    "oidc",
			"user_agent":     "client",
			"trace_id":       sc.TraceID().String(),
		}}, rec.ChangeAfter["triggered_by"])
		require.Equal(t, "tenant", rec.TenantID, "the tenant of the user who triggered it")
		require.Empty(t, rec.ClientAddress)
		require.Empty(t, rec.SessionID)
		require.Empty(t, rec.AuthMethod)
		require.Empty(t, rec.UserAgent)
		require.Equal(t, sc.TraceID().String(), rec.TraceID)
		require.Equal(t, []string{"alice"}, triggeredByUsers(t, rec))
	}
	success := byOutcome[audit.OutcomeSuccess]
	versions := success.ChangeBefore["versions"].([]any)
	require.Len(t, versions, 1)
	require.Equal(t, "a.REV.2", versions[0].(map[string]any)["key"])
	require.Equal(t, float64(3), versions[0].(map[string]any)["size"])
	failure := byOutcome[audit.OutcomeFailure]
	require.Equal(t, reasonPurgeFailed, failure.OutcomeReason)
	require.Equal(t, float64(4), failure.ChangeBefore["bytes"])
}

// blockingEmitter is an emitter whose Close blocks until it is released, like a NatsEmitter
// that can't reach NATS.
type blockingEmitter struct {
	audit.Discard
	release chan struct{}
}

func (e blockingEmitter) Emit(context.Context, audit.Event) error { return nil }
func (e blockingEmitter) Close()                                  { <-e.release }

// Shutdown waits for the emitter to send its records no longer than its context allows.
func TestShutdownDoesNotWaitForTheEmitterBeyondItsContext(t *testing.T) {
	policy, err := NewPolicy(PolicyConfig{Default: "1"})
	require.NoError(t, err)
	emitter := blockingEmitter{release: make(chan struct{})}
	defer close(emitter.release)
	s, err := NewService(policy, nil, nil, AsyncOptions{}, nil, emitter)
	require.NoError(t, err)
	s.closeEmitter = true

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	require.NoError(t, s.Shutdown(ctx))
	require.Less(t, time.Since(start), 2*time.Second)
}
