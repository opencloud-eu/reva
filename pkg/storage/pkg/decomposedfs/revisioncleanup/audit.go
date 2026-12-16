// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package revisioncleanup

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"

	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/metadata"

	"github.com/opencloud-eu/reva/v3/pkg/appctx"
	"github.com/opencloud-eu/reva/v3/pkg/audit"
	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/storage/pkg/decomposedfs/node"
	"github.com/opencloud-eu/reva/v3/pkg/storagespace"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
)

// The cleanup deletes versions inside the storage driver, without a CS3 call of its own: in a
// background worker after an upload or a restore, after a change on disk with posix, and in a
// command line tool. The events middleware, which records the CS3 calls, sees none of these, so
// the Service records them itself, as file.version.delete (see audit.FileVersionDelete), with
// an emitter of its own, see NewServiceFromOptions. This is
// https://github.com/opencloud-eu/opencloud/issues/4068.
//
// The decisions behind the records:
//
//   - One record per file, not per version: the target is the file, the deleted versions are
//     listed in change.before. A cleanup can delete thousands of versions of a file at once,
//     e.g. with the strategy "0", and one record each would flood the log.
//   - Versions that could not be deleted get a second record for the file, with the outcome
//     failure and the reason purge_failed.
//   - The actor is the system: the versions are deleted by OpenCloud according to the strategy
//     an administrator configured, not by the user whose upload or restore triggered the
//     cleanup. Who and what triggered it is in change.after.triggered_by, see Trigger. A
//     cleanup on demand has the actor given in Request.AuditActor, by default the CLI.
//   - A dry run records nothing, as it deletes nothing.

// Trigger is what made the revisions of a file be cleaned up, recorded in the audit records of
// the cleanup.
type Trigger string

const (
	// TriggerUpload is an upload that replaced the file.
	TriggerUpload Trigger = "upload"
	// TriggerRestore is the restore of a version of the file.
	TriggerRestore Trigger = "restore"
	// TriggerChangeOnDisk is a change of the file on disk, with posix.
	TriggerChangeOnDisk Trigger = "change_on_disk"
	// TriggerOnDemand is a cleanup on demand, see Run.
	TriggerOnDemand Trigger = "on_demand"
)

// maxTriggers is the number of different triggers recorded for one cleanup. Requests for a file
// whose cleanup is already queued are merged into it, so that one cleanup can have many
// triggers, e.g. a file that a client uploads again and again. The requests beyond this whose
// trigger isn't listed are only counted, repeats included: keeping them apart would mean
// keeping all of them.
const maxTriggers = 10

// maxRecordedVersions is the number of versions listed in one record. Deleting all versions of
// a file with a long history would otherwise make a record too large for the audit stream; the
// ones beyond this are only counted.
const maxRecordedVersions = 1000

// reasonPurgeFailed is the reason of the record for the versions of a file that could not be
// deleted, see recordCleanup. It is part of the records, which other tools may evaluate: don't
// change it.
const reasonPurgeFailed = "purge_failed"

// auditConnectionName is the name of the NATS connection of the emitter, see NewAuditEmitter.
const auditConnectionName = "revisioncleanup-audit"

// NewAuditEmitter returns the emitter for the audit records of the cleanup, configured by cfg, or
// a no-op one if cfg doesn't enable them. Its records carry the host name of the machine or
// container as service.instance.id: with several instances of a service, or a command line tool
// run in a container, it tells where the cleanup ran. The caller closes it with
// audit.CloseEmitter, which flushes the records not sent yet.
func NewAuditEmitter(ctx context.Context, cfg audit.EmitterConfig, log *zerolog.Logger) (audit.Emitter, error) {
	host, _ := os.Hostname()
	e, err := audit.EmitterFromConfig(ctx, auditConnectionName, cfg, audit.Options{Logger: log, Service: audit.Service{InstanceID: host}})
	if err != nil {
		return nil, fmt.Errorf("could not set up the audit records of the revision cleanup: %w", err)
	}
	return e, nil
}

// triggeredBy is one trigger of a cleanup, with the user whose request it was, if any, and what
// the audit log knows about that request: the client, the session and the trace. The records of
// the cleanup are records of the system, whose top-level fields describe no request (see
// recordContext): the requests that triggered it are described here, one by one, as there may
// be several, from different clients.
type triggeredBy struct {
	trigger  Trigger
	userID   string
	userName string
	tenantID string
	request  audit.RequestContext
	// traceID is the trace of the request; it doesn't tell requests apart in merge, see same
	traceID string
}

// same reports whether t and o are the same trigger by the same user from the same client and
// session, whose request differs at most in its trace, e.g. a client uploading a file again
// and again: merge keeps only the first of them.
func (t triggeredBy) same(o triggeredBy) bool {
	t.traceID, o.traceID = "", ""
	return t == o
}

// triggers collects the triggers of the cleanup of a node. Once its request is queued, it is
// guarded by Service.mu, until a worker takes the request out of the queue.
type triggers struct {
	list []triggeredBy
	// more counts the requests beyond maxTriggers whose trigger isn't in list, repeats
	// included
	more int
}

// newTriggers returns the trigger of a cleanup requested with ctx: the user, the details of the
// request (see audit.ContextSetRequest) and its trace, as far as ctx has them.
func newTriggers(ctx context.Context, trigger Trigger) *triggers {
	t := triggeredBy{trigger: trigger}
	t.request, _ = audit.ContextGetRequest(ctx)
	if t.request.UserAgent == "" {
		t.request.UserAgent = clientUserAgent(ctx)
	}
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		t.traceID = sc.TraceID().String()
	}
	if u, ok := ctxpkg.ContextGetUser(ctx); ok && u != nil {
		t.userID = u.GetId().GetOpaqueId()
		t.tenantID = u.GetId().GetTenantId()
		t.userName = u.GetDisplayName()
		if t.userName == "" {
			t.userName = u.GetUsername()
		}
	}
	return &triggers{list: []triggeredBy{t}}
}

// merge adds the triggers of o that ts doesn't have yet.
func (ts *triggers) merge(o *triggers) {
	if ts == nil || o == nil {
		return
	}
	for _, t := range o.list {
		switch {
		case slices.ContainsFunc(ts.list, t.same):
		case len(ts.list) >= maxTriggers:
			ts.more++
		default:
			ts.list = append(ts.list, t)
		}
	}
	ts.more += o.more
}

// tenant returns the tenant of the first user who triggered the cleanup, if any.
func (ts *triggers) tenant() string {
	if ts == nil {
		return ""
	}
	for _, t := range ts.list {
		if t.tenantID != "" {
			return t.tenantID
		}
	}
	return ""
}

// value returns the triggers as they are recorded in change.after.triggered_by.
func (ts *triggers) value() []recordedTrigger {
	if ts == nil {
		return nil
	}
	v := make([]recordedTrigger, 0, len(ts.list))
	for _, t := range ts.list {
		v = append(v, recordedTrigger{
			Trigger:       t.trigger,
			UserID:        t.userID,
			UserName:      t.userName,
			ClientAddress: t.request.ClientAddress,
			UserAgent:     t.request.UserAgent,
			SessionID:     t.request.SessionID,
			AuthMethod:    t.request.AuthMethod,
			AuthClientID:  t.request.ClientID,
			TraceID:       t.traceID,
		})
	}
	return v
}

// clientUserAgent reads the user agent of the client from the x-user-agent metadata the reva
// HTTP services set, like the audit package does for its records: the gRPC user agent is the one
// of the calling service, not of the client.
func clientUserAgent(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	if lst := md.Get(ctxpkg.UserAgentHeader); len(lst) > 0 {
		return lst[0]
	}
	return ""
}

type triggersKey struct{}

// withTriggers returns a context carrying ts, for the cleanup that runs with it.
func withTriggers(ctx context.Context, ts *triggers) context.Context {
	return context.WithValue(ctx, triggersKey{}, ts)
}

// triggersFrom returns the triggers withTriggers stored in ctx, nil if there are none.
func triggersFrom(ctx context.Context) *triggers {
	ts, _ := ctx.Value(triggersKey{}).(*triggers)
	return ts
}

// recordCleanup records the versions of n that the cleanup with the given result deleted, and
// the ones it failed to delete, see the decisions above. It does nothing in a dry run, when
// nothing was deleted, and when audit is off.
func (s *Service) recordCleanup(ctx context.Context, n *node.Node, result Result) {
	if result.DryRun || !audit.Enabled(s.emitter) {
		return
	}
	var deleted, failed []RevisionResult
	for _, rev := range result.Revisions {
		if rev.Decision != Deleted {
			continue
		}
		// A revision whose blob could not be deleted is gone for the user, but the space of
		// its blob wasn't freed: it is a failure, like one that wasn't deleted at all.
		if rev.Err != nil {
			failed = append(failed, rev)
			continue
		}
		deleted = append(deleted, rev)
	}
	if len(deleted) == 0 && len(failed) == 0 {
		return
	}

	ts := triggersFrom(ctx)
	after := recordedCleanup{Strategy: result.Strategy, StrategySource: result.StrategySource, TriggeredBy: ts.value()}
	if len(after.TriggeredBy) > 0 {
		after.TriggeredByOmitted = ts.more
	}
	afterValue, err := changeValue(after)
	if err != nil {
		appctx.GetLogger(ctx).Error().Err(err).Str("spaceid", n.SpaceID).Str("nodeid", n.ID).Msg("revision cleanup: audit record not emitted")
		return
	}
	tenant := ts.tenant()
	if tenant == "" && n.SpaceRoot != nil {
		// no user triggered it, e.g. a change on disk or a command line tool: the tenant of
		// the space
		tenant = n.Owner().GetTenantId()
	}
	target := s.auditTarget(ctx, n)
	emitCtx := recordContext(ctx)

	emit := func(revs []RevisionResult, outcome audit.Outcome, reason string) {
		before, err := changeValue(versionsValue(revs))
		if err != nil {
			appctx.GetLogger(ctx).Error().Err(err).Str("spaceid", n.SpaceID).Str("nodeid", n.ID).Msg("revision cleanup: audit record not emitted")
			return
		}
		ev := audit.Event{
			Definition: audit.FileVersionDelete,
			Outcome:    outcome,
			Reason:     reason,
			Target:     target,
			Change:     &audit.Change{Before: before, After: afterValue},
			Actor:      s.actor,
			Tenant:     tenant,
		}
		if err := s.emitter.Emit(emitCtx, ev); err != nil {
			appctx.GetLogger(ctx).Error().Err(err).Str("spaceid", n.SpaceID).Str("nodeid", n.ID).Msg("revision cleanup: audit record not emitted")
		}
	}
	if len(deleted) > 0 {
		emit(deleted, audit.OutcomeSuccess, "")
	}
	if len(failed) > 0 {
		emit(failed, audit.OutcomeFailure, reasonPurgeFailed)
	}
}

// recordContext returns the context the records of a cleanup are emitted with. The system
// deletes the versions, so the top-level fields of the records describe no request: a cleanup
// in synchronous mode would otherwise fill them with the request that triggered it, one in the
// background doesn't have it (see detach), and a cleanup may have been triggered by several.
// The requests that triggered it, with their client, session and trace, are in
// change.after.triggered_by, see triggeredBy. It keeps the logger and the span, so that the
// records name the trace of the cleanup.
func recordContext(ctx context.Context) context.Context {
	detached, _ := detach(ctx)
	return trace.ContextWithSpanContext(detached, trace.SpanContextFromContext(ctx))
}

// versionsValue returns the versions as they are recorded in change.before, with their number
// and total size.
func versionsValue(revs []RevisionResult) recordedVersions {
	v := recordedVersions{Count: len(revs)}
	for _, rev := range revs {
		v.Bytes += rev.Size
	}
	listed := revs[:min(len(revs), maxRecordedVersions)]
	v.Versions = make([]recordedVersion, 0, len(listed))
	for _, rev := range listed {
		v.Versions = append(v.Versions, recordedVersion{Key: rev.Key, Time: rev.Time.UTC().Format(audit.TimeFormat), Size: rev.Size})
	}
	v.Omitted = len(revs) - len(listed)
	return v
}

// The values recorded in change.before and change.after. The json tags are the attributes of
// the records, which other tools may evaluate: don't change them. audit.Change takes maps, see
// changeValue.

// recordedVersions is change.before: the versions of the file.
type recordedVersions struct {
	// Versions lists at most maxRecordedVersions, Omitted counts the others.
	Versions []recordedVersion `json:"versions"`
	Count    int               `json:"count"`
	// Bytes is the total size of the versions, not necessarily the space freed: a blob that
	// another version or the file itself still uses is kept.
	Bytes   uint64 `json:"bytes"`
	Omitted int    `json:"omitted,omitempty"`
}

// recordedVersion is one version in recordedVersions.
type recordedVersion struct {
	Key string `json:"key"`
	// Time is in audit.TimeFormat.
	Time string `json:"time"`
	Size uint64 `json:"size"`
}

// recordedCleanup is change.after: how and why the file was cleaned up.
type recordedCleanup struct {
	Strategy       string            `json:"strategy"`
	StrategySource StrategySource    `json:"strategy_source"`
	TriggeredBy    []recordedTrigger `json:"triggered_by,omitempty"`
	// TriggeredByOmitted counts the triggers beyond maxTriggers.
	TriggeredByOmitted int `json:"triggered_by_omitted,omitempty"`
}

// recordedTrigger is one trigger in recordedCleanup, with the request it came with, as far as
// it is known: see triggeredBy.
type recordedTrigger struct {
	Trigger       Trigger `json:"trigger"`
	UserID        string  `json:"user_id,omitempty"`
	UserName      string  `json:"user_name,omitempty"`
	ClientAddress string  `json:"client_address,omitempty"`
	UserAgent     string  `json:"user_agent,omitempty"`
	SessionID     string  `json:"session_id,omitempty"`
	AuthMethod    string  `json:"auth_method,omitempty"`
	AuthClientID  string  `json:"auth_client_id,omitempty"`
	// TraceID is the trace of the request, the record's own trace_id is the one of the cleanup.
	TraceID string `json:"trace_id,omitempty"`
}

// changeValue converts v, one of the recorded types above, to the map audit.Change takes, so
// that the attributes are only written in the json tags of those types. Numbers stay
// json.Number, so the record has them as they are.
func changeValue(v any) (map[string]any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

// auditTarget returns the file n as the target of an audit record, with its path in the space
// if it can be found, like the records of the events middleware have it.
func (s *Service) auditTarget(ctx context.Context, n *node.Node) audit.Target {
	t := audit.Target{
		ID:      storagespace.FormatResourceID(&provider.ResourceId{StorageId: s.storageID, SpaceId: n.SpaceID, OpaqueId: n.ID}),
		SpaceID: storagespace.FormatStorageID(s.storageID, n.SpaceID),
		Name:    n.Name,
	}
	if s.lu != nil {
		if p, err := s.lu.Path(ctx, n, node.NoCheck); err == nil && p != "" && p != "/" {
			t.Path = utils.MakeRelativePath(p)
		}
	}
	return t
}
