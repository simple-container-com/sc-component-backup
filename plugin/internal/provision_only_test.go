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

// testResolve is the core's ResolveSecret for a test; nil means an older core.
var testResolve ResolveSecretFunc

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
		_, perr := NewProcessor(ProcessorConfig{HTTPClient: srv.Client(), Project: project, ResolveSecret: testResolve}).Process(ctx, api.Stack{}, input, col, pApi.ProvisionParams{})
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

// Core strips signingKey from a consumer's view (provision-only): the project
// key signs, and a project without one fails naming the secret to seal.
func TestProcess_ConsumerWithoutSigningKey(t *testing.T) {
	const projectKey = "the-project-key-for-app-0123456789abcdef"
	testResolve = func(_ context.Context, ref string) (string, bool) {
		if ref == "my-backup-project-key--app" {
			return projectKey, true
		}
		return "", false
	}
	t.Cleanup(func() { testResolve = nil })

	_, bearer, _ := runConsumerProcessAs(t, map[string]any{}, "app")
	if _, err := jwt.Parse(bearer, func(*jwt.Token) (any, error) { return []byte(projectKey), nil }, jwt.WithValidMethods([]string{"HS256"})); err != nil {
		t.Fatalf("register token not signed with the project key: %v", err)
	}

	input := api.ResourceInput{
		Descriptor:  &api.ResourceDescriptor{Type: "sc-backup", Name: "my-backup", Config: api.Config{Config: map[string]any{"_test_service_url": "http://127.0.0.1:1"}}},
		StackParams: &api.StackParams{StackName: "app--staging", Environment: "staging"},
	}
	col := pApi.NewComputeContextCollector(context.Background(), logger.New(), "app--staging", "staging")
	var procErr error
	_ = sdk.RunErr(func(ctx *sdk.Context) error {
		_, procErr = NewProcessor(ProcessorConfig{Project: "other", ResolveSecret: testResolve}).Process(ctx, api.Stack{}, input, col, pApi.ProvisionParams{})
		return nil
	}, sdk.WithMocks("project", "stack", noopMocks{}))
	if procErr == nil || !strings.Contains(procErr.Error(), `"my-backup-project-key--other"`) {
		t.Errorf("project without a key: err = %v, want it to name the project key", procErr)
	}
}
