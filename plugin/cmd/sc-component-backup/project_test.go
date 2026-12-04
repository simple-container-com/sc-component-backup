// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"testing"

	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"
)

func TestProcessorConfig_ProjectFromHeader(t *testing.T) {
	p := &backupPlugin{}
	req := &scpluginv1.ComputeProcessRequest{Header: &scpluginv1.RequestHeader{StackName: "app--staging", ProjectName: "app"}}
	if got := p.processorConfig(req, nil, nil).Project; got != "app" {
		t.Errorf("Project = %q, want the header's project_name", got)
	}
	if got := p.processorConfig(&scpluginv1.ComputeProcessRequest{}, nil, nil).Project; got != "" {
		t.Errorf("Project from an older core = %q, want empty", got)
	}
}
