# Web Request Commit Status Controller

The Web Request Commit Status controller enables environment gating based on external HTTP/HTTPS API validation. This controller makes HTTP requests to external systems and evaluates their responses to determine if a promotion should proceed, allowing integration with virtually any external validation system.

## Overview

The WebRequestCommitStatus controller provides flexible validation by calling external HTTP APIs and evaluating the responses. It supports both simple polling and advanced expression-based triggering, making it suitable for a wide range of integration scenarios.

> [!NOTE]
> WebRequestCommitStatus uses the [expr](https://github.com/expr-lang/expr) library for expression evaluation. The library provides a powerful expression language with familiar syntax.

### How It Works

Behavior depends on **`spec.mode.context`** (see [Request scope](#request-scope-environments-vs-promotionstrategy) below). By default (`environments`), the controller runs **one HTTP request per applicable environment**. With `promotionstrategy`, it runs **at most one HTTP request per WebRequestCommitStatus** and maps the result to every applicable environment’s `CommitStatus`.

For each applicable environment (after resolving context):

1. The controller determines which SHA to validate based on the `reportOn` setting:
   - `proposed` (default): Validates the commit that will be promoted
   - `active`: Validates the currently deployed commit
2. The controller evaluates whether to make an HTTP request (polling mode always makes requests, trigger mode evaluates a trigger expression first). In `promotionstrategy` context this decision applies to the **single** shared request for that reconcile.
3. If triggered, the controller makes an HTTP request to the configured endpoint using templated URL, headers, and body (in `promotionstrategy` context there is only one request per fire, not one per environment).
4. The controller evaluates `success.when.expression` **every reconcile** to determine the commit status phase. When an HTTP request was made, `Response` is populated; when no request was made, `Response` is `nil`. The expression also has access to `Branch`, `Phase`, `PromotionStrategy`, `WebRequestCommitStatus`, `NamespaceMetadata`, and output variables (`TriggerOutput`, `ResponseOutput`, `SuccessOutput`) — see [Success expression variables](#success-expression-variables) below.
5. The controller creates/updates a **CommitStatus per environment**, each with that environment’s SHA and its own phase when using per-branch results.
6. The PromotionStrategy checks the CommitStatus before allowing promotion

### Operating Modes

WebRequestCommitStatus supports two distinct operating modes:

#### Polling Mode

Continuously polls the HTTP endpoint at a fixed interval. Simple and reliable for most use cases.

**Use cases:**
- External approval systems with status endpoints
- Change management APIs that update status over time
- Monitoring systems with health check endpoints
- Simple API integrations without complex state tracking

**Behavior:**
- Makes HTTP request every interval (default: 1 minute)
- For `reportOn: proposed`: Stops polling once success is achieved for a given SHA
- For `reportOn: active`: Continuously polls forever to track active state changes

#### Trigger Mode

Uses expressions to dynamically control when HTTP requests are made. Powerful for advanced scenarios requiring state tracking or conditional logic.

**Use cases:**
- Only trigger requests when SHA changes
- Implement rate limiting or backoff strategies based on previous responses
- Track custom state between reconciliations
- Conditional triggering based on previous environment status
- Complex integration patterns requiring decision logic

**Behavior:**
- Evaluates trigger expression on each reconciliation
- Only makes HTTP request if trigger expression returns true
- Can store and access custom state via `TriggerOutput` (via `trigger.when.output.expression`)
- Can access previous HTTP response data via `ResponseOutput` (via `response.output.expression`)
- Can store and access custom state from success evaluation via `SuccessOutput` (via `success.when.output.expression`)
- Always reconciles at `requeueDuration` interval (default: 1 minute)

### Keep the status out of the SCM (`publishTo`)

Set **`spec.publishTo: []`** to keep the generated CommitStatus in Kubernetes only. The default, `[scm]`, posts it to the SCM. Omitting the field uses the default. See [Where a status is published](../../index.md#where-a-status-is-published-publishto).

### Shared trigger and success expr (`when.variables`)

Optional **`when.variables`** (same shape as `when.output`: an `expression` string) runs **once per evaluation** of that `when` block, **before** `when.expression` and optional `when.output.expression`. It must return a **JSON object** (expr map). The result is injected as top-level binding **`Variables`** for those two expressions only.

**Order:** `when.variables` (if set) → `when.expression` (boolean) → `when.output` (if set, map persisted to `triggerOutput` or `successOutput`).

**Base environment** for `when.variables` is the same as for `when.expression`: `Branch`, `Phase`, `PromotionStrategy`, `WebRequestCommitStatus`, `NamespaceMetadata`, `TriggerOutput`, `ResponseOutput`, `SuccessOutput` (and `Response` for **`success.when`** only). There is **no** `Variables` binding inside the variables program itself.

**Downstream:** use `Variables.<key>` in `when.expression` and `when.output.expression`, for example `Variables.fingerprint == (TriggerOutput.lastFingerprint ?? "")`.

**Available in Go templates:** keys from `when.variables.expression` are **not** promoted to the template root. They appear only as map entries on **`.TriggerVariables`** or **`.SuccessVariables`** (see table below). **`httpRequest.urlTemplate`**, **`httpRequest.headerTemplates`**, and **`httpRequest.bodyTemplate`** are rendered **before** `success.when` runs, so only **`.TriggerVariables`** (trigger mode) is set there — use **`.SuccessVariables`** in **`spec.descriptionTemplate`** and **`spec.urlTemplate`**, which are rendered after the reconcile has evaluated success (and may carry both maps).

| Source | Template binding |
|--------|------------------|
| `spec.mode.trigger.when.variables.expression` | `{{ index .TriggerVariables "key" }}` |
| `spec.success.when.variables.expression` | `{{ index .SuccessVariables "key" }}` |

Both are `map[string]any`. They are `nil` when the corresponding `when.variables` is not configured (so `index` returns the zero value, which is safe for templates). `.TriggerVariables` is also `nil` outside trigger mode.

**Not in scope:** `Variables` is **not** passed to `response.output.expression` (that program only receives `Response`).

The same field exists on **`spec.success.when`**: variables run before the success boolean (and optional `success.when.output`), with `Response` included when an HTTP response exists for that reconcile.

### HTTP request variables (`httpRequestVariables`)

**`spec.httpRequest.httpRequestVariables`** holds an optional expr expression that runs **once per HTTP request, before any template is rendered**. It must return a map/object; every key is then available in `urlTemplate`, `methodTemplate`, `headerTemplates`, and `bodyTemplate` as `{{ index .HTTPRequestVariables "key" }}`.

Use it to centralise branching logic that would otherwise be duplicated across multiple templates, or to build URL-encoded query strings without hand-writing `%xx` sequences.

**Available variables:** the same set as `httpRequest` Go templates.

**Built-in helper — `urlValuesEncode(map)`:** encodes a string→any map as a percent-encoded `key=value&key2=value2` query string (`url.Values.Encode` — keys sorted alphabetically, values percent-encoded). Pass it to build clean query strings; append the result with `?{{ index .HTTPRequestVariables "qs" }}`.

```yaml
httpRequest:
  httpRequestVariables:
    expression: |
      {
        "qs": urlValuesEncode({
          "query":  "Namespace:petclinic-" + Branch + "+Violation State:ACTIVE",
          "limit":  "50"
        })
      }
  urlTemplate: >-
    https://api.example.com/alerts
    {{- $qs := index .HTTPRequestVariables "qs" -}}
    {{- if $qs }}?{{ $qs }}{{ end -}}
  methodTemplate: GET
```

When combined with trigger mode, `TriggerVariables` lets the expression branch on values already computed by `trigger.when.variables`:

```yaml
httpRequest:
  httpRequestVariables:
    expression: |
      let close = TriggerVariables["inCloseMode"] ?? false;
      {
        "pathSuffix": close ? "/change/close/" + (TriggerVariables["changeId"] ?? "") : "/changes/search",
        "method":     close ? "POST" : "GET"
      }
  urlTemplate: 'https://api.example.com{{ index .HTTPRequestVariables "pathSuffix" }}'
  methodTemplate: '{{ index .HTTPRequestVariables "method" }}'
```

Expr owns all branching; templates contain no conditionals.

## Request scope: environments vs promotionstrategy

Use **`spec.mode.context`** to choose **`environments`** (default) or **`promotionstrategy`**. This field controls **how many HTTP requests** the controller performs per `WebRequestCommitStatus` and **how** the success expression’s result maps to `CommitStatus` resources.

| Value | HTTP requests per WebRequestCommitStatus (when the trigger allows) | `CommitStatus` resources |
|-------|------------------------------------------------------|---------------------------|
| `environments` (default) | One per applicable environment | One per environment; each request uses that environment’s templates and SHA |
| `promotionstrategy` | **One** for the whole `WebRequestCommitStatus` | Still one per environment, but all are derived from the **same** response; each CommitStatus reports on that environment's `reportOn` SHA |

The controller reconciles when the `WebRequestCommitStatus` or the referenced **`PromotionStrategy`** changes (for example environment SHAs moving), so promotion-strategy context stays in sync with the strategy.

### When to use `promotionstrategy` context

Use it when a **single** external API call represents validation for the whole PromotionStrategy (or a subset of environments that share one backend), and you do not want N identical HTTP calls for N environments. Examples:

- One “release train” or “deployment pipeline” status API keyed by application or repo, not by individual environment branch
- A batch endpoint that returns status for multiple environments in one JSON payload (pair with a success expression that returns [per-branch phases](#promotionstrategy-context))

### Template and trigger variables (`promotionstrategy` context)

For the **HTTP request** (URL, headers, body), **trigger** `when.expression`, and **trigger** `when.output.expression`, `Branch` is empty (`""`) because there is no single current environment for that one request. Use `PromotionStrategy` (e.g. status environments) for branch-specific values.

**You can use:** `PromotionStrategy` (full spec and status), `WebRequestCommitStatus` (full spec and status snapshot), `Phase` (aggregate of all applicable branches' phases), `TriggerOutput`, `ResponseOutput` (trigger mode), `SuccessOutput`, **`Variables`** (when `when.variables` is set), and `NamespaceMetadata` labels and annotations.

When rendering **CommitStatus** `descriptionTemplate` and `urlTemplate`, the controller sets **`{{ .Branch }}`** to that environment's branch and **`{{ .Phase }}`** to that environment's resolved phase (`success`, `pending`, or `failure`). Use `{{ .Branch }}` with `{{ .PromotionStrategy }}` to look up branch-specific data.

### Success expression variables

The `success.when.expression` is evaluated **every reconcile**, regardless of whether an HTTP request was made. It receives the same variables as `trigger.when.expression` (see `WhenWithOutputSpec` in `api/v1alpha1/webrequestcommitstatus_types.go`), plus `Response`:

| Variable | Type | Description |
|----------|------|-------------|
| `Response` | map or nil | HTTP response from this reconcile's request. `nil` when no request was made. When non-nil: `Response.StatusCode` (int), `Response.Body` (parsed JSON or raw string), `Response.Headers` (map[string][]string). |
| `Branch` | string | The environment branch currently being processed. Empty for the shared HTTP request in `promotionstrategy` context; set per-branch for CommitStatus templates. Use with `PromotionStrategy` or `WebRequestCommitStatus` to look up per-branch data. |
| `Phase` | string | Phase from the previous reconcile (`"success"`, `"pending"`, or `"failure"`). Per-environment in `environments` context; aggregate of all branches in `promotionstrategy` context. |
| `PromotionStrategy` | PromotionStrategy | The full PromotionStrategy spec and status. Use `find(PromotionStrategy.Status.Environments, {.Branch == Branch})` to access per-environment data (e.g. `.Proposed.Hydrated.Sha`). |
| `WebRequestCommitStatus` | WebRequestCommitStatus | The full WebRequestCommitStatus spec and status (snapshot from the previous reconcile). Access per-branch status via `Status.Environments` or `Status.PromotionStrategyContext`. |
| `NamespaceMetadata` | object | Labels and annotations of the WebRequestCommitStatus's namespace: `NamespaceMetadata.Labels` and `NamespaceMetadata.Annotations` (`map[string]string`). Same binding as Go templates. Empty when `ControllerConfiguration.spec.webRequestCommitStatus.namespaceMetadata` is `Disabled`. |
| `TriggerOutput` | map[string]any | Custom data from the previous `when.output.expression` evaluation (trigger mode only). |
| `ResponseOutput` | map[string]any | Response data from the previous HTTP request's `response.output.expression` (trigger mode only). |
| `SuccessOutput` | map[string]any | Custom data from the previous `success.when.output.expression` evaluation. |
| `Variables` | map[string]any | Present when `success.when.variables` is set: object returned by `variables.expression` this reconcile. Also available to `descriptionTemplate` / `urlTemplate` as `.SuccessVariables` (and as `.TriggerVariables` for the trigger-side `when.variables`). |

> [!IMPORTANT]
> Since the expression runs every reconcile, it must handle `Response` being `nil` (no HTTP request this reconcile). Expressions that only reference `Response.*` will error when `Response` is `nil`, causing the reconcile to return an error and requeue. Guard `Response` access:

```
Response != nil ? Response.StatusCode == 200 : Phase == "success"
```

This is the **carry-forward pattern**: when an HTTP response is available, evaluate it (`Response.StatusCode == 200`). When no request was made this reconcile (`Response` is `nil`), fall back to `Phase` -- which holds the phase from the previous reconcile. If the previous reconcile already determined `"success"`, the expression preserves it without needing another HTTP call. On the very first reconcile `Phase` is `""` (empty), so the fallback returns `false` and the phase starts as `pending`.

### Success expression return types

Both contexts accept a **boolean** or an **object**. The object shape differs because of what each context resolves: one environment per evaluation, or every environment from a single shared evaluation. Any other return type — or a `phase` string outside `success` / `pending` / `failure` — fails the reconcile and surfaces on the `Ready` condition.

#### `environments` context

1. **Boolean** — `true`: phase **success** for the environment being processed; `false`: **pending**.
2. **Object** — shape: `{ "phase"?: "success" \| "pending" \| "failure" }`. An omitted or empty `phase` means **`pending`**, so the object form is what you use to report **failure** and fail the gate fast instead of staying pending until a timeout.

Each evaluation is already scoped to one branch, so the per-branch keys below (`defaultPhase`, `environments`) are **rejected** in this context.

```yaml
success:
  when:
    # 5xx is a hard rejection; anything else is the usual success/pending ladder
    expression: |
      Response == nil ? { phase: Phase } :
      Response.StatusCode >= 500 ? { phase: "failure" } :
      { phase: Response.StatusCode == 200 && Response.Body.approved ? "success" : "pending" }
```

#### `promotionstrategy` context

1. **Boolean** — `true`: all applicable environments get phase **success**; `false`: all get **pending** (not failure).
2. **Object** — shape: `{ "defaultPhase"?: "success" \| "pending" \| "failure", "environments"?: [ { "branch": "<branch>", "phase": "..." }, ... ] }`  
   - If `environments` is omitted or empty, every environment gets `defaultPhase` (default **`pending`** if `defaultPhase` is omitted).  
   - If `environments` is non-empty, each listed **branch** gets its `phase`; any applicable environment **not** listed uses `defaultPhase`.

Branch strings must match **`PromotionStrategy.spec.environments[].branch`** for the environments this gate applies to.

### Status shape (`promotionstrategy` context)

Observed state is stored under **`status.promotionStrategyContext`**, not under **`status.environments`** (that slice is used only for `environments` context).

Notable fields:

- **`phasePerBranch`** — list of `{ branch, phase }` entries (Kubernetes list type **map**, merge key **`branch`**) with resolved phase (`success`, `pending`, or `failure`) for every applicable environment. This is always fully populated after reconciliation, regardless of whether the success expression returned a boolean or the object form.
- **`lastSuccessfulShas`** — list of `{ branch, lastSuccessfulSha }` entries (list type **map**, merge key **`branch`**) recording the last SHA that reached **success** for each branch (used for optimizations below)
- **`lastRequest`** — same role as per-environment `lastRequest` in the default context, but stored once for the shared request (see [Last Request](#last-request-lastrequest) below)
- **`triggerOutput`**, **`responseOutput`**, **`successOutput`** — same roles as per-environment status in the default context, but stored once for the shared request

In trigger mode, **`triggerOutput`**, **`responseOutput`**, and **`successOutput`** are read from / written to **`promotionStrategyContext`**, not to `status.environments[]`.

### Last Request (`lastRequest`)

After each HTTP request the controller writes a `lastRequest` sub-object to the status. It groups metadata about the most recent outbound call and is set only when a request is actually sent — headers and body are intentionally omitted because they often contain secret values.

| Field | Type | Description |
|---|---|---|
| `time` | RFC 3339 timestamp | When the request was made |
| `method` | string | HTTP method used (e.g. `GET`, `POST`) |
| `url` | string | Fully-rendered `spec.httpRequest.urlTemplate`, including any `HTTPRequestVariables` substitutions |
| `responseStatusCode` | integer | HTTP status code returned by the server |

**Location in status:**

- **`environments` context** — `status.environments[].lastRequest`, one entry per environment.
- **`promotionstrategy` context** — `status.promotionStrategyContext.lastRequest`, shared across all environments.

All fields are empty until the first HTTP request fires. The entire sub-object carries forward unchanged on reconciles that skip the HTTP call (polling interval not elapsed, trigger returned false, or polling fast-path), so `time` and `responseStatusCode` always reflect the most recent actual request, not the current reconcile. Use `url` to verify that Go template logic and `HTTPRequestVariables` expressions resolve to the expected endpoint.

```yaml
status:
  environments:
    - branch: env/dev
      lastRequest:
        time: "2026-10-24T09:12:03Z"
        method: GET
        url: https://api.example.com/alerts?branch=env%2Fdev
        responseStatusCode: 200
```

### Polling optimization (`reportOn: proposed` only)

When **`mode.polling`** is set, **`reportOn` is `proposed`**, and context is **`promotionstrategy`**, the controller can **skip** issuing a new HTTP request if **every** applicable environment is already **success** and each branch’s current proposed SHA matches the **`lastSuccessfulSha`** value in **`lastSuccessfulShas`** for that branch. It still refreshes `CommitStatus` resources and requeues on the polling interval. This avoids hammering the API when nothing has changed.

### Delivery semantics: at-least-once, not exactly-once

The controller dedupes HTTP requests by comparing fresh state (e.g. each branch's current `Proposed.Hydrated.Sha`) against state it persisted in the `WebRequestCommitStatus.status` on the **previous** reconcile (e.g. `environments[].triggerOutput.trackedSha`, `environments[].lastRequest.time`, `promotionStrategyContext.lastSuccessfulShas`). The persisted state is written via a Server-Side Apply at the **end** of a reconcile and read from the controller's informer cache at the **start** of the next reconcile. There is a small but unavoidable window between those two events:

1. Reconcile A writes status to the API server.
2. The API server publishes the change to watchers; the controller's informer cache observes it.
3. Reconcile B starts and reads from the cache.

If reconcile B starts before its cache has observed A's status update — which can happen under cache-propagation lag, controller restarts, status-write retries (transient API errors, conflict retries, OpenAPI/CEL validation rejections that the controller retries with conditions-only fallback), or a brief WRCS object recreate — B will evaluate `trigger.when.expression` as if A's `triggerOutput`, `responseOutput`, and `lastRequest.time` had never been written, and may re-fire the HTTP request.

The same caveat applies to:

- **Polling mode's `lastRequest.time` short-circuit.** If a reconcile starts before the previous reconcile's `lastRequest.time` is visible in cache, the within-interval skip cannot fire and the HTTP request is repeated.
- **`promotionstrategy`-context polling fast-path** (skip when every branch already succeeded for its current SHA). Same cache-propagation window — the fast path may not fire on a reconcile that hasn't yet seen the prior `lastSuccessfulShas` write.
- **`success.when` carry-forward.** The success expression sees `Response == nil` plus the prior `Phase` / `ResponseOutput` / `SuccessOutput`. Stale cache means stale carry-forward inputs.

**Implications for integrators:**

- **Treat WebRequestCommitStatus as at-least-once HTTP delivery, not exactly-once.** A given `(branch, sha)` may be re-checked more than once even though the persisted `triggerOutput` records that the SHA has already been tracked.
- **Make external endpoints idempotent** for the same input. A retry must produce the same answer (or at least an answer the success expression treats the same way) so duplicate calls don't change the promotion outcome.
- **Don't rely on trigger output to count attempts authoritatively.** Counters built with `{ attemptCount: (TriggerOutput["attemptCount"] ?? 0) + 1 }` are eventually-consistent: under cache lag, the controller may briefly read a stale older value and increment the same attempt twice, so use them only for backoff hints, not for hard "fail after N tries" gates.
- This applies to both `environments` and `promotionstrategy` contexts; both rely on persisted status for dedup.

**Testing tolerance.** Tests in this repository that assert "the controller stops calling the endpoint" check that the HTTP-request count **eventually stabilizes** after each environment has tracked its SHA, not that it stops growing immediately. New tests for trigger-based dedup should use the same pattern (a few stragglers from cache lag are acceptable; sustained growth under steady inputs is a regression).

### Examples

#### Trigger mode with `when.variables` (shared expr)

`when.variables` computes a map once; `when.expression` and `when.output.expression` read it as **`Variables`**, and `descriptionTemplate` / `urlTemplate` read it as **`.TriggerVariables`** / **`.SuccessVariables`**. This avoids duplicating the same `let` / lookup logic across expressions and templates. The example uses **`environments`** context (per-environment HTTP); `Branch` is set for each reconcile.

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: trigger-with-vars-example
spec:
  promotionStrategyRef:
    name: my-app
  key: sha-change-gate
  reportOn: proposed
  descriptionTemplate: 'Gate ({{ .Phase }}) for {{ index .TriggerVariables "currentSha" }}'
  httpRequest:
    urlTemplate: "https://hooks.example.com/promo/{{ .Branch }}"
    methodTemplate: GET
    timeout: 30s
  success:
    when:
      variables:
        expression: '{ "requireApproval": true }'
      expression: >-
        Response != nil ? (Response.StatusCode == 200 && Variables.requireApproval) : Phase == "success"
  mode:
    trigger:
      requeueDuration: 1m
      when:
        variables:
          expression: |
            {
              currentSha: find(PromotionStrategy.Status.Environments, {.Branch == Branch}).Proposed.Hydrated.Sha
            }
        expression: 'Variables.currentSha != (TriggerOutput["trackedSha"] ?? "")'
        output:
          expression: "{ trackedSha: Variables.currentSha }"
```

The **`success.when`** block shows the same pattern: optional `variables` (map) then a boolean `expression` that can reference **`Variables`** when `Response` is present. The `descriptionTemplate` reuses the SHA computed once in `trigger.when.variables` via `.TriggerVariables` — no duplicate `find(...)` in template syntax.

#### Surfacing `Variables` in the CommitStatus description / URL

A common use case is computing a value once in expr and showing it on the SCM CommitStatus (description text, target URL). The keys returned by `success.when.variables.expression` are exposed to templates as `.SuccessVariables`; keys returned by `trigger.when.variables.expression` are exposed as `.TriggerVariables`.

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: build-tag-display
spec:
  promotionStrategyRef:
    name: my-app
  key: build-validation
  reportOn: proposed
  descriptionTemplate: 'Build {{ index .SuccessVariables "tag" }} ({{ .Phase }})'
  urlTemplate: 'https://ci.example.com/runs/{{ index .SuccessVariables "runId" }}'
  httpRequest:
    urlTemplate: "https://ci.example.com/api/v1/builds/{{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha }}{{ end }}{{ end }}"
    methodTemplate: GET
  success:
    when:
      variables:
        expression: |
          let prev = SuccessOutput ?? { tag: "pending", runId: "", ok: false };
          Response != nil ? {
            tag:   Response.Body.buildTag   ?? prev.tag,
            runId: Response.Body.buildRunId ?? prev.runId,
            ok:    Response.StatusCode == 200,
          } : prev
      expression: 'Variables.ok'
      output:
        expression: 'Variables'
  mode:
    polling:
      interval: 2m
```

How it works:

- `success.when.variables` is the single source of truth: it computes `tag`, `runId`, and `ok` once per reconcile.
- On **fire** reconciles (HTTP response present), it reads from `Response.Body`. On **carry-forward** reconciles (`Response == nil`), it returns last reconcile's `SuccessOutput` verbatim — so the description/URL stay stable and `ok` is preserved without a separate `Phase == "success"` check. In polling mode with `reportOn: proposed`, a reconcile for a SHA that already succeeded skips the request and is also a carry-forward reconcile.
- The boolean `expression: 'Variables.ok'` reuses the same value — no duplicate `Response != nil ? ... : ...` ladder.
- `output: 'Variables'` persists the whole map to `SuccessOutput`, which is what the next carry-forward reconcile reads back as `prev`.
- `descriptionTemplate` / `urlTemplate` reference the same map via `.SuccessVariables.tag` and `.SuccessVariables.runId`.

> [!NOTE]
> **`descriptionTemplate`** and **`urlTemplate`** receive both `.TriggerVariables` and `.SuccessVariables` for that reconcile. **`httpRequest.urlTemplate`**, **`headerTemplates`**, and **`bodyTemplate`** are rendered earlier (when building the outbound request): only **`.TriggerVariables`** is set in trigger mode; **`.SuccessVariables`** is still unset there. Use `index` for safe access — it returns the zero value if the map is `nil` or the key is missing.

#### Single boolean — one API for the whole strategy

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: pipeline-gate
spec:
  promotionStrategyRef:
    name: my-app
  key: pipeline-approved
  descriptionTemplate: "Pipeline gate: {{ .Phase }} ({{ .PromotionStrategy.Name }})"
  reportOn: proposed
  httpRequest:
    urlTemplate: "https://deployments.example.com/api/v1/apps/{{ .PromotionStrategy.Spec.RepositoryReference.Name }}/pipeline-status"
    methodTemplate: GET
    authentication:
      bearer:
        secretRef:
          name: deployments-api-token
  success:
    when:
      expression: "Response.StatusCode == 200 && Response.Body.ready == true"
  mode:
    context: promotionstrategy
    polling:
      interval: 2m
```

#### Per-environment phases from one response

Use this when the JSON body lists status per environment branch:

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: batch-env-status
spec:
  promotionStrategyRef:
    name: my-app
  key: batch-validation
  descriptionTemplate: "{{ .Phase }} — see runbook"
  reportOn: proposed
  httpRequest:
    urlTemplate: "https://orchestrator.example.com/status?app={{ .PromotionStrategy.Spec.RepositoryReference.Name }}"
    methodTemplate: GET
  success:
    when:
      expression: |
        {
          defaultPhase: "pending",
          environments: [
            { branch: "environment/dev", phase: Response.Body.devOk ? "success" : "pending" },
            { branch: "environment/staging", phase: Response.Body.stagingOk ? "success" : "pending" },
            { branch: "environment/prod", phase: Response.Body.prodOk ? "success" : "pending" }
          ]
        }
  mode:
    context: promotionstrategy
    polling:
      interval: 3m
```

Adjust `branch` values to match your `PromotionStrategy` environment branches. The expression must return a value of the shape described above; the example assumes `Response.Body` fields exist and are booleans.

## Security Considerations

The WebRequestCommitStatus controller renders URLs (and optionally headers and body) from Go templates and makes HTTP requests on behalf of the cluster. Although URLs are typically admin-controlled via CRDs, no validation is performed on the rendered URL. Malicious or misconfigured templates could potentially make requests to internal services, cloud metadata endpoints (e.g. `169.254.169.254`), or other sensitive targets (SSRF risk). The following practices help reduce risk.

**Recommendations for administrators:**

- **Restrict who can create or modify WebRequestCommitStatus resources** using RBAC. Only trusted actors should be able to set or change `spec.httpRequest.urlTemplate` and related fields.
- **Be cautious with templates that include user-controlled or namespace-controlled data.** Template variables such as `NamespaceMetadata.Labels`, `NamespaceMetadata.Annotations`, and data from `TriggerOutput`, `ResponseOutput`, or `SuccessOutput` can influence the rendered URL. If those values are controllable by less-trusted users, they could push the URL toward internal or metadata endpoints.
- **Consider network policies** to limit egress traffic from the controller (e.g. only to approved external APIs). This helps limit which destinations the controller can reach even if a CRD is misconfigured or compromised.

### Summary for administrators

| Control | Recommendation |
|--------|----------------|
| **RBAC** | Restrict create/update/patch of `webrequestcommitstatuses` to trusted admins. |
| **Templates** | Avoid putting user- or tenant-controlled data into URL (or host) templates when possible. |
| **Network** | Use network policies or similar mechanisms to restrict controller egress to intended destinations. |

## Example Configurations

The snippets below each show one feature. For complete gates with tests, see [`wrcs-examples`](https://github.com/argoproj-labs/gitops-promoter/tree/main/wrcs-examples) in the repository.

### Basic Polling Mode

Simple polling configuration that checks an external approval API:

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: external-approval
spec:
  promotionStrategyRef:
    name: my-app
  key: external-approval
  descriptionTemplate: "Waiting for external approval"
  reportOn: proposed
  httpRequest:
    urlTemplate: "https://approvals.example.com/api/check/{{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha }}{{ end }}{{ end }}"
    methodTemplate: GET
    timeout: 30s
  success:
    when:
      expression: "Response.StatusCode == 200 && Response.Body.approved == true"
  mode:
    polling:
      interval: 2m
```

### Polling with Authentication

Using bearer token authentication to call a protected API:

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: change-validation
spec:
  promotionStrategyRef:
    name: my-app
  key: change-validation
  descriptionTemplate: "Validating change request for {{ .Branch }}"
  urlTemplate: "https://dashboard.example.com/changes/{{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha }}{{ end }}{{ end }}"
  httpRequest:
    urlTemplate: "https://api.example.com/v1/changes/{{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha }}{{ end }}{{ end }}/status"
    methodTemplate: GET
    headerTemplates:
      Content-Type: "application/json"
    authentication:
      bearer:
        secretRef:
          name: api-token-secret
  success:
    when:
      expression: "Response.StatusCode == 200 && Response.Body.status == 'approved'"
  mode:
    polling:
      interval: 5m
---
apiVersion: v1
kind: Secret
metadata:
  name: api-token-secret
  labels:
    promoter.argoproj.io/webrequestcommitstatus-access: allowed
type: Opaque
stringData:
  token: "your-bearer-token-here"
```

### Trigger Mode - SHA Change Detection

Only make HTTP requests when the SHA changes, avoiding redundant calls:

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: deployment-check
spec:
  promotionStrategyRef:
    name: my-app
  key: deployment-check
  descriptionTemplate: "Checking deployment {{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha | trunc 7 }}{{ end }}{{ end }} ({{ .Phase }})"
  httpRequest:
    urlTemplate: "https://monitoring.example.com/api/deployment/{{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha }}{{ end }}{{ end }}"
    methodTemplate: GET
  success:
    when:
      expression: "Response.StatusCode == 200 && Response.Body.ready == true"
  mode:
    trigger:
      requeueDuration: 1m
      when:
        expression: 'find(PromotionStrategy.Status.Environments, {.Branch == Branch}).Proposed.Hydrated.Sha != (TriggerOutput["lastCheckedSha"] ?? "")'
        output:
          expression: '{ lastCheckedSha: find(PromotionStrategy.Status.Environments, {.Branch == Branch}).Proposed.Hydrated.Sha }'
```

### Trigger Mode - Only when another commit status is success

Only run the HTTP request when a particular commit status (for example Argo CD health) is already success. This gates your validation on another gate so you avoid calling the API until it is relevant:

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: validate-after-argocd
spec:
  promotionStrategyRef:
    name: my-app
  key: validate-after-argocd
  descriptionTemplate: "External validation for {{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha | trunc 7 }}{{ end }}{{ end }}"
  reportOn: proposed
  httpRequest:
    urlTemplate: "https://api.example.com/validate/{{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha }}{{ end }}{{ end }}"
    methodTemplate: GET
  success:
    when:
      expression: "Response.StatusCode == 200"
  mode:
    trigger:
      requeueDuration: 30s
      when:
        expression: |
          let env = find(PromotionStrategy.Status.Environments, {.Branch == Branch});
          any(env.Proposed.CommitStatuses, {.Key == "argocd-health" && .Phase == "success"})
```

Use the same `Key` as in your PromotionStrategy's proposed or active commit statuses (e.g. `argocd-health`, `timer`).

### Trigger Mode with Response Data Tracking

Store and use data from previous HTTP responses to implement retry logic:

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: progressive-check
spec:
  promotionStrategyRef:
    name: my-app
  key: progressive-check
  descriptionTemplate: "Progressive validation (attempt {{ index .TriggerOutput \"attemptCount\" | default 0 }})"
  httpRequest:
    urlTemplate: "https://validation.example.com/api/check/{{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha }}{{ end }}{{ end }}"
    methodTemplate: GET
  success:
    when:
      expression: "Response.StatusCode == 200 && Response.Body.validated == true"
  mode:
    trigger:
      requeueDuration: 1m
      when:
        expression: |
          ResponseOutput == nil || 
          ResponseOutput.status == "retry" || 
          ResponseOutput.validated == false
        output:
          expression: |
            { attemptCount: (TriggerOutput["attemptCount"] ?? 0) + 1 }
      response:
        output:
          expression: |
            {
              status: Response.Body.status,
              validated: Response.Body.validated,
              retryAfter: Response.Body.retryAfter
            }
```

### Trigger Mode with Success Output

Store computed state from the success evaluation that persists across reconcile cycles. `SuccessOutput` is available in trigger expressions, success expressions, and templates on the next reconcile:

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: approval-with-metadata
spec:
  promotionStrategyRef:
    name: my-app
  key: approval-with-metadata
  descriptionTemplate: "Approved by {{ index .SuccessOutput \"approver\" | default \"pending\" }}"
  httpRequest:
    urlTemplate: "https://approvals.example.com/api/check/{{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha }}{{ end }}{{ end }}"
    methodTemplate: GET
  mode:
    trigger:
      requeueDuration: 1m
      when:
        expression: 'SuccessOutput == nil || SuccessOutput["checkedSha"] != find(PromotionStrategy.Status.Environments, {.Branch == Branch}).Proposed.Hydrated.Sha'
  success:
    when:
      expression: |
        Response != nil
          ? (Response.StatusCode == 200 && Response.Body.approved == true)
          : (Phase == "success" && (let wrcsEnv = find(WebRequestCommitStatus.Status.Environments ?? [], {.Branch == Branch}); wrcsEnv != nil && find(PromotionStrategy.Status.Environments, {.Branch == Branch}).Proposed.Hydrated.Sha == wrcsEnv.LastSuccessfulSha))
      output:
        expression: |
          {
            checkedSha: find(PromotionStrategy.Status.Environments, {.Branch == Branch}).Proposed.Hydrated.Sha,
            approver: Response != nil ? Response.Body.approver : (SuccessOutput ?? {})["approver"],
            approvedAt: Response != nil ? Response.Body.approvedAt : (SuccessOutput ?? {})["approvedAt"]
          }
```

The `success.when.output.expression` runs every reconcile (whether or not an HTTP request was made). Its map result is stored in `status.environments[].successOutput` (or `status.promotionStrategyContext.successOutput` in `promotionstrategy` context) and exposed as `SuccessOutput` in all expressions and Go templates on the next reconcile.

### POST Request with JSON Body

Sending structured data to an external validation service:

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: compliance-check
spec:
  promotionStrategyRef:
    name: my-app
  key: compliance-check
  descriptionTemplate: "Checking compliance for {{ .Branch }}"
  httpRequest:
    urlTemplate: "https://compliance.example.com/api/v1/validate"
    methodTemplate: POST
    headerTemplates:
      Content-Type: "application/json"
      X-Environment: "{{ .Branch }}"
    bodyTemplate: |
      {
        "branch": "{{ .Branch }}",
        "namespace": "{{ index .NamespaceMetadata.Labels \"team\" }}",
        "phase": "{{ .Phase }}"
      }
    authentication:
      basic:
        secretRef:
          name: compliance-api-creds
  success:
    when:
      expression: |
        Response.StatusCode == 200 && 
        Response.Body.compliant == true &&
        Response.Body.score >= 0.8
  mode:
    polling:
      interval: 5m
---
apiVersion: v1
kind: Secret
metadata:
  name: compliance-api-creds
  labels:
    promoter.argoproj.io/webrequestcommitstatus-access: allowed
type: Opaque
stringData:
  username: "service-account"
  password: "your-password-here"
```

### OAuth2 Authentication

Using OAuth2 client credentials flow for enterprise API integration:

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: enterprise-gate
spec:
  promotionStrategyRef:
    name: my-app
  key: enterprise-gate
  descriptionTemplate: "Enterprise approval check"
  httpRequest:
    urlTemplate: "https://api.enterprise.com/v2/deployments/{{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha }}{{ end }}{{ end }}/approval"
    methodTemplate: GET
    authentication:
      oauth2:
        tokenURL: "https://auth.enterprise.com/oauth/token"
        scopes: ["deployments:read", "approvals:read"]
        secretRef:
          name: oauth-credentials
  success:
    when:
      expression: "Response.StatusCode == 200 && Response.Body.approved == true"
  mode:
    polling:
      interval: 3m
---
apiVersion: v1
kind: Secret
metadata:
  name: oauth-credentials
  labels:
    promoter.argoproj.io/webrequestcommitstatus-access: allowed
type: Opaque
stringData:
  clientID: "your-client-id"
  clientSecret: "your-client-secret"
```

### Mutual TLS (mTLS) Authentication

Using client certificates for high-security environments:

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: secure-validation
spec:
  promotionStrategyRef:
    name: my-app
  key: secure-validation
  descriptionTemplate: "Secure validation check"
  httpRequest:
    urlTemplate: "https://secure.internal.company.com/api/validate/{{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha }}{{ end }}{{ end }}"
    methodTemplate: GET
    authentication:
      tls:
        secretRef:
          name: mtls-client-cert
  success:
    when:
      expression: "Response.StatusCode == 200"
  mode:
    polling:
      interval: 2m
---
apiVersion: v1
kind: Secret
metadata:
  name: mtls-client-cert
  labels:
    promoter.argoproj.io/webrequestcommitstatus-access: allowed
type: kubernetes.io/tls
data:
  tls.crt: <base64-encoded-certificate>
  tls.key: <base64-encoded-private-key>
  ca.crt: <base64-encoded-ca-cert>  # Optional, for custom CA
```

### Opting Secrets in with a label

The controller sends the credentials from a `basic`, `bearer`, `oauth2`, or `tls` `secretRef` to the request URL
you template (for `oauth2`, also to `tokenURL`). Because a WebRequestCommitStatus author chooses that URL, the
controller only reads a referenced Secret that carries the label `promoter.argoproj.io/webrequestcommitstatus-access: allowed`.
Without it the reconcile fails with a `Ready=False` condition naming the label, and no request is made.

The label is the only check. The controller does not check whether the WebRequestCommitStatus author can read the
Secret. Adding the label is an explicit grant by someone who can write the Secret: any user who can create a
WebRequestCommitStatus in the Secret's namespace can then reference it and have its credentials sent to a URL they
choose. Only label a Secret if everyone with WebRequestCommitStatus create access in that namespace may use its
credentials.

A WebRequestCommitStatus can only reference Secrets in its own namespace. To limit who can use a labeled Secret,
restrict WebRequestCommitStatus create permissions in that namespace, or keep the Secret in a namespace where only
trusted users can create WebRequestCommitStatuses.

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: deployments-api-token
  labels:
    promoter.argoproj.io/webrequestcommitstatus-access: allowed
type: Opaque
stringData:
  token: your-api-token
```

Label an existing Secret in place:

```bash
kubectl label secret deployments-api-token promoter.argoproj.io/webrequestcommitstatus-access=allowed
```

`authentication.scm` does not use this label: it uses the ScmProvider's Secret and is limited to the provider's host.

### SCM Provider Credentials

Instead of creating separate secrets, you can reuse the SCM provider credentials configured in your PromotionStrategy. This is useful when:

- Making requests to the same SCM provider's API (e.g. GitHub API, GitLab API)
- Your external API accepts the same credentials as your SCM provider
- You want to avoid duplicating secrets

Set `authentication.scm: {}` and the controller will use the credentials from the ScmProvider referenced by the PromotionStrategy's repository. The authentication method is applied automatically based on the SCM provider type (GitHub App, GitLab token, Azure DevOps PAT, etc.).

Because the SCM credentials travel with the request, the rendered URL must point at the SCM provider's host (the provider's `domain`, or the vendor's API host when none is set), and the controller only follows a redirect whose target stays on that host. A redirect to any other host, or from `https` to plain `http`, fails the request with a `Ready=False` condition instead of forwarding the credentials.


**Example — Gate on all GitHub check runs:**

This uses the [GitHub check runs API](https://docs.github.com/en/rest/checks/runs#list-check-runs-for-a-git-reference) to check whether every check run on the proposed SHA has completed successfully, whether or not GitHub requires it. It skips the gate's own check run, which is named `<key>/<branch>`, and stays pending until at least one other check run exists. The `filter=latest` parameter returns only the most recent run for each check name. GitHub returns at most 100 check runs per request, so on a commit with more than that the gate stays pending instead of passing on part of the list.

> [!TIP]
> To gate only on the checks that GitHub requires, or on a list of your own, use the tested [GitHub required checks example](https://github.com/argoproj-labs/gitops-promoter/tree/main/wrcs-examples/github-required-checks). It also handles rate limits, retries, and commit statuses.

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: github-all-check-runs
spec:
  promotionStrategyRef:
    name: my-promotion-strategy
  key: github-all-check-runs
  reportOn: proposed
  descriptionTemplate: "GitHub check runs: {{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha | trunc 7 }}{{ end }}{{ end }}"
  httpRequest:
    urlTemplate: "https://api.github.com/repos/my-org/my-repo/commits/{{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha }}{{ end }}{{ end }}/check-runs?filter=latest&per_page=100"
    methodTemplate: GET
    headerTemplates:
      Accept: "application/vnd.github+json"
      X-GitHub-Api-Version: "2022-11-28"
    authentication:
      scm: {}
  success:
    when:
      expression: |
        // Only read the body of a 200. An error body may not be JSON.
        let runs = Response.StatusCode == 200 ? Response.Body.check_runs : [];
        // The promoter publishes this gate as a check run too. Skip it, or the gate waits for itself.
        let others = filter(runs, .name != "github-all-check-runs/" + Branch);
        len(others) > 0 &&
        len(runs) == Response.Body.total_count &&
        all(others, .status == "completed" && (.conclusion == "success" || .conclusion == "skipped"))
  mode:
    polling:
      interval: 1m
```

Replace `my-org/my-repo` with your repository's owner and name. The WebRequestCommitStatus uses the same GitHub App credentials as the ScmProvider in the PromotionStrategy — no additional secret is required.

### Active Commit Monitoring

Monitor the currently deployed commit rather than the proposed commit:

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: production-health
spec:
  promotionStrategyRef:
    name: my-app
  key: production-health
  descriptionTemplate: "Monitoring production health"
  reportOn: active  # Monitor what's currently deployed
  httpRequest:
    urlTemplate: "https://monitoring.example.com/health/{{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Active.Hydrated.Sha }}{{ end }}{{ end }}"
    methodTemplate: GET
  success:
    when:
      expression: "Response.StatusCode == 200 && Response.Body.errorRate < 0.01"
  mode:
    polling:
      interval: 1m  # Continuously monitor active deployment
```

### Complex Response Validation

Evaluating multiple conditions from the HTTP response:

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: multi-check
spec:
  promotionStrategyRef:
    name: my-app
  key: multi-check
  descriptionTemplate: "Running comprehensive checks"
  reportOn: proposed
  httpRequest:
    urlTemplate: "https://api.example.com/comprehensive-check/{{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha }}{{ end }}{{ end }}"
    methodTemplate: GET
  success:
    when:
      expression: |
        Response.StatusCode == 200 &&
        Response.Body.securityScan.passed == true &&
        Response.Body.performanceTest.score >= 90 &&
        len(Response.Body.criticalIssues) == 0 &&
        Response.Body.approvals.managerApproval == true &&
        Response.Body.approvals.securityApproval == true
  mode:
    polling:
      interval: 5m
```

### Using Namespace Metadata

Leverage namespace labels and annotations in your requests:

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: team-approval
spec:
  promotionStrategyRef:
    name: my-app
  key: team-approval
  descriptionTemplate: "Waiting for {{ index .NamespaceMetadata.Labels \"team\" }} approval"
  httpRequest:
    urlTemplate: "https://approvals.example.com/api/check"
    methodTemplate: POST
    headerTemplates:
      X-Team-ID: "{{ index .NamespaceMetadata.Labels \"team-id\" }}"
      X-Cost-Center: "{{ index .NamespaceMetadata.Annotations \"cost-center\" }}"
    bodyTemplate: |
      {
        "branch": "{{ .Branch }}",
        "team": "{{ index .NamespaceMetadata.Labels \"team\" }}",
        "phase": "{{ .Phase }}"
      }
  success:
    when:
      expression: "Response.StatusCode == 200 && Response.Body.approved == true"
  mode:
    polling:
      interval: 2m
```

### Method varies by reconcile state

`methodTemplate` is a Go template, so the HTTP method can switch across reconciles based on previous responses. This example issues a `GET` to find a record, then a `POST` to act on it once the ID is known — alternating method, URL, and body together off a single `ResponseOutput.changeId` flag.

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: change-management-close
spec:
  promotionStrategyRef:
    name: my-app
  key: change-management-close
  reportOn: active
  httpRequest:
    methodTemplate: |
      {{- if .ResponseOutput -}}
        {{- $cid := index .ResponseOutput "changeId" -}}
        {{- if and $cid (ne $cid "") -}}POST{{- else -}}GET{{- end -}}
      {{- else -}}GET{{- end -}}
    urlTemplate: |
      {{- if .ResponseOutput -}}
        {{- $cid := index .ResponseOutput "changeId" -}}
        {{- if and $cid (ne $cid "") -}}https://change-management.example.com/close/{{ $cid }}{{- else -}}https://change-management.example.com/search?commit={{ index .TriggerVariables "sha" }}{{- end -}}
      {{- else -}}https://change-management.example.com/search?commit={{ index .TriggerVariables "sha" }}{{- end -}}
    bodyTemplate: |
      {{- if .ResponseOutput }}{{- $cid := index .ResponseOutput "changeId" }}{{- if and $cid (ne $cid "") -}}
      {"status": "SUCCEEDED"}
      {{- end -}}{{- end -}}
  success:
    when:
      expression: "true"
  mode:
    context: promotionstrategy
    trigger:
      requeueDuration: 1m
      when:
        expression: "true"
      response:
        output:
          expression: |
            let isSearch = Response.Body != nil && (Response.Body.records ?? nil) != nil;
            let priorChangeId = ResponseOutput != nil ? (ResponseOutput.changeId ?? "") : "";
            {
              changeId: isSearch ? string((Response.Body.records ?? [])[0].id ?? "") : priorChangeId,
            }
```

After each `response.output` evaluation, `ResponseOutput.changeId` is either populated from a search hit (next reconcile sends `POST`) or carried forward (continued action), so the next reconcile naturally renders the matching method, URL, and body.

### HTTP request variables — clean query strings with `urlValuesEncode`

`httpRequestVariables.expression` computes a map before any template is rendered. The `urlValuesEncode` helper builds percent-encoded query strings without hand-writing `%xx` sequences.

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: rhacs-alert-gate
spec:
  promotionStrategyRef:
    name: my-app
  key: rhacs-alert-gate
  reportOn: proposed
  descriptionTemplate: "RHACS alert gate ({{ .Phase }}) — {{ .Branch }}"
  httpRequest:
    httpRequestVariables:
      expression: |
        {
          "qs": urlValuesEncode({
            "query":            "Namespace:petclinic-" + Branch + "+Platform Component:false+Entity Type:DEPLOYMENT+Violation State:ACTIVE",
            "pagination.limit":  "50",
            "pagination.offset": "0"
          })
        }
    urlTemplate: >-
      https://central-rhacs.example.com/v1/alerts
      {{- $qs := index .HTTPRequestVariables "qs" -}}
      {{- if $qs }}?{{ $qs }}{{ end -}}
    methodTemplate: GET
    authentication:
      bearer:
        secretRef:
          name: rhacs-api-token
  success:
    when:
      expression: |
        Response != nil
          ? Response.StatusCode == 200 && len(Response.Body.alerts) == 0
          : Phase == "success"
  mode:
    polling:
      interval: 2m
```

### Integrating with PromotionStrategy

Configure your PromotionStrategy to use the web request validation as a gate:

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: PromotionStrategy
metadata:
  name: my-app
spec:
  gitRepositoryRef:
    name: my-app-repo
  orderCommitStatusRef:
    group: promoter.argoproj.io
    kind: DependentsSuccessfulCommitStatus
    name: my-app
  proposedCommitStatuses:
    - key: external-approval  # Must match WebRequestCommitStatus.spec.key
  environments:
    - branch: environment/development
    - branch: environment/staging
    - branch: environment/production
      proposedCommitStatuses:
        - key: compliance-check  # Additional gate for production only
```

## Best Practices

### Reset to Pending When Proposed Content Changes

When a WebRequestCommitStatus achieves `success`, it stays successful for that SHA until something changes. If new content is pushed (new dry commit → new hydrated commit), the WRCS should go back to `pending` so the external system re-validates the new content before promotion proceeds. Without this, there is a risk of promoting content that was never approved by the external system.

The same applies to `reportOn: active` — when the active content changes, the WRCS should re-validate.

**Key insight:** The dry SHA and hydrated SHA always change together (the dry SHA is embedded in the hydrated commit's `hydrator.metadata`). The controller already tracks `LastSuccessfulSha` (hydrated) per environment in status. So comparing the current hydrated SHA against `LastSuccessfulSha` is sufficient to detect content changes — no separate dry SHA tracking needed.

#### `environments` context

In `environments` context, use `Branch` with `PromotionStrategy` and `WebRequestCommitStatus` to look up the current SHA and last successful SHA. Use trigger mode with a trigger that fires when the SHA changes or the phase is not yet success:

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: approval-with-revalidation
spec:
  promotionStrategyRef:
    name: my-app
  key: external-approval
  descriptionTemplate: "External approval: {{ .Phase }}"
  reportOn: proposed
  httpRequest:
    urlTemplate: "https://approvals.example.com/api/check/{{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha }}{{ end }}{{ end }}"
    methodTemplate: GET
    authentication:
      bearer:
        secretRef:
          name: api-token
  success:
    when:
      expression: |
        Response != nil
          ? (Response.StatusCode == 200 && Response.Body.approved == true)
          : (Phase == "success" && (let wrcsEnv = find(WebRequestCommitStatus.Status.Environments ?? [], {.Branch == Branch}); wrcsEnv != nil && find(PromotionStrategy.Status.Environments, {.Branch == Branch}).Proposed.Hydrated.Sha == wrcsEnv.LastSuccessfulSha))
  mode:
    trigger:
      requeueDuration: 1m
      when:
        expression: |
          find(PromotionStrategy.Status.Environments, {.Branch == Branch}).Proposed.Hydrated.Sha != (TriggerOutput["lastCheckedSha"] ?? "") || Phase != "success"
        output:
          expression: |
            { lastCheckedSha: find(PromotionStrategy.Status.Environments, {.Branch == Branch}).Proposed.Hydrated.Sha }
```

How it works:

1. **First commit arrives** — trigger fires (SHA mismatch via PromotionStrategy lookup), HTTP request made, external system approves → `success`. Controller records `LastSuccessfulSha` = current hydrated SHA.
2. **New content pushed** — hydrated SHA changes, trigger fires, HTTP request made. If external system has not approved the new content → `pending`. If already approved → `success`.
3. **No changes, carry-forward reconcile** — trigger does not fire (SHA matches). Success expression runs with `Response` as `nil`. `Phase == "success"` and the current SHA matches `LastSuccessfulSha` from the WRCS status → stays `success` because the SHA hasn't changed.
4. **SHA changed but trigger hasn't fired yet** — success expression runs with `Response` as `nil`. Current SHA != `LastSuccessfulSha` → returns `false` → phase resets to `pending`. On the next reconcile, `Phase != "success"` fires the trigger.
5. **Still pending** — `Phase != "success"` keeps the trigger firing on every requeue until the external system approves.

No `success.when.output` expression is needed. No `SuccessOutput` tracking. The SHA comparison in the carry-forward path ensures the WRCS never stays `success` for a SHA that has been superseded.

> [!IMPORTANT]
> For `reportOn: proposed`, you must use **trigger mode** for this pattern. In polling mode with `reportOn: proposed`, the controller has an optimization that skips the success expression entirely once a SHA has succeeded. Trigger mode does not have this optimization. For `reportOn: active`, polling mode works because the optimization only applies to `reportOn: proposed`.

#### `promotionstrategy` context — per-branch re-validation

In `promotionstrategy` context, `Branch` is empty for the shared HTTP request (there is no single "current environment"). Use the `WebRequestCommitStatus` variable to access the full WRCS status, including `Status.PromotionStrategyContext.LastSuccessfulShas` — a per-branch list of the hydrated SHAs that last achieved success.

Use `find` with `let` to look up each branch's last successful SHA and compare it against the current hydrated SHA from the PromotionStrategy:

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: per-branch-revalidation
spec:
  promotionStrategyRef:
    name: my-app
  key: external-approval
  descriptionTemplate: "External approval: {{ .Phase }}"
  reportOn: proposed
  httpRequest:
    urlTemplate: "https://approvals.example.com/api/status?app={{ .PromotionStrategy.Spec.RepositoryReference.Name }}"
    methodTemplate: GET
  success:
    when:
      expression: |
        Response != nil
          ? (Response.StatusCode == 200 && Response.Body.approved == true
              ? { defaultPhase: "success" }
              : { defaultPhase: "pending" })
          : {
              defaultPhase: "pending",
              environments: map(PromotionStrategy.Status.Environments, {
                let env = #;
                let lastSha = find(
                  WebRequestCommitStatus.Status.PromotionStrategyContext.LastSuccessfulShas ?? [],
                  {.Branch == env.Branch}
                );
                {
                  branch: env.Branch,
                  phase: lastSha != nil && lastSha.LastSuccessfulSha == env.Proposed.Hydrated.Sha
                    ? "success" : "pending"
                }
              })
            }
  mode:
    context: promotionstrategy
    trigger:
      requeueDuration: 1m
      when:
        expression: |
          Phase != "success" ||
          any(PromotionStrategy.Status.Environments, {
            let env = #;
            let lastSha = find(
              WebRequestCommitStatus.Status.PromotionStrategyContext.LastSuccessfulShas ?? [],
              {.Branch == env.Branch}
            );
            lastSha == nil || lastSha.LastSuccessfulSha != env.Proposed.Hydrated.Sha
          })
```

How it works:

- **`success.when.expression`**: When `Response` is present and approved, returns `{ defaultPhase: "success" }` so all environments become success. When no response, builds per-branch phases by comparing each branch's current `Proposed.Hydrated.Sha` against the controller's `LastSuccessfulShas`. Branches whose SHA matches stay `"success"`; branches with a new SHA get `"pending"`.
- **`trigger.when.expression`**: Re-fires the HTTP request when any branch's hydrated SHA doesn't match its last successful SHA, or when the aggregate phase isn't success.

No `success.when.output` expression is needed. The controller's existing `LastSuccessfulShas` tracking (accessible via `WebRequestCommitStatus.Status.PromotionStrategyContext.LastSuccessfulShas`) replaces the manual `SuccessOutput` bookkeeping that was previously required.

## Field reference

Field-level documentation (required/optional, template variables, expression variables, defaults) is maintained on the API types. Use either:

- **Godoc:** `api/v1alpha1/webrequestcommitstatus_types.go`
- **CLI:** `kubectl explain webrequestcommitstatus.spec` (and drill down, e.g. `kubectl explain webrequestcommitstatus.spec.mode.trigger`)
