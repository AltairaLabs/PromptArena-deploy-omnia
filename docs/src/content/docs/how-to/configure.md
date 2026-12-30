---
title: Configure the Adapter
description: All configuration options for the Omnia deploy adapter
---

The Omnia adapter is configured through the `deploy.config` section of your arena configuration file. This guide covers every available option.

:::tip[Prefer the `OMNIA_API_TOKEN` environment variable for the token]
The recommended way to supply the API token is the **`OMNIA_API_TOKEN`** environment variable — leave `api_token` out of the config entirely so the secret never lands in a committed file:

```bash
export OMNIA_API_TOKEN="omnia_sk_…"
promptarena deploy plan
```

The CLI passes the variable through to the adapter subprocess, so nothing else is needed. A dashboard-exported deploy profile includes `api_token` inline for convenience; **delete that line and set the env var instead** for anything you commit or share. The examples below show `api_token` only to document the field.
:::

## Minimal configuration

```yaml
deploy:
  provider: omnia
  config:
    api_endpoint: "https://omnia.example.com"
    workspace: "my-workspace"
    providers:
      default: claude-prod
```

## Full configuration

```yaml
deploy:
  provider: omnia
  config:
    api_endpoint: "https://omnia.example.com"
    workspace: "my-workspace"
    api_token: "optional-inline-token"   # prefer the OMNIA_API_TOKEN env var instead
    providers:
      - name: default
        ref: claude-sonnet-4-20250514
        role: llm
      - name: embedder
        ref: text-embedding-3-large
        role: embedding
    tools:
      - name: weather
        type: http
        tool:
          name: get_weather
          description: Get the current weather for a city.
          inputSchema:
            type: object
            properties:
              city: { type: string }
            required: [city]
        httpConfig:
          url: "https://api.example.com/weather"
        timeout: "10s"
    skills:
      - source: company-skills
        include: [refund-policy, escalation]
        mountAs: support
    skillsConfig:
      maxActive: 3
      selector: model-driven
    runtime:
      replicas: 2
      cpu: "1000m"
      memory: "1Gi"
      autoscaling:
        enabled: true
        type: hpa
        min_replicas: 1
        max_replicas: 10
        target_cpu_utilization: 70
    externalAuth:
      oidc:
        issuer: "https://auth.example.com/"
        audience: "omnia-agents"
        claimMapping:
          subject: sub
          role: groups
      sharedToken:
        secretRef: agent-shared-token
        trustEndUserHeader: true
    memory:
      enabled: true
      retrieval:
        strategy: semantic
        limit: 10
    evals:
      enabled: true
      inline:
        groups: [fast-running]
      worker:
        groups: [long-running, external]
    labels:
      team: platform
      environment: production
    dry_run: false
```

## Field reference

### `api_endpoint` (required)

The base URL of the Omnia Management API. The adapter appends `/api/v1/workspaces/<workspace>` to form the full API path.

```yaml
api_endpoint: "https://omnia.example.com"
```

Must be a valid URI. Trailing slashes are stripped automatically.

### `workspace` (required)

The Omnia workspace to deploy into. Must be a valid Kubernetes DNS subdomain: lowercase alphanumeric characters and hyphens, starting and ending with an alphanumeric character.

```yaml
workspace: "prod-workspace"
```

Pattern: `^[a-z0-9][a-z0-9-]*[a-z0-9]$`

### `api_token` (optional)

Bearer token for authenticating with the Omnia Management API. If omitted, the adapter reads the `OMNIA_API_TOKEN` environment variable.

```yaml
api_token: "your-token"
```

The environment variable approach is strongly recommended for CI/CD pipelines and shared configurations to avoid committing secrets:

```bash
export OMNIA_API_TOKEN="your-token"
```

One of `api_token` or `OMNIA_API_TOKEN` must be set. Validation fails if neither is provided.

### `providers` (required)

Provider bindings tell each AgentRuntime which Omnia `Provider` CRD fulfils a given capability. Every binding is emitted to each runtime; the binding named `default` is the runtime's primary provider. The field accepts two shapes.

**List form (recommended)** — a list of `{name, ref, role}` bindings. `role` defaults to `llm` and must be one of `llm`, `embedding`, `tts`, `stt`, `image`, `inference`:

```yaml
providers:
  - name: default
    ref: claude-sonnet-4-20250514
    role: llm
  - name: embedder
    ref: text-embedding-3-large
    role: embedding
  - name: reranker
    ref: bge-reranker
    role: inference
```

Binding names must be unique, and each `ref` must name an Omnia `Provider` CRD.

**Legacy map form** — a `name → Provider CRD` map. Each entry becomes a binding with role `llm`:

```yaml
providers:
  default: claude-sonnet-4-20250514
  router: gpt4-prod
```

### `tools` (optional)

Setting `tools` selects **create mode**: the adapter synthesizes a `<pack-id>-tools` ToolRegistry from these handlers plus the pack's tools, in order. It is **mutually exclusive** with [`tool_registry_ref`](#tool_registry_ref-optional).

The synthesized registry is **create-only** — it is created once when absent, then owned by the operator (never updated on a later apply, and left in place on destroy). Each pack tool not covered by a handler here is synthesized from its arena source: a `mode: live` tool is wired to its real URL, a `mode: mock`/no-URL tool gets a `https://placeholder.invalid/<tool>` endpoint to complete in Omnia. See [Tool-registry resolution](/explanation/resource-lifecycle/#tool-registry-resolution-3-modes).

When neither `tools` nor `tool_registry_ref` is set, the adapter **discovers**: it auto-binds an existing registry iff exactly one covers all the pack's tools, otherwise binds none and advises.

```yaml
tools:
  - name: weather
    type: http
    tool:
      name: get_weather
      description: Get the current weather for a city.
      inputSchema:
        type: object
        properties:
          city: { type: string }
        required: [city]
    httpConfig:
      url: "https://api.example.com/weather"
    timeout: "10s"
  - name: docs-search
    type: mcp
    mcpConfig:
      server: "docs-mcp"
```

| Sub-field | Type | Description |
|---|---|---|
| `name` | string | Handler name; unique across handlers. Pattern `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`. |
| `type` | string | One of `http`, `openapi`, `grpc`, `mcp`, `client`. Selects the type-specific config block. |
| `tool` | object | Tool schema (`name`, `description`, `inputSchema`, optional `outputSchema`). Required for `http` and `grpc`. |
| `selector` | object | Selector matching tools to this handler. |
| `httpConfig` / `openAPIConfig` / `grpcConfig` / `mcpConfig` / `clientConfig` | object | Type-specific config; passed through verbatim. |
| `timeout` | string | Per-handler timeout (e.g. `"30s"`). |

Per-type requirements: `http`/`grpc` need a `tool` block **plus** the matching config block or a `selector`; `openapi`/`mcp` need the matching config block or a `selector`; `client` has no hard requirement. The omnia CRD validates the inner config fields deeply.

### `tool_registry_ref` (optional)

Bind the AgentRuntime to an **existing** workspace ToolRegistry by name, instead of synthesizing a new one. Mutually exclusive with `tools`. The adapter never creates or updates the referenced registry — it must already exist.

```yaml
tool_registry_ref: shared-tools
```

At plan/apply time the adapter verifies the binding without blocking: it warns for pack tools the registry doesn't provide and for input-schema drift, and skips per-tool verification for **dynamic** (OpenAPI/MCP) registries that resolve tools externally. Pattern: `^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`.

### `skills` (optional)

Skill bindings projected onto the PromptPack's `spec.skills[]`. Each references an Omnia `SkillSource` CRD. At apply time the adapter pre-flights each source and fails if it is missing or its `status.phase` is not `Ready`.

```yaml
skills:
  - source: company-skills
    include: [refund-policy, escalation]
    mountAs: support
```

| Sub-field | Type | Description |
|---|---|---|
| `source` | string | SkillSource CRD name. Pattern `^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`. |
| `include` | array of string | Skill names to mount from the source. All skills mounted when omitted. |
| `mountAs` | string | Rename the mounted skill set. |

### `skillsConfig` (optional)

Maps to the PromptPack's `spec.skillsConfig`: how active skills are selected for a turn.

```yaml
skillsConfig:
  maxActive: 3
  selector: model-driven
```

| Sub-field | Type | Description |
|---|---|---|
| `maxActive` | integer | Maximum concurrently-active skills. Must be >= 1. |
| `selector` | string | Activation strategy: `model-driven`, `tag`, or `embedding`. |

### `externalAuth` (optional)

Data-plane authentication for the deployed agent, projected onto the AgentRuntime's `spec.externalAuth`. It holds up to four **independent** validators — `sharedToken`, `apiKeys`, `oidc`, and `edgeTrust` — evaluated with **OR** logic: a request is admitted if **any** configured validator accepts it.

**Dashboard-only by default.** When `externalAuth` is omitted — or present but with no validator configured — the agent is reachable **only** from the Omnia dashboard (the management plane) and serves no external traffic. To accept external traffic you must configure **at least one** validator.

```yaml
externalAuth:
  allowManagementPlane: true
  oidc:
    issuer: "https://auth.example.com/"
    audience: "omnia-agents"
    claimMapping:
      subject: sub
  apiKeys:
    defaultRole: viewer
    trustEndUserHeader: true
```

:::caution[Removed upstream]
Omnia removed `sharedToken` and the `role` claim/header mappings. They are no
longer fields on the AgentRuntime, so **no deploy path can apply them** — the
apiserver silently discards unknown fields and returns success.

The adapter therefore migrates `sharedToken` onto client keys
(`trustEndUserHeader` carries over) and warns at plan and apply time. Its
`secretRef` has no equivalent: client keys are created in the dashboard and
stored hashed, not declared here — so **the Secret is no longer read**, and you
must create a client key for the caller or the agent will reject it.

A `role` entry under `claimMapping` or `headerMapping` is ignored with a
warning. Roles are now ordinary claims: an OIDC role claim passes through
unmapped under its own name, and edge-trust reads a fixed default header into
`identity.claims.role`.
:::

| Sub-field | Type | Description |
|---|---|---|
| `allowManagementPlane` | boolean | Accept dashboard-minted management-plane tokens (the debug view). Defaults to `true` at the CRD. |
| `sharedToken` | object | **Removed upstream.** Migrated onto client keys with a warning; its `secretRef` is no longer read. See the caution above. |
| `apiKeys` | object | Per-caller client keys, emitted as the CRD's `clientKeys`. `defaultRole` and `trustEndUserHeader` (boolean). The key list lives in Secrets, not here. |
| `oidc` | object | Validate customer-issued JWTs. `issuer` and `audience` are both required; optional `claimMapping` overrides the `subject`/`endUser` claim names (`role` is ignored). |
| `edgeTrust` | object | Trust claim-headers injected by an upstream edge. Optional `headerMapping` (`subject`/`endUser`/`email`; `role` is ignored) and `claimsFromHeaders` (claim → header map). No required fields. |

At least **one** validator is required to serve external traffic. Client-key Secrets must already exist in the workspace — the adapter does not pre-flight them at plan time. The omnia controller validates Secret existence and fetches the OIDC discovery document at reconcile time.

### `memory` (optional)

Cross-session memory for the deployed agent, projected onto the AgentRuntime's `spec.memory`. `retrieval` tunes the **ambient per-turn recall**: on every turn the runtime injects an always-on "profile" set (the user's identity / preferences / health memories, capped at 20) plus an **episodic** set from a per-turn search — your `retrieval` config controls that episodic set. (This is the automatic in-context path, separate from the explicit `memory__recall` tool.)

```yaml
memory:
  enabled: true
  retrieval:
    strategy: semantic            # only `semantic` runs semantic search + applies accessFilter
    limit: 10                     # max episodic hits per turn (profile set is capped separately)
    accessFilter:
      denyCEL: 'metadata.url.contains("restricted")'   # only enforced when strategy: semantic
```

| Sub-field | Type | Description |
|---|---|---|
| `enabled` | boolean | Turn cross-session memory on. Defaults to `false`. Always emitted to the CRD. |
| `retrieval.strategy` | string | Episodic recall mode. **`semantic`** = workspace-scoped hybrid semantic search, and the only mode that applies `accessFilter`. Any other value falls back to keyword search; `graph`/`composite` are accepted by the schema but **not yet implemented** (they behave as `keyword`). |
| `retrieval.limit` | integer | Max **episodic** memories injected per turn (`1`–`50`, default `10`). Doesn't affect the always-on profile set. |
| `retrieval.accessFilter` | object | `denyCEL` — a CEL expression over memory metadata; matching memories are dropped from recall. **Enforced only on the `semantic` strategy.** |

:::note
Embedding for semantic memory is configured at the **workspace** level (the workspace service group's memory-api uses a configured embedding `Provider`), not per agent — there is no per-agent embedding setting here.
:::

### `evals` (optional)

Turns runtime evaluations on for the deployed agent and routes which eval **groups** run where, projected onto the AgentRuntime's `spec.evals`. The eval **definitions** come from the **PromptPack** (`pack.json` `evals`), *not* this block — here you only flip evals on and choose which groups run **inline** (synchronously in the runtime) vs in the per-service-group **worker** (asynchronously).

```yaml
evals:
  enabled: true
  inline:
    groups: [fast-running]              # run synchronously in the runtime
  worker:
    groups: [long-running, external]    # run async in the per-service-group worker
```

| Sub-field | Type | Description |
|---|---|---|
| `enabled` | boolean | Turn evals on for the agent. Always emitted. Defaults to `false`. |
| `inline.groups` | array of strings | Eval group names run **synchronously in the runtime**. Defaults to `["fast-running"]` when omitted. |
| `worker.groups` | array of strings | Eval group names run **asynchronously in the per-service-group eval-worker**. Defaults to `["long-running", "external"]` when omitted. |

Group names are free-form and resolved against the PromptPack's eval definitions. Both `inline` and `worker` are emitted only when their `groups` list is non-empty, so an omitted path falls back to the CRD default.

:::note
`sampling`, `rateLimit`, `sessionCompletion`, and `podOverrides` are **intentionally not exposed**. The first three exist on the CRD but have no runtime/controller consumers (dead config); `podOverrides` is advanced eval-worker pod infrastructure with per-namespace last-writer-wins semantics — a platform-level concern, not a per-agent deploy setting.
:::

### `runtime` (optional)

Resource sizing and autoscaling for AgentRuntime CRDs.

```yaml
runtime:
  replicas: 2
  cpu: "500m"
  memory: "512Mi"
  autoscaling:
    enabled: true
    type: hpa
    min_replicas: 1
    max_replicas: 10
    target_cpu_utilization: 70
    scale_down_stabilization_seconds: 300
```

| Sub-field | Type | Description |
|---|---|---|
| `replicas` | integer | Number of runtime replicas. Must be >= 1. Ignored when autoscaling is enabled. |
| `cpu` | string | CPU request in Kubernetes resource format (e.g., `"500m"`, `"1"`). |
| `memory` | string | Memory request in Kubernetes resource format (e.g., `"512Mi"`, `"1Gi"`). |
| `autoscaling` | object | Horizontal autoscaling (see below). |

#### `runtime.autoscaling`

Faithful passthrough to `spec.runtime.autoscaling` — only fields you set are emitted; omitted fields fall back to CRD defaults. An omitted block means the platform default applies (currently static replicas).

| Sub-field | Type | Description |
|---|---|---|
| `enabled` | boolean | Turn autoscaling on. When enabled, the autoscaler manages replica count. |
| `type` | string | `hpa` or `keda`. `keda` enables scale-to-zero but requires KEDA installed. |
| `min_replicas` | integer (>= 0) | Minimum replicas. |
| `max_replicas` | integer (>= 1) | Maximum replicas. Must not be below `min_replicas`. |
| `target_cpu_utilization` | integer (1-100) | Target average CPU utilization percentage. |
| `target_memory_utilization` | integer (1-100) | Target average memory utilization percentage. |
| `scale_down_stabilization_seconds` | integer (0-3600) | Stabilization window before scaling down. |

If `runtime` is omitted, the Omnia platform applies its own defaults.

### `labels` (optional)

Extra labels to apply to all created resources. These are merged with the adapter's managed labels.

```yaml
labels:
  team: platform
  environment: production
  cost-center: eng-42
```

User-supplied labels cannot override the adapter's managed labels. See [Resource Labels](/how-to/labels/) for details.

### `dry_run` (optional)

When set to `true`, the Apply operation generates a deployment preview without making any API calls. Resources are planned but not created.

```yaml
dry_run: true
```

Default: `false`. See [Use Dry-Run Mode](/how-to/dry-run/) for details.

## Validation

The adapter validates the configuration before any operation. Validation checks:

- `api_endpoint` is non-empty
- `workspace` is non-empty
- `providers` contains at least one binding with a non-empty `ref`; roles are valid and binding names unique
- An API token is available (from config or environment)
- Each `tools` handler is structurally valid (name pattern/uniqueness, type enum, per-type tool/config-or-selector rules)
- Each `skills` binding's `source` matches the SkillSource pattern; `skillsConfig` selector/`maxActive` are valid
- `runtime.replicas` is >= 1 and any `runtime.autoscaling` values are within range (if runtime is specified)
- If `externalAuth` is specified, each configured validator is structurally valid (`sharedToken.secretRef` non-empty, `apiKeys.defaultRole` a valid role, `oidc.issuer`/`oidc.audience` non-empty). Secret existence and OIDC discovery are checked by the controller at reconcile time, not at plan time.
- If `memory` is specified, it is structurally valid: `retrieval.strategy` (if set) is valid; `retrieval.limit` (if set) is between 1 and 50.
- If `evals` is specified, it is structurally valid: no `inline.groups`/`worker.groups` entry is an empty string (group names are otherwise free-form, resolved against the PromptPack's eval definitions).

Validation errors are returned as a list of human-readable messages.

## Generate scenarios from recorded sessions

`promptarena generate --source omnia` reads the workspace's recorded sessions and writes a scenario for each one. It uses the `api_endpoint`, `workspace` and token of your `deploy` section, and the token's owner needs permission to read the workspace's sessions.

Write a scenario for every session with a failed verdict:

```bash
promptarena generate --source omnia --config config.arena.yaml --filter-passed=false --output scenarios/regression
```

Write one for every session that scored below a bound, or never measured that eval. The scenario asserts the bound:

```bash
promptarena generate --source omnia --config config.arena.yaml --expect 'faithfulness>=0.8' --output scenarios/regression
```

Use `--workspace` to read another workspace than the configured one. Sessions are read from the workspace's `default` service group.

### What a scenario contains

Each user message becomes a turn, word for word. A file a user attached is kept as a reference into Omnia's media store (`omnia://…`). The file itself is not downloaded, so replace the reference with a file of your own before you run the scenario.

The adapter does no redaction. It writes what Omnia serves, so set up redaction in Omnia.

### Sessions that are refused

A refused session is reported as skipped, with the reason, and the rest are still generated.

| Session | Result |
|---|---|
| Records no person | Generated |
| Belongs to a person, in a workspace with no privacy service | Generated |
| Belongs to a person, in a workspace with a privacy service | Refused |
| Recorded by a run on a protected project | Refused |

Omnia lets people opt out of having their conversations reused, and it does not tell the adapter what a person chose. To make a scenario from one of those sessions, save it as a scenario in Omnia, which checks the choice first and records the copy for data erasure.
