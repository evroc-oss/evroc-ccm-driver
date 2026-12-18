// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 evroc

package evroc

import (
	"context"
	"strings"
	"testing"

	ccmconfig "github.com/evroc-oss/evroc-ccm-driver/pkg/config"
)

func TestLBEnsureBackendServiceIPProtocol(t *testing.T) {
	const lbName, listener = "ccm-0123456789abcdef01234567", "http-80"

	for _, tc := range []struct {
		stackType string
		want      string
	}{
		{stackType: "", want: "IPv4"},
		{stackType: ccmconfig.StackTypeIPv4Only, want: "IPv4"},
		{stackType: ccmconfig.StackTypeDualStack, want: "IPv4"},
		{stackType: ccmconfig.StackTypeIPv6Only, want: "IPv6"},
	} {
		for _, conflict := range []bool{false, true} {
			name := tc.stackType
			if name == "" {
				name = "unset"
			}
			if conflict {
				name += " update"
			} else {
				name += " create"
			}
			t.Run(name, func(t *testing.T) {
				r := &sdkRecorder{
					conflict: conflict,
					lbName:   lbName,
					listener: listener,
					posts:    map[string]map[string]any{},
					patches:  map[string]map[string]any{},
					deletes:  map[string]bool{},
				}
				opts := lbEnsureOptions{
					Owner:            "test-project",
					Name:             lbName,
					PublicIPRef:      "/networking/projects/p/regions/r/publicIPs/ip",
					Listeners:        []listenerInput{{Name: listener, FrontendPort: 80, BackendPort: 30080}},
					BackendRefs:      []string{"/compute/projects/p/regions/r/virtualMachines/node-a"},
					BackendStackType: tc.stackType,
				}
				if _, err := lbEnsure(context.Background(), testSDKLBClient(t, r), opts); err != nil {
					t.Fatal(err)
				}

				requests, suffix := r.posts, "/backendServices"
				if conflict {
					requests, suffix = r.patches, "/backendServices/"+lbBackendServiceName(lbName, listener)
				}
				found := false
				for path, body := range requests {
					if !strings.HasSuffix(path, suffix) {
						continue
					}
					found = true
					spec := body["spec"].(map[string]any)
					if got := spec["ipProtocolSelection"]; got != tc.want {
						t.Errorf("ipProtocolSelection = %v, want %q: %v", got, tc.want, spec)
					}
				}
				if !found {
					t.Fatal("missing backend service request")
				}
			})
		}
	}
}
