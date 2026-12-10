# Multi-Tenancy

## Scope of tenant isolation

Within a single install, GitOps Promoter's tenancy model protects tenants from improper data access. One tenant cannot
use another tenant's SCM credentials or write to another tenant's repositories, as the sections below describe.

A single install does not protect tenants from denial of service by other tenants. All tenants share one controller
process, its work queues, and its memory and CPU. A tenant who can create GitOps Promoter resources can degrade or
stop promotions for every other tenant of that install, whether on purpose or by mistake. For example:

* Go templates in tenant-managed fields, such as a WebRequestCommitStatus `urlTemplate` or `bodyTemplate`, run inside
  the controller with no time limit. A template that loops for a long time holds a reconcile worker until it finishes.
  Enough of them occupy every worker for that resource kind.
* A template or expression that produces a very large result can exhaust the controller's memory and restart it.
* A large number of resources, or resources that reconcile often, delay other tenants' reconciles.
* Tenants that share SCM credentials through a ClusterScmProvider also share that credential's API rate limit.

If tenants need to be isolated from each other's resource consumption, run a separate GitOps Promoter install for
each tenant or group of tenants that trust each other. There are two ways to do that:

* Give each tenant a [namespaced install](#install-modes) in its own namespace. The install reconciles only resources
  in that namespace, so a tenant cannot place resources in another tenant's install.
* Run [multiple cluster-scoped installs](../multi-install.md) partitioned by instance ID. The
  `promoter.argoproj.io/instance-id` label decides which install reconciles a resource, and anyone who can write a
  resource can set its labels. GitOps Promoter does not restrict who sets that label. To use instance IDs as a tenant
  boundary, restrict the label per namespace with an admission policy.

## PromotionStrategy Tenancy

GitOps Promoter provides namespace-based tenancy for PromotionStrategies.

To enable environment promotion, a user must install these namespaced resources:

* PromotionStrategy
* GitRepository
* ScmProvider
* Secret (for SCM access)

To enable self-service PromotionStrategy management for multiple tenants, a GitOps Promoter admin can give each 
tenant write access to a namespace to manage these resources. As long as the GitOps Promoter controller has access to 
those namespaces, it will reconcile the resources. 

Secrets with SCM credentials may only be referenced by ScmProviders in the same namespace, which in turn may only be
referenced by GitRepositories in the same namespace, which may only be referenced by PromotionStrategies in the same
namespace. Limiting these references to a namespace prevents one tenant from referencing a Secret in another tenant's 
namespace and thereby gaining write access to another tenant's repositories.

**Important**: Provision Secrets securely!

We recommend using a GitOps-friendly Secret provisioning system that populates the Secret resource on-cluster, such as 
an external secrets operator or sealed secrets.

If an administrator does not want to use namespace-based tenancy, they must either fully manage GitOps Promoter 
resources themselves or build some other system to regulate Secret access among tenants (for example, by validating
that one tenant's resources do not reference another tenant's resources within the same namespace).

If there are no trust boundaries to be enforced among PromotionStrategy users, a GitOps Promoter admin may choose to 
host all resources in a single namespace, keeping in mind the need to avoid resource name collisions.

## Install modes

By default, GitOps Promoter watches all namespaces and requires a `ClusterRole`. To run it with a namespace-scoped
`Role` instead, configure these `ControllerConfiguration` fields:

| Field | Values | Description |
| --- | --- | --- |
| `spec.scope` | `Cluster` (default), `Namespace` | Which namespaces are watched. `Namespace` watches only the install namespace. |
| `spec.clusterScmProvider.mode` | `Enabled` (default), `Disabled` | Whether `ClusterScmProvider` resources can be used. |
| `spec.webRequestCommitStatus.namespaceMetadata` | `Enabled` (default), `Disabled` | Whether `NamespaceMetadata` is available to WebRequestCommitStatus templates and expressions. When disabled, it is empty. |

Restart the controller after changing `spec.scope` or `spec.clusterScmProvider.mode`.

### Cluster (default)

Watches all namespaces. Requires a `ClusterRole`.

```yaml
spec:
  scope: Cluster
  clusterScmProvider:
    mode: Enabled
  webRequestCommitStatus:
    namespaceMetadata: Enabled
```

### Namespaced with cluster resources

Watches only the install namespace, but keeps `ClusterScmProvider` and `NamespaceMetadata` support. Requires a `Role`
in the install namespace, plus a `ClusterRole` to read `clusterscmproviders` and `namespaces`.

```yaml
spec:
  scope: Namespace
  clusterScmProvider:
    mode: Enabled
  webRequestCommitStatus:
    namespaceMetadata: Enabled
```

### Fully isolated

Watches only the install namespace and uses no cluster-scoped promoter resources. The controller's reconcile permissions are a `Role` in the install namespace.

```yaml
spec:
  scope: Namespace
  clusterScmProvider:
    mode: Disabled
  webRequestCommitStatus:
    namespaceMetadata: Disabled
```

The `-namespaced` release bundles use this mode. See [Installation](../getting-started.md#namespaced).

### Limitations of namespaced modes

* Only resources in the install namespace are reconciled, including CommitStatuses. PromotionStrategies cannot be gated
  by CommitStatuses in other namespaces (see [CommitStatus Tenancy](#commitstatus-tenancy)).
* CRDs are cluster-scoped and must still be installed by a cluster administrator.
* The dashboard API is registered cluster-wide, and only one can be installed per cluster. Each `-namespaced` bundle
  binds `system:auth-delegator` to the apiserver ServiceAccount, a `RoleBinding` in `kube-system` for
  `extension-apiserver-authentication-reader`, and the metrics proxy `ClusterRole` to the controller.
* Namespaced installs do not include built-in serving-cert rotation. That rotator needs
  `promoter-apiserver-cert-rotation`, a `ClusterRole` with `get`, `list`, and `watch` on `APIService` and `update` on
  `v1alpha1.view.promoter.argoproj.io`, so the controller can inject `caBundle`. Use the cert-manager or bring-your-own
  namespaced bundle. The cluster-wide `install-with-dashboard.yaml` bundle is the one that includes the built-in rotator.

## CommitStatus Tenancy

As with PromotionStrategies, all references from CommitStatuses (to GitRepositories, then ScmProviders, and finally to
SCM Secrets) must resolve within the same namespace as the CommitStatus.

WebRequestCommitStatus `httpRequest.authentication` secretRefs (`basic`, `bearer`, `oauth2`, `tls`) send the Secret's
credentials to a URL the WebRequestCommitStatus author controls, so the controller only reads Secrets labeled
`promoter.argoproj.io/webrequestcommitstatus-access: allowed`. The controller does not check whether the WebRequestCommitStatus
author can read the Secret, so labeling a Secret lets anyone who can create a WebRequestCommitStatus in that
namespace use its credentials. Treat the label as an explicit grant by the Secret's writer to all of those users.
A WebRequestCommitStatus can only reference Secrets in its own namespace, so restricting WebRequestCommitStatus create
permissions in a namespace limits who can use its labeled Secrets. See
[Opting Secrets in with a label](../gating-promotions/built-in-gates/web-request-commit-status/index.md#opting-secrets-in-with-a-label).

Various actors may want to manage CommitStatuses:

1. GitOps Promoter administrators
2. Special interest teams (for example, a compliance team)
3. PromotionStrategy users

A given PromotionStrategy may need to reference CommitStatuses from any or all of these actors.

### Cluster-scoped gating (single install)

To facilitate cross-team communication in the **default** controller install (`ControllerConfiguration.spec.instanceID` unset), _PromotionStrategy references to CommitStatuses are cluster-scoped within that partition_. The default install's cache only holds unlabeled Promoter CRs, so only unlabeled CommitStatuses on the cluster match. This allows different actors to host CommitStatuses in their own namespaces, using their own SCM credentials, as long as those CommitStatuses are not labeled for another install.

This cluster-scoped reference is reasonably safe in a multi-tenant setup because:

1. The reference is read-only. When referencing a CommitStatus in another namespace, a PromotionStrategy does not leak any information about itself. It just reads the status.
2. A CommitStatus's commit SHA must match the SHA of a commit being promoted to affect promotion. In other words, the CommitStatus's creator must already have knowledge about the SHAs in the PromotionStrategy's repository.
3. The worst a malicious or faulty CommitStatus can do is block an environment's promotion. If a promotion is erroneously blocked, the PromotionStrategy user can take advantage of an override mechanism (such as manually merging the blocked PR), and the GitOps Promoter's admin can investigate and remediate the faulty blocker.

### Instance-id partitioning (multiple installs)

[Multiple controller installs](../multi-install.md) add a separate axis from namespace tenancy. When `spec.instanceID` is set on `ControllerConfiguration`, each install's informer cache only holds Promoter CRs labeled `promoter.argoproj.io/instance-id` with that value. Gating lists run against that cache, so CommitStatuses from another install **do not** affect promotion—even if the key and SHA match.

Namespace tenancy (who may reference whose Secrets) and instance-id partitioning (which install reconciles which CRs) are independent. You can combine both: tenants in separate namespaces within one install, or multiple installs on one cluster with hard isolation between them.

# ScmProvider and ClusterScmProvider Tenancy

ScmProvider and ClusterScmProvider are the same resource but are available for different scopes and have different tenancy considerations:

- ScmProvider is a namespaced resource and must exist in the same namespace as the GitRepository referencing it. It is ideal for teams that want to manage the access to their SCM themselves and stay isolated from other tenants. 
  The secret referenced by the ScmProvider must be in the same namespace as the ScmProvider.
- ClusterScmProvider is a cluster-scoped resource and can be referenced by any GitRepository from all namespaces. This allows a centralized way to configure the SCM access for all tenants in the cluster. 
  The secret referenced by a ClusterScmProvider must be in the namespace where the promoter is deployed.
