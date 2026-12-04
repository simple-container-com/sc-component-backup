// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	scPlugin "github.com/simple-container-com/api/pkg/plugin"
	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"
	"github.com/simple-container-com/api/pkg/plugin/runtime"
)

type provisionMocks struct{}

func (provisionMocks) Call(a sdk.MockCallArgs) (resource.PropertyMap, error) {
	return a.Args.Copy(), nil
}

func (provisionMocks) NewResource(a sdk.MockResourceArgs) (string, resource.PropertyMap, error) {
	return a.Name, a.Inputs.Copy(), nil
}

// Consumer stacks read and decrypt parent outputs, so Provision must export
// neither key, secret-wrapped or not.
func TestProvision_ExportsNoSigningKeys(t *testing.T) {
	const sk, opk = "0123456789abcdef0123456789abcdef-signing", "fedcba9876543210fedcba9876543210-operator"
	raw, _ := json.Marshal(map[string]any{"deployTo": "cloudrun", "signingKey": sk, "operatorSigningKey": opk})

	var resp *scpluginv1.ProvisionResponse
	var provErr error
	_ = sdk.RunErr(func(ctx *sdk.Context) error {
		p := &backupPlugin{
			progress: scPlugin.NewPublisher(0),
			provisionContextOpts: []runtime.ContextOption{runtime.WithContextFactory(
				func(context.Context, *scpluginv1.RequestHeader) (*sdk.Context, error) { return ctx, nil })},
		}
		resp, provErr = p.Provision(context.Background(), &scpluginv1.ProvisionRequest{
			Header:                &scpluginv1.RequestHeader{StackName: "infra", Environment: "staging"},
			ResourceType:          "sc-backup",
			ResourceName:          "my-backup",
			ComponentRaw:          raw,
			DependencyOutputsJson: []byte(`{"_deployed_service":"https://backup.example.com"}`),
		})
		return nil
	}, sdk.WithMocks("project", "stack", provisionMocks{}))
	if provErr != nil {
		t.Fatalf("Provision: %v", provErr)
	}

	names := make([]string, 0, len(resp.GetOutputs()))
	for k, v := range resp.GetOutputs() {
		names = append(names, k)
		if strings.Contains(v.String(), sk) || strings.Contains(v.String(), opk) {
			t.Errorf("output %q carries a key value", k)
		}
	}
	slices.Sort(names)
	if want := []string{"my-backup-backup-component", "my-backup-service-url"}; !slices.Equal(names, want) {
		t.Fatalf("exports = %v, want %v", names, want)
	}
	if got := resp.GetOutputs()["my-backup-backup-component"]; got.GetSecret() || got.GetStringValue() != "true" {
		t.Errorf("marker = %v, want non-secret \"true\"", got)
	}
}
