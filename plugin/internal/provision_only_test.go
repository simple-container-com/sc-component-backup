// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package backup

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/api/logger"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
)

type noopMocks struct{}

func (noopMocks) Call(a sdk.MockCallArgs) (resource.PropertyMap, error) { return a.Args.Copy(), nil }

func (noopMocks) NewResource(a sdk.MockResourceArgs) (string, resource.PropertyMap, error) {
	return a.Name, a.Inputs.Copy(), nil
}

const provisionOnlyTestKey = "test-signing-key"

// runConsumerProcess drives Process the way runtime.ResourceInputForComputeProcess
// hands it component_raw, with a Cloud SQL Postgres sibling discovered.
func runConsumerProcess(t *testing.T, raw map[string]any) (body string, bearer string, col pApi.ComputeContextCollector) {
	t.Helper()
	return runConsumerProcessAs(t, raw, "")
}

// runConsumerProcessAs is runConsumerProcess with RequestHeader.project_name
// set to project.
func runConsumerProcessAs(t *testing.T, raw map[string]any, project string) (body string, bearer string, col pApi.ComputeContextCollector) {
	t.Helper()
	var mu sync.Mutex
	var bodies, tokens []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		tokens = append(tokens, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	raw["_test_service_url"] = srv.URL
	raw["cloudSqlInstances"] = map[string]any{"pg": "proj:europe-west1:pg"}

	col = pApi.NewComputeContextCollector(context.Background(), logger.New(), "app--staging", "staging")
	for k, v := range map[string]string{"POSTGRES_USERNAME": "app", "POSTGRES_DATABASE": "app"} {
		col.AddEnvVariableIfNotExist(k, v, gcpCloudSQLPostgresType, "pg", "infra")
	}
	col.AddSecretEnvVariableIfNotExist("POSTGRES_PASSWORD", "pg-pass", gcpCloudSQLPostgresType, "pg", "infra")

	input := api.ResourceInput{
		Descriptor:  &api.ResourceDescriptor{Type: "sc-backup", Name: "my-backup", Config: api.Config{Config: raw}},
		StackParams: &api.StackParams{StackName: "app--staging", Environment: "staging"},
	}
	err := sdk.RunErr(func(ctx *sdk.Context) error {
		_, perr := NewProcessor(ProcessorConfig{HTTPClient: srv.Client(), Project: project}).Process(ctx, api.Stack{}, input, col, pApi.ProvisionParams{})
		return perr
	}, sdk.WithMocks("project", "stack", noopMocks{}))
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(bodies) != 1 {
		t.Fatalf("register calls = %d, want 1", len(bodies))
	}
	return bodies[0], tokens[0], col
}

// TestProcess_RegistersWithoutProvisionOnlyFields: core strips the keys the
// Schema declares provision-only from component_raw; the hook must still mint
// with signingKey and register, and never have read those keys.
func TestProcess_RegistersWithoutProvisionOnlyFields(t *testing.T) {
	stripped, bearer, col := runConsumerProcess(t, map[string]any{"signingKey": provisionOnlyTestKey})

	keyFn := func(*jwt.Token) (any, error) { return []byte(provisionOnlyTestKey), nil }
	if _, err := jwt.Parse(bearer, keyFn, jwt.WithValidMethods([]string{"HS256"})); err != nil {
		t.Fatalf("register token not signed with signingKey: %v", err)
	}
	var tok string
	for _, v := range col.SecretEnvVariables() {
		if v.Name == backupTokenVar {
			tok = v.Value
		}
	}
	if _, err := jwt.Parse(tok, keyFn, jwt.WithValidMethods([]string{"HS256"})); err != nil {
		t.Fatalf("%s not minted with signingKey: %v", backupTokenVar, err)
	}
	var rec TenantRecord
	if err := json.Unmarshal([]byte(stripped), &rec); err != nil || len(rec.Resources) != 1 || rec.Resources[0].Connection["instance"] != "proj:europe-west1:pg" {
		t.Fatalf("registered %s (err %v)", stripped, err)
	}

	full, fullBearer, _ := runConsumerProcess(t, map[string]any{
		"signingKey":       provisionOnlyTestKey,
		"operatorPassword": "op-pass",
		"schedulerToken":   "sched-token",
		"migrationToken":   "mig-token",
		"notify":           map[string]any{"url": "https://notify.example.com"},
		"notifyToken":      "notify-token",
		// Must not be read: a token signed with it would be refused.
		"operatorSigningKey": "operator-signing-key",
	})
	if _, err := jwt.Parse(fullBearer, keyFn, jwt.WithValidMethods([]string{"HS256"})); err != nil {
		t.Errorf("register token not signed with signingKey when operatorSigningKey is present: %v", err)
	}
	if full != stripped {
		t.Errorf("provision-only keys changed what ComputeProcess registers:\n without: %s\n with:    %s", stripped, full)
	}
}

// The register token, which the consumer also receives as its token env, carries
// the header's project as its project claim, and none against an older core.
func TestProcess_RegisterTokenCarriesProject(t *testing.T) {
	for _, project := range []string{"app", ""} {
		_, bearer, _ := runConsumerProcessAs(t, map[string]any{"signingKey": provisionOnlyTestKey}, project)
		claims := jwt.MapClaims{}
		if _, _, err := jwt.NewParser().ParseUnverified(bearer, claims); err != nil {
			t.Fatalf("parse token: %v", err)
		}
		got, has := claims["project"].(string)
		if project == "" && has {
			t.Errorf("no project_name: token carries project=%q, want no project claim", got)
		}
		if project != "" && got != project {
			t.Errorf("token project=%q, want %q", got, project)
		}
	}
}
