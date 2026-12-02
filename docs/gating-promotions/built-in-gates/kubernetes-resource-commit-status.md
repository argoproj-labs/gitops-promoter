# Kubernetes Resource Commit Status

`KubernetesResourceCommitStatus` gates a promotion on a Kubernetes resource the controller creates for you: a
`batch/v1 Job` that runs a smoke test, an Argo Workflows `Workflow`, an Argo Rollouts `AnalysisRun`, or any other
namespaced kind installed in the cluster. For every environment of the referenced `PromotionStrategy` the controller
instantiates the resource from an inline **template**, then evaluates a
[CEL](https://kubernetes.io/docs/reference/using-api/cel/) expression against the live resource to compute the commit
status phase (`pending`, `success`, or `failure`). The CEL environment is the one Kubernetes uses for CRD validation
rules and admission policies, with the same extension libraries, and expressions are type-checked against the
created kind's schema.

## Quick start

Three objects make a gate. This one runs a smoke-test Job against every proposed commit.

**1. Allow gates to manage Jobs in your namespace.** Gates create resources as the `promoter-gate-resources`
ServiceAccount, which starts with no access. A namespace administrator can grant it:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: promoter-jobs
  namespace: team-a
rules:
  - apiGroups: ["batch"]
    resources: ["jobs"]
    verbs: ["get", "list", "watch", "create", "patch", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: promoter-jobs
  namespace: team-a
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: promoter-jobs
subjects:
  - kind: ServiceAccount
    name: promoter-gate-resources
    namespace: promoter-system
```

**2. Write the gate.** It holds the object to create, with `${ }` expressions for the commit and environment, and an
expression that turns the object's status into `pending`, `success`, or `failure`:

```yaml
{!internal/controller/testdata/KubernetesResourceCommitStatus.yaml!}
```

**3. Require the gate's key on the PromotionStrategy:**

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: PromotionStrategy
metadata:
  name: demo
spec:
  proposedCommitStatuses:
    - key: smoke-test
```

If something is wrong, the gate's `Ready` condition says what: a template the kind's schema rejects, an expression
that does not compile, or [missing access](#when-access-is-missing).

## How a gate behaves

```mermaid
flowchart LR
  RB[RoleBinding in the gate's namespace] -->|allows| G
  G[KubernetesResourceCommitStatus<br/>spec.template] -->|creates per environment + SHA| J[batch/v1 Job]
  J -->|status → CEL| G
  G -->|upserts| CS[CommitStatus]
```

**When the resource is created.** As soon as the PromotionStrategy reports a hydrated SHA for an environment, the
controller creates that environment's resource: the proposed SHA with `reportOn: proposed` (the default), the live
SHA with `reportOn: active`. With `proposed`, that usually means every environment's resource is created when a commit
is hydrated, before earlier environments have promoted. It does not wait for promotion to reach the environment. To
hold a later environment's run, compute a field from `Environment`, as the `suspend` line in the gate above does.

**Where it runs.** In the gate's namespace, in the cluster the controller runs in. A check against an environment in
another cluster has to reach it over the network.

**What blocks promotion.** Promotion needs a `success` report for the exact SHA being promoted. Anything else blocks
it: a resource still running, a failure, and also a gate that cannot reconcile. A gate with missing access or an
invalid template reports nothing for a new SHA, and Promoter treats a missing report as `pending`.

**No timeout.** A resource that never finishes leaves the gate `pending` indefinitely. Bound the run in the
template, for example `activeDeadlineSeconds` on a Job or Workflow, or `timeouts` on a PipelineRun.

**Rerunning a failure.** A failed SHA stays failed: the controller does not create the resource again. Either push
a new commit, or set [`lifecycle.retryOnDelete`](#lifecycle-modes) and delete the failed resource to run it again.

**What the resource can do.** The gate only creates the object. What runs afterwards runs with the permissions its
own spec gives it: a Job's pod uses the `serviceAccountName` in the template, or the namespace's default
ServiceAccount. That is unrelated to `promoter-gate-resources`.

## RBAC

`promoter-gate-resources` needs `get`, `list`, `watch`, `create`, `patch`, and `delete` on the kind **in each
namespace that has a gate for it**. The Role and RoleBinding in the [quick start](#quick-start) are enough.

A namespace administrator can create both objects without help from the platform team: Kubernetes lets you grant
permissions you hold yourself, so anyone who may manage Jobs and RoleBindings in the namespace may delegate Jobs to
gates. The same rule means a namespace can never give gates more than its own administrators have.

> [!IMPORTANT]
> Anyone who can create a `KubernetesResourceCommitStatus` in a namespace can have the kinds that namespace granted
> to `promoter-gate-resources` created there. Grant kinds whose impact is bounded to the namespace (Jobs, Workflows,
> AnalysisRuns), and treat permission to create gates like permission to create those kinds. Do not grant it
> Promoter's own kinds, such as CommitStatus or PullRequest.

### When access is missing

The gate reports the problem in its `Ready` condition, in the namespace where the fix belongs. The message carries
the API server's refusal, which names the ServiceAccount and the verb, and what to grant:

```text
cannot watch Job (batch/v1) in namespace team-a: failed to list batch/v1, Kind=Job: jobs.batch is forbidden:
User "system:serviceaccount:promoter-system:promoter-gate-resources" cannot list resource "jobs" in API group "batch"
in the namespace "team-a". Grant ServiceAccount "promoter-gate-resources" in namespace "promoter-system" get, list,
watch, create, patch, and delete on "jobs" (API group "batch") with a Role and RoleBinding in namespace "team-a"; the
gate recovers on its own once access is granted
```

Nothing needs restarting or re-creating after the grant: the watch retries with backoff and the gate recovers, usually
within seconds and at most after about a minute.
A namespace without access does not affect gates in other namespaces. If access is revoked later, the gate returns
to `Ready=False` when the controller next fails to write the resource or to reconnect its watch.

## Fields

| Field | Description |
| --- | --- |
| `key` | Commit status key matched against `proposedCommitStatuses` / `activeCommitStatuses`. |
| `reportOn` | `proposed` (default) creates the resource for the proposed hydrated SHA and reports on it; `active` uses the active hydrated SHA. |
| `publishTo` | Copied to the child CommitStatus. Default `["scm"]`. |
| `template` | The object to create, see below. Its `apiVersion`/`kind` must be a namespaced kind the cluster serves, and `promoter-gate-resources` needs [RBAC](#rbac) on it in the gate's namespace. |
| `lifecycle.mode` | `PerSha` (default) or `InPlace`, see below. |
| `lifecycle.historyLimit` | Resources kept per environment in `PerSha` mode, including the current one (default 1). |
| `phase.expression` | CEL expression, see below. |
| `description` / `url` | Optional CommitStatus description and URL, with `${ }` expressions. |

## The template

`spec.template` is an ordinary Kubernetes object. `apiVersion` and `kind` must be literal and name a namespaced kind
the cluster serves. `metadata.name`, `metadata.namespace`, and `status` are ignored because the controller sets them;
`metadata.labels` and `metadata.annotations` are kept and merged under the controller's labels. Everything else is
copied into the created resource.

### Expressions

Any **string** value may contain [CEL](https://kubernetes.io/docs/reference/using-api/cel/) expressions wrapped in
`${ }`. Two forms exist:

- **Standalone.** A value that is exactly one expression, such as `suspend: ${ Branch == 'environment/production' }`
  or `env: ${ [...] }`, is replaced by the expression's result **with its type preserved**. This is how integers,
  booleans, lists, and whole objects are computed. A result of `null`, or an absent optional such as
  `optional.none()` or `Environment.?active.?hydrated.?sha`, removes the field (or the list item).
- **Embedded.** A string that mixes text and expressions, such as `"smoke-${ ShortSha }"`, concatenates the pieces;
  numbers and booleans are formatted as text, lists and objects as JSON, and `null` is an error (use `orValue()` for
  a default).

`$${` produces a literal `${`. Values without `${` and non-string values are copied verbatim.

Objects are addressed by their **JSON field names**, as in `kubectl` output: `Environment.proposed.hydrated.sha`,
`PromotionStrategy.spec.environments`. CEL requires both branches of a conditional to have the same type; to set a
field conditionally use optionals: `${ cond ? optional.of(value) : optional.none() }`.

| Variable | Description |
| --- | --- |
| `Branch` | Environment branch, for example `environment/development` |
| `Sha` / `ShortSha` | Reported hydrated SHA and its first 7 characters |
| `ReportOn` | `proposed` or `active` |
| `Environment` | The `PromotionStrategy.status.environments[]` entry for the branch |
| `PromotionStrategy` | The full PromotionStrategy |
| `KubernetesResourceCommitStatus` | The gate (snapshot from the previous reconcile) |
| `NamespaceMetadata` | `labels` and `annotations` of the gate's namespace, for example `NamespaceMetadata.labels['team']`; both maps are empty when `namespaceMetadata` is `Disabled` in the ControllerConfiguration |

### Type checking

The Promoter variables are typed from the Promoter OpenAPI schema, and the controller resolves the created kind's
OpenAPI v3 schema through discovery. Expressions are compiled against both, so these are reported as `Ready=False`
with the expression and the template path **before anything is created**:

- a misspelled variable, or a misspelled field of a typed variable such as `Environment.propsed`;
- a standalone expression or a literal whose type does not match the field it populates, for example a string for
  `spec.parallelism` or an integer for `spec.suspend`, including the item type of a list and the value type of a
  map (`args: ${ [1, 2] }` is rejected for a list of strings);
- a literal that is not one of the field's enum values;
- a literal that breaks another constraint of its field: format, minimum and maximum, length, pattern, or item count;
- for kinds served from a CustomResourceDefinition, a CRD CEL rule (`x-kubernetes-validations`) that the literal
  values break, evaluated with the schema's defaults applied. A rule is skipped when the node it is attached to holds
  an expression anywhere below it, since it could read a value only known after rendering, and rules on the
  object's root are always skipped, because the controller sets `metadata`;
- a required field missing from an object written out in the template, such as a container without `name`.
  Nothing can add it later, because an expression replaces only its own field's value. Fields inside an expression's
  result (`containers: ${ [...] }`) and under `metadata` are not checked, and for CRD kinds a field with a schema
  default is not reported, since the API server applies defaults first;
- an expression that can remove a field the schema requires (a `null` or an optional result);
- text with embedded expressions in a non-string field, and a list, map, or null in a label, annotation,
  `description`, or `url`.

Fields the schema does not describe are dynamically typed: an object that preserves unknown fields keeps its declared
fields typed and accepts anything else, and an untyped union such as a Tekton param `value` is `dyn`. Such fields are
not checked in the template, and reading them from `Resource` compiles but is only type-checked at run time. When the
kind's schema cannot be resolved at all, `Resource` is untyped and only the API server validates the rendered object.

The library set is the Kubernetes one: `has()`, optionals (`.?`, `orValue()`, `optMap()`), list macros (`exists`,
`all`, `map`, `filter`), two-variable comprehensions (`transformMap`, `transformList`), `quantity()`, `semver()`,
`url()`, `isURL()`, `format`, IP and CIDR helpers, and the string, math, sets, and encoders extensions, plus
`cel.bind(name, value, expression)` for naming a value an expression uses more than once:

```yaml
description: >-
  ${ cel.bind(results, Resource.?status.?results.orValue([]),
       cel.bind(vulns, (results.filter(r, r.name == 'vulnerabilities').map(r, string(r.value)) + ['0'])[0],
         vulns == '0' ? 'No vulnerabilities' : vulns + ' vulnerabilities found')) }
```

### Validation at admission time

The gate holds the whole template, so the CRD schema cannot validate it. The controller instead serves a
[validating admission webhook](../../advanced-usage/admission-webhook.md) that runs the same compile-time checks
when the gate is created or updated, plus a check that every template field exists in the kind's schema (the API
server would otherwise drop a misspelled field silently, so a close match is suggested). A bad gate is then rejected
by `kubectl apply` or shown as a sync error by Argo CD:

```text
The KubernetesResourceCommitStatus "smoke-test" is invalid:
* spec.template.spec.parallelism: Invalid value: "${ Sha }": expression "Sha" returns string but the field expects int
* spec.template.spec.template.spec.containers[0].imag: Invalid value: "imag": unknown field: the schema of batch/v1, Kind=Job has no field "imag" here and the API server would drop it (did you mean "image"?)
* spec.template.spec.template.spec.containers[0].name: Required value
```

The controller runs the same checks on every reconcile, so a gate stored while the webhook was off reports these
errors as `Ready=False` and creates nothing.

How much is checked for a custom resource depends on its CRD's schema. Argo Workflows ships two `Workflow` CRDs: the
**full** CRD declares every field, so a typo such as `entrypont` is rejected, while the default **minimal** CRD marks
`spec` with `x-kubernetes-preserve-unknown-fields`, so almost nothing under `spec` is checked. Tekton's `PipelineRun`
CRD declares most of `spec`, but leaves some values (such as parameter values) open.

### Validation by dry-run

A schema cannot express a kind's native validation (`Job.spec.backoffLimit` must be non-negative, `restartPolicy` is
required), its defaulting, its CEL rules, or the cluster's admission policies, and a static check cannot know the
value an expression produces. So in `PerSha` mode the controller also renders the template for **every** applicable
environment, once per gate `metadata.generation`, and submits a **dry-run create** of the real kind with strict field
validation. Each environment is validated separately because expressions can change the shape of the object per
environment. The real create uses strict field validation too, so an unknown field that an expression renders only
for a later SHA is rejected (and reported as `Ready=False`) instead of being dropped silently. The verdict is recorded
in `status.environments[].templateValidation`:

```yaml
status:
  environments:
    - branch: environment/staging
      phase: success
      reportedSha: 0123456789abcdef0123456789abcdef01234567
      templateValidation:
        observedGeneration: 3
        valid: false
        message: 'Job.batch "smoke-environment-staging-0123456-dryrun" is invalid: spec.backoffLimit: Invalid value: -1: must be greater than or equal to 0'
        lastValidationTime: "2026-10-31T01:00:00Z"
```

An environment whose rendering is rejected keeps its previous report and gets no new resource until the template is
fixed; the gate reports `Ready=False` naming the environment, while the other environments keep reconciling. This is
the only timely signal for a template edited after an environment's current SHA already has its resource or reached a
terminal phase, since that SHA is never re-run. The dry-run uses the same `create` permission as the real resource.
Admission webhooks on the kind must declare `sideEffects: None` or `NoneOnDryRun`; when one does not, the API server
refuses the dry-run and the controller records the template as not validated (`valid: true` with a message) rather
than blocking the gate. `InPlace` resources are re-applied on every reconcile, so their errors surface directly and
they are not dry-run.

Examples:

```yaml
# A label-safe branch name
labels:
  environment: ${ Branch.replace('/', '-') }

# Only set a field in one environment
activeDeadlineSeconds: ${ Branch == 'environment/development' ? optional.of(600) : optional.none() }

# A resource request computed from a quantity
memory: ${ quantity('256Mi').add(quantity('64Mi')).asInteger() }
```

## Lifecycle modes

**`PerSha`** (default) creates a new resource for every (environment, SHA) pair and never mutates it afterwards. The
name is derived from the gate name, branch, and SHA and is bounded to 63 characters so it is valid for kinds such as Job
that copy their name into a label. Once the current SHA's resource exists, older resources for the same environment are
deleted down to `historyLimit`. Use this for immutable or run-once kinds (Job, Workflow, AnalysisRun).

A SHA that reached `success` or `failure` is **terminal**: if its resource disappears afterwards (for example a Job
removed by `ttlSecondsAfterFinished`), the gate keeps the last report and does not recreate the resource. A new SHA
always starts over with a fresh resource and `pending`. Two options adjust this:

- `pruneOnSuccess: true` deletes the resource once `success` is recorded in the gate's status. Success stays
  terminal, so the report is kept and nothing is recreated. Use it when successful runs are not worth keeping around.
- `retryOnDelete: true` makes failure non-terminal: deleting the resource of a failed SHA makes the controller create
  a new one, and the phase returns to `pending`, so deleting the resource is how you rerun a failed check. Leave it
  off for kinds that remove failed resources on their own, such as a Job with `ttlSecondsAfterFinished`, or every
  removal starts another run.

```yaml
spec:
  lifecycle:
    pruneOnSuccess: true
    retryOnDelete: true
```

Each per-SHA resource carries the finalizer `kubernetesresourcecommitstatus.promoter.argoproj.io/resource-finalizer`
until the gate has recorded its terminal phase, so a TTL shorter than a controller outage cannot remove the result
before it was observed and make the gate re-run the work. The finalizer is released on the reconcile after the
terminal phase is written, when a resource is deleted before it finished (the gate then recreates it), when the
resource is pruned, and for every resource when the gate itself is deleted (the gate holds
`kubernetesresourcecommitstatus.promoter.argoproj.io/finalizer` for that). `InPlace` resources carry no finalizer.

**`InPlace`** keeps a single resource per environment and re-applies the rendered template with Server-Side Apply on
every reconcile, so SHA changes and template changes propagate into the same object. Fields set by other managers are
preserved unless the template also sets them. Use this for mutable kinds. Immutable-field changes surface as
`Ready=False` on the gate.

## Phase expression

`spec.phase.expression` runs on every reconcile while the resource exists. It sees the template variables plus:

| Variable | Description |
| --- | --- |
| `Resource` | The live resource as a map, including `status` |

Return either a boolean (`true` → `success`, `false` → `pending`) or an object `{ phase, description?, url? }` where
`phase` is `success`, `pending`, or `failure` (omitted means `pending`). Because CEL conditionals must have one type,
an expression returns booleans throughout or objects throughout. Any other value fails the reconcile, and an
expression whose type is statically neither is rejected at compile time.

> [!WARNING]
> CEL raises an error when an absent field is accessed. A freshly created Job has no `status.conditions`, so always
> guard optional paths with `.?` and `orValue()`, for example `Resource.?status.?conditions.orValue([])` or
> `Resource.?status.?succeeded.orValue(0) > 0`.

For a Job, counting pods instead of reading conditions:

```text
{!internal/controller/testdata/KubernetesResourceCommitStatus-JobPodCountsPhase.cel!}
```

### Phase expressions for common kinds

Each of these is a tested example on this page that you can copy and adjust:

| Kind | `success` when | `failure` when | Expression |
| --- | --- | --- | --- |
| `batch/v1` Job | condition `Complete` is `True` | condition `Failed` is `True` | [quick start](#quick-start) |
| `batch/v1` Job, by pod counts | `status.succeeded` is above 0 | `status.failed` is above 0 | above |
| Argo Workflows `Workflow` | `status.phase` is `Succeeded` | `status.phase` is `Failed` or `Error` | [Argo Workflows](#argo-workflows) |
| Tekton `PipelineRun` | condition `Succeeded` is `True` and a result has the expected value | condition `Succeeded` is `False`, or the result is missing or wrong | [Tekton](#tekton) |
| Argo Rollouts `AnalysisRun` | `status.phase` is `Successful` | `status.phase` is `Failed`, `Error`, or `Inconclusive` | [Argo Rollouts AnalysisRun](#argo-rollouts-analysisrun) |

Everything else is `pending`.

## Examples

Every example on this page is a file in the repository's test data, included here verbatim. The test suite admits
each one through the admission webhook against the real CRD of its kind, then runs it in the controller: it checks
the created resource and reports a phase from the status the kind's own controller would write. For each kind,
grant `promoter-gate-resources` [RBAC](#rbac) on it in the gate's namespace.

### Job

See the [quick start](#quick-start). `suspend` holds the first production run until something is live there, and a
standalone expression computes the whole `env` list.

### Argo Workflows

A Workflow per proposed commit. `{{ }}` is Argo Workflows' own templating and is passed through untouched; `${ }` is
resolved by the controller before the Workflow is created. The Workflow's `status.phase` maps to the gate's phase.

```yaml
{!internal/controller/testdata/KubernetesResourceCommitStatus-ArgoWorkflow.yaml!}
```

With Argo Workflows' default **minimal** CRD, almost nothing under `spec` is checked when the gate is applied (see
[validation at admission time](#validation-at-admission-time)); install the full CRD to catch typos early.

### Tekton

Tekton `PipelineRun` and `TaskRun` are ordinary kinds, so gating on a Pipeline needs no Tekton-specific support:
write the run you would write by hand, with the SHA and branch as parameters. Tekton results are a name/value list
on `status.results`; `transformMapEntry` turns it into a map.

```yaml
{!internal/controller/testdata/KubernetesResourceCommitStatus-TektonPipelineRun.yaml!}
```

`reportOn: proposed` runs the pipeline against the proposed commit and gates it; `reportOn: active` runs it against
what is live and gates the environments after it. To run against the active commit while gating the proposed one,
keep `reportOn: proposed` and pass `${ Environment.active.hydrated.sha }` as the parameter.

### Argo Rollouts AnalysisRun

An AnalysisRun against what is live in each environment, reusing Argo Rollouts' metric providers outside a Rollout.
With `reportOn: active`, the key belongs in `activeCommitStatuses`, so a failed analysis blocks promotion to the
environments after this one. `Inconclusive` is treated as a failure here; map it to `pending` instead to wait for a
person to decide.

```yaml
{!internal/controller/testdata/KubernetesResourceCommitStatus-ArgoRolloutsAnalysisRun.yaml!}
```

## Description and URL

`spec.description` and `spec.url` use the same `${ }` expressions as the template and see the template variables plus:

| Variable | Description |
| --- | --- |
| `Phase` | The phase computed this reconcile |
| `Resource` | The live resource as a map (nil when it does not exist) |
| `ResourceName` / `ResourceKind` | The created resource's name and Kind |
| `ExpressionDescription` / `ExpressionUrl` | The description and url returned by the phase expression, if any |

When `description` is empty, the description returned by the expression is used, falling back to
`Waiting for Job <name>`, `Job <name> reports success`, or `Job <name> reports failure`. When `url` is empty, the
`url` returned by the expression is used.

## Status

```yaml
status:
  observedGeneration: 2
  conditions:
    - type: Ready
      status: "True"
  environments:
    - branch: environment/development
      phase: success
      description: Smoke test smoke-environment-development-01234567-9f3e2a1b is success
      reportedSha: 0123456789abcdef0123456789abcdef01234567
      resource:
        apiVersion: batch/v1
        kind: Job
        name: smoke-environment-development-01234567-9f3e2a1b
      lastEvaluationTime: "2026-10-31T01:00:00Z"
      templateValidation:
        observedGeneration: 2
        valid: true
        lastValidationTime: "2026-10-31T00:59:58Z"
```

`Ready=False` reports configuration problems: a template without `apiVersion`/`kind`, a kind the cluster does not
serve or that is cluster-scoped, an expression that does not compile or type-check, a rendered object the API server rejects,
an invalid phase expression result, or [missing RBAC](#when-access-is-missing) on the kind in the gate's namespace.

Created resources carry these labels, which also drive pruning:

| Label | Value |
| --- | --- |
| `promoter.argoproj.io/kubernetes-resource-commit-status` | gate name |
| `promoter.argoproj.io/environment` | label-safe branch |
| `promoter.argoproj.io/commit-status` | `spec.key` |
| `promoter.argoproj.io/sha` | reported SHA |
| `promoter.argoproj.io/instance-id` | the install's instance ID in [multi-install](../../multi-install.md) mode |

They also carry the annotation `promoter.argoproj.io/created-at` (RFC 3339 with nanoseconds), which `historyLimit`
pruning orders by because `metadata.creationTimestamp` only has second granularity.

The gate is the controller owner of every resource it creates and of its CommitStatuses, so deleting the gate garbage
collects them.

## Operating

This section is for whoever installs and runs the controller.

### The gate-resources ServiceAccount

The controller does not create gate resources as itself. It acts as a separate ServiceAccount,
`promoter-gate-resources` in the controller's namespace (`promoter-system` in the default install), for everything it
does to them: reading, watching, creating, patching, and deleting.

The separation is deliberate. The controller's own permissions exist for its own work: it may create CommitStatuses
and PullRequests, for example. If gates created resources with those permissions, anyone who could create a gate
could have the controller create such an object for them. Access granted to `promoter-gate-resources` is, by
definition, access meant for gates, and the controller is only allowed to impersonate that one ServiceAccount.

The install grants `promoter-gate-resources` one thing: `update` on the finalizers of
`KubernetesResourceCommitStatus`. Created resources are owned by their gate, and clusters that enforce owner
reference permissions require that of whoever sets the reference. It has no access to any kind a gate could create
until someone grants it, so gates can only create what a namespace has opted into. If your installation uses another
name for the ServiceAccount, pass it to the controller with `--gate-resources-service-account`.

To hand out a ready-made rule set, publish a `ClusterRole` per kind and have each namespace bind it to
`promoter-gate-resources` with a `RoleBinding`. Binding it with a `ClusterRoleBinding` grants the kind in every
namespace, and also switches the controller to a single watch for the kind, as described next.

### Watches and scale

The controller watches the resources it creates so a status change triggers a reconcile immediately. How it
watches a kind follows from the access you gave `promoter-gate-resources`:

- **Namespace access only** (a `RoleBinding` per namespace): one watch per namespace, started when the first gate
  there needs the kind and stopped a few minutes after the last such gate is gone.
- **Cluster-wide `list` and `watch` on the kind** (a `ClusterRoleBinding`): a single watch for the kind, serving
  every namespace.

There is nothing to configure: granting cluster-wide access is how you opt a kind into the single watch. `create`,
`patch`, and `delete` can still be granted per namespace. Either way the watch is limited to the resources the
controller created.

The controller decides once per kind, the first time a gate needs it, and keeps that choice until it restarts.
**Restart the controller after granting or revoking cluster-wide `list` and `watch` on a kind.** Until then:

- access granted later is not used for watching: the kind keeps its per-namespace watches, which still work;
- access revoked later leaves the cluster-wide watch unable to reconnect, and gates for the kind report
  `Ready=False` once it drops.

Each namespace watch costs the controller roughly 100 KiB of memory and 14 goroutines, and one watch stream on the API
server. After a restart the controller starts at most 20 watches per second, so gates in 600 namespaces take about half
a minute to all be watched again. Namespace watches are fine for hundreds of namespaces; for a kind with gates in
thousands, grant cluster-wide `list` and `watch`. The
[`promoter_resource_watches`](../../monitoring/metrics.md#promoter_resource_watches) metric shows how many watches each
kind uses.

`ControllerConfiguration.spec.kubernetesResourceCommitStatus.namespaceMetadata` (`Enabled` by default) controls whether
the controller reads the gate's namespace to fill the `NamespaceMetadata` expression variable; set it to `Disabled`
to skip the read.

### Multiple controller installs

Created resources are stamped with the `promoter.argoproj.io/instance-id` label automatically when the controller runs
with one; no extra labeling is needed.

## Events

| Event Type | Event Reason | Description |
| --- | --- | --- |
| Normal | KubernetesResourceCreated | The resource was created for an environment and SHA. |
| Warning | KubernetesResourceTemplateInvalid | The template rendered for an environment was rejected by a server-side dry-run; the environment keeps its previous report. |
| Normal | KubernetesResourcePruned | A created resource was deleted because it exceeded `historyLimit` or its environment is no longer gated. |
| Normal/Warning | CommitStatusPhaseChanged | The phase for an environment changed. Warning when the new phase is `failure`. |
| Warning | CommitStatusesNotReady | A managed CommitStatus is not Ready. |
| Normal | OrphanedCommitStatusDeleted | A CommitStatus for a removed environment was deleted. |

## Field reference

See the [CRD specification](../../crd-specs.md#kubernetesresourcecommitstatus) and `kubectl explain
kubernetesresourcecommitstatus.spec`.
