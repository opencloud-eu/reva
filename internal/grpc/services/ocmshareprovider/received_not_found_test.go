// Copyright 2018-2026 CERN
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// In applying this license, CERN does not waive the privileges and immunities
// granted to it by virtue of its status as an Intergovernmental Organization
// or submit itself to any jurisdiction.

package ocmshareprovider

import (
	"context"
	"path/filepath"
	"testing"

	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	provider "github.com/cs3org/go-cs3apis/cs3/storage/provider/v1beta1"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	ctxpkg "github.com/opencloud-eu/reva/v3/pkg/ctx"
	"github.com/opencloud-eu/reva/v3/pkg/ocm/share/repository/json"
)

// A received share that is gone, because the owner withdrew it, must be
// answered with NOT_FOUND. The repository reports it as errtypes.NotFound, and
// the service used to turn everything but one sentinel value into INTERNAL,
// which the DAV stat of the mount then showed as a 500.
func TestReceivedShareNotFound(t *testing.T) {
	user := &userpb.User{Id: &userpb.UserId{Idp: "oc2.example", OpaqueId: "alice", Type: userpb.UserType_USER_TYPE_PRIMARY}}
	ctx := ctxpkg.ContextSetUser(context.Background(), user)

	repo, err := json.New(map[string]interface{}{"file": filepath.Join(t.TempDir(), "shares.json")})
	if err != nil {
		t.Fatal(err)
	}
	s := &service{repo: repo}

	stored, err := repo.StoreReceivedShare(ctx, &ocm.ReceivedShare{
		Grantee: &provider.Grantee{
			Type: provider.GranteeType_GRANTEE_TYPE_USER,
			Id:   &provider.Grantee_UserId{UserId: user.Id},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ref := func(id string) *ocm.ShareReference {
		return &ocm.ShareReference{Spec: &ocm.ShareReference_Id{Id: &ocm.ShareId{OpaqueId: id}}}
	}
	get := func(id string) rpc.Code {
		res, err := s.GetReceivedOCMShare(ctx, &ocm.GetReceivedOCMShareRequest{Ref: ref(id)})
		if err != nil {
			t.Fatal(err)
		}
		return res.Status.Code
	}
	update := func(id string) rpc.Code {
		res, err := s.UpdateReceivedOCMShare(ctx, &ocm.UpdateReceivedOCMShareRequest{
			Share:      &ocm.ReceivedShare{Id: &ocm.ShareId{OpaqueId: id}, State: ocm.ShareState_SHARE_STATE_ACCEPTED},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"state"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return res.Status.Code
	}

	if got := get(stored.Id.OpaqueId); got != rpc.Code_CODE_OK {
		t.Fatalf("get of a stored share: got %v, want OK", got)
	}
	if got := get("never-existed"); got != rpc.Code_CODE_NOT_FOUND {
		t.Errorf("get of an unknown share: got %v, want NOT_FOUND", got)
	}
	if got := update("never-existed"); got != rpc.Code_CODE_NOT_FOUND {
		t.Errorf("update of an unknown share: got %v, want NOT_FOUND", got)
	}

	// the owner withdraws the share: the recipient's copy is deleted
	if err := repo.DeleteReceivedShare(ctx, user, ref(stored.Id.OpaqueId)); err != nil {
		t.Fatal(err)
	}
	if got := get(stored.Id.OpaqueId); got != rpc.Code_CODE_NOT_FOUND {
		t.Errorf("get after the withdrawal: got %v, want NOT_FOUND", got)
	}
	if got := update(stored.Id.OpaqueId); got != rpc.Code_CODE_NOT_FOUND {
		t.Errorf("update after the withdrawal: got %v, want NOT_FOUND", got)
	}
}
