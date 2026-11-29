// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/simple-container-com/api/pkg/api/logger"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
)

// resolvedDefaults runs the plugin's defaults through the same two passes
// SC core applies before a template sees them.
func resolvedDefaults(t *testing.T) map[string]any {
	t.Helper()
	interpolated := pApi.InterpolateDefaults(decodeDefaults(t), pApi.DefaultsContext{
		Name: "my-backup", Env: "staging", Stack: "infra",
	})
	collector := pApi.NewComputeContextCollector(context.Background(), logger.New(), "infra", "staging")
	collector.AddResourceTplExtension("my-backup", map[string]string{
		"scheduler-token": "tok-sched",
		"storage-bucket":  "backup-archives--staging",
	})
	if err := collector.ResolvePlaceholders(&interpolated); err != nil {
		t.Fatalf("ResolvePlaceholders: %v", err)
	}
	return interpolated
}

func TestCloudRunDefaults_ResolveAndMirrorAWS(t *testing.T) {
	d := resolvedDefaults(t)
	cr, ok := d["cloudrun"].(map[string]any)
	if !ok {
		t.Fatalf("no cloudrun block: %#v", d["cloudrun"])
	}
	b, _ := json.Marshal(cr)
	if strings.Contains(string(b), "${") || strings.Contains(string(b), pApi.DefaultsSentinel) {
		t.Fatalf("cloudrun block keeps an unresolved placeholder: %s", b)
	}
	if cr["maxInstances"] != float64(1) || cr["cpuIdle"] != true {
		t.Fatalf("scaling: %v %v", cr["maxInstances"], cr["cpuIdle"])
	}
	if st, _ := cr["storage"].(map[string]any); st["type"] != "gcs" || st["bucket"] != "backup-archives--staging" {
		t.Fatalf("storage: %#v", cr["storage"])
	}

	env := cr["env"].(map[string]any)
	if env["GOEMBEDB_GCS_BUCKET"] != "backup-archives--staging" {
		t.Fatalf("GOEMBEDB_GCS_BUCKET = %#v", env["GOEMBEDB_GCS_BUCKET"])
	}
	// Every top-level env entry that only makes sense on AWS is removed.
	awsOnly := []string{"GOEMBEDB_S3_BUCKET", "STORAGE_REGION"}
	for k, v := range d["env"].(map[string]any) {
		if s, _ := v.(string); strings.HasPrefix(k, "BACKUP_ECS_") || strings.Contains(s, "subnets-csv") {
			awsOnly = append(awsOnly, k)
		}
	}
	for _, k := range awsOnly {
		if v, ok := env[k]; !ok || v != "" {
			t.Errorf("cloudrun.env must blank AWS-only %s, got %#v (present=%v)", k, v, ok)
		}
	}

	roles := map[string]bool{}
	for _, br := range cr["bucketRoles"].([]any) {
		m := br.(map[string]any)
		if m["bucket"] != "backup-archives--staging" {
			t.Fatalf("bucketRoles bucket %#v", m["bucket"])
		}
		roles[m["role"].(string)] = true
	}
	for _, r := range []string{"roles/storage.objectAdmin", "roles/storage.objectCreator", "roles/storage.objectViewer"} {
		if !roles[r] {
			t.Errorf("missing bucket role %s", r)
		}
	}
	if rs := cr["roles"].([]any); len(rs) != 1 || rs[0] != "roles/cloudsql.client" {
		t.Fatalf("project roles %#v", rs)
	}

	scheds := cr["schedules"].([]any)
	if len(scheds) != 1 {
		t.Fatalf("schedules %#v", scheds)
	}
	s := scheds[0].(map[string]any)
	if s["appToken"] != "tok-sched" {
		t.Fatalf("appToken %#v (must be the bare token, no Bearer)", s["appToken"])
	}
	var lambdaReq struct {
		Path       string `json:"path"`
		HTTPMethod string `json:"httpMethod"`
		Body       string `json:"body"`
	}
	if err := json.Unmarshal([]byte(scheduleRequestOf(t, d)), &lambdaReq); err != nil {
		t.Fatal(err)
	}
	if s["path"] != lambdaReq.Path || s["method"] != lambdaReq.HTTPMethod || s["body"] != lambdaReq.Body {
		t.Fatalf("cloud scheduler %v %v %v != lambda %+v", s["method"], s["path"], s["body"], lambdaReq)
	}
	name, _ := s["name"].(string)
	if len(name) == 0 || len(name) > 30 || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
		t.Fatalf("schedule name %q breaks the [a-z0-9-]{1,30} rule", name)
	}

	// Same cadence as bk-tick on AWS: the tick drives go-embedb replay.
	lambdaExpr := decodeDefaults(t)["cloudExtras"].(map[string]any)["lambdaSchedules"].([]any)[0].(map[string]any)["expression"].(string)
	lambdaCadence, err := parseRateExpression(lambdaExpr)
	if err != nil {
		t.Fatal(err)
	}
	if got := cronEveryNMinutes(t, s["cron"].(string)); got != lambdaCadence {
		t.Fatalf("cloud scheduler fires every %s, EventBridge every %s", got, lambdaCadence)
	}
	if dl, _ := s["attemptDeadline"].(float64); dl < 15 || dl > 1800 {
		t.Fatalf("attemptDeadline %v outside Cloud Scheduler's 15..1800", s["attemptDeadline"])
	}
	if to, _ := cr["timeout"].(float64); to < 1 || to > 3600 {
		t.Fatalf("timeout %v outside 1..3600", cr["timeout"])
	}
}

func cronEveryNMinutes(t *testing.T, cron string) time.Duration {
	t.Helper()
	f := strings.Fields(cron)
	if len(f) != 5 || f[1] != "*" || f[2] != "*" || f[3] != "*" || f[4] != "*" || !strings.HasPrefix(f[0], "*/") {
		t.Fatalf("cron %q is not */N * * * *", cron)
	}
	n, err := time.ParseDuration(strings.TrimPrefix(f[0], "*/") + "m")
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSchema_AllowsCloudRunOverrides(t *testing.T) {
	resp, err := (&backupPlugin{}).Schema(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{}
	for _, v := range resp.GetComponentAllowedOverrides()["sc-backup"].GetValues() {
		allowed[v] = true
	}
	for _, k := range []string{"cloudrun", "cloudSqlInstances", "cloudSqlPrivateIp"} {
		if !allowed[k] {
			t.Errorf("%q not in ComponentAllowedOverrides; SC core refuses the stack at parse time", k)
		}
	}
}
