// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package share

import (
	"errors"

	ocm "github.com/cs3org/go-cs3apis/cs3/sharing/ocm/v1beta1"
	typespb "github.com/cs3org/go-cs3apis/cs3/types/v1beta1"
	"github.com/opencloud-eu/reva/v3/pkg/utils"
)

const finalizedVersionKey = "ocm-finalized-version"

// SetFinalizedVersion tells the gateway which version of the share an update
// produced, as a later read can return the version of another update. It carries
// only the ID, the rights, the expiration and the modification time. An older
// gateway passes the entry on to its caller, so it must never hold the token.
func SetFinalizedVersion(res *ocm.UpdateOCMShareResponse, sh *ocm.Share) error {
	data, err := utils.MarshalProtoV1ToJSON(&ocm.Share{
		Id: sh.GetId(), AccessMethods: sh.GetAccessMethods(), Expiration: sh.GetExpiration(), Mtime: sh.GetMtime(),
	})
	if err != nil {
		return err
	}
	if res.Opaque == nil {
		res.Opaque = &typespb.Opaque{}
	}
	if res.Opaque.Map == nil {
		res.Opaque.Map = map[string]*typespb.OpaqueEntry{}
	}
	res.Opaque.Map[finalizedVersionKey] = &typespb.OpaqueEntry{Decoder: "json", Value: data}
	return nil
}

// TakeFinalizedVersion removes the entry from the response and returns it. It
// returns nil if the provider did not set one.
func TakeFinalizedVersion(res *ocm.UpdateOCMShareResponse) (*ocm.Share, error) {
	entry, ok := res.GetOpaque().GetMap()[finalizedVersionKey]
	if !ok {
		return nil, nil
	}
	delete(res.Opaque.Map, finalizedVersionKey)
	if len(res.Opaque.Map) == 0 {
		res.Opaque = nil
	}
	sh := &ocm.Share{}
	if entry.GetDecoder() != "json" || utils.UnmarshalJSONToProtoV1(entry.GetValue(), sh) != nil || sh.GetMtime() == nil {
		return nil, errors.New("invalid finalized OCM share version")
	}
	return sh, nil
}
