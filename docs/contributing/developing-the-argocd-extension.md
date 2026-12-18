# Building and Testing the Argo CD UI Extension

This page describes how to build the GitOps Promoter Argo CD UI extension locally and load it into a running Argo CD server for testing.

## Prerequisites

- Node.js and npm
- Argo CD running in-cluster (e.g. in the `argocd` namespace)
- `kubectl` configured to access the cluster

## Build the extension

From the repository root:

```bash
make build-extension
```

The built file is written to `ui/extension/dist/extension-promoter.js`.

## Load your build into Argo CD

The server serves extension scripts from `/tmp/extensions/` inside the `argocd-server` pod. Any file whose name matches `extension*.js` is concatenated and served at the `/extensions.js` endpoint. There is no server-side caching.

### If the extension init container is **not** installed

Copy your build into the pod and refresh the UI:

```bash
POD=$(kubectl get pods -n argocd -l app.kubernetes.io/name=argocd-server -o jsonpath='{.items[0].metadata.name}')
kubectl cp ui/extension/dist/extension-promoter.js argocd/$POD:/tmp/extensions/extension-gitops-promoter.js -n argocd -c argocd-server
```

Then hard-refresh the Argo CD UI (e.g. Cmd+Shift+R or Ctrl+Shift+R) so the browser loads the new script.

### If the extension init container **is** installed

The init container runs on every pod start and populates `/tmp/extensions/` from the release tarball. If you copy your file to `/tmp/extensions/` as well, the server will load both the release extension and your copy (two copies of the extension). The init container also writes files under a path owned by another user, so you cannot overwrite them from the running pod.

To test **only** your local build:

1. **Remove the init container** from the `argocd-server` deployment:

    ```bash
    kubectl patch deployment argocd-server -n argocd --type='json' -p='[{"op": "remove", "path": "/spec/template/spec/initContainers"}]'
    ```

2. **Wait for the rollout** so a new pod starts with an empty `/tmp/extensions/`:

    ```bash
    kubectl rollout status deployment/argocd-server -n argocd --timeout=120s
    ```

3. **Copy your build** into the pod:

    ```bash
    POD=$(kubectl get pods -n argocd -l app.kubernetes.io/name=argocd-server -o jsonpath='{.items[0].metadata.name}')
    kubectl cp ui/extension/dist/extension-promoter.js argocd/$POD:/tmp/extensions/extension-gitops-promoter.js -n argocd -c argocd-server
    ```

4. Hard-refresh the Argo CD UI to load the new extension.

When you are done testing, re-apply your extension patch (e.g. the one from the [Integrating with Argo CD index](../integrating-with-argocd/index.md#ui-extension)) and restart the deployment to restore the release extension.

## Commit status UI plugins

A commit status UI plugin replaces the generic rendering of a commit status in the Promotion Explorer. Plugins apply to statuses whose commit status manager (for example a `TimedCommitStatus` or `WebRequestCommitStatus`) the view resolves, and are selected by that manager resource.

A plugin provides up to two surfaces. Each surface has a required `header` and an optional `content` component:

```ts
interface CommitStatusContext {
  check: Check;
  manager: CommitStatusManager;
}

interface PluginSurface {
  header: React.FC<CommitStatusContext>;
  content?: React.FC<CommitStatusContext>;
}

interface CommitStatusPlugin {
  cell?: PluginSurface;
  drawer?: PluginSurface;
}
```

- `cell` renders in the Promotion Explorer grid cells that list checks (live, in-flight and failed cells). `header` replaces the check name inside the host's row, which keeps the status icon, tooltip and link. `content` is shown behind an expand toggle.
- `drawer` renders in the details drawer. `header` replaces the whole check row and `content` is shown behind an expand toggle.

If the selected plugin lacks a surface, that surface uses the generic rendering. If a plugin's `header` throws, the host renders the generic header in its place; if its `content` throws, the host renders nothing in the expanded panel. The host retries the component when the plugin is re-registered or the check's data changes.

### Plugin resolution

For each commit status, the UI picks one plugin for its manager in this order:

1. A plugin registered for the manager's group, version and kind together with the value of the manager's `promoter.argoproj.io/ui-plugin` annotation.
2. A plugin registered for the manager's group, version and kind.
3. The built-in plugin for the manager's kind.
4. None, so the generic rendering is used.

The annotation lets one plugin serve many resources of a kind, or replace a built-in plugin for specific resources only:

```yaml
apiVersion: promoter.argoproj.io/v1alpha1
kind: WebRequestCommitStatus
metadata:
  name: change-management-approval
  annotations:
    promoter.argoproj.io/ui-plugin: change-management
```

### Built-in plugins

Built-in plugins live in `ui/shared/src/components/plugins/` and are listed in the `commitStatusPlugins` map in `index.ts`, keyed by manager kind. To bundle a plugin into a custom build of the dashboard or extension, add its directory there and an entry to that map.

### External plugins

Plugins built outside this repo register through `window.promoterPluginsAPI`, which the Argo CD extension installs when it loads:

```ts
window.promoterPluginsAPI.registerCommitStatusPlugin(plugin, {
  group: 'promoter.argoproj.io',
  version: 'v1alpha1',
  kind: 'WebRequestCommitStatus',
  annotation: 'change-management',
});
```

Omit `annotation` to register for every resource of the kind. Registering the same target again replaces the earlier plugin. `registerCommitStatusPlugin` returns a function that removes the registration. Views that are already rendered pick up changes.

An external plugin bundle must:

- Treat `react` and `react-dom` as externals (`window.React` / `window.ReactDOM`) so it shares the Argo CD React instance.
- Be named `extension*.js` so the Argo CD server serves it alongside `extension-promoter.js`.
- Wait for `window.promoterPluginsAPI` before registering. Argo CD concatenates extension files in directory order, so the plugin may run before the promoter extension.

Plugins can only target the commit status manager kinds that the PromotionStrategyDetails view includes. Statuses written by other controllers have no manager in the view, so they always use the generic rendering.

See [argoproj-labs/gitops-promoter-ui-plugins](https://github.com/argoproj-labs/gitops-promoter-ui-plugins) for a worked example.

### Loading external plugins in the dashboard

The standalone dashboard installs the same `window.promoterPluginsAPI`, sets `window.React` and `window.ReactDOM`, and loads `/plugins.js`. That route concatenates every file under the dashboard's `--plugins-dir` (default `/tmp/plugins`, searched recursively) whose name matches `plugin*.js` or `extension-plugin*.js`. Files are read on every request and each one is wrapped in its own `try`/`catch`, as Argo CD does for `/extensions.js`, so a bundle that throws at load time is logged to the browser console without stopping the others. A bundle with a syntax error still breaks the whole response, because the combined script fails to parse and no plugin in it loads.

Name a bundle `extension-plugin-<name>.js` to load it in both Argo CD and the dashboard. To install plugins into the dashboard, use the same `argocd-extension-installer` init container as for Argo CD, and mount its volume at the plugins directory in the dashboard container:

```yaml
spec:
  template:
    spec:
      initContainers:
        - name: plugin-timed-commit-status
          image: quay.io/argoprojlabs/argocd-extension-installer:v1.1.0
          env:
            - name: EXTENSION_NAME
              value: timed-commit-status
            - name: EXTENSION_URL
              value: https://example.com/plugin-timed-commit-status.tar.gz
          volumeMounts:
            - name: plugins
              mountPath: /tmp/extensions/
      containers:
        - name: dashboard
          volumeMounts:
            - name: plugins
              mountPath: /tmp/plugins/
      volumes:
        - name: plugins
          emptyDir: {}
```
