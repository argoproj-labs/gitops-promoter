# Roadmap

## Planned features

### Promotion workflow

- **[First-class support for long-running promotions](https://github.com/argoproj-labs/gitops-promoter/issues/2407)** — Let a promotion work through later environments without being replaced each time a new commit lands.
- **[Squash merging](https://github.com/argoproj-labs/gitops-promoter/issues/673)** — Choose how promotion pull requests are merged, for repositories that don't allow merge commits.

### Commit status and gating

- **[Self-registering commit status controllers](https://github.com/argoproj-labs/gitops-promoter/issues/1154)** — Register commit status keys with Promoter without listing them on every PromotionStrategy.
- **[KubernetesResourceCommitStatus](https://github.com/argoproj-labs/gitops-promoter/issues/1597)** — Gate promotions on the result of any Kubernetes resource Promoter creates, such as a Job, Argo Workflow, or Tekton PipelineRun.
- **[Commit signature verification via GitCommitStatus](https://github.com/argoproj-labs/gitops-promoter/issues/1801)** — Require that promoted commits are signed and verify against trusted keys.
- **[Webhook-triggered reconciliation in WebRequestCommitStatus](https://github.com/argoproj-labs/gitops-promoter/issues/1704)** — Accept push notifications from external systems to trigger gate checks instead of polling only.

### SCM providers and integrations

- **Additional SCM providers** — Integrate providers beyond those supported today.
- **[SSH protocol for git operations](https://github.com/argoproj-labs/gitops-promoter/issues/254)** — Clone and push via SSH for self-hosted GitLab and other SSH-only setups.
- **[Sign commits during conflict resolution](https://github.com/argoproj-labs/gitops-promoter/issues/1800)** — GPG-sign commits created when Promoter resolves merge conflicts.
- **[SCM webhooks for pull request changes](https://github.com/argoproj-labs/gitops-promoter/issues/360)** — Reconcile promotion state when the SCM signals PR updates.
- **[Verified GitHub webhook signatures](https://github.com/argoproj-labs/gitops-promoter/issues/1285)** — Validate `X-Hub-Signature-256` using constant-time comparison.

### Operations, scaling, and observability

- **[DORA metrics](https://github.com/argoproj-labs/gitops-promoter/issues/574)** — Export deployment frequency, lead time, and related delivery metrics.
- **[SLSA release provenance](https://github.com/argoproj-labs/gitops-promoter/issues/1445)** — Publish SLSA attestations for release binaries and images.

## v1.0 expected breaking changes

v1.0 will mark a stabilized API. The items below are expected or possible before then.

### `spec.key` may become required (planned for v1.0)

Today, **ArgoCDCommitStatus** and **TimedCommitStatus** expose an optional `spec.key` with CRD defaults (`argocd-health` and `timer`). **WebRequestCommitStatus** and **GitCommitStatus** already require `spec.key`.

For v1.0, we may make `spec.key` **required** on ArgoCDCommitStatus and TimedCommitStatus so all built-in gate CRs share the same API shape. The deprecated `CommitStatusKey()` helpers on those spec types (empty-key fallback for pre-upgrade CRDs) will be removed; controllers will use `spec.Key` directly ([#1465](https://github.com/argoproj-labs/gitops-promoter/issues/1465)).

We recommend setting `spec.key` explicitly on ArgoCDCommitStatus and TimedCommitStatus now (use `argocd-health` or `timer` when those are your gate names). That keeps manifests aligned with PromotionStrategy keys and avoids churn if the field becomes required in v1.0:

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: ArgoCDCommitStatus
metadata:
  name: webservice-tier-1
spec:
  key: argocd-health
  promotionStrategyRef:
    name: webservice-tier-1
  applicationSelector:
    matchLabels:
      app: webservice-tier-1
```

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: TimedCommitStatus
metadata:
  name: webservice-tier-1
spec:
  key: timer
  promotionStrategyRef:
    name: webservice-tier-1
  environments:
    - branch: environment/development
      duration: 1h
```

Use the same key in `PromotionStrategy` `activeCommitStatuses` for ArgoCDCommitStatus, or in `activeCommitStatuses` / `proposedCommitStatuses` for TimedCommitStatus as appropriate.

See also: [Argo CD Commit Status](gating-promotions/built-in-gates/argocd-commit-status.md), [Timed Commit Status](gating-promotions/built-in-gates/timed-commit-status.md), and [Developing a CommitStatus](contributing/developing-a-commitstatus.md).

### Promotion ordering safety check (planned for v1.0)

The PromotionStrategy controller currently hard-fails reconcile when no `DependentsSuccessfulCommitStatus` targets a
strategy, or when a gate's `key` is undeclared in the effective `proposedCommitStatuses` for an environment branch.
This guard may be relaxed in v1.0 so misconfiguration surfaces differently. See [Upgrading](upgrading.md#038-promotion-ordering-gate-dependentssuccessfulcommitstatus) for the 0.38
migration that introduced the gate CR.

### ArgoCDCommitStatus legacy CommitStatus cleanup (planned for v1.0)

Remove `cleanupLegacyOrphanedCommitStatusesWithoutParentLabel` once clusters are past the Argo CD CommitStatus naming and parent-gate label migration ([#1460](https://github.com/argoproj-labs/gitops-promoter/issues/1460)).

### DependentsSuccessfulCommitStatus legacy previous-environment cleanup (planned for v1.0)

Remove `cleanupLegacyPreviousEnvironmentCommitStatuses` (and the related constants and annotation) once clusters are past the 0.38 promotion-ordering-gate migration. See [Upgrading](upgrading.md#038-promotion-ordering-gate-dependentssuccessfulcommitstatus).
