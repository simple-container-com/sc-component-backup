// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/pkg/errors"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
	scPlugin "github.com/simple-container-com/api/pkg/plugin"
	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"
)

// DeregisterOnDestroyKey is the component setting that, when false, keeps a
// destroyed consumer registered.
const DeregisterOnDestroyKey = "deregisterOnDestroy"

const (
	deregisterJWTTTL  = 60 * time.Second
	deregisterTimeout = 30 * time.Second
	deregisterPath    = "/api/v1/tenants/"
)

// deregisterClient is swapped by tests.
var deregisterClient = &http.Client{Timeout: deregisterTimeout}

// DeregisterOnDestroy reads deregisterOnDestroy; absent or unparsable is true.
func DeregisterOnDestroy(raw map[string]any) bool {
	switch v := raw[DeregisterOnDestroyKey].(type) {
	case bool:
		return v
	case string:
		if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			return b
		}
	}
	return true
}

// DeregisterUsed retires the destroyed consumer (the header's stack, the same
// tenant ComputeProcess registered) from each backup it used. Nothing
// here fails the destroy: the service may be down or the tenant long gone.
func DeregisterUsed(ctx context.Context, publisher *scPlugin.Publisher, req *scpluginv1.PreDestroyRequest) {
	stack := req.GetHeader().GetStackName()
	for _, u := range req.GetUsedResources() {
		name := u.GetResourceName()
		if req.GetHeader().GetDryRun() {
			publisher.Info("pre-destroy", fmt.Sprintf("dry run: not deregistering %q from %q", stack, name))
			continue
		}
		raw := usedResourceRaw(u)
		if !DeregisterOnDestroy(raw) {
			publisher.Info("pre-destroy", fmt.Sprintf("%s is false on %q: %q stays registered", DeregisterOnDestroyKey, name, stack))
			continue
		}
		status, err := deregisterOne(ctx, stack, req.GetHeader().GetProjectName(), u, raw, NewSecretResolver(req.GetHeader()))
		switch {
		case err != nil:
			publisher.Warn("pre-destroy", fmt.Sprintf("deregister %q from %q failed, destroy continues: %v", stack, name, err))
		case status == http.StatusNotFound:
			publisher.Info("pre-destroy", fmt.Sprintf("%q was not registered with %q", stack, name))
		default:
			publisher.Info("pre-destroy", fmt.Sprintf("deregistered %q from %q", stack, name))
		}
	}
}

func usedResourceRaw(u *scpluginv1.PreDestroyUsedResource) map[string]any {
	if b := u.GetComponentRaw(); len(b) > 0 {
		var raw map[string]any
		if err := json.Unmarshal(b, &raw); err == nil {
			return raw
		}
	}
	return scPlugin.InputsToPlain(u.GetInputs())
}

// parentOutputString reads one auto.OutputValue JSON off the parent outputs.
func parentOutputString(u *scpluginv1.PreDestroyUsedResource, key string) string {
	var v struct {
		Value any `json:"value"`
	}
	if err := json.Unmarshal(u.GetParentOutputs()[key], &v); err != nil {
		return ""
	}
	s, _ := v.Value.(string)
	return s
}

// deregisterServiceURL follows ComputeProcess: the `<name>-service-url`
// export, then the dispatched template's per-component URL exports.
func deregisterServiceURL(u *scpluginv1.PreDestroyUsedResource, _ map[string]any) (string, error) {
	name := u.GetResourceName()
	if s := parentOutputString(u, name+"-service-url"); !isUnsetServiceURL(s) {
		return s, nil
	}
	var parent pApi.ParentInfo
	if err := json.Unmarshal(u.GetParentInfoJson(), &parent); err == nil && parent.StackName != "" {
		for _, env := range []string{parent.ParentEnv, parent.StackEnv} {
			for _, key := range parentFunctionURLKeys(parent.StackName, name, env) {
				if s := parentOutputString(u, key); !isUnsetServiceURL(s) {
					return s, nil
				}
			}
		}
	}
	return "", errors.Errorf("no %s-service-url or template URL in the parent outputs", name)
}

// mintDeregisterJWT carries the consumer stack as both tenant and sub; the
// service accepts it for that tenant only.
func mintDeregisterJWT(signingKey, stack, project string, lifetime time.Duration) (string, error) {
	now := time.Now().UTC()
	claims := jwt.MapClaims{
		"op":     "deregister",
		"tenant": stack,
		"sub":    stack,
		"iat":    now.Unix(),
		"nbf":    now.Unix(),
		"exp":    now.Add(lifetime).Unix(),
	}
	withProject(claims, project)
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(signingKey))
}

func deregisterOne(ctx context.Context, stack, project string, u *scpluginv1.PreDestroyUsedResource, raw map[string]any, resolve ResolveSecretFunc) (int, error) {
	if stack == "" {
		return 0, errors.New("no consumer stack name on the request")
	}
	signingKey, _ := raw["signingKey"].(string)
	signingKey, _ = TenantSigningKey(ctx, resolve, u.GetResourceName(), project, signingKey)
	if signingKey == "" {
		return 0, errors.New("neither a project key nor signingKey is available for the component")
	}
	serviceURL, err := deregisterServiceURL(u, raw)
	if err != nil {
		return 0, err
	}
	token, err := mintDeregisterJWT(signingKey, stack, project, deregisterJWTTTL)
	if err != nil {
		return 0, errors.Wrap(err, "mint the deregistration JWT")
	}
	// Like ComputeProcess, PreDestroy runs on the SC host, which cannot resolve
	// a *.svc.cluster.local URL: without the tunnel the tenant stays registered
	// and the service keeps backing up a database the destroy just removed.
	reachURL, closeTunnel, err := registrationURLForCompute(ctx, raw, serviceURL)
	if err != nil {
		return 0, errors.Wrap(err, "open the deregistration tunnel")
	}
	defer closeTunnel()
	reqCtx, cancel := context.WithTimeout(ctx, deregisterTimeout)
	defer cancel()
	target := strings.TrimRight(reachURL, "/") + deregisterPath + url.PathEscape(stack)
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodDelete, target, nil)
	if err != nil {
		return 0, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("User-Agent", userAgent)
	resp, err := deregisterClient.Do(httpReq)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, errors.Errorf("DELETE %s: http %d: %s", target, resp.StatusCode, strings.TrimSpace(string(body)))
}
