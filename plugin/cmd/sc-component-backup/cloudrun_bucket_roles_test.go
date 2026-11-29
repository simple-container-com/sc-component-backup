// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import "testing"

// objectAdmin already includes create and view; the other two only added
// IAM bindings to every deploy.
func TestCloudRunDefaults_SingleBucketRole(t *testing.T) {
	cr := resolvedDefaults(t)["cloudrun"].(map[string]any)
	roles := cr["bucketRoles"].([]any)
	if len(roles) != 1 || roles[0].(map[string]any)["role"] != "roles/storage.objectAdmin" {
		t.Fatalf("bucketRoles = %#v, want only roles/storage.objectAdmin", roles)
	}
}
