// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package backup

import (
	"context"
	"fmt"
	"sort"
	"strings"

	scPlugin "github.com/simple-container-com/api/pkg/plugin"
	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"
)

// ComponentMarkerSuffix names the non-secret `<res>-backup-component`
// output Provision exports so PreDestroy can find the component.
const ComponentMarkerSuffix = "-backup-component"

// Provision exported these before markers existed. Consumer stacks can read
// and decrypt parent outputs, so they are never used, only detected.
const (
	legacySigningKeySuffix  = "-signing-key"
	legacyOperatorKeySuffix = "-operator-key"
)

// PreDestroy is the backup's pre-destroy hook. On a consumer (child) stack
// destroy it deregisters the consumer from each backup it used (see
// DeregisterUsed). On the component's own destroy it only warns that scoped
// database users are left for the operator: the hook holds no operator key,
// so it cannot list tenants. Errors are logged, never returned.
func PreDestroy(ctx context.Context, publisher *scPlugin.Publisher, req *scpluginv1.PreDestroyRequest) error {
	publisher.Info("pre-destroy", fmt.Sprintf("backup component resource_type=%q stack=%q env=%q",
		req.GetResourceType(), req.GetHeader().GetStackName(), req.GetHeader().GetEnvironment()))

	outputs := req.GetStackOutputs()
	publisher.Info("pre-destroy", fmt.Sprintf("stack outputs: %d key(s)", len(outputs)))

	warnScopedUsersLeft(publisher, outputs)
	DeregisterUsed(ctx, publisher, req)

	return nil
}

func warnScopedUsersLeft(publisher *scPlugin.Publisher, outputs map[string][]byte) {
	components, legacy := discoverComponents(outputs)
	for _, res := range components {
		publisher.Warn("pre-destroy", fmt.Sprintf("scoped database users of tenants of component %q are not cleaned up automatically; "+
			"list its tenants with an operator token (GET /api/v1/tenants) and delete their scoped users", res))
	}
	if len(legacy) > 0 {
		publisher.Warn("pre-destroy", fmt.Sprintf("legacy key outputs found for component(s) %s (<name>%s, <name>%s); they are not used. "+
			"The next provision of this stack removes them. Rotate signingKey and operatorSigningKey: consumer stacks could read them",
			strings.Join(legacy, ", "), legacySigningKeySuffix, legacyOperatorKeySuffix))
	}
}

// discoverComponents returns every backup component in the stack outputs,
// found by its marker or, on stacks provisioned before markers, by a legacy
// signing-key output. legacy lists the components that still carry one.
func discoverComponents(outputs map[string][]byte) (components, legacy []string) {
	seen := map[string]bool{}
	for k := range outputs {
		if res, ok := strings.CutSuffix(k, ComponentMarkerSuffix); ok && res != "" {
			seen[res] = true
		}
		if res, ok := strings.CutSuffix(k, legacySigningKeySuffix); ok && res != "" {
			seen[res] = true
			legacy = append(legacy, res)
		}
	}
	for res := range seen {
		components = append(components, res)
	}
	sort.Strings(components)
	sort.Strings(legacy)
	return components, legacy
}
