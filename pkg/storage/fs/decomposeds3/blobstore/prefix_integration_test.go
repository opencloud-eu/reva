// SPDX-License-Identifier: Apache-2.0

package blobstore

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"github.com/opencloud-eu/reva/v3/pkg/storage/pkg/decomposedfs/node"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testS3Blobstore(t *testing.T) *Blobstore {
	t.Helper()
	endpoint := os.Getenv("REVA_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("set REVA_TEST_S3_ENDPOINT, REVA_TEST_S3_ACCESS_KEY and REVA_TEST_S3_SECRET_KEY for S3 integration tests")
	}
	bs, err := New(endpoint, "us-east-1", "oc-prefix-test-"+uuid.NewString(),
		os.Getenv("REVA_TEST_S3_ACCESS_KEY"), os.Getenv("REVA_TEST_S3_SECRET_KEY"),
		Options{Prefix: "opencloud/", SendContentMd5: true, PartSize: 5 * 1024 * 1024})
	require.NoError(t, err)
	require.NoError(t, bs.client.MakeBucket(t.Context(), bs.bucket, minio.MakeBucketOptions{}))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for object := range bs.client.ListObjects(ctx, bs.bucket, minio.ListObjectsOptions{Recursive: true}) {
			if assert.NoError(t, object.Err) {
				assert.NoError(t, bs.client.RemoveObject(ctx, bs.bucket, object.Key, minio.RemoveObjectOptions{}))
			}
		}
		assert.NoError(t, bs.client.RemoveBucket(ctx, bs.bucket))
	})
	return bs
}

func TestS3FileRoundTrip(t *testing.T) {
	bs := testS3Blobstore(t)
	n := &node.Node{BaseNode: node.BaseNode{SpaceID: uuid.NewString()}, BlobID: uuid.NewString(), Blobsize: 4}
	source := t.TempDir() + "/blob"
	require.NoError(t, os.WriteFile(source, []byte("blob"), 0600))
	require.NoError(t, bs.Upload(n, source, ""))
	assertBlobContent(t, bs, n)
	require.NoError(t, bs.Delete(n))
}

func TestS3NamespaceIsolation(t *testing.T) {
	bs := testS3Blobstore(t)
	n := &node.Node{BaseNode: node.BaseNode{SpaceID: uuid.NewString()}, BlobID: uuid.NewString(), Blobsize: 4}
	key := strings.TrimPrefix(bs.Path(n), bs.prefix)
	sentinels := []string{key, "opencloud-other/" + key}
	for _, key := range sentinels {
		_, err := bs.client.PutObject(t.Context(), bs.bucket, key, strings.NewReader("root"), 4, minio.PutObjectOptions{})
		require.NoError(t, err)
	}
	require.NoError(t, bs.UploadFromReader(n, strings.NewReader("blob"), -1))
	assertBlobContent(t, bs, n)
	listed, err := bs.List()
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, n.SpaceID, listed[0].SpaceID)
	require.Equal(t, n.BlobID, listed[0].BlobID)
	require.NoError(t, bs.Delete(listed[0]))
	_, err = bs.Download(n)
	require.Error(t, err, "must not fall back to the root-level blob")
	for _, key := range sentinels {
		_, err := bs.client.StatObject(t.Context(), bs.bucket, key, minio.StatObjectOptions{})
		require.NoError(t, err, key)
	}
}

func assertBlobContent(t *testing.T, bs *Blobstore, n *node.Node) {
	t.Helper()
	rc, err := bs.Download(n)
	require.NoError(t, err)
	data, err := io.ReadAll(rc)
	require.NoError(t, rc.Close())
	require.NoError(t, err)
	require.Equal(t, "blob", string(data))
}
