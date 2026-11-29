// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"testing"

	"github.com/simple-container-com/sc-component-backup/service/internal/backup/project"
	"github.com/simple-container-com/sc-component-backup/service/internal/backup/scheduler"
	"github.com/simple-container-com/sc-component-backup/service/internal/tenant"
)

func cloudSQLTenant(password string) tenant.Record {
	return tenant.Record{StackName: "app--staging", Resources: []tenant.Resource{{
		Type: "postgres", Name: "app--staging",
		Connection: map[string]string{"driver": "postgres", "instance": "p:r:i", "user": "app", "password": password, "database": "app"},
	}}}
}

// Cloud SQL tenants carry instance+user+password, never a uri; the SPA
// must not flag them as unconfigured.
func TestURISet_CloudSQLTenant(t *testing.T) {
	if !mergedResponse(cloudSQLTenant("pw"), true, project.Config{}, false).URISet {
		t.Fatal("project view: Cloud SQL tenant shown as unconfigured")
	}
	if !tenantToProjectSummary(context.Background(), cloudSQLTenant("pw"), scheduler.NewInMemoryRunStore()).URISet {
		t.Fatal("overview: Cloud SQL tenant shown as unconfigured")
	}
	if mergedResponse(cloudSQLTenant(""), true, project.Config{}, false).URISet {
		t.Fatal("an instance without a password is not a usable credential")
	}
}
