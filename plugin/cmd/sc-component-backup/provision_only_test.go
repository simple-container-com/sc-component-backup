// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"context"
	"slices"
	"testing"

	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"

	backupApi "github.com/simple-container-com/sc-component-backup/api"
)

func TestSchema_ComponentProvisionOnlyFields(t *testing.T) {
	resp, err := (&backupPlugin{}).Schema(context.Background(), &scpluginv1.SchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	m := resp.GetComponentProvisionOnlyFields()
	if len(m) != 1 {
		t.Fatalf("component_provision_only_fields = %v, want one entry for %q", m, backupApi.ResourceType)
	}
	got := slices.Sorted(slices.Values(m[backupApi.ResourceType].GetValues()))
	want := []string{"acceptLegacyTenantKey", "migrationToken", "notify", "notifyToken", "operatorPassword", "operatorSigningKey", "schedulerToken"}
	if !slices.Equal(got, want) {
		t.Errorf("provision-only fields = %v, want %v", got, want)
	}
	for _, k := range []string{"signingKey", "databases", "atlasAdmin", "cloudSqlInstances", "cloudSqlPrivateIp", "tenantEnvironments", "deregisterOnDestroy"} {
		if slices.Contains(got, k) {
			t.Errorf("%s is read by ComputeProcess and must never be provision-only", k)
		}
	}
}
