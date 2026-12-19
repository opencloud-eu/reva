// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/stretchr/testify/require"
)

// lateOCMUpdate holds an update back, as a long wait for the share would.
type lateOCMUpdate struct {
	ocm.OcmAPIServer
	reached, release chan struct{}
}

func (l *lateOCMUpdate) UpdateOCMShare(ctx context.Context, req *ocm.UpdateOCMShareRequest) (*ocm.UpdateOCMShareResponse, error) {
	close(l.reached)
	<-l.release
	return l.OcmAPIServer.UpdateOCMShare(ctx, req)
}

// This is a known limit: writers of a share are not first come, first served, and
// an edit whose caller has left still runs. It can undo a newer edit. The record,
// the peer and the storage must agree even then.
func TestOCMAbandonedUpdateAfterNewerOne(t *testing.T) {
	f := newOCMStorageFixture(t)
	var mu sync.Mutex
	var told []string
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		role := "viewer"
		if strings.Contains(string(body), `"write"`) {
			role = "editor"
		}
		mu.Lock()
		told = append(told, role)
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(peer.Close)
	f.peer = peer.URL + "/ocm"
	sh := f.share(t, false)

	a, sharesA := f.gateway(t)
	b, _ := f.gateway(t)
	late := &lateOCMUpdate{OcmAPIServer: sharesA.service, reached: make(chan struct{}), release: make(chan struct{})}
	sharesA.service = late
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = a.UpdateOCMShare(ctx, ocmEdit(sh, true, 2))
	}()
	<-late.reached
	cancel()
	res, err := b.UpdateOCMShare(f.ctx, ocmEdit(sh, false, 3))
	requireOCMCode(t, rpc.Code_CODE_OK, res, err)
	f.requireGrant(t, false, 3)
	close(late.release)
	<-done

	require.Equal(t, []string{"viewer", "editor"}, told)
	f.requireRecord(t, sh, true, 2)
	f.requireGrant(t, true, 2)
}
