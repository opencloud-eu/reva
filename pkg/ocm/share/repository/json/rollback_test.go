// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package json

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// The stored version can be ahead of the clock, and a candidate that is never
// staged, such as one with rights the peer cannot express, must not leave a trace.
func TestLockedShareCandidateAdvancesVersionWithoutWriting(t *testing.T) {
	f := newLockedFixture(t)
	f.sh.Mtime = utils.TimeToTS(time.Now().Add(time.Hour))
	f.edit(t, func(model map[string]map[string]json.RawMessage) {
		var err error
		model["shares"][f.sh.GetId().GetOpaqueId()], err = utils.MarshalProtoV1ToJSON(f.sh)
		require.NoError(t, err)
	})
	before, err := os.ReadFile(f.file)
	require.NoError(t, err)
	locked, err := f.repo.LockShare(t.Context(), lockedOwner, f.ref)
	require.NoError(t, err)
	candidate, err := locked.Candidate(rollbackAccess(true))
	require.NoError(t, err)
	require.True(t, proto.Equal(f.sh, locked.Current()))
	locked.Unlock()
	require.True(t, utils.TSToTime(candidate.GetMtime()).After(utils.TSToTime(f.sh.GetMtime())))
	after, err := os.ReadFile(f.file)
	require.NoError(t, err)
	require.Equal(t, before, after)

	// Writing the same rights again is still a new version.
	written, err := f.full.UpdateShare(t.Context(), lockedOwner, f.ref, rollbackAccess(false))
	require.NoError(t, err)
	require.True(t, utils.TSToTime(written.GetMtime()).After(utils.TSToTime(f.sh.GetMtime())))
}

func rollbackAccess(write bool) *ocm.UpdateOCMShareRequest_UpdateField {
	access := &ocm.AccessMethod{Term: &ocm.AccessMethod_WebdavOptions{WebdavOptions: &ocm.WebDAVAccessMethod{
		Permissions: &provider.ResourcePermissions{InitiateFileDownload: true, InitiateFileUpload: write},
	}}}
	return &ocm.UpdateOCMShareRequest_UpdateField{
		Field: &ocm.UpdateOCMShareRequest_UpdateField_AccessMethods{AccessMethods: access},
	}
}
