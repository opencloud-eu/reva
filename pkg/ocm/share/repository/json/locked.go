// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package json

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"time"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/gofrs/flock"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/share"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"google.golang.org/protobuf/proto"
)

var _ share.LockingRepository = (*mgr)(nil)

const (
	grantWait    = 15 * time.Second
	grantPoll    = 25 * time.Millisecond
	grantRelease = 5 * time.Second
)

// A pending entry marks an outgoing share whose stored row is the last finalized
// version while an update of it is being delivered. The update itself is never
// written down, so nothing can serve it or build on it.
//
// The writer holds the grant lock for as long as the entry says "sending". The
// kernel drops that lock with the process, so "sending" without a lock holder
// means the same as "interrupted": the peer may or may not know the update.
type pendingState struct {
	State string `json:"state"`
}

const (
	pendingSending     = "sending"
	pendingInterrupted = "interrupted"
)

func pendingEntry(state string) json.RawMessage {
	data, _ := json.Marshal(pendingState{State: state})
	return data
}

// grantLockFile hashes the ID, as an ID read from the file must not choose a path.
func (m *mgr) grantLockFile(id string) string {
	sum := sha256.Sum256([]byte(id))
	return m.c.File + "." + hex.EncodeToString(sum[:16]) + ".lock"
}

// tryGrant opens the lock file afresh on every call. Lock files are only
// created, probed and unlinked under the repository lock, so two holders can
// never lock different files for one grant.
func (m *mgr) tryGrant(id string) (*flock.Flock, error) {
	grant := flock.New(m.grantLockFile(id))
	locked, err := grant.TryLock()
	if err != nil || !locked {
		_ = grant.Close()
		return nil, err
	}
	return grant, nil
}

// dropGrant requires the repository lock.
func dropGrant(grant *flock.Flock) {
	_ = os.Remove(grant.Path())
	_ = grant.Close()
}

func (m *mgr) findOutgoing(user *userpb.User, ref *ocm.ShareReference) (string, bool) {
	for id, s := range m.model.Shares {
		if sharesEqual(ref, s) && (utils.UserEqual(user.GetId(), s.GetOwner()) || utils.UserEqual(user.GetId(), s.GetCreator())) {
			return id, true
		}
	}
	return "", false
}

// lockGrant waits until no other writer holds the share, across handles and
// processes. On success the caller holds the grant lock and the repository lock
// and the model is loaded. The repository lock is free while it waits.
func (m *mgr) lockGrant(ctx context.Context, user *userpb.User, ref *ocm.ShareReference) (id string, grant *flock.Flock, unlock func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, grantWait)
	defer cancel()
	known := false
	for {
		unlock, err = m.lock(ctx)
		if err != nil {
			return "", nil, nil, err
		}
		if !known {
			if err = m.load(); err == nil {
				if id, known = m.findOutgoing(user, ref); !known {
					err = share.ErrShareNotFound
				}
			}
		}
		if err == nil {
			grant, err = m.tryGrant(id)
		}
		if err == nil && grant != nil {
			// The share can have changed or gone since it was looked up.
			if err = m.load(); err == nil {
				current, ok := m.findOutgoing(user, ref)
				if ok && current == id {
					return id, grant, unlock, nil
				}
				known = false
			}
			dropGrant(grant)
		}
		unlock()
		if err != nil {
			return "", nil, nil, err
		}
		select {
		case <-ctx.Done():
			return "", nil, nil, ctx.Err()
		case <-time.After(grantPoll):
		}
	}
}

// interrupted reports whether the outcome of an update of this share is unknown.
// It requires the repository lock. Shares without an entry never touch a lock file.
func (m *mgr) interrupted(id string) bool {
	entry, ok := m.model.Pending[id]
	if !ok {
		return false
	}
	var pending pendingState
	if err := json.Unmarshal(entry, &pending); err != nil || pending.State != pendingSending {
		return true
	}
	if _, err := os.Stat(m.grantLockFile(id)); err != nil {
		return true
	}
	grant, err := m.tryGrant(id)
	if err != nil {
		return true
	}
	if grant != nil {
		dropGrant(grant)
		return true
	}
	return false
}

type lockedShare struct {
	m           *mgr
	id          string
	grant       *flock.Flock
	base        *ocm.Share
	candidate   *ocm.Share
	interrupted bool
}

func (m *mgr) LockShare(ctx context.Context, user *userpb.User, ref *ocm.ShareReference) (share.LockedShare, error) {
	id, grant, unlock, err := m.lockGrant(ctx, user, ref)
	if err != nil {
		return nil, err
	}
	defer unlock()
	l := &lockedShare{m: m, id: id, grant: grant, base: m.model.Shares[id]}
	if _, ok := m.model.Pending[id]; ok {
		// Its writer is gone. Say so before this lock makes the entry look live.
		l.interrupted = true
		m.model.Pending[id] = pendingEntry(pendingInterrupted)
		if err := m.save(); err != nil {
			dropGrant(grant)
			return nil, err
		}
	}
	return l, nil
}

func (l *lockedShare) Current() *ocm.Share { return proto.CloneOf(l.base) }

func (l *lockedShare) Interrupted() bool { return l.interrupted }

func (l *lockedShare) Candidate(fields ...*ocm.UpdateOCMShareRequest_UpdateField) (*ocm.Share, error) {
	candidate := proto.CloneOf(l.base)
	applyShareFields(candidate, fields)
	var err error
	if candidate.Mtime, err = nextShareMtime(candidate.GetMtime()); err != nil {
		return nil, err
	}
	return cloneShare(candidate)
}

// transact runs change on the stored share, which is nil if it was deleted.
func (l *lockedShare) transact(ctx context.Context, change func(stored *ocm.Share) error) error {
	if l.grant == nil {
		return errors.New("OCM share is not locked")
	}
	unlock, err := l.m.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := l.m.load(); err != nil {
		return err
	}
	return change(l.m.model.Shares[l.id])
}

func (l *lockedShare) unchanged(stored *ocm.Share) error {
	if stored == nil {
		return share.ErrShareNotFound
	}
	if !proto.Equal(stored, l.base) {
		return share.ErrShareChanged
	}
	return nil
}

func (l *lockedShare) setPending(state string) {
	if l.m.model.Pending == nil {
		l.m.model.Pending = map[string]json.RawMessage{}
	}
	l.m.model.Pending[l.id] = pendingEntry(state)
}

func (l *lockedShare) Save(ctx context.Context, candidate *ocm.Share) error {
	return l.transact(ctx, func(stored *ocm.Share) error {
		if err := l.unchanged(stored); err != nil {
			return err
		}
		l.m.model.Shares[l.id] = candidate
		if err := l.m.save(); err != nil {
			return err
		}
		l.base = proto.CloneOf(candidate)
		return nil
	})
}

func (l *lockedShare) Stage(ctx context.Context, candidate *ocm.Share) error {
	return l.transact(ctx, func(stored *ocm.Share) error {
		if err := l.unchanged(stored); err != nil {
			return err
		}
		if !l.interrupted {
			l.setPending(pendingSending)
			if err := l.m.save(); err != nil {
				return err
			}
		}
		l.candidate = proto.CloneOf(candidate)
		return nil
	})
}

func (l *lockedShare) Commit(ctx context.Context) error {
	if l.candidate == nil {
		return errors.New("OCM share has no staged update")
	}
	return l.transact(ctx, func(stored *ocm.Share) error {
		conflict := l.unchanged(stored)
		switch {
		case errors.Is(conflict, share.ErrShareNotFound):
			delete(l.m.model.Pending, l.id)
		case conflict != nil:
			// The peer may have the candidate, but a later version is stored.
			l.setPending(pendingInterrupted)
		default:
			l.m.model.Shares[l.id] = l.candidate
			delete(l.m.model.Pending, l.id)
		}
		if err := l.m.save(); err != nil {
			return err
		}
		l.interrupted = errors.Is(conflict, share.ErrShareChanged)
		if conflict == nil {
			l.base = proto.CloneOf(l.candidate)
		}
		l.candidate = nil
		return conflict
	})
}

func (l *lockedShare) Discard(ctx context.Context) error {
	if l.candidate == nil {
		return errors.New("OCM share has no staged update")
	}
	return l.transact(ctx, func(stored *ocm.Share) error {
		conflict := l.unchanged(stored)
		// Nothing was sent, so only an earlier interruption stays unresolved.
		if !l.interrupted || errors.Is(conflict, share.ErrShareNotFound) {
			delete(l.m.model.Pending, l.id)
			if err := l.m.save(); err != nil {
				return err
			}
		}
		l.candidate = nil
		return conflict
	})
}

func (l *lockedShare) Delete(ctx context.Context) error {
	return l.transact(ctx, func(stored *ocm.Share) error {
		if stored == nil {
			return share.ErrShareNotFound
		}
		delete(l.m.model.Shares, l.id)
		delete(l.m.model.Pending, l.id)
		return l.m.save()
	})
}

// Unlock leaves a staged update that was neither committed nor discarded
// interrupted. It is safe to call more than once.
func (l *lockedShare) Unlock() {
	if l.grant == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), grantRelease)
	defer cancel()
	if unlock, err := l.m.lock(ctx); err == nil {
		dropGrant(l.grant)
		unlock()
	} else {
		// Without the repository lock the file has to stay.
		_ = l.grant.Close()
	}
	l.grant = nil
}
