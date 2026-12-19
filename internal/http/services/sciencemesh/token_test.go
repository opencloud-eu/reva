// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package sciencemesh

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gateway "github.com/cs3org/go-cs3apis/cs3/gateway/v1beta1"
	userpb "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"
	invitepb "github.com/cs3org/go-cs3apis/cs3/ocm/invite/v1beta1"
	rpc "github.com/cs3org/go-cs3apis/cs3/rpc/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/rgrpc/todo/pool"
	cs3mocks "github.com/opencloud-eu/reva/v3/tests/cs3mocks/mocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func TestDeleteAcceptedProviderOmission(t *testing.T) {
	const actor = "Actor@directory"
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	require.NoError(t, form.WriteField("user_id", actor))
	require.NoError(t, form.Close())
	for _, tc := range []struct {
		name, query, contentType, data string
	}{
		{name: "JSON", contentType: "application/json", data: `{"user_id":"Actor@directory"}`},
		{name: "form", contentType: form.FormDataContentType(), data: body.String()},
		{name: "urlencoded", contentType: "application/x-www-form-urlencoded; charset=utf-8", data: "user_id=Actor%40directory"},
		{name: "query", query: "?user_id=Actor%40directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodDelete, "/delete-accepted-user"+tc.query, strings.NewReader(tc.data))
			r.Header.Set("Content-Type", tc.contentType)
			got, err := getDeleteAcceptedRequest(r)
			require.NoError(t, err)
			require.Equal(t, http.MethodDelete, r.Method)
			require.Equal(t, actor, got.UserID)
			require.Empty(t, got.Idp)
		})
	}
}

func TestDeleteAcceptedUserMapsStoreOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name string
		code rpc.Code
		want int
	}{
		{"removed", rpc.Code_CODE_OK, http.StatusOK},
		{"ambiguous", rpc.Code_CODE_INVALID_ARGUMENT, http.StatusBadRequest},
		{"wrong owner", rpc.Code_CODE_PERMISSION_DENIED, http.StatusInternalServerError},
		{"store failure", rpc.Code_CODE_INTERNAL, http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw := cs3mocks.NewGatewayAPIClient(t)
			req := &invitepb.DeleteAcceptedUserRequest{
				RemoteUserId: &userpb.UserId{OpaqueId: "Actor@directory", Type: userpb.UserType_USER_TYPE_FEDERATED},
			}
			gw.On("DeleteAcceptedUser", mock.Anything, req).Return(&invitepb.DeleteAcceptedUserResponse{
				Status: &rpc.Status{Code: tc.code, Message: "store detail"},
			}, nil).Once()
			const id = "passthrough:///delete-accepted-user"
			selector := pool.GetSelector("GatewaySelector", id, func(grpc.ClientConnInterface) gateway.GatewayAPIClient { return gw })
			t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + id) })
			h := tokenHandler{gatewaySelector: selector}
			r := httptest.NewRequest(http.MethodDelete, "/delete-accepted-user", strings.NewReader("user_id=Actor%40directory"))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			h.DeleteAccepted(w, r)
			require.Equal(t, tc.want, w.Code)
			require.NotContains(t, w.Body.String(), "store detail")
		})
	}
}

func TestDeleteAcceptedRejectsBlankUserID(t *testing.T) {
	for _, tc := range []struct {
		name, contentType, data, query string
	}{
		{name: "JSON empty", contentType: "application/json", data: `{"idp":"directory","user_id":""}`},
		{name: "JSON spaces", contentType: "application/json", data: `{"idp":"directory","user_id":"  \t"}`},
		{name: "JSON omitted", contentType: "application/json", data: `{"idp":"directory"}`},
		{name: "form empty", contentType: "application/x-www-form-urlencoded", data: "idp=directory&user_id="},
		{name: "form spaces", contentType: "application/x-www-form-urlencoded", data: "idp=directory&user_id=%20%20"},
		{name: "form omitted", contentType: "application/x-www-form-urlencoded", data: "idp=directory"},
		{name: "query spaces", query: "?idp=directory&user_id=%20"},
		{name: "no parameters"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The mock has no expectations, so any gateway call fails the test.
			gw := cs3mocks.NewGatewayAPIClient(t)
			const id = "passthrough:///delete-accepted-blank"
			selector := pool.GetSelector("GatewaySelector", id, func(grpc.ClientConnInterface) gateway.GatewayAPIClient { return gw })
			t.Cleanup(func() { pool.RemoveSelector("GatewaySelector" + id) })
			h := tokenHandler{gatewaySelector: selector}
			r := httptest.NewRequest(http.MethodDelete, "/delete-accepted-user"+tc.query, strings.NewReader(tc.data))
			if tc.contentType != "" {
				r.Header.Set("Content-Type", tc.contentType)
			}
			w := httptest.NewRecorder()
			h.DeleteAccepted(w, r)
			require.Equal(t, http.StatusBadRequest, w.Code)
		})
	}
}
