package gateway

import (
	"context"
	"testing"

	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/status"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
)

// fakeOCMShareProvider answers the read of a received share with a fixed status
// and records whether the update was reached.
type fakeOCMShareProvider struct {
	ocm.OcmAPIClient
	read    *rpc.Status
	updated bool
}

func (f *fakeOCMShareProvider) GetReceivedOCMShare(context.Context, *ocm.GetReceivedOCMShareRequest, ...grpc.CallOption) (*ocm.GetReceivedOCMShareResponse, error) {
	return &ocm.GetReceivedOCMShareResponse{Status: f.read, Share: &ocm.ReceivedShare{Id: &ocm.ShareId{OpaqueId: "share-1"}}}, nil
}

func (f *fakeOCMShareProvider) UpdateReceivedOCMShare(ctx context.Context, _ *ocm.UpdateReceivedOCMShareRequest, _ ...grpc.CallOption) (*ocm.UpdateReceivedOCMShareResponse, error) {
	f.updated = true
	return &ocm.UpdateReceivedOCMShareResponse{Status: status.NewOK(ctx)}, nil
}

// The update of a received share starts with a read of it. A share that is not
// there stays not found for the caller, other failures stay internal.
func TestUpdateReceivedOCMShareKeepsTheReadStatus(t *testing.T) {
	const endpoint = "ocm-share-provider:9999"
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		read    *rpc.Status
		want    rpc.Code
		updated bool
	}{
		{"share not found", status.NewNotFound(ctx, "share not found"), rpc.Code_CODE_NOT_FOUND, false},
		{"read fails", status.NewInternal(ctx, "storage error"), rpc.Code_CODE_INTERNAL, false},
		{"share found", status.NewOK(ctx), rpc.Code_CODE_OK, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeOCMShareProvider{read: tc.read}
			pool.RemoveSelector("SharingOCMSelector" + endpoint)
			t.Cleanup(func() { pool.RemoveSelector("SharingOCMSelector" + endpoint) })
			pool.GetSelector[ocm.OcmAPIClient]("SharingOCMSelector", endpoint, func(grpc.ClientConnInterface) ocm.OcmAPIClient { return fake })
			s := &svc{c: &config{OCMShareProviderEndpoint: endpoint}}

			res, err := s.UpdateReceivedOCMShare(ctx, &ocm.UpdateReceivedOCMShareRequest{
				Share:      &ocm.ReceivedShare{Id: &ocm.ShareId{OpaqueId: "share-1"}, State: ocm.ShareState_SHARE_STATE_ACCEPTED},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"state"}},
			})

			require.NoError(t, err)
			require.Equal(t, tc.want, res.GetStatus().GetCode())
			require.Equal(t, tc.updated, fake.updated, "update reached the share provider")
		})
	}
}
