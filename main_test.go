//===----------------------------------------------------------------------===//
// Copyright © 2026 Apple Inc. and the container-builder-shim project authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//   https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//===----------------------------------------------------------------------===//

package main

import (
	"net"
	"testing"
)

// The debug endpoints are unauthenticated, so they must not listen on a routable address.
func TestDebugEndpointsListenOnLoopbackOnly(t *testing.T) {
	endpoints := map[string]string{
		"pprof":          pprofAddress,
		"buildkit debug": buildkitDebugAddress,
	}
	for name, address := range endpoints {
		t.Run(name, func(t *testing.T) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				t.Fatalf("%q is not host:port: %v", address, err)
			}
			if port == "" {
				t.Errorf("%q has no port", address)
			}
			ip := net.ParseIP(host)
			if ip == nil || !ip.IsLoopback() {
				t.Errorf("%q listens on %q, which is not a loopback address", address, host)
			}
		})
	}
}
