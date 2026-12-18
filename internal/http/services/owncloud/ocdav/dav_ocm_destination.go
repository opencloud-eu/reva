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

package ocdav

import (
	"net/url"
	"path"
	"strings"
)

// ocmLegacyDestination puts the share id in front of the path of a Destination
// header, the way the handler does for the source of a legacy (Basic) OCM
// request. base is the OCM base URI. A header that does not parse or is not
// below base is returned as it is, the move and copy handlers reject it. ok is
// false when the destination, once cleaned, leaves the share.
func ocmLegacyDestination(base, ocmshare, destination string) (string, bool) {
	u, err := url.ParseRequestURI(destination)
	if err != nil {
		return destination, true
	}
	parts := strings.Split(u.Path, base)
	if len(parts) != 2 {
		return destination, true
	}
	root := path.Join("/", ocmshare)
	dst := path.Join(root, parts[1])
	if dst != root && !strings.HasPrefix(dst, root+"/") {
		return "", false
	}
	u.Path = parts[0] + base + dst
	u.RawPath = ""
	return u.String(), true
}
