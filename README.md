# sc-component-backup

Scheduled backups for the Simple Container fleet. Any SC consumer that
declares `uses: [the-backup]` in its `client.yaml` gets per-tenant
`mongodump` / `pg_dump` / `mariadb-dump` to a shared S3 bucket, driven
from a managed backup microservice the operator declares once under the
parent `server.yaml`.

**Component class, not plugin.** `sc-component-backup` is the first real
member of the SC Component class (defined in
[sc-components-platform](https://github.com/simple-container-com/forge/blob/main/docs/roadmap/items/sc-components-platform.md),
slice 1b.b): the plugin's resource declaration provisions a cloud template
(Lambda or ECS Fargate — operator picks per-tenant) *plus* a full backup
microservice behind it (Go backend + React SPA via `go:embed` + Atlas
tenant store). Scaffold cloned from
[sc-component-dummy](https://github.com/simple-container-com/sc-component-dummy)
(the empty reference), business-logic surface ported from
[local-db-backup](https://github.com/simple-container-com/local-db-backup)
(the ad-hoc Python impl we're replacing).

## How it works

```
operator's server.yaml                  operator's client.yaml (per service)
  resources:
    the-backup:                             stacks:
      type: sc-backup                         staging:
      config:                                   uses: [the-backup]        ← consumer opt-in
        deployTo: lambda                        type: single-image
        signingKey: ${secret:JWT_KEY}           template: lambda
        schedulerToken: ${secret:TICK}          parent: forge/infra
        ingress:
          hostname: backups.example.com
```

That is the whole component block. `deployTo:` picks the template and
everything derivable follows from it — the `image` (from this plugin's
own released version, so the two cannot drift), Lambda sizing, the IAM
action set, the Fargate worker cluster, the storage and metadata
backends, the go-embedb wiring, and the scheduler tick. Override any of
them with one key in `config:`; operator wins per key, but note that a
**list** value is taken wholesale rather than merged, so writing your own
`cloudExtras.awsRoles` replaces the component's set instead of adding to
it.

1. `sc provision` on the parent → slice 1a's sidecar wrapper dispatches
   the Backup service into the chosen deployTo template (Lambda in the
   example). A real backup service Lambda comes up at
   `backups.example.com`, wired to the shared S3 bucket + its own
   Mongo tenant store.
2. `sc deploy` on a consumer → the plugin's `ComputeProcess` sidecar
   reads the consumer's sibling DB dependency outputs via
   `dependency_outputs_json`, mints a per-consumer HS256 JWT, and
   `POST`s a tenant row to the Backup service's
   `/api/v1/tenants/register`. The consumer gets `BACKUP_AGENT_URL`
   and `BACKUP_TOKEN` injected into its env.
3. A timer POSTs `/api/v1/scheduler/tick`. The handler walks the
   registered tenants, fires an ECS Fargate one-shot per tenant that is
   DUE, and reports the rest under `skipped` with a reason —
   `mongodump`/`pg_dump` to
   `s3://<bucket>/<consumer-stack>/<db>/<ts>.archive.gz`.

   Due-ness is `now - lastSuccessAt >= IntervalMinutes`, read from the
   run history rather than a stored marker, so there is no second source
   of truth to drift. `IntervalMinutes: 0` means **use the default**
   (4 h), not "never" — zero is what records written before the field
   carry. Only SUCCEEDED runs count, so a failing tenant stays due
   rather than being marked done by having been attempted.

### The timer is a component default; one secret is yours

The service does not schedule itself: a Lambda cannot hold a ticker (the
runtime freezes background goroutines when the handler returns), so the
timer must be a platform resource. On `deployTo: lambda` the component
declares it for you — a `bk-tick` EventBridge rule on `rate(2 minutes)`
— and all you supply is the credential it presents:

```yaml
    schedulerToken: "${secret:backup-scheduler-token}"
```

**Tick every 2 minutes, back up every 4 hours.** The tick is cheap — it
lists tenants and fires only the due ones — and a finer tick than the
interval is what makes a missed fire self-heal instead of doubling the
gap to 8 h.

The cadence is 2 minutes rather than something lazier because the tick
is also the only thing that drives go-embedb's replication loops on a
Lambda (`Handler.TickNow`; a frozen container does not tick). Reader
catch-up is one of those loops, so **the tick period is the window in
which a peer replays another replica's log** — and a write that is not
replayed before its writer's slot is reclaimed becomes permanently
unreadable, epoch-fenced or GC'd, despite being durable in S3 and
acked. At `rate(30 minutes)` that cost real data on 2026-11-26: a
rotated Atlas password that never reached the tenant row, and four
finished 1.9 GB backups stuck on `running`. See the long comment on the
plugin's `lambdaSchedules` default.

> This was missing until 2026-11-19, and the gap was invisible: no rule
> existed, the handler was a no-op without `?force=true`, and the SPA
> displayed "every hour" from a stored value nothing read. Every archive
> in the bucket was from a manual Run Now.
>
> The first fix put a ~30-line schedule block in every operator's
> server.yaml, on the reading that *"SC resolves `${secret:NAME}` inside a
> schedule request but not the `${resource:...}` form"*. That was a
> misdiagnosis: the `$sc:` sentinel has to be at **position 0 of the
> payload** rather than beside the token, because `substituteString`
> returns a string unchanged unless it *begins* with the sentinel — and
> says nothing when it doesn't. With that corrected the component ships
> the schedule itself. See `schedulerTickRequest` in
> `plugin/cmd/sc-component-backup/main.go`.

### Operator signing key

`signingKey` cannot be kept from consumers: every consumer deploy reads it to mint
its own tenant tokens. Without a second key, anyone who can deploy a consumer can
also sign `op: "operator"`, `op: "scheduler"` and `op: "worker"` tokens and gets the operator API. Set `operatorSigningKey` to a different
32+-byte secret and the service accepts those tokens only when they are signed with it:

```yaml
    signingKey:         "${secret:backup-signing-key}"           # tenant tokens only
    operatorSigningKey: "${secret:backup-operator-signing-key}"  # `op: "operator"`, `op: "scheduler"` and `op: "worker"` tokens
```

It is provision-only: core keeps it out of the consumer's view, and the service
receives it as `SERVICE_OPERATOR_JWT_SECRET`. Operator UI sessions are signed with it
too. If it is unset, one key verifies everything as before, and the service logs a
WARN at startup. If it is set but shorter than 32 bytes, or equal to `signingKey`,
the service refuses to start.

Migrating an existing deployment:

1. Generate a new secret, e.g. `openssl rand -base64 48`, and store it as
   `backup-operator-signing-key`.
2. Re-mint the scheduler token with the new key and replace the value of the
   `schedulerToken` secret. A token signed with `signingKey` is refused once the key is set:

   ```python
   jwt.encode({"op": "scheduler", "sub": "scheduler",
               "iat": now, "nbf": now, "exp": now + 10*365*24*3600},
              operator_signing_key, algorithm="HS256")
   ```
3. Add `operatorSigningKey` to the component config and provision the parent stack.
   Existing operator sessions end, so log in again. Privileged tokens that anyone
   minted earlier with `signingKey` stop working at the same moment.
4. Worker callback tokens are signed with the operator key as well. A Fargate run
   started before the switch reports completion with an old token, gets 401, and shows
   up as a stale run.
5. Provision exports neither key into the parent stack's outputs. Consumer stacks
   read and decrypt the parent's outputs, so an exported key, secret-wrapped or not,
   is readable by every consumer's deployer. Provision exports only `<name>-service-url`
   and the non-secret marker `<name>-backup-component` = `"true"`.

When the component itself is destroyed, PreDestroy holds no operator key, so it does
not call the service and does not remove the scoped database users of its tenants.
It logs a WARN per component instead: list the tenants with an operator token
(`GET /api/v1/tenants`) and delete their scoped users. Consumer deregistration on a
consumer stack's destroy is unchanged.

Rotation after upgrading: stacks provisioned by an older plugin carry
`<name>-signing-key` and `<name>-operator-key` outputs. The plugin never reads them,
PreDestroy warns while they are present, and the next provision of the parent stack
removes them. Consumers could read both, so rotate both: `operatorSigningKey` as in
steps 1 to 3 above, and `signingKey` by replacing its secret, provisioning the parent
stack, then redeploying each consumer so its tenant token is minted with the new key.

### Per-project signing keys

Tenant tokens (`register`, `deregister`) carry two claims, `tenant` (the consumer stack name) and `project`
(the consumer's SC project, from the plugin request header's `project_name`), and are
verified with a key derived for that project, not with `signingKey` itself:

```
projectKey = hex(HMAC-SHA256(signingKey, "sc-project-key/v1:" + project))
```

The key is per project, not per stack, because an SC secrets scope serves a whole project
(for example both `app` and `app-worker`) and resolves secrets by name only, so one scope
cannot hold a different value per stack. The service reads the `project` claim before
verification only to pick the key. A tenant token without a `tenant` or `project` claim gets
401. Operator and scheduler tokens are unchanged, and so are `worker` tokens and the filesystem download presign, which keep using the master `signingKey`.

The parent operator keeps the master `signingKey` in the parent's scope and seals one
derived key per consumer project into that project's scope under its own name,
`<resource>-project-key--<project>` (for a resource `my-backup` and project `app`:
`my-backup-project-key--app`). At a consumer deploy and destroy the plugin asks SC core for
that name through the SCCore `ResolveSecret` callback and signs tenant tokens with it.
`signingKey` is provision-only: SC core strips it from a consumer's view, so a consumer
project needs its project key sealed, and a consumer deploy without one fails naming the
secret. Only an SC core that ignores provision-only fields still hands `signingKey` to a
consumer, and then the plugin falls back to it. Project keys need an SC core that sends
`project_name` to compute processors (2026.12.8 or later). Do not seal the
derived key under the master's name: one secret name with two values in two scopes of a stack
is ambiguous for any key that opens both. Derive the value with:

```sh
printf %s "$MASTER_SIGNING_KEY" | hack/derive-project-key <project>
```

It prints the 64-character hex value with no trailing newline, which is the secret value
as is. Go tooling can call `DeriveProjectKey` / `ProjectSigningKey` from the `api` module.

**Tenant-to-project binding.** A project key lets its holder sign for any stack name, so
the service also binds each tenant to one project. The first tenant op verified with a
project key that creates or updates the tenant's record (register, or a consumer deregister of a record that has none) stores that project on
the record. From then on a token for that tenant from any other project, even one that
verifies, gets 403 `tenant bound to another project` and the service logs a WARN with
`tenant`, `bound_project` and `token_project`. A soft-deleted tenant keeps its binding,
so only the same project can revive it. To move a tenant to another project, unbind it with the operator `DELETE /api/v1/tenants/{name}` (hard delete): the binding goes with the row, along with its run history and archives, and the next project-key registration binds it again.

Transition: `acceptLegacyTenantKey` (provision-only, default `true` in this release, to
be removed) also accepts tenant tokens signed with the master `signingKey`, with or without
a `project` claim, and the service logs a WARN with `"tenant":"<name>"` (and `"project"`
when the token has one) for each. Legacy tokens never create a binding and are not held to
one: their `project` claim is not authenticated. A plugin running against an SC core that
sends no `project_name` mints no `project` claim, so its tokens pass only as legacy.

1. Seal every consumer project's key (step 2) before upgrading: from this release
   `signingKey` no longer reaches consumer deploys, so a consumer project without its key
   fails to deploy. Tokens minted earlier with the master still pass with a WARN.
2. For each consumer project: derive its key, seal it into the project's scope as
   `<resource>-project-key--<project>`, redeploy the project's stacks, then remove the
   master `signingKey` copy from that scope. Their WARNs stop, and each tenant binds
   to its project on its first tenant op.
3. When no WARNs remain, set `acceptLegacyTenantKey: false` and provision the parent
   stack. Master-signed tenant tokens now get 401.

The parent-side PreDestroy cleanup mints an `op: "operator"` token from the parent stack's
own outputs (`operatorSigningKey`, else the master `signingKey`), not a tenant token, so it
is unaffected.

## Three Go modules

```
sc-component-backup/
├── api/         ← config tier. Documents the expected .Raw keys of a
│                  `type: sc-backup` resource. NOT imported by SC core;
│                  the production `sc` binary reaches this plugin only
│                  via go-plugin gRPC, so SC core reads these keys off
│                  PluginFieldConfig.Raw directly (see TRAPS.md).
├── plugin/      ← provisioning tier. hashicorp/go-plugin subprocess
│                  binary SC core spawns via the `plugins:` block.
│                  Schema advertises `sc-backup` under
│                  `component_resource_types`. ComputeProcess is where
│                  the P3 push-register call lives (see the design doc).
└── service/     ← the microservice. go-aws-lambda-sdk entry (runs under
                   Lambda or as plain HTTP when `PORT` is set). go-chi
                   router. Embedded React SPA via `//go:embed all:dist`.
                   MongoDB tenant store. Published to Dockerhub as
                   `simplecontainer/sc-component-backup:<CalVer>` by
                   the release workflow when `DOCKERHUB_USERNAME` +
                   `DOCKERHUB_TOKEN` org secrets are present.
```

## Running tests

```
make test       # fans out to all three modules
```

All three modules stay green on `main`. `service/` tests cover the
HTTP handlers, JWT middleware, scheduler, storage, and driver
dispatch; they need Go 1.26+ and no external services (mongodump /
pg_dump / mariadb-dump are stubbed when unavailable).

## Release

Push to `main` → the release workflow:
1. Builds `sc-component-backup-{linux,darwin}-{amd64,arm64}`
   binaries (OOM-pinned per the `sc-plugin-echo` template).
2. Cuts a `v<CalVer>-<sha>` tag + GitHub Release with the binaries.
3. Builds + pushes `simplecontainer/sc-component-backup:<version>`
   + `:latest` to Dockerhub **if** `DOCKERHUB_USERNAME` +
   `DOCKERHUB_TOKEN` org secrets are present. Without them, the step
   emits a `::warning` and no-ops; the plugin release still completes.

Manual tag push (`git tag v2026.11.12-XXXX && git push origin v2026.11.12-XXXX`)
cuts a named release without an auto-tag step.

## Status

- Repo scaffolded 2026-11-11 (from sc-component-dummy).
- Dummy→backup rename + scaffold bug fixes 2026-11-12.
- Slice 1b.b bring-up — this commit. Dispatch mechanism (Schema+Raw,
  Path A) proven live by slice 1a's fleet smoke on 2026-11-12; see the
  [sc-components-platform roadmap item](https://github.com/simple-container-com/forge/blob/main/docs/roadmap/items/sc-components-platform.md).
- Slice 1c (plugin Provision wires the service URL back) — next.
- Slice 1e (backup logic port from `local-db-backup`) — the Python
  engines/scheduler/storage/retention become Go. Not in 1b.b.
- Slice 1f (restore SPA + live smoke) — after 1e.

## Storage

The service persists two very different kinds of thing, and the
go-embedb adoption only moves one of them.

- **Archive blobs** (`.tar.gz`, `.sql.gz`, `.gz` artefacts produced
  by `mongodump` / `pg_dump` / `mariadb-dump`) stay in
  **S3 / GCS / filesystem**, picked by `STORAGE_TYPE`
  (`service/cmd/backup/config.go#buildArchiveStore`). Flipping
  `USE_GOEMBEDB=1` does NOT move these — the archive store is read
  on every download + presigned-URL request, and it is deliberately
  object-storage-shaped. The S3 keys the operator sees in
  `s3://<bucket>/<consumer-stack>/<db>/<ts>.archive.gz` keep their
  shape across the cutover.
- **Metadata rows** (tenants, projects, backup + restore runs,
  snapshots + object samples, telegram settings, alerts
  dismissals — the `sc_component_backup` database's eight
  collections) can ride on the existing external-Mongo backend
  (`METADATA_TYPE=mongo`) OR on an embedded **go-embedb**
  (ferretdb + sqlite + optional S3 active-active replication) when
  `USE_GOEMBEDB=1` is set.

### Environment variables (go-embedb)

| var | default | purpose |
|---|---|---|
| `USE_GOEMBEDB` | `0` | `1` diverts the metadata backend onto the embedded listener. |
| `GOEMBEDB_SQLITE_DIR` | `/tmp/goembedb/` | sqlite base dir (per-Lambda, warm-reused). |
| `GOEMBEDB_REPLSET_NAME` | `backup-rs` | replica-set name the embed advertises. |
| `GOEMBEDB_REPLICATION_BACKEND` | derived | `gcs` when `GOEMBEDB_GCS_BUCKET` is set, else `s3` when `GOEMBEDB_S3_BUCKET` is set. |
| `GOEMBEDB_GCS_BUCKET` | unset | GCS bucket for replication (native backend, generation-precondition CAS, ADC). Wins over `GOEMBEDB_S3_BUCKET`. **Required on Cloud Run** (`K_SERVICE` set): the service refuses to boot without it, for the same reason as Lambda below. |
| `GOEMBEDB_GCS_PREFIX` | `sc-component-backup--staging/` | key prefix inside the GCS bucket. |
| `GOEMBEDB_S3_BUCKET` | — | S3 bucket for active-active replication. Unset: on a long-lived host this is a single-node embed; **on Lambda the service refuses to boot with `GOEMBEDB_S3_BUCKET is required on Lambda …`**. The Lambda hard-fail is deliberate: without a shared bucket each warm container runs its own `/tmp`-backed store, the scheduler reads an empty sink on each cold start, and concludes a backup it already ran never happened — **re-running it**, permanent and recurring on every container recycle. Set the bucket BEFORE flipping `USE_GOEMBEDB=1`. |
| `GOEMBEDB_S3_PREFIX` | `sc-component-backup--staging/` | key prefix inside the bucket. |
| `GOEMBEDB_S3_REGION` | `$AWS_REGION` | bucket region. |
| `GOEMBEDB_ACK_WAIT_LIVE_ONLY` | auto (on under Lambda) | guards against go-embedb Bug 13 — never wait for a replica that never came back. |
| `GOEMBEDB_MAX_REPLICAS` | 10 under Lambda | upper bound on tracked replicas. Cloud Run keeps one stable replica id (`cloudrun-<K_SERVICE>`), so no default is needed there. |
| `GOEMBEDB_HEARTBEAT_TTL` | 90m under Lambda and Cloud Run | when a silent replica is dropped. Must stay well above the `bk-tick` cadence. |
| `ADMIN_MIGRATION_TOKEN` | — | bearer for the migration endpoint. Set on the service **via the plugin's `config.migrationToken` as a `${secret:…}` value** (plaintext env is the pre-wire path and is discouraged — the per-function SecretsManager ARN is resolved once at startup; the gate compares against the plaintext, never the ARN string). Empty = route not mounted. |

### Building against go-embedb (a private dependency)

go-embedb is a **private** fork of FerretDB, published under the upstream module path, so
`service/go.mod` routes it with

```
replace github.com/FerretDB/FerretDB => github.com/simple-container-com/go-embedb v0.0.0-…
```

Two properties of that line are load-bearing, and the first one took this repo's `main` red
once already (`3a888c5`, reverted by `#35`):

- **It must be a module path + pseudo-version, never a filesystem path.** A sibling-path
  replace (`=> ../../go-embedb`) resolves only on a machine that happens to have the fork
  checked out next door. And it fails in `go mod download` — while the module graph is
  being loaded, *before* any build tag or env var is read — so `USE_GOEMBEDB` defaulting to
  `0` gates nothing: the external-Mongo path becomes unbuildable too.
- **A filesystem replace never validates the pseudo-version string**, so a wrong timestamp
  in it stays invisible until the day the path is swapped for a module path.

Because the fork is private, a build needs a read credential:

| Where | How |
|---|---|
| **CI** (`.github/workflows/pr.yml`) | The `GO_EMBEDB_DEPLOY_KEY` repository secret is written to `.sc/deploy-keys/go-embedb.pem`, and `docker/build-push-action`'s `secret-files:` mounts it into the `go-builder` stage. The mount is not a layer and not a build-arg, so the key reaches neither the image nor the log. |
| **CI** (`.github/workflows/release.yml`) | Same file, same mount, materialised by `sc secrets reveal --force` from this repo's SC registry. |
| **Locally** | `sc secrets reveal --force`, then `GOPRIVATE='github.com/simple-container-com/*' GIT_SSH_COMMAND='ssh -i .sc/deploy-keys/go-embedb.pem -o IdentitiesOnly=yes' go mod download`. `GOPRIVATE` is required: without it the public proxy tries the fetch, cannot read a private repo, and reports git's auth failure wrapped as a misleading `invalid version`. |
| **`dev/smoke.sh`** | Same reveal; `dev/docker-compose.yml` passes the plaintext path as a compose build secret. The script checks for the file up front rather than letting the failure surface 90 s into the image build. |

The key itself is **SC-encrypted in `.sc/secrets.yaml`**, which is committed; the plaintext
half and `.sc/cfg.*.yaml` are gitignored. The registry is encrypted to the fleet's shared
recipient set, so the org-level `SC_CONFIG` decrypts it — see the fleet convention in
`forge/CLAUDE.md` §"Secret management".

Pull-request workflows do **not** use that route. They hold the same deploy key as the
`GO_EMBEDB_DEPLOY_KEY` repository secret, so a job triggered by a pull request carries a
read credential for this one module rather than the registry key, which opens every other
value the fleet keeps there.

## Migration (metadata → go-embedb)

The cutover uses one of TWO admin-only endpoints, picked by what the
deploy's PRE-cutover metadata backend was:

| Operator currently runs… | Endpoint                                     | What it reads |
|---|---|---|
| `METADATA_TYPE=mongo` against an EXTERNAL DB (cross-fleet import) | `POST /admin/migrate-mongo-to-goembedb` | that external `METADATA_URI` database |
| `metadata: colocated` (the staging default — JSON under `s3://.../_meta/`) | `POST /admin/migrate-colocated-to-goembedb` | the live S3 colocated keyspace via the service's own `meta.Store` accessors |

Both routes are **opt-in** — mounted only when `ADMIN_MIGRATION_TOKEN`
is non-empty AND `USE_GOEMBEDB=1` is live (a sink exists); same auth
gate, same per-request constant-time bearer compare. One-time operator
tool; not part of the steady-state surface.

**Which endpoint to call.** If the staging deploy you are cutting over
has NO `METADATA_URI` set (archive is S3 + metadata is colocated — the
default production shape today), reach for `migrate-colocated-to-goembedb`.
The mongo-source endpoint on that deploy would walk an EMPTY external
database, "verify" against `0 >= 0`, and leave every tenant orphaned on
the next scheduler tick. The colocated endpoint walks the live
`_meta/...` S3 keyspace via the same accessors the service already uses
in production, so a drift between the writer's key layout and the
migration's reader is unreachable by construction.

### Operator-side wire (how the bearer gets in)

In the consumer stack's `server.yaml`, set `config.migrationToken` on
the backup Component as a `${secret:…}` value — never plaintext:

```yaml
resources:
  resources:
    my-backup:
      type: sc-backup
      config:
        signingKey:       ${secret:my-backup-signing-key}
        operatorPassword: ${secret:my-backup-operator-password}
        migrationToken:   ${secret:my-backup-migration-token}
        # …storage, metadata, worker, etc.
```

SC core + the aws-lambda template bind this through the plugin's
`ComponentSecretEnvMap` as a **per-function SecretsManager entry** —
the Lambda env holds an `arn:aws:secretsmanager:…` string, not the
token. The service resolves the ARN once at startup
(`service/cmd/backup/main.go`, next to the matching resolution for
`SERVICE_JWT_SECRET` and `BACKUP_OPERATOR_PASSWORD`); the migration
gate reads the resolved plaintext.

**Unmount semantics (not lock).** Removing `migrationToken` from the
config and redeploying leaves the endpoint un-registered — a
subsequent `POST /admin/migrate-mongo-to-goembedb` returns the
router's own 404, not a 401. This is deliberate: you cannot brute-
force a route that is not wired. To take the endpoint down after a
cutover, drop the key and deploy; do not merely rotate it.

### Calling the endpoint

```
POST /admin/migrate-mongo-to-goembedb[?dry_run=1]
Headers: X-Admin-Token: <resolved plaintext of config.migrationToken>
```

Behaviour:

1. For each collection in `internal/goembedbadmin/collections.go#Collections`:
   - `CountDocuments` on the source external Mongo.
   - `Find` streams every document; each upserted into the same-named
     sink collection by its own `_id`.
2. The response reports per-collection source + migrated counts,
   plus a `verified` boolean that is true only when every source
   row landed and no per-document error fired.

`dry_run=1` counts but does not copy. Per-document errors are
non-fatal — the endpoint continues past them and lists every
failure, so a half-populated sink is observable rather than silent.

Example (staging smoke):

```sh
# Dry-run — see what WOULD move.
curl -s -X POST -H "X-Admin-Token: $TOK" \
  "https://backups.example.com/admin/migrate-mongo-to-goembedb?dry_run=1" | jq .

# Real run.
curl -s -X POST -H "X-Admin-Token: $TOK" \
  "https://backups.example.com/admin/migrate-mongo-to-goembedb" | jq .verified
```

The archive bucket is **never** touched by this endpoint. See the
package-doc §"Blob carve-out" for the closed set of collections
that are copied.

### Calling `migrate-colocated-to-goembedb`

Same auth header, same `?dry_run=1` support, different response
shape — one row per sink collection, with `source: "colocated"` for
the four domain stores the colocated store exposes accessors for
(`tenants`, `projects`, `backup_runs`, `restore_runs`, `db_snapshots`)
and `source: "none"` with a reason for the three that are NOT
colocated-backed (`settings` in `notify.MongoStore`,
`alerts_dismissals` in `alerts.MongoStore`, `object_samples` has no
list-all accessor — samples regenerate on the next scheduler tick).

```
POST /admin/migrate-colocated-to-goembedb[?dry_run=1]
Headers: X-Admin-Token: <resolved plaintext of config.migrationToken>
```

Response (abridged):

```json
{
  "dry_run": false,
  "source_empty": false,
  "source_count": 42,
  "migrated_count": 42,
  "verified": true,
  "elapsed_ms": 231,
  "rows": [
    { "collection": "alerts_dismissals", "source": "none", "reason": "no colocated accessor — stored elsewhere (alerts.MongoStore); dismissals will reset after cutover" },
    { "collection": "backup_runs",       "source": "colocated", "source_count": 21, "migrated_count": 21 },
    { "collection": "db_snapshots",      "source": "colocated", "source_count": 6,  "migrated_count": 6  },
    { "collection": "object_samples",    "source": "none", "reason": "no list-all accessor on colocated SnapshotStore; samples regenerate on the next scheduler tick" },
    { "collection": "projects",          "source": "colocated", "source_count": 3,  "migrated_count": 3  },
    { "collection": "restore_runs",      "source": "colocated", "source_count": 1,  "migrated_count": 1  },
    { "collection": "settings",          "source": "none", "reason": "no colocated accessor — stored elsewhere (notify.MongoStore); re-create via SPA after cutover" },
    { "collection": "tenants",           "source": "colocated", "source_count": 11, "migrated_count": 11 }
  ]
}
```

**Empty-source refusal.** A WET run that found zero across every
colocated-owned class answers **HTTP 422** (not 200) so a runbook
`curl -f` catches the orphan path without parsing JSON. Body carries
`source_empty: true` + `verified: false`. A dry run on the same empty
source answers 200 (counting an empty source is a valid dry run) but
still reports `source_empty: true` + `verified: false`. `verified` is
`true` ONLY when the walk found at least one row AND every row landed
AND no per-document error fired — an empty source can NEVER verify by
construction.

Example (staging smoke):

```sh
# Dry-run — see what WOULD move, and spot an empty source before touching anything.
curl -fs -X POST -H "X-Admin-Token: $TOK" \
  "https://backups.example.com/admin/migrate-colocated-to-goembedb?dry_run=1" | jq .

# Real run — fails LOUDLY on an empty source (422), green on verified.
curl -fs -X POST -H "X-Admin-Token: $TOK" \
  "https://backups.example.com/admin/migrate-colocated-to-goembedb" | jq .verified
```

## Rollback

- `USE_GOEMBEDB=0` on the Lambda env → the next deploy reverts to
  the `METADATA_TYPE=mongo` + `METADATA_URI` path exactly as before
  go-embedb was wired. Any writes made against the embed after the
  cutover are NOT replicated back to the external cluster by this
  service; keep the external cluster hot during the first 24h of a
  cutover for exactly this reason, then decommission.
- The archive bucket keeps its contents regardless — there is no
  rollback step for blobs because they never moved.
- Pulumi state for the per-tenant ECS Fargate task + the EventBridge
  rule is untouched by the cutover.

## Metrics

A Prometheus text-exposition endpoint ships at `GET /metrics` for
operator alerting:

```
backup_store_backend{backend="goembedb"} 1
backup_store_backend{backend="mongo"} 0
backup_store_backend{backend="postgres"} 0
backup_store_backend{backend="mysql"} 0
backup_store_backend{backend="sqlite"} 0
backup_store_backend{backend="colocated"} 0
```

The gauge is set once at boot in `cmd/backup/main.go` after the
metadata backend is chosen; a deploy flip (operator set
`USE_GOEMBEDB=1` but the env never propagated) shows up as a stale
`mongo==1` sample instead of a silent misconfiguration.

The endpoint is unauthenticated on purpose — it exposes no
tenant-scoped data, only process-level counters + the backend
gauge. Same shape as forge-notifier, forge-aigateway and
sc-component-observatory.

## Design docs

- Platform: [sc-components-platform](https://github.com/simple-container-com/forge/tree/main/docs/design/2026-11-10/sc-components-platform/)
- Backup refactor plan: [sc-component-backup-refactor](https://github.com/simple-container-com/forge/tree/main/docs/design/2026-11-12/sc-component-backup-refactor/)
- go-embedb active-active S3: [go-embedb-active-active-s3](https://github.com/simple-container-com/forge/tree/main/docs/design/2026-11-22/go-embedb-active-active-s3/)
- Source for the business-logic port: [local-db-backup](https://github.com/simple-container-com/local-db-backup)

## License

MIT. See [LICENSE](LICENSE).
