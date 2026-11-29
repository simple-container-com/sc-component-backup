// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package backup

import (
	"sort"

	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
)

// pendingUses returns the consumer's uses: entries (other than this
// component) that have emitted no env into the shared collector yet. SC
// core iterates uses: as a Go map (api pkg/clouds/pulumi/deploy.go), so a
// database processor may run after the backup's and be invisible here.
func pendingUses(uses []string, self string, collector pApi.ComputeContextCollector) []string {
	if len(uses) == 0 {
		return nil
	}
	seen := map[string]bool{}
	for _, e := range collector.EnvVariables() {
		seen[e.ResourceName] = true
	}
	for _, e := range collector.SecretEnvVariables() {
		seen[e.ResourceName] = true
	}
	var out []string
	for _, u := range uses {
		if u != "" && u != self && !seen[u] {
			out = append(out, u)
		}
	}
	sort.Strings(out)
	return out
}

// UsesFromClientDescriptor reads uses: from the raw client descriptor. On
// the wire core marshals StackClientDescriptor.Config under "Config" (its
// json:",inline" tag is not honoured by encoding/json), so the list sits at
// Config.config.uses; config.uses is accepted too.
func UsesFromClientDescriptor(raw map[string]any) []string {
	cfg, _ := raw["config"].(map[string]any)
	if outer, ok := raw["Config"].(map[string]any); ok {
		if inner, ok := outer["config"].(map[string]any); ok {
			cfg = inner
		}
	}
	list, _ := cfg["uses"].([]any)
	var out []string
	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
