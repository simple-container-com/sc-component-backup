// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package backup

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/pkg/errors"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/simple-container-com/api/pkg/api"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
	scPlugin "github.com/simple-container-com/api/pkg/plugin"
)

// Retry policy constants — per sc-components-platform design doc v1.3 §P3
// push-model operational contract. DO NOT lower the attempt count or the
// timeout without updating the design doc and reasoning about how
// consumer deploys behave when the Backup service is cold / rolling /
// 5xx-ing.
const (
	maxAttempts        = 3
	attemptTimeout     = 10 * time.Second
	jwtLifetime        = 60 * time.Second
	userAgent          = "sc-component-backup/0.0.1 (+https://github.com/simple-container-com/sc-component-backup)"
	signingKeyEnvVar   = "BACKUP_SIGNING_KEY" // on plugin side, from Provision inputs
	backupAgentURLVar  = "BACKUP_AGENT_URL"   // injected into consumer's env (plain)
	backupTokenVar     = "BACKUP_TOKEN"       // injected into consumer's env (secret, per-consumer)
	tenantsRegisterURL = "/api/v1/tenants/register"
)

// Backoff schedule, in seconds. Jitter ±25% applied per attempt.
var backoffSeconds = []int{1, 2, 4}

// ProcessorConfig carries per-plugin wiring into the ComputeProcessor fn.
// Progress is required; HTTPClient defaults to a sensible one with
// attemptTimeout per attempt (not the whole chain).
type ProcessorConfig struct {
	Progress   *scPlugin.Publisher
	HTTPClient *http.Client // nil → use default

	// PeerDialer opens a PeerClient to SC core's SCCore endpoint.
	// Supplied by main.go, which closes over the plugin's GRPC
	// broker + receives the current ComputeProcessRequest.header at
	// call time. REQUIRED — scoped-user mint happens exclusively via
	// peer-invoke to the database-owning plugin (sc-plugin-mongodb
	// for mongodb, etc.). A nil dialer disables scoped-user mint;
	// provisionScopedUsers returns an error naming the gap.
	PeerDialer func(ctx context.Context) (*scPlugin.PeerClient, error)

	// ConsumerUses is the consumer's uses: list (client descriptor).
	ConsumerUses []string

	// Project is RequestHeader.project_name, carried as the tenant token's
	// project claim. Empty against an older SC core.
	Project string

	// ResolveSecret looks up the per-project tenant key. Nil against an
	// older SC core.
	ResolveSecret ResolveSecretFunc
}

// Processor is the ComputeProcessor for a `uses: [my-backup]` consumer.
type Processor struct {
	cfg ProcessorConfig
}

func NewProcessor(cfg ProcessorConfig) *Processor {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: attemptTimeout}
	}
	return &Processor{cfg: cfg}
}

// Process is the push-register call.
//
//   - Reads the deployed service URL from the dependency outputs (the
//     `_deployed_service` key SC core's sidecar wrapper populates in
//     slice 1a; or a `<my-backup>-service-url` export from Provision).
//   - Mints a short-TTL HS256 JWT with the consumer stack as `tenant`.
//   - POSTs a tenant record to {service-url}/api/v1/tenants/register,
//     with the retry policy from design doc §P3.
//   - Injects BACKUP_AGENT_URL + BACKUP_TOKEN env into the consumer.
//
// The signing key is read from the plugin's own Provision inputs
// (`signingKey`); for the backup's purposes we expect the test harness to
// pass it via the DependencyOutputsJson or an env var in the plugin
// binary's process.
func (p *Processor) Process(ctx *sdk.Context, _ api.Stack, input api.ResourceInput, collector pApi.ComputeContextCollector, params pApi.ProvisionParams) (*api.ResourceOutput, error) {
	resName := input.Descriptor.Name
	resType := input.Descriptor.Type
	stackName := input.StackParams.StackName
	deps := params.ResourceOutputs

	// Slice 1d.4-redux: SC core doesn't populate `params.ResourceOutputs`
	// on consumer-side ComputeProcess today (api/pkg/clouds/pulumi/
	// provision.go:373-382), so deps is empty on the live path. Open a
	// StackReference to the parent as the fallback source — matching
	// sc-plugin-mongodb's precedent. Primary stays `deps` so the day
	// SC core populates that map, no plugin change is needed.
	parentRef, parentRefErr := newParentStackRef(ctx, stackName, resName, params.ParentStack)
	// A missing parent is a hard error only if deps is empty too. Hold
	// `parentRefErr` and defer the decision to each helper — service URL
	// lookup needs ParentInfo; signingKey reads only Config.Raw.
	serviceURL, err := p.readServiceURL(input, deps, params.ParentStack, parentRef, parentRefErr)
	if err != nil {
		return nil, errors.Wrapf(err, "component %q unable to resolve service URL", resName)
	}
	signingKey, keyErr := p.readSigningKey(input)
	signingKey, perProject := TenantSigningKey(ctx.Context(), p.cfg.ResolveSecret, resName, p.cfg.Project, signingKey)
	if keyErr != nil && !perProject {
		return nil, errors.Wrapf(keyErr, "component %q has neither its project key %q nor signingKey", resName, ProjectKeyRef(resName, p.cfg.Project))
	}
	if perProject && p.cfg.Progress != nil {
		p.cfg.Progress.Info("compute-process", fmt.Sprintf("signing tenant tokens with the project key %q", ProjectKeyRef(resName, p.cfg.Project)))
	}

	tenantToken, err := mintJWT(signingKey, stackName, p.cfg.Project, jwtLifetime)
	if err != nil {
		return nil, errors.Wrap(err, "mint per-consumer JWT")
	}

	record := TenantRecord{
		StackName: stackName,
		Version:   deriveConsumerVersion(input),
		Resources: readConsumerResources(input),
	}

	// Scoped-user provisioning via peer-invoke to the database-owning
	// plugin. Driver-agnostic: backup discovers DB siblings via env
	// vars (slice 1d.7); each driver maps to its owning plugin's name
	// (see driverPlugins in scoped_user.go); mint is a peer.PluginInvoke
	// call to that plugin's `mint-scoped-user` capability (api
	// v2026.11.63+, Tier-4 of sc-components-backup-scalar-defaults).
	//
	// No Atlas-specific knowledge in this plugin — operator writes NO
	// `atlasAdmin:` block. Credentials live on the mongodb resource;
	// the mongodb plugin uses them to mint via its own ComputeProcess-
	// stashed cache.
	//
	// Ordering caveat: `uses:` is processed in declaration order; this
	// only sees env vars emitted by siblings whose compute ran BEFORE
	// the backup component's. Operators must list `my-backup` LAST in
	// `uses:` for discovery to work. SC core sorting Component-type
	// processors last is a separate api follow-up.
	rawCfg, _ := extractConfigRaw(input.Descriptor)
	scopedResources, err := p.provisionScopedUsers(ctx.Context(), stackName, collector, rawCfg)
	if err != nil {
		return nil, errors.Wrapf(err, "component %q scoped-user provisioning", resName)
	}
	record.PendingResources = pendingUses(p.cfg.ConsumerUses, resName, collector)
	if len(record.PendingResources) > 0 && p.cfg.Progress != nil {
		p.cfg.Progress.Info("compute-process", fmt.Sprintf(
			"component %q: uses: entries %v had not run before this one (SC core walks uses: in map order); resources registered for them earlier are kept, new ones are picked up on the next deploy",
			resName, record.PendingResources,
		))
	}
	for _, r := range scopedResources {
		record.Resources = append(record.Resources, r)
		if p.cfg.Progress != nil {
			p.cfg.Progress.Info("compute-process", fmt.Sprintf("scoped user minted for tenant %q on database %q (discovered via %s)", stackName, r.Connection["database"], r.Connection["driver"]))
		}
	}

	// Discovery found nothing. The operator explicitly listed this
	// component in `uses:`, so "no databases" is far more likely to be a
	// discovery miss (a no-op/cached sibling resource, a `uses:` ordering
	// change, plugin version skew) than a genuine stateless consumer.
	//
	// Registering anyway would push a resource-less record. The service
	// now defends against that (tenants_register.go preserves existing
	// resources), but the plugin should not send a registration it knows
	// carries no information: an older service build would overwrite a
	// live scoped-user URI and silently stop backing the tenant up.
	//
	// Live-caught 2026-11-18 on forge-conductor — an unrelated deploy
	// wiped the resources of the fleet's largest DB (1.78 GB).
	//
	// WARN + skip rather than fail the deploy: a genuinely stateless
	// consumer that lists the component must not be blocked from
	// deploying, and the warning is visible in the deploy log.
	if len(record.Resources) == 0 {
		if p.cfg.Progress != nil {
			p.cfg.Progress.Warn("compute-process", fmt.Sprintf(
				"component %q: no database siblings discovered for tenant %q — SKIPPING registration so an existing record is not overwritten. If this consumer does have a DB, check that %q is listed LAST in its `uses:` (discovery only sees env from preceding entries).",
				resName, stackName, resName,
			))
		}
		collector.AddEnvVariableIfNotExist(backupAgentURLVar, serviceURL, resType, resName, stackName)
		collector.AddSecretEnvVariableIfNotExist(backupTokenVar, tenantToken, resType, resName, stackName)
		return &api.ResourceOutput{Ref: sdk.String(fmt.Sprintf("backup-compute:%s:%s", resType, resName)).ToStringOutput()}, nil
	}

	registrationURL, closeTunnel, err := registrationURLForCompute(ctx.Context(), rawCfg, serviceURL)
	if err != nil {
		return nil, errors.Wrapf(err, "component %q registration", resName)
	}
	defer closeTunnel()
	if err := p.pushRegister(ctx.Context(), registrationURL, tenantToken, record); err != nil {
		// The consumer's deploy fails, with a diagnosable error naming
		// the component as the blocker (per §P3 non-silent-skip rule).
		return nil, errors.Wrapf(err,
			"component %q unreachable after %d attempts (check the component service is live at %s; or remove the component from client.yaml uses: if intentionally torn down)",
			resName, maxAttempts, registrationURL)
	}

	// On success, inject BACKUP_AGENT_URL (plain) + BACKUP_TOKEN (secret,
	// per-consumer short-TTL JWT) into the consumer's compute env.
	collector.AddEnvVariableIfNotExist(backupAgentURLVar, serviceURL, resType, resName, stackName)
	collector.AddSecretEnvVariableIfNotExist(backupTokenVar, tenantToken, resType, resName, stackName)

	if p.cfg.Progress != nil {
		p.cfg.Progress.Info("compute-process", fmt.Sprintf("registered tenant %q at %s", stackName, serviceURL))
	}

	return &api.ResourceOutput{Ref: sdk.String(fmt.Sprintf("backup-compute:%s:%s", resType, resName)).ToStringOutput()}, nil
}

// pushRegister executes the retry loop. Returns nil on first successful
// attempt (2xx); wrapped error on all-retries-exhausted. Each attempt uses
// its own context.WithTimeout so the overall wall time is bounded.
func (p *Processor) pushRegister(ctx context.Context, serviceURL, token string, record TenantRecord) error {
	body, err := json.Marshal(record)
	if err != nil {
		return errors.Wrap(err, "marshal tenant record")
	}

	target := strings.TrimRight(serviceURL, "/") + tenantsRegisterURL
	var lastErr error
	var lastStatus int
	var lastBody string

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			delay := jitteredBackoff(backoffSeconds[attempt-2])
			if p.cfg.Progress != nil {
				p.cfg.Progress.Info("compute-process", fmt.Sprintf("register attempt %d/%d in %s", attempt, maxAttempts, delay))
			}
			select {
			case <-ctx.Done():
				return errors.Wrap(ctx.Err(), "retry loop cancelled")
			case <-time.After(delay):
			}
		}

		attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		status, respBody, err := doPost(attemptCtx, p.cfg.HTTPClient, target, token, body)
		cancel()

		if err == nil && status >= 200 && status < 300 {
			if p.cfg.Progress != nil {
				p.cfg.Progress.Info("compute-process", fmt.Sprintf("register attempt %d/%d status=%d (ok)", attempt, maxAttempts, status))
			}
			return nil
		}
		lastStatus = status
		lastBody = truncate(respBody, 256)
		if err != nil {
			lastErr = err
		} else {
			lastErr = errors.Errorf("http %d: %s", status, lastBody)
		}
		if p.cfg.Progress != nil {
			p.cfg.Progress.Error("compute-process", fmt.Sprintf("register attempt %d/%d status=%d err=%v", attempt, maxAttempts, status, lastErr))
		}

		// Non-retryable: 4xx except 429. See design doc §P3.
		if status >= 400 && status < 500 && status != 429 {
			return errors.Wrapf(lastErr, "non-retryable http %d from %s", status, target)
		}
	}

	return errors.Wrapf(lastErr, "all %d attempts failed (last status=%d, last body=%q)", maxAttempts, lastStatus, lastBody)
}

func doPost(ctx context.Context, client *http.Client, url, token string, body []byte) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(respBody), nil
}

// jitteredBackoff returns `base ± 25%` as a time.Duration. When baseSeconds
// is 0 (e.g. the first-attempt backoff on the push-register loop), returns
// 0 immediately — `rand.Int(_, 0)` panics with "argument to Int is <= 0".
func jitteredBackoff(baseSeconds int) time.Duration {
	if baseSeconds <= 0 {
		return 0
	}
	// jitter in [-250ms, +250ms] per second of base, i.e. ±25%.
	base := time.Duration(baseSeconds) * time.Second
	jitterRange := base / 2 // ±25% = range of 50%
	jitter, err := rand.Int(rand.Reader, big.NewInt(int64(jitterRange)))
	if err != nil {
		return base
	}
	return base - (jitterRange / 2) + time.Duration(jitter.Int64())
}

func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "…"
}

// provisionScopedUsers is the slice-1d.7 + Tier-4 hook: enumerate
// databases the consumer actually uses (via collector env-var
// discovery — see `discoverDatabasesFromCollector`), and for each
// one call the OWNING plugin's `mint-scoped-user` capability via
// peer-invoke. Returns one TenantResource per database.
//
// Driver-agnostic by design: backup plugin knows nothing about
// Atlas / RDS / etc. The mint logic lives in each database plugin.
// `PluginForDriver` maps a discovered driver to the SC plugin name
// (sc-plugin-mongodb for mongodb; future sc-plugin-postgres, etc.).
//
// Returns an empty slice when discovery finds no DB siblings —
// either the consumer uses no DBs, OR the operator listed
// `my-backup` before its DB siblings in `uses:` (discovery sees
// nothing then — documented ordering caveat).
//
// Errors are returned verbatim — a failed peer-invoke blocks the
// consumer deploy (per §P3 non-silent-skip rule) so the operator
// sees the exact failure.
func (p *Processor) provisionScopedUsers(
	ctx context.Context, consumerStack string, collector pApi.ComputeContextCollector, rawCfg map[string]any,
) ([]TenantResource, error) {
	var out []TenantResource
	var discovered []discoveredDB
	for _, db := range discoverDatabasesFromCollector(collector) {
		if db.driver != "postgres" {
			discovered = append(discovered, db)
			continue
		}
		r, err := postgresTenantResource(db, consumerStack, CloudSQLInstancesFromConfig(rawCfg), CloudSQLPrivateIPFromConfig(rawCfg))
		if err != nil {
			return nil, errors.Wrapf(err, "component %q", consumerStack)
		}
		out = append(out, r)
	}
	if len(discovered) == 0 {
		return out, nil
	}

	if p.cfg.PeerDialer == nil {
		return nil, errors.New("provisionScopedUsers: PeerDialer not wired on this backup plugin — rebuild against a binary that wires scPlugin.NewPeerClient in main.go")
	}

	peer, err := p.cfg.PeerDialer(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "peer-dial SCCore")
	}
	defer peer.Close()

	for _, db := range discovered {
		if _, known := PluginForDriver(db.driver); !known {
			// Driver not wired to a plugin name. Skip rather than
			// error — allows future drivers to be added without
			// breaking existing stacks.
			if p.cfg.Progress != nil {
				p.cfg.Progress.Warn("compute-process", fmt.Sprintf("discovered driver %q has no plugin wired on this backup binary; skipping scoped-user mint (known drivers: %v)", db.driver, knownDrivers()))
			}
			continue
		}
		if db.database == "" {
			// Discovered a URI but no DB name — the sibling compute
			// processor didn't emit the matching _DATABASE env (or
			// an operator override wiped it). Skip rather than mint
			// a user without a scoped grant.
			continue
		}
		if db.cluster == "" {
			// Owning plugin didn't stamp ResourceName on the env
			// var (older plugin version). Required for peer-invoke
			// to route to the right cluster.
			return nil, errors.Errorf("component %q: discovered %s driver but no ResourceName on %s_URI — upgrade sc-plugin-%s so its ComputeProcessor stamps the cluster name on emits", consumerStack, db.driver, db.driver, db.driver)
		}

		result, err := MintScopedUser(ctx, peer, db.driver, db.cluster, db.database, consumerStack)
		if err != nil {
			return nil, errors.Wrapf(err, "component %q: mint scoped user via peer-invoke for %s cluster %q database %q", consumerStack, db.driver, db.cluster, db.database)
		}

		// Prefer the owning plugin's woven URI; fall back to
		// rewriting the discovered URI locally if the plugin
		// returned an empty URI (defensive — current mongodb
		// weaver emits a non-empty one, but a future plugin
		// might differ).
		uri := result.URI
		if uri == "" {
			var rewriteErr error
			uri, rewriteErr = rewriteMongoURICreds(db.uri, result.Username, result.Password)
			if rewriteErr != nil {
				return nil, errors.Wrapf(rewriteErr, "component %q: weave scoped creds into URI", consumerStack)
			}
		}

		out = append(out, TenantResource{
			Type: db.driver,
			Name: consumerStack,
			Connection: map[string]string{
				"driver":   db.driver,
				"uri":      uri,
				"database": db.database,
				// Lets an operator find the scoped user's cluster
				// from the tenant record.
				"cluster": db.cluster,
			},
		})
	}
	return out, nil
}

// rewriteMongoURICreds swaps the user:pass segment of a mongodb[+srv]://
// URI with the given credentials. Mirrors the inner body of the old
// `scopedMongoURI`, decoupled from any sibling-output lookup since the
// URI is already discovered via the collector.
func rewriteMongoURICreds(uri, username, password string) (string, error) {
	for _, prefix := range []string{"mongodb+srv://", "mongodb://"} {
		if !strings.HasPrefix(uri, prefix) {
			continue
		}
		rest := strings.TrimPrefix(uri, prefix)
		if idx := strings.Index(rest, "@"); idx >= 0 {
			rest = rest[idx+1:]
		}
		return prefix + username + ":" + password + "@" + rest, nil
	}
	return "", errors.Errorf("unexpected mongo URI shape: %q", uri)
}

// readServiceURL reads the backup component's own service URL. Three
// sources, in order (1d.4-redux):
//
//  1. `deps[resName].Outputs["<resName>-service-url"]` — the (b) path,
//     works once SC core populates `params.ResourceOutputs` on consumer-
//     side ComputeProcess. Returns immediately when the key exists.
//  2. Parent StackReference, with a cascade of candidate keys:
//     a. `<resName>-service-url` — the backup plugin's own Provision
//     export. Today this is the pre-slice-1a placeholder
//     `unset-pre-slice-1a` (SC core's component-dispatch sidecar
//     doesn't populate `_deployed_service` yet), which we treat as
//     "not found" and fall through.
//     b. `<parentStackName>-<resName>-<parentEnv>-function-url`, then
//     the legacy `<parentStackName>-<parentEnv>-function-url` — the
//     aws-lambda template's own export, published by sc-plugin-aws
//     when the component dispatches `deployTo: lambda`. This is the
//     working URL today (live-caught on backup-smoke-1d, 2026-11-14).
//     The scoped spelling landed when the template started naming
//     per-Component so a parent stack could host more than one; see
//     the comment at the lookup for why scoped is tried first.
//  3. `_test_service_url` override on Config.Raw — unit tests that
//     don't construct dep fixtures or open StackReferences.
//
// `parentRefErr` is non-nil when `newParentStackRef` failed (no
// ParentInfo on params). In that case the StackReference path is
// skipped and only the deps + test-override sources are tried.
func (p *Processor) readServiceURL(input api.ResourceInput, deps pApi.ResourcesOutputs, parent *pApi.ParentInfo, parentRef *sdk.StackReference, parentRefErr error) (string, error) {
	resName := input.Descriptor.Name
	// (b) — typed deps.
	if pro := pluginOutputOf(deps, resName); pro != nil {
		if s, ok := stringOutputValue(pro, resName+"-service-url"); ok && !isUnsetServiceURL(s) {
			return s, nil
		}
		for k, v := range pro.Outputs {
			if strings.HasSuffix(k, "-service-url") || strings.HasSuffix(k, "-function-url") || strings.HasSuffix(k, "-cloudrun-url") {
				if s, ok := v.Value.(string); ok && !isUnsetServiceURL(s) {
					return s, nil
				}
			}
		}
	}
	// (a) — StackReference.
	if parentRefErr == nil && parentRef != nil {
		if s, found, err := parentStringOutput(parentRef, resName+"-service-url"); err != nil {
			return "", errors.Wrapf(err, "parent-stack lookup for service URL")
		} else if found && !isUnsetServiceURL(s) {
			return s, nil
		}
		// Fallback: aws-lambda template's own `<parentStack>-<env>-function-url`
		// export. The template publishes this from sc-plugin-aws when the
		// component dispatches `deployTo: lambda`. Covers the slice-1a gap
		// (SC core's component-dispatch sidecar doesn't propagate
		// `_deployed_service` to the plugin's Provision input yet).
		if parent != nil && parent.StackName != "" && parent.StackEnv != "" {
			// Two candidate keys, component-scoped FIRST.
			//
			// sc-plugin-aws used to name the aws-lambda template's
			// export from the stack name alone, which is why the
			// legacy key is `<parentStack>-<env>-function-url`. That
			// meant a parent stack could host exactly ONE Component
			// dispatched into aws-lambda: a second one collided on
			// every resource name, loudest on the ECR repository
			// (`Duplicate resource URN ... ::infra-infra`), and
			// silently on this very export — a map set, so the last
			// Component provisioned would have overwritten the first's
			// URL and both would have resolved to the same service.
			// Live-caught 2026-11-19 adding sc-observatory alongside
			// this component on forge/infra (forge run 44463662474).
			//
			// The template now scopes those names per Component, so the
			// export this resource's own dispatch publishes is
			// `<parentStack>-<resName>-<env>-function-url`. The legacy
			// key is kept as a second candidate so an operator running
			// an older sc-plugin-aws still resolves — the two can never
			// both be right for the same resource, and preferring the
			// scoped one means a multi-Component parent stack picks the
			// right URL instead of whichever dispatch happened to be
			// last.
			for _, key := range parentFunctionURLKeys(parent.StackName, resName, parent.StackEnv) {
				if s, found, err := parentStringOutput(parentRef, key); err != nil {
					return "", errors.Wrapf(err, "parent-stack lookup for %q", key)
				} else if found && !isUnsetServiceURL(s) {
					return s, nil
				}
			}
		}
	}
	if raw, ok := extractConfigRaw(input.Descriptor); ok {
		if v, ok := raw["_test_service_url"].(string); ok && v != "" {
			return v, nil
		}
	}
	return "", errors.Errorf("service URL not found: no %q-service-url on deps/parent (or value is the unset placeholder), no %q-<env>-function-url on parent, and no _test_service_url override on Config.Raw", resName, func() string {
		if parent != nil {
			return parent.StackName
		}
		return ""
	}())
}

// isUnsetServiceURL returns true for empty strings OR the pre-slice-1a
// placeholder the plugin's Provision exports when SC core's sidecar
// wrapper hasn't populated `_deployed_service` on its dependency outputs.
// Treats either as "not a real URL" so callers can fall through to the
// template's own `-function-url` export.
func isUnsetServiceURL(s string) bool {
	return s == "" || s == "unset-pre-slice-1a"
}

func (p *Processor) readSigningKey(input api.ResourceInput) (string, error) {
	if raw, ok := extractConfigRaw(input.Descriptor); ok {
		if v, ok := raw["signingKey"].(string); ok && v != "" {
			return v, nil
		}
	}
	return "", errors.New("signingKey not found on Config.Raw — operator must declare config.signingKey: ${secret:...}")
}

// extractConfigRaw reads the opaque PluginFieldConfig.Raw map off a
// resource descriptor. Returns nil + false if the shape is unexpected
// (shouldn't happen in production — slice 1a's parse-time validation
// catches it earlier — but we guard defensively here).
func extractConfigRaw(desc *api.ResourceDescriptor) (map[string]any, bool) {
	// desc.Config (embedded) carries .Config as `any`. In production,
	// that's *api.PluginFieldConfig with .Raw populated.
	if desc == nil || desc.Config.Config == nil {
		return nil, false
	}
	type rawHaver interface {
		GetRaw() map[string]any
	}
	if rh, ok := desc.Config.Config.(rawHaver); ok {
		return rh.GetRaw(), true
	}
	// Direct access on *api.PluginFieldConfig via reflection-free field read.
	type rawField interface {
		GetRaw() map[string]any
	}
	_ = rawField(nil)
	// Last-resort: check for a plain map[string]any (tests, dev).
	if m, ok := desc.Config.Config.(map[string]any); ok {
		return m, true
	}
	return nil, false
}

// deriveConsumerVersion picks a stable version string for idempotency.
// In production, this is the consumer's deployed image version;
// pre-slice-1a-wired, we use the resource name as the version marker.
func deriveConsumerVersion(input api.ResourceInput) string {
	if input.StackParams != nil {
		return input.StackParams.Version
	}
	return ""
}

// readConsumerResources enumerates the consumer's sibling resources
// relevant to a real component (DBs, S3, etc.). For the backup, we just
// return an empty list — real components (Backup, Monitoring, …) will
// populate this from DependencyOutputsJson.
func readConsumerResources(_ api.ResourceInput) []TenantResource {
	return []TenantResource{}
}

// mintJWT creates a short-TTL HS256 JWT for the tenant record. Signing
// key is the operator's `config.signingKey` secret value, the same key
// the service was deployed with (as SERVICE_JWT_SECRET env).
func mintJWT(signingKey, tenant, project string, lifetime time.Duration) (string, error) {
	return mintJWTWithOp(signingKey, "register", tenant, project, lifetime)
}

func mintJWTWithOp(signingKey, op, tenant, project string, lifetime time.Duration) (string, error) {
	now := time.Now().UTC()
	claims := jwt.MapClaims{
		"op":     op,
		"tenant": tenant,
		"iat":    now.Unix(),
		"exp":    now.Add(lifetime).Unix(),
		"nbf":    now.Unix(),
	}
	withProject(claims, project)
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return tok.SignedString([]byte(signingKey))
}

// withProject adds the project claim the service picks the verification key
// from. Without one (an older core) the token only passes as legacy.
func withProject(claims jwt.MapClaims, project string) {
	if project != "" {
		claims["project"] = project
	}
}

// TenantRecord is the request body shape for POST /api/v1/tenants/register.
type TenantRecord struct {
	StackName string           `json:"stackName"`
	Version   string           `json:"version"`
	Resources []TenantResource `json:"resources"`
	// PendingResources names the consumer's uses: entries whose compute
	// processor had not run yet, so the service keeps what an earlier
	// deploy registered for them.
	PendingResources []string `json:"pendingResources,omitempty"`
}

// TenantResource describes one sibling resource the consumer has
// (DB, S3, etc.). Backup v1 has no resources; real components populate
// from DependencyOutputsJson via the §P3 canonical `connection.*` family.
type TenantResource struct {
	Type       string            `json:"type"`
	Name       string            `json:"name"`
	Connection map[string]string `json:"connection,omitempty"`
}

// ReadDeployedServiceURL reads the Path A sidecar wrapper's populated
// `_deployed_service` key off DependencyOutputsJson. Returns empty +
// false if the key is absent (pre-slice-1a SC core).
//
// Three shapes supported (added over time as the slice-1a dispatch
// wire evolved):
//  1. Bare string value (the simplest shape; pre-sidecar).
//  2. `{url: <lambda-url>}` map (early sidecar prototypes).
//  3. `*api.PluginResourceOutput` JSON shape — the CURRENT shape SC
//     core's `plugin_sidecars.go:244-260` packs: an object with
//     `PluginName` / `Urn` / `Outputs: {<key>: {Value, Secret}}`
//     where one of the keys ends in `-function-url` (sc-plugin-aws
//     aws-lambda template's own export).
//
// On a PluginResourceOutput, the function scans `Outputs` for ANY
// key ending in `-function-url` or `-lambda-url` and returns its
// `Value` as a string. The scan is suffix-based because the full
// key is `<stack>-<env>-function-url` and the plugin reader doesn't
// know the exact stack/env prefix at parse time (parent-stack
// dispatch uses the component's own name; client-stack dispatch
// uses the client stack name).
func ReadDeployedServiceURL(depOutputsJSON []byte) (string, bool) {
	if len(depOutputsJSON) == 0 {
		return "", false
	}
	var m map[string]any
	if err := json.Unmarshal(depOutputsJSON, &m); err != nil {
		return "", false
	}
	// Shape 1: bare string.
	if v, ok := m["_deployed_service"].(string); ok && v != "" {
		return v, true
	}
	// Shape 2 or 3: the map form.
	ds, ok := m["_deployed_service"].(map[string]any)
	if !ok {
		return "", false
	}
	// Shape 2: {url: <string>}.
	if v, ok := ds["url"].(string); ok && v != "" {
		return v, true
	}
	// Shape 3: PluginResourceOutput. The aws-lambda template's
	// `*-function-url` / `*-lambda-url` first (unchanged AWS path),
	// then the cloud-neutral `_endpoint_url` every component template
	// publishes (the cloudrun template's run.app URI), then the cloudrun
	// template's own `*-cloudrun-url`.
	outs, ok := ds["Outputs"].(map[string]any)
	if !ok {
		return "", false
	}
	value := func(raw any) string {
		valObj, _ := raw.(map[string]any)
		v, _ := valObj["Value"].(string)
		return v
	}
	for key, raw := range outs {
		if strings.HasSuffix(key, "-function-url") || strings.HasSuffix(key, "-lambda-url") {
			if v := value(raw); v != "" {
				return v, true
			}
		}
	}
	if v := value(outs["_endpoint_url"]); v != "" {
		return v, true
	}
	for key, raw := range outs {
		if strings.HasSuffix(key, "-cloudrun-url") {
			if v := value(raw); v != "" {
				return v, true
			}
		}
	}
	return "", false
}

// parentFunctionURLKeys returns the parent-stack output keys that may
// hold this component's deployed Function URL, most specific first.
//
// Extracted as a pure function so the preference ORDER is pinned by a
// test. Order is the whole point: on a parent stack hosting more than
// one Component, the legacy un-scoped key holds whichever dispatch ran
// last, so trying it first would hand one Component the other's URL
// with no error anywhere.
func parentFunctionURLKeys(parentStackName, resName, parentEnv string) []string {
	return []string{
		// Published by sc-plugin-aws once the aws-lambda template names
		// per-Component.
		parentStackName + "-" + resName + "-" + parentEnv + "-function-url",
		// The cloudrun template's per-service export (scope
		// <stack>-<component>-<env>). _endpoint_url is deliberately not
		// read: it is one stack-level key that every Component dispatch
		// overwrites, so it may hold another Component's URL.
		parentStackName + "-" + resName + "-" + parentEnv + "-cloudrun-url",
		// Legacy: the template named every resource from the stack name
		// alone, which allowed exactly one Component per parent stack.
		// Kept so an older sc-plugin-aws still resolves.
		parentStackName + "-" + parentEnv + "-function-url",
	}
}
