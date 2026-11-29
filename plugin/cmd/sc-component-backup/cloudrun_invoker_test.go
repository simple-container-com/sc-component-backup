// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import "testing"

func TestCloudRunDefaults_InvokerAndSelfTokenCreator(t *testing.T) {
	cr := resolvedDefaults(t)["cloudrun"].(map[string]any)
	if cr["invoker"] != "public-iam-disabled" {
		t.Fatalf("invoker = %#v: allUsers is rejected under Domain Restricted Sharing", cr["invoker"])
	}
	if cr["selfTokenCreator"] != true {
		t.Fatalf("selfTokenCreator = %#v: signed download URLs need signBlob on the runtime SA", cr["selfTokenCreator"])
	}
	for _, r := range cr["roles"].([]any) {
		if r == "roles/iam.serviceAccountTokenCreator" {
			t.Fatal("token creator must be self-scoped, not project-wide")
		}
	}
}
