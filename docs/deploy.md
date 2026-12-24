# Deploying kflare with Helm

This guide installs the kflare controller into a Kubernetes cluster, connects it to a Cloudflare
account, and covers running it in production, upgrades, uninstalling and troubleshooting.

- [Requirements](#requirements)
- [1. Create a Cloudflare API token](#1-create-a-cloudflare-api-token)
- [2. Install the chart](#2-install-the-chart)
  - [With Argo CD or Flux](#with-argo-cd-or-flux)
  - [Health checks in Argo CD and Flux](#health-checks-in-argo-cd-and-flux)
- [3. Connect your Cloudflare account](#3-connect-your-cloudflare-account)
- [4. Manage Cloudflare resources](#4-manage-cloudflare-resources)
- [Configuration](#configuration)
  - [Scoping an installation](#scoping-an-installation)
- [Security model](#security-model)
- [Verifying a release](#verifying-a-release)
- [Running in production](#running-in-production)
  - [Monitoring](#monitoring)
  - [Network access](#network-access)
  - [Protecting objects that must outlive their manifests](#protecting-objects-that-must-outlive-their-manifests)
  - [Moving to a new cluster](#moving-to-a-new-cluster)
- [Upgrading](#upgrading)
- [Uninstalling](#uninstalling)
- [Troubleshooting](#troubleshooting)

## Requirements

- Kubernetes 1.34 to 1.37: each release supports the four newest minors (see
  [Kubernetes versions](versioning.md#kubernetes-versions)). The chart refuses to install on older clusters.
- Helm 3.8 or newer (OCI chart support), or a GitOps tool that installs Helm charts from an OCI registry, such as
  Argo CD or Flux.
- One kflare installation per cluster, or several, each limited to namespaces or labels of its own (see
  [Several installations in one cluster](#several-installations-in-one-cluster)).
- Outbound HTTPS from the controller to `api.cloudflare.com` (see [Network access](#network-access)).
- For the HorizontalPodAutoscaler the chart creates, the metrics API, which metrics-server provides. Without it, the
  autoscaler cannot scale on use, and a new install runs `autoscaling.minReplicas` replicas, 2 by default (see
  [Scaling and resources](#scaling-and-resources)).

## 1. Create a Cloudflare API token

Create an API token in the Cloudflare dashboard (**My Profile → API Tokens**, or an account-owned token under
**Manage Account → Account API Tokens**). Grant only what the resources you plan to use need:

| Resource | Permission |
|---|---|
| `CloudflareAccount` (always) | Account · Account Settings · Read |
| `Zone` | Zone · Zone · Edit (Read is enough to adopt existing zones) |
| `Zone` with `spec.plan` | Account · Billing · Edit, and changing a plan bills the account |
| `DNSRecord` | Zone · DNS · Edit |
| `Tunnel`, `TunnelConfiguration` | Account · Cloudflare Tunnel · Edit |
| `WorkerScript` | Account · Workers Scripts · Edit |
| `WorkerRoute` | Zone · Workers Routes · Edit |
| `CustomHostname` | Zone · SSL and Certificates · Edit, on a zone with Cloudflare for SaaS |
| `KVNamespace` | Account · Workers KV Storage · Edit |
| `R2Bucket` | Account · Workers R2 Storage · Edit |
| `D1Database` | Account · D1 · Edit |
| `WAFCustomRule`, `RateLimitRule`, `ManagedRuleset` | Zone · Zone WAF · Edit |
| `TransformRule` | Zone · Transform Rules · Edit |
| `RedirectRule` | Zone · Single Redirect · Edit |
| `CacheRule` | Zone · Cache Rules · Edit |
| `ConfigurationRule` | Zone · Config Rules · Edit |
| `OriginRule` | Zone · Origin Rules · Edit |
| `ManagedTransform` | Zone · Managed Headers · Edit |
| `IPList` | Account · Account Rule Lists · Edit |

These are enough on their own: in October 2026 a token holding only them (with Zone · Zone · Read, and without Billing)
ran kflare's full live test suite against an existing zone, and again before v0.2.0 with `ManagedTransform`'s row,
which came later. kflare also asks Cloudflare about the token itself, its status and expiry, which takes no permission:
in November 2026 a token holding only Account Settings Read was verified, active, disabled and expired. `R2Bucket`'s
row has not been checked live since 2026-11-17, when the test account's R2 subscription ended. `CustomHostname`'s row
was checked live in December 2026, with a
custom hostname that stayed pending.
Scope zone permissions to the zones kflare should manage. Note the account ID, shown on the account's overview page.

## 2. Install the chart

Each release publishes the chart and the controller image to GitHub Container Registry. Pick a version from the
[releases page](https://github.com/JonathanGraniero/kflare/releases):

```sh
helm install kflare oci://ghcr.io/jonathangraniero/charts/kflare \
  --version <version> \
  --namespace kflare --create-namespace \
  --values kflare-values.yaml
```

Install into a namespace of kflare's own, `kflare` here: kflare may read and write the Secrets of the release
namespace, so the chart refuses to install into `default`, where Helm installs when `--namespace` is left out, unless
`allowDefaultNamespace` is set. Keep `kflare-values.yaml` in git (see [Configuration](#configuration)). The chart's
version pins the image too:
`image.tag` defaults to the chart's `appVersion`. To pull from a registry mirror, set `image.repository` and, if it
needs credentials, `imagePullSecrets`. From v0.2.1, the image and the chart are signed:
[Verifying a release](#verifying-a-release) checks them, and pins the image by digest.

From a checkout of this repository, for example to run unreleased changes:

```sh
helm install kflare ./helm/kflare \
  --namespace kflare --create-namespace \
  --set image.repository=<your-registry>/kflare,image.tag=<tag>
```

The chart installs:

- the kflare CRDs (kept on uninstall, see [Uninstalling](#uninstalling))
- the controller Deployment, ServiceAccount and a Service for metrics
- a ClusterRole for the controller, which grants nothing on Secrets, a Role for its Secrets in the release namespace
  and in each of `secretNamespaces` (see [Security model](#security-model)), and a Role for leader election in the
  release namespace; with `watchNamespaces`, a Role in each of those namespaces holds what the ClusterRole would on
  them, Secrets included (see [Scoping an installation](#scoping-an-installation))
- a `kflare-metrics-reader` ClusterRole for whoever scrapes the metrics (see [Monitoring](#monitoring))
- a HorizontalPodAutoscaler, from 2 to 3 replicas (see [Scaling and resources](#scaling-and-resources))
- a PodDisruptionBudget, when the Deployment can run more than one replica
- `view`/`edit` aggregation roles (see [Security model](#security-model))
- optionally, a ServiceMonitor and a NetworkPolicy (see [Running in production](#running-in-production))

Wait for the controller:

```sh
kubectl -n kflare rollout status deployment/kflare
```

### With Argo CD or Flux

Install kflare from the platform repository your GitOps tool syncs, in its own Argo CD `Application` or Flux
`HelmRelease`, and keep kflare resources in the applications that use them. The `CloudflareAccount` and its token
Secret belong with the kflare installation, since only cluster administrators should create accounts (see
[Security model](#security-model)).

Argo CD, with the chart from GitHub Container Registry (Argo CD takes an OCI registry's address without `oci://`):

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: kflare
  namespace: argocd
spec:
  project: default
  source:
    repoURL: ghcr.io/jonathangraniero/charts
    chart: kflare
    targetRevision: <version>
    helm:
      valuesObject:
        driftCheckInterval: 30m
  destination:
    name: in-cluster
    namespace: kflare
  syncPolicy:
    automated:
      selfHeal: true
    syncOptions:
      - CreateNamespace=true
```

Flux, with an `OCIRepository` for the chart:

```yaml
apiVersion: source.toolkit.fluxcd.io/v1
kind: OCIRepository
metadata:
  name: kflare
  namespace: flux-system
spec:
  interval: 1h
  url: oci://ghcr.io/jonathangraniero/charts/kflare
  ref:
    tag: <version>
  layerSelector:
    mediaType: application/vnd.cncf.helm.chart.content.v1.tar+gzip
    operation: copy
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: kflare
  namespace: flux-system
spec:
  interval: 1h
  chartRef:
    kind: OCIRepository
    name: kflare
  releaseName: kflare          # otherwise Flux names it kflare-kflare
  targetNamespace: kflare
  install:
    createNamespace: true
  values:
    driftCheckInterval: 30m
```

Things to know:

- **The CRDs come with the chart**, as templates rather than in Helm's `crds/` directory, so Argo CD and Flux upgrade
  them with the chart. They carry `helm.sh/resource-policy: keep`: Flux uninstalls with Helm, which keeps them, and
  Argo CD treats the annotation as its `Delete=false` sync option, so deleting the Application keeps them too.
- **Decide who owns the CRDs once, at install time.** Removing a CRD deletes every resource of its kind, and with them
  their Cloudflare objects. Switching `crds.enabled` to `false` on a running installation stops the chart from
  rendering the CRDs, and a GitOps tool that prunes could then delete them. This is why the Argo CD example above does
  not turn on `prune`. To manage the CRDs yourself, set `crds.enabled=false` from the start and apply
  `config/crd/bases` from the matching release, for example in an earlier sync wave.
- **On a new cluster, kflare resources need the CRDs first.** In Argo CD, an application holding kflare resources
  fails its first sync until the CRDs exist; `syncPolicy.retry` lets it try again. In Flux, put the `HelmRelease` in
  a `Kustomization` that the ones holding kflare resources list under `dependsOn`.
- **Without the metrics API, Argo CD reports kflare's application Degraded**, though the controller runs. The chart's
  HorizontalPodAutoscaler cannot read the controller's CPU then (its `ScalingActive` condition is `False`), and Argo
  CD's health check for an autoscaler takes that for Degraded. Install metrics-server (see
  [Requirements](#requirements)), or set `autoscaling.enabled: false`.
- **Upgrade by changing the version in git**, after reading the release notes (see [Upgrading](#upgrading)).

### Health checks in Argo CD and Flux

kflare reports each resource's state in its `Ready` condition, for the generation of the spec it last reconciled (the
condition's `observedGeneration`). Neither tool reads it unaided. Argo CD gives a custom resource no health without a
health check for its kind, so an application stays Healthy while Cloudflare refuses its records, and a sync wave does
not wait for a `Zone`. Flux's default check, [kstatus][kstatus], reads a `status.observedGeneration` that kflare does
not set: it takes a resource kflare has not reconciled yet, or has not reconciled since its spec changed, for ready,
and waits until its timeout for one Cloudflare refused. The checks below read `Ready` for the current generation:

| `Ready` | Argo CD | Flux |
|---|---|---|
| `True`, for the current generation | Healthy | Current |
| `False`, for the current generation, for a reason a person must act on (below) | Degraded | Failed |
| Reason `Paused` | Suspended | Current if `Ready` is `True` for the current generation, else InProgress |
| Anything else, such as no `Ready` yet, an older generation, `APIError` or a parent not ready | Progressing | InProgress |

The reasons a person must act on, which [Troubleshooting](#troubleshooting) explains: Cloudflare refused the request
(`TerminalError`); kflare cannot build a client from the token (`InvalidToken`); Cloudflare reports the account's
token as expired or disabled (`TokenExpired`, `TokenDisabled`); another resource manages the
Cloudflare object or configures the same settings (`NameConflict`, `TitleConflict`, `PatternConflict`,
`HostnameConflict`, `RulesetConflict`, `CredentialsSecretConflict`, `AlreadyConfigured`, `TunnelAlreadyConfigured`);
Cloudflare gave up activating a custom hostname or issuing its certificate (`ValidationFailed`); the object exists,
or is missing, against the adoption policy (`AlreadyExists`, `NotFound`, `InvalidAdoptionPolicy`); an observed
resource's object differs from its spec, or cannot be observed (`DriftDetected`, `ObserveNotSupported`,
`InvalidManagementPolicy`); a setting is wrong
(`AccountNotAllowed`, `ZoneReferenceNotAllowed`, `AccountMismatch`, `InvalidAllowedNamespaces`,
`TokenKeyMissing`, `ScriptKeyMissing`, `BindingSecretKeyMissing`); a Worker's
secret binding names an account's token Secret (`BindingSecretNotAllowed`); the account, or a resource referenced,
is outside what the installation watches (`NotWatched`), or a Secret is in a namespace where it may not use Secrets
(`SecretNamespaceNotAllowed`). kflare retries any other reason, or waits for what it names to appear or become ready.
A `CustomHostname` waiting for its owner's DNS records (`PendingValidation`) is Progressing: Cloudflare activates it
by itself once they are in place, and status lists them.

[kstatus]: https://github.com/kubernetes-sigs/cli-utils/tree/master/pkg/kstatus

#### Argo CD

Add the health check to `argocd-cm`. One entry covers every kflare kind, as Argo CD takes a wildcard in the key of
`resource.customizations` (and not in the `resource.customizations.health.<group>_<kind>` keys). Save this as
`argocd-cm-kflare.yaml`:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-cm
  namespace: argocd
  labels:
    app.kubernetes.io/name: argocd-cm
    app.kubernetes.io/part-of: argocd
data:
  resource.customizations: |
    kflare.dev/*:
      health.lua: |
        -- Argo CD health check for every kflare kind (kflare.dev/*), from kflare's Ready condition.
        --
        -- kflare reports each resource's state in one condition, Ready, set for the generation it last reconciled
        -- (its observedGeneration; kflare sets no status.observedGeneration). docs/deploy.md, "Health checks in
        -- Argo CD and Flux", explains it:
        --   Healthy      Ready is True for the current generation
        --   Degraded     Ready is False for the current generation, for a reason a person must act on
        --   Suspended    the kflare.dev/paused annotation stops kflare from reconciling the resource
        --   Progressing  anything else: kflare has not reconciled the current spec yet, or waits for
        --                Cloudflare, for a rate limit, or for another resource
        --
        -- Argo CD opens only Lua's base, table and package libraries for a script in argocd-cm, so this one uses
        -- no string function. config/argocd/health_test.yaml holds its tests, in Argo CD's format.

        -- The reasons of Ready=False that wait for a person rather than for time: Cloudflare refused the spec,
        -- another resource holds the object, the object exists or is missing against the adoption policy, or a
        -- setting is wrong. Every other reason clears up by itself: an API error or a rate limit is retried, and
        -- a missing or unready parent is waited for.
        local needsPerson = {
          -- Cloudflare refused the request (4xx), or kflare cannot build a client from the token
          TerminalError = true,
          InvalidToken = true,
          -- Cloudflare reports the account's API token as expired or disabled
          TokenExpired = true,
          TokenDisabled = true,
          -- The CloudflareAccount, or a reference, does not fit, or is outside the installation's scope
          AccountNotAllowed = true,
          ZoneReferenceNotAllowed = true,
          NotWatched = true,
          SecretNamespaceNotAllowed = true,
          AccountMismatch = true,
          InvalidAllowedNamespaces = true,
          BindingSecretNotAllowed = true,
          -- A Secret or ConfigMap exists but lacks the key the spec names
          TokenKeyMissing = true,
          ScriptKeyMissing = true,
          BindingSecretKeyMissing = true,
          -- Adoption (the kflare.dev/adoption-policy annotation)
          AlreadyExists = true,
          NotFound = true,
          InvalidAdoptionPolicy = true,
          -- Observe mode (the kflare.dev/management-policy annotation, or --observe-only): the object differs
          -- from the spec, the kind cannot be observed yet, or the annotation is wrong
          DriftDetected = true,
          ObserveNotSupported = true,
          InvalidManagementPolicy = true,
          -- Another resource manages the Cloudflare object, or configures the same settings
          NameConflict = true,
          TitleConflict = true,
          PatternConflict = true,
          HostnameConflict = true,
          RulesetConflict = true,
          CredentialsSecretConflict = true,
          AlreadyConfigured = true,
          TunnelAlreadyConfigured = true,
          -- Cloudflare gave up activating a custom hostname or issuing its certificate
          ValidationFailed = true,
        }

        local hs = {}

        local ready = nil
        if obj.status ~= nil and obj.status.conditions ~= nil then
          for _, condition in ipairs(obj.status.conditions) do
            if condition.type == "Ready" then
              ready = condition
            end
          end
        end

        if ready == nil then
          hs.status = "Progressing"
          hs.message = "Waiting for kflare to reconcile the resource"
          return hs
        end

        -- A paused resource keeps the status and generation of its last reconcile.
        if ready.reason == "Paused" then
          hs.status = "Suspended"
          hs.message = ready.message
          return hs
        end

        if ready.observedGeneration ~= obj.metadata.generation then
          hs.status = "Progressing"
          hs.message = "Waiting for kflare to reconcile generation " .. tostring(obj.metadata.generation) ..
            " (last reconciled: " .. tostring(ready.observedGeneration) .. ")"
          return hs
        end

        if ready.status == "True" then
          hs.status = "Healthy"
        elseif ready.status == "False" and needsPerson[ready.reason] then
          hs.status = "Degraded"
        else
          hs.status = "Progressing"
        end
        hs.message = ready.message
        return hs
```

Then merge it into the `argocd-cm` your Argo CD has:

```sh
kubectl -n argocd patch configmap argocd-cm --patch-file argocd-cm-kflare.yaml
```

- **Patch the ConfigMap, do not `kubectl apply` the file.** The file holds only what kflare adds, so on an `argocd-cm`
  last applied with client-side `kubectl apply`, applying it removes every other key, such as `resource.exclusions`.
- **Keep the labels** wherever you manage this ConfigMap: Argo CD reads only one labelled
  `app.kubernetes.io/part-of: argocd`, and without it reports every application's health and sync as Unknown.
- If `argocd-cm` already has `resource.customizations`, add the `kflare.dev/*` entry to that value first: the key holds
  one YAML document for every group, and the patch replaces it whole. With Argo CD's Helm chart, set the key under
  `configs.cm`.
- Argo CD takes the check up without a restart, the next time it refreshes an application, which can take a few
  minutes. `argocd app get <app> --hard-refresh` does it at once.
- The script uses only the Lua libraries Argo CD opens for any health check, so it needs no `useOpenLibs`. The script
  is [`config/argocd/health.lua`](../config/argocd/health.lua), with its tests in Argo CD's format next to it.
- `argocd admin settings resource-overrides health <resource.yaml> --argocd-cm-path argocd-cm-kflare.yaml` shows the
  health the check gives a resource saved with `kubectl get -o yaml`.
- An application's health is the worst of its resources': a resource Cloudflare refused makes it Degraded, and a paused
  one Suspended. Argo CD reports a resource being deleted as Progressing, whatever the check says, so a deletion kflare
  holds back (`InUse`, `ListInUse`, `BucketNotEmpty`) shows as Progressing.

With the health check, sync waves wait for kflare resources: Argo CD applies a wave once every resource of the waves
before it is Healthy. A resource that turns Degraded there fails the sync (which `syncPolicy.retry` retries), and a
Progressing or Suspended one holds the next wave back. Argo CD waits for nothing in the last wave, though: the sync
succeeds once that wave is applied. So a resource Cloudflare refuses in the last wave, or in an application without
waves, leaves the sync Succeeded and the application Degraded: alert on the application's health, not only on failed
syncs.

kflare does not need waves for its own resources: a DNSRecord waits for its Zone by itself, reporting `ZoneNotReady`.
They help to hold back what depends on Cloudflare, such as a workload that should start only once its hostname
resolves:

```yaml
apiVersion: kflare.dev/v1alpha1
kind: Zone
metadata:
  name: example
  namespace: web
  annotations:
    argocd.argoproj.io/sync-wave: "0"
    kflare.dev/adoption-policy: adopt
    kflare.dev/deletion-policy: retain
spec:
  accountRef:
    name: my-account
  name: example.com
---
apiVersion: kflare.dev/v1alpha1
kind: DNSRecord
metadata:
  name: www
  namespace: web
  annotations:
    argocd.argoproj.io/sync-wave: "1"
spec:
  zoneRef:
    name: example
  name: www.example.com
  type: A
  content: 192.0.2.1
  proxied: true
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: web
  annotations:
    argocd.argoproj.io/sync-wave: "2"
spec:
  replicas: 2
  selector:
    matchLabels:
      app: web
  template:
    metadata:
      labels:
        app: web
    spec:
      containers:
        - name: web
          image: nginx:1.29
```

The `CloudflareAccount` comes with the kflare installation, in its own application: until it exists and is `Ready`,
the `Zone` reports `AccountNotFound` or `AccountNotReady`, Progressing, and the sync waits for it.

That wait has no time limit. A Deployment that cannot start turns Degraded at its `progressDeadlineSeconds`, but a
kflare resource stays Progressing for as long as what it waits for is missing, and a paused one stays Suspended. A
`zoneRef` with a typo holds the sync, and nothing reports Degraded, as the Zone it names does not exist. Argo CD starts
no other sync meanwhile, so a fix in git waits too. To get out of it:

- `argocd app terminate-op <app>` ends the sync, and an automated sync then applies the latest commit.
- For a paused resource, removing `kflare.dev/paused` from the object on the cluster also lets the sync go on.
- A fix to an immutable field, such as `zoneRef`, is refused: delete the resource as well.

To limit how long any sync runs, set `controller.sync.timeout.seconds` in `argocd-cmd-params-cm`. Its default, 0, means
no limit.

#### Flux

Add the expressions to each Kustomization or HelmRelease that holds kflare resources and waits for them. One entry
without a `kind` covers every kflare kind, which needs Flux 2.9 or newer; on Flux 2.5 to 2.8, repeat the entry once per
kind, with its `kind` (a HelmRelease takes `healthCheckExprs` from Flux 2.8). The entry is
[`config/flux/health-check-exprs.yaml`](../config/flux/health-check-exprs.yaml), with its tests next to it.

```yaml
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: web
  namespace: flux-system
spec:
  interval: 10m
  path: ./apps/web
  prune: true
  sourceRef:
    kind: GitRepository
    name: platform
  wait: true
  timeout: 5m
  healthCheckExprs:
    - apiVersion: kflare.dev/v1alpha1
      failed: >-
        status.conditions.exists(c, c.type == 'Ready' && c.status == 'False' && c.observedGeneration ==
        metadata.generation && c.reason in ['TerminalError', 'InvalidToken', 'TokenExpired', 'TokenDisabled',
        'AccountNotAllowed', 'ZoneReferenceNotAllowed', 'NotWatched', 'SecretNamespaceNotAllowed',
        'AccountMismatch', 'InvalidAllowedNamespaces',
        'BindingSecretNotAllowed', 'TokenKeyMissing', 'ScriptKeyMissing', 'BindingSecretKeyMissing',
        'AlreadyExists', 'NotFound', 'InvalidAdoptionPolicy',
        'DriftDetected', 'ObserveNotSupported', 'InvalidManagementPolicy',
        'NameConflict', 'TitleConflict', 'PatternConflict', 'HostnameConflict', 'RulesetConflict',
        'CredentialsSecretConflict', 'AlreadyConfigured', 'TunnelAlreadyConfigured', 'ValidationFailed'])
      current: >-
        status.conditions.exists(c, c.type == 'Ready' && c.status == 'True' && c.observedGeneration ==
        metadata.generation)
```

A HelmRelease waits for its resources unless `disableWait` is set, with the `poller` wait strategy, the default:

```yaml
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: web
  namespace: web
spec:
  interval: 10m
  chartRef:
    kind: OCIRepository
    name: web
  healthCheckExprs:
    - apiVersion: kflare.dev/v1alpha1
      failed: >-
        status.conditions.exists(c, c.type == 'Ready' && c.status == 'False' && c.observedGeneration ==
        metadata.generation && c.reason in ['TerminalError', 'InvalidToken', 'TokenExpired', 'TokenDisabled',
        'AccountNotAllowed', 'ZoneReferenceNotAllowed', 'NotWatched', 'SecretNamespaceNotAllowed',
        'AccountMismatch', 'InvalidAllowedNamespaces',
        'BindingSecretNotAllowed', 'TokenKeyMissing', 'ScriptKeyMissing', 'BindingSecretKeyMissing',
        'AlreadyExists', 'NotFound', 'InvalidAdoptionPolicy',
        'DriftDetected', 'ObserveNotSupported', 'InvalidManagementPolicy',
        'NameConflict', 'TitleConflict', 'PatternConflict', 'HostnameConflict', 'RulesetConflict',
        'CredentialsSecretConflict', 'AlreadyConfigured', 'TunnelAlreadyConfigured', 'ValidationFailed'])
      current: >-
        status.conditions.exists(c, c.type == 'Ready' && c.status == 'True' && c.observedGeneration ==
        metadata.generation)
```

Flux then marks the Kustomization or HelmRelease ready once every kflare resource in it is Current, and fails it as
soon as one is Failed. A Kustomization that lists it under `dependsOn` waits until then, which orders kflare resources
and what depends on them as Argo CD's sync waves do. Until kflare writes a resource's first status, the expressions
cannot read it, and Flux reports the resource Unknown and goes on waiting.

## 3. Connect your Cloudflare account

Store the token in a Secret. kflare reads the key `CF_API_TOKEN` unless `tokenSecretRef.key` says otherwise.
Keep it in the release namespace, where kflare may read it: a Secret in any other namespace needs that namespace in
`secretNamespaces` (see [Security model](#security-model)).

```sh
kubectl -n kflare create secret generic cloudflare-token \
  --from-literal=CF_API_TOKEN=<your-api-token>
```

Point a cluster-scoped `CloudflareAccount` at it:

```yaml
apiVersion: kflare.dev/v1alpha1
kind: CloudflareAccount
metadata:
  name: my-account
spec:
  accountID: <your-account-id>
  tokenSecretRef:
    name: cloudflare-token
    namespace: kflare
```

```sh
kubectl apply -f account.yaml
kubectl get cloudflareaccounts.kflare.dev
# NAME         ACCOUNT ID   ACCOUNT NAME     READY   TOKEN EXPIRES
# my-account   0123abcd…    Example Account  True    2027-03-07T23:59:59Z
```

`READY=True` means the token works and the account is reachable. kflare first asks Cloudflare about the token itself,
and records its status (`status.tokenStatus`: `active`, `disabled` or `expired`) and when it expires
(`status.tokenExpiresAt`, unset for a token that never does). It checks again every hour (`tokenCheckInterval`), and
just after the token expires, so a token disabled, expired or deleted in Cloudflare shows on its account within the
hour: `READY=False` with reason `TokenDisabled`, `TokenExpired` or, for a token Cloudflare no longer accepts,
`TerminalError`. The resources using the account then wait for it (`AccountNotReady`), as for any account that is not
ready, and go on once it is `Ready` again. From 14 days before the token expires (`tokenExpiryWarning`), each check
also records a `TokenExpiresSoon` Warning Event on the account; [Monitoring](#monitoring) has an alert on the expiry.

kflare watches the Secret, so a rotated token is re-validated straight away. Rotate it by updating the Secret in
place: kflare holds a finalizer on it (`kflare.dev/token-protection`) while an account references it, so a deleted
Secret stays `Terminating` until its accounts are gone. A token re-enabled in Cloudflare, or given a later expiry
there, changes nothing in the cluster, so its account is `Ready` again at the next check.

Managing the Secret with [External Secrets Operator](https://external-secrets.io) or Sealed Secrets works the
same way; only the Secret's name and namespace matter.

## 4. Manage Cloudflare resources

Every other kind references the account (or a resource that does). Examples are in
[`config/samples`](../config/samples):

| Kind | Scope | References | Sample |
|---|---|---|---|
| `Zone` | Namespaced | `accountRef` | [zone](../config/samples/cloudflare_v1alpha1_zone.yaml) |
| `DNSRecord` | Namespaced | `zoneRef`, optional `tunnelRef` (same namespace) | [A](../config/samples/cloudflare_v1alpha1_dnsrecord_a.yaml), [MX](../config/samples/cloudflare_v1alpha1_dnsrecord_mx.yaml), [SRV](../config/samples/cloudflare_v1alpha1_dnsrecord_srv.yaml), [to a tunnel](../config/samples/cloudflare_v1alpha1_dnsrecord_tunnel.yaml) |
| `Tunnel` | Namespaced | `accountRef` | [tunnel](../config/samples/cloudflare_v1alpha1_tunnel.yaml) |
| `TunnelConfiguration` | Namespaced | `tunnelRef` (same namespace) | [tunnel configuration](../config/samples/cloudflare_v1alpha1_tunnelconfiguration.yaml) |
| `WorkerScript` | Namespaced | `accountRef` | [worker](../config/samples/cloudflare_v1alpha1_workerscript.yaml) |
| `WorkerRoute` | Namespaced | `zoneRef`, optional `workerScriptRef` (same namespace) | [route](../config/samples/cloudflare_v1alpha1_workerroute.yaml) |
| `CustomHostname` | Namespaced | `zoneRef` (same namespace; a Cloudflare for SaaS zone) | [custom hostname](../config/samples/cloudflare_v1alpha1_customhostname.yaml) |
| `KVNamespace` | Namespaced | `accountRef`; WorkerScripts bind it with `kvNamespaceRef` | [KV namespace](../config/samples/cloudflare_v1alpha1_kvnamespace.yaml) |
| `R2Bucket` | Namespaced | `accountRef`; WorkerScripts bind it with `r2BucketRef` | [R2 bucket](../config/samples/cloudflare_v1alpha1_r2bucket.yaml) |
| `D1Database` | Namespaced | `accountRef` | [D1 database](../config/samples/cloudflare_v1alpha1_d1database.yaml) |
| `WAFCustomRule` | Namespaced | `zoneRef` (same namespace) | [block rule](../config/samples/cloudflare_v1alpha1_wafcustomrule.yaml) |
| `RateLimitRule` | Namespaced | `zoneRef` (same namespace) | [API rate limit](../config/samples/cloudflare_v1alpha1_ratelimitrule.yaml) |
| `IPList` | Namespaced | `accountRef`; rule expressions use it as `$name` | [office addresses and a rule using them](../config/samples/cloudflare_v1alpha1_iplist.yaml) |
| `ManagedRuleset` | Namespaced | `zoneRef` (same namespace) | [Free Managed Ruleset with overrides](../config/samples/cloudflare_v1alpha1_managedruleset.yaml) |
| `TransformRule` | Namespaced | `zoneRef` (same namespace) | [URL rewrite, request and response headers](../config/samples/cloudflare_v1alpha1_transformrule.yaml) |
| `RedirectRule` | Namespaced | `zoneRef` (same namespace) | [www to the apex domain](../config/samples/cloudflare_v1alpha1_redirectrule.yaml) |
| `CacheRule` | Namespaced | `zoneRef` (same namespace) | [static assets for a day](../config/samples/cloudflare_v1alpha1_cacherule.yaml) |
| `ConfigurationRule` | Namespaced | `zoneRef` (same namespace) | [stricter settings for admin pages](../config/samples/cloudflare_v1alpha1_configurationrule.yaml) |
| `OriginRule` | Namespaced | `zoneRef` (same namespace) | [API requests to port 8443](../config/samples/cloudflare_v1alpha1_originrule.yaml) |
| `ManagedTransform` | Namespaced | `zoneRef` (same namespace); one per Cloudflare zone | [visitor location and security headers](../config/samples/cloudflare_v1alpha1_managedtransform.yaml) |

Every kind is in the `kflare` category, so one command lists everything kflare manages, the way `kubectl get all`
lists a namespace's workloads. With `-n`, the list also holds the cluster's CloudflareAccounts:

```sh
kubectl get kflare -n my-namespace
kubectl get kflare -A
```

Right after the CRDs are installed or upgraded, the first `kubectl get kflare` can answer `the server doesn't have a
resource type "kflare"`; the next one works.

To expose a Service on your domain through a Cloudflare Tunnel, see
[`examples/expose-a-service`](../examples/expose-a-service). It puts the pieces together: a Zone, a Tunnel, its
TunnelConfiguration, a DNSRecord whose `tunnelRef` points the hostname at the tunnel, and a `cloudflared` Deployment
that connects it. kflare writes the tunnel's token Secret in the example's namespace, `kflare-example`, so list it in
`secretNamespaces`.

Things to know before pointing kflare at existing infrastructure:

- **Adoption.** kflare never takes over something you already have unless you ask it to. A resource whose
  object already exists in Cloudflare (a zone with its name, a bucket, a database, a Worker...) reports
  `AlreadyExists` and leaves it alone. To manage the existing object, annotate the resource
  `kflare.dev/adoption-policy: adopt` (adopt it, never create one) or `adopt-or-create` (adopt it, or create
  one if there is none). kflare then corrects drift toward your spec, and marks the resource
  `kflare.dev/adopted: "true"`.
- **Adopting a proxied DNS record.** A `DNSRecord` without `proxied` asks for a DNS-only record. So that adopting
  a proxied (orange cloud) record does not turn its proxy off by omission, such a resource reports `AlreadyExists`
  and leaves the record alone until its spec says `proxied: true`, to keep it proxied, or `proxied: false`.
- **Deletion policy.** Deleting a kflare resource deletes the Cloudflare object kflare created, and keeps one
  it adopted. The annotation `kflare.dev/deletion-policy` overrides that: `retain` keeps the object, and
  `delete` deletes it even if it was adopted.
- **R2 objects.** kflare never deletes objects. Deleting an `R2Bucket` deletes the bucket only once it is
  empty; until then it reports `BucketNotEmpty`. Use `retain` to keep a bucket and its objects.
- **KV data.** Deleting a `KVNamespace` deletes the namespace and everything stored in it. Use `retain` on
  namespaces holding data you need.
- **D1 data.** Deleting a `D1Database` deletes the database and everything stored in it. Use `retain` on
  databases holding data you need. A database's name, jurisdiction and location hint are set when it is created
  and cannot change. Free accounts can have 10 D1 databases.
- **WAF custom rules.** Each `WAFCustomRule` manages one rule in its zone, which kflare marks with a ref
  derived from the resource's namespace and name. kflare never adopts or changes rules it did not create,
  and keeps its own rules in `spec.priority` order (lower first) while other rules keep their place. Free
  zones allow 5 custom rules, without regular expressions.
- **Rate limiting rules.** Each `RateLimitRule` manages one rate limiting rule in its zone, marked and ordered
  like WAF custom rules. Free zones allow one, which counts per IP address over 10 seconds and can only block.
  Cloudflare also counts per data center, and requires rules to say so: list `cf.colo.id` in
  `spec.ratelimit.characteristics`, next to `ip.src` (the API server refuses a rule without it).
- **IP lists.** An `IPList` manages a custom list in its account, created or adopted by its name, and
  replaces the list's items whenever they differ from `spec.items`. Rule expressions use it as
  `$<spec.name>`. Cloudflare refuses a rule that uses a list the account does not have yet, and refuses to
  delete a list that a rule uses: kflare writes such a rule once the list exists, and deletes the list once
  its rules are gone (reporting `ListInUse` meanwhile). Free accounts can have one IP list, with up to
  10,000 items.
- **Managed rulesets.** Cloudflare deploys its Free Managed Ruleset to Free zones by default, but only while the
  zone has no rules of its own in the managed phase. A `ManagedRuleset` deploys a ruleset explicitly, so the zone
  keeps it; to turn it off, set the ManagedRuleset's `enabled: false` rather than deleting it. Deleting the last
  ManagedRuleset in a zone hands it back to Cloudflare's default, which turns the Free Managed Ruleset on again even
  if it was off before kflare. A zone deploys each ruleset once: a second deployment, or one a rule created outside
  kflare already makes, reports `RulesetConflict`. Free zones can only deploy the Free Managed Ruleset.
- **Transform rules.** Each `TransformRule` manages one rule in its zone, marked and ordered like WAF custom
  rules. Its `spec.type`, which cannot change, picks what it transforms: `urlRewrite` rewrites the URL the origin
  receives (`uri`), `requestHeaders` sets or removes headers of the request to the origin, and `responseHeaders`
  adds, sets or removes headers of the response (`headers`). Free zones allow 10 transform rules across the three
  types, without regular expressions (`regex_replace`).
- **Redirect rules.** Each `RedirectRule` manages one single redirect in its zone, marked and ordered like WAF custom
  rules. `fromValue.targetURL` is the URL to redirect to, a static `value` or an `expression` that computes it;
  `statusCode` defaults to 301, and the query string is dropped unless `preserveQueryString` is set. Free zones allow
  10 single redirects, without regular expressions (`regex_replace`, or `matches` in the rule's expression);
  `wildcard_replace` works on every plan.
- **Cache rules.** Each `CacheRule` manages one cache rule in its zone, marked and ordered like WAF custom rules:
  whether responses are cached (`cache`), for how long at the edge and in browsers (`edgeTTL`, with TTLs by status code,
  and `browserTTL`), the cache key (`cacheKey`) and how the `Vary` header shapes it (`vary`), and more. Free zones allow
  10 cache rules, and of a custom cache key only leaving out the whole query string. kflare leaves out what Free zones
  cannot use or Cloudflare refuses in this phase: an extended read timeout, shared dictionaries, the rest of the custom
  cache key, and stripping ETags, Last-Modified or Set-Cookie headers.
- **Configuration rules.** Each `ConfigurationRule` manages one configuration rule in its zone, marked and ordered like
  WAF custom rules: settings changed for the requests its expression matches, such as the SSL mode, the security level,
  Rocket Loader, Polish or Browser Integrity Check. Free zones allow 10 configuration rules; some values need a higher
  plan (Polish other than `off`, `ssl: origin_pull`, `securityLevel: off`), and Cloudflare refuses them on Free.
  kflare leaves out the deprecated settings (Auto Minify, Cloudflare Apps, Mirage, Signed Exchanges) and Pay Per
  Crawl, which Free zones cannot set.
- **Origin rules.** Each `OriginRule` manages one origin rule in its zone, marked and ordered like WAF custom rules: the
  requests its expression matches reach the origin on another destination port (`origin.port`, 1 to 65535). The port is
  the only override Free, Pro and Business zones may use: Cloudflare's documentation lists the Host header, SNI and DNS
  record overrides for Enterprise plans, and Cloudflare refuses them on Free, so kflare leaves them out. Cloudflare's
  documentation gives Free zones 10 origin rules.
- **Managed transforms.** A `ManagedTransform` turns its zone's managed transforms on and off, by ID: those that add
  or remove request headers (`managedRequestHeaders`) and response headers (`managedResponseHeaders`). The transforms
  it does not list keep their state. One ManagedTransform configures a zone: another one for the same Cloudflare zone,
  in any namespace, reports `AlreadyConfigured` until the first is gone. A zone with any transform on counts as
  configured outside kflare, so a ManagedTransform takes it over only with an adoption policy. Deleting it turns all of
  the zone's managed transforms off, unless it adopted them or the retain policy is set. Free zones have six
  transforms; `GET /zones/{zone_id}/managed_headers` lists those a zone has.
- **Immutable fields.** Names and references (`spec.name`, `accountRef`, `zoneRef`, DNS `type`, ...) cannot be
  changed. Create a new resource instead.

## Configuration

Every value is documented in [`helm/kflare/values.yaml`](../helm/kflare/values.yaml), and
[`values.schema.json`](../helm/kflare/values.schema.json) rejects unknown or invalid values at install time.
A values file for a production cluster usually sets:

```yaml
# High availability: one replica is active, and the standby the chart keeps by
# default (autoscaling.minReplicas: 2) waits on the leader lease and takes over
# within about 20 seconds (once the lease's 15 have run out) if it goes. A
# PodDisruptionBudget lets a node drain evict one pod at a time, and the chart
# spreads the pods over nodes (topologySpreadDefault). Your own constraints
# replace that spread, so one over zones keeps the nodes' too:
topologySpreadConstraints:
  - maxSkew: 1
    topologyKey: topology.kubernetes.io/zone
    whenUnsatisfiable: ScheduleAnyway
    labelSelector:
      matchLabels:
        app.kubernetes.io/name: kflare
    matchLabelKeys: [pod-template-hash]
  - maxSkew: 1
    topologyKey: kubernetes.io/hostname
    whenUnsatisfiable: ScheduleAnyway
    labelSelector:
      matchLabels:
        app.kubernetes.io/name: kflare
    matchLabelKeys: [pod-template-hash]

# Prometheus Operator scraping, over HTTPS with Prometheus' own ServiceAccount
# token (see Monitoring).
metrics:
  serviceMonitor:
    enabled: true
    labels:
      release: prometheus   # match your Prometheus' serviceMonitorSelector
  prometheusRule:           # kflare's alerts
    enabled: true
    labels:
      release: prometheus   # match your Prometheus' ruleSelector
  grafanaDashboard:         # kflare's dashboard, for Grafana's dashboard sidecar
    enabled: true

logging:
  level: info               # debug, info or error
  format: json              # json or console

# The namespaces, besides the release's, where kflare may read and write
# Secrets: those of your Tunnels, of WorkerScripts with secret bindings, and of
# token Secrets kept elsewhere (see Security model). Each must exist first.
secretNamespaces:
  - edge

# The controller caches the Secrets of those namespaces and of the release's
# (token and credential Secrets are looked up by reference). With many, size its
# memory from them (see Scaling and resources), such as:
resources:
  requests:
    memory: 256Mi
  limits:
    memory: 1Gi
```

`defaultDeletionPolicy: retain` keeps the Cloudflare objects of deleted resources, unless a resource says
`kflare.dev/deletion-policy: delete` (see
[Protecting objects that must outlive their manifests](#protecting-objects-that-must-outlive-their-manifests)).

`renameGracePeriod: 30s` is how long a deleted resource keeps the object kflare would delete with it, in case the
deletion is half of a rename (see [Renaming a resource](#renaming-a-resource)). `0s` deletes it at once.

Each controller reconciles one resource at a time by default (see [Reconciles at once](#reconciles-at-once)), so kflare
bounds every call to Cloudflare: one that gets no answer, from a proxy that goes silent or over a connection a network
change broke, cannot stall the others. A
connection attempt gives up after 30 seconds, a TLS handshake after 10, the wait for a response to start after a
minute, and a whole request, a Worker's upload included, after two. An HTTP/2 connection that goes 30 seconds without
a frame from Cloudflare is pinged, and closed if the ping gets no answer within 15 seconds. `reconcileTimeout` (5
minutes by default) bounds a whole reconcile on top of that: one that runs out of time ends with reason `APIError`
and is retried with back-off. `0s` turns that timeout off.

The pod runs under the restricted Pod Security Standard: non-root, no privilege escalation, all
capabilities dropped and a read-only root filesystem.

### Correcting changes made outside kflare

kflare reverts a change made in the Cloudflare dashboard, through the API or by Terraform when it reconciles the
resource: when the resource, or something it depends on, changes, and at each drift check (see
[When drift is detected](../ARCHITECTURE.md#when-drift-is-detected)). The chart checks every hour by default:

```yaml
driftCheckInterval: 1h
```

Every resource is checked against Cloudflare that long after each successful reconcile, give or take a tenth at
random, so that resources synced together spread their checks: an object's next check is at most 66 minutes away,
and it can be seconds away. To make a change by hand, such as a fix during an incident, annotate the resource
`kflare.dev/paused: "true"` first, then change the object, and remove the annotation once the spec says the same. A
check kflare holds back for the rate limit runs later than that, and a resource whose reconcile fails is retried
with back-off instead. A check reads the resource's object and writes only
what differs. The read is one Cloudflare API call for most kinds and two for a `Tunnel`. An `IPList` takes two, plus
one per 500 items past the first 500.

Pick the interval for the number of resources. Cloudflare allows 1,200 API calls per five minutes, 4 a second, for a
user, counting the dashboard and all of the user's tokens, or for an account-owned token. Past that it refuses every
call for five minutes
([Cloudflare's API limits](https://developers.cloudflare.com/fundamentals/api/reference/limits/)). Checks of N
resources take about N calls per interval, so an interval of at least N seconds keeps them to a quarter of the limit:
10 minutes for 600 resources, 30 minutes for 1,800, and the default of an hour for up to 3,600. That leaves room for
kflare's own changes and for anything else using the token's budget. It is an average: after a restart or a
failover, every resource is reconciled in one paced pass, so their checks come due together, and the tenth they
move by spreads them out again only over several hours. Until then, checks take most of kflare's budget for part of
each hour, and its other changes wait their turn (`reason="budget"` in
`kflare_cloudflare_reconciles_deferred_total`). The count is of every resource that spends one
budget: a user's token used for several accounts is one budget, not one per account. **Raise the interval for more
than 3,600 resources per budget**, and lower it to correct changes sooner when there are fewer.

`driftCheckInterval: ""` (or `0s`) turns the checks off. A resource is then reconciled again only when it, or
something it depends on, changes, or at the resync every 10 hours, so a change made outside kflare can stay that
long. `kflare_drift_corrections_total` counts the changes kflare corrects (see [Monitoring](#monitoring)).

### Cloudflare's API rate limit

kflare keeps each API token to 900 requests per five minutes, three quarters of the limit above, across all its
controllers. A handful of changes goes out at once. A large one, or a restart, which reconciles every resource, is
paced, and `kubectl get` shows the resources catching up. 900 requests take five minutes, so count on that many minutes
per 900 resources of one token for a restart with `Ready` resources, whose reconciles make one or two calls each. With
several tokens, each paced on its own, the wait for Cloudflare's answers can take longer than the budgets: see
[Reconciles at once](#reconciles-at-once).

```yaml
cloudflareRateLimit: 900    # 0 turns the pacing off
```

If Cloudflare still answers 429, kflare stops calling with that token for as long as Cloudflare asks, five minutes if
it does not say. kflare also stops for a moment when Cloudflare reports that a limit has a tenth of its quota left, so
that the dashboard and other tools using the token keep working. In both cases, resources that were `Ready` stay
`Ready`, and any others report reason `RateLimited` until kflare gets to them.

#### Several Cloudflare accounts

One installation can manage many Cloudflare accounts, such as those of a
[Cloudflare Organization](https://developers.cloudflare.com/fundamentals/organizations/), with a `CloudflareAccount`
for each. A rate limit on one account does not stop the others: its resources wait out of the way, and the controller
goes on to the next resource. What the accounts share depends on their tokens, since budgets are per token:

| Tokens | Budget |
|---|---|
| An [account API token](https://developers.cloudflare.com/fundamentals/api/get-started/account-owned-tokens/) for each account | One each, so one account's work never slows another's. Recommended |
| One user token reaching several accounts | One, shared: Cloudflare counts a user's calls together, so kflare does too |
| Several tokens of one user | One each in kflare, but one at Cloudflare. Share `cloudflareRateLimit` between them, or use account API tokens |

An Enterprise customer can ask Cloudflare to raise a limit. kflare does not assume that, so set it on the account:

```yaml
apiVersion: kflare.dev/v1alpha1
kind: CloudflareAccount
metadata:
  name: my-account
spec:
  accountID: <your account ID>
  tokenSecretRef:
    name: cloudflare-token
    namespace: kflare
  rateLimit:
    requestsPerFiveMinutes: 4500    # with a limit raised to 6,000
```

`CloudflareAccount`s sharing a token share its budget, so the lowest `requestsPerFiveMinutes` among them applies. Each
kind reconciles one resource at a time however many accounts it serves, unless `maxConcurrentReconciles` says more, so
with many busy accounts, that is the ceiling to watch rather than Cloudflare's limits (`workqueue_depth`, by `name`):
see [Reconciles at once](#reconciles-at-once).

### Scoping an installation

By default an installation manages the kflare resources of every namespace, and uses the Secrets of its release
namespace and `secretNamespaces`. To limit it to some namespaces, list them:

```yaml
watchNamespaces:
  - kflare    # where the CloudflareAccounts' token Secrets are
  - team-a
  - team-b
```

- **The controller neither watches nor caches anything in other namespaces, Secrets included.** It uses the Secrets
  of the namespaces listed, in place of the release namespace and `secretNamespaces`, which the chart refuses beside
  `watchNamespaces`. Its memory follows them (see [Scaling and resources](#scaling-and-resources)).
- **Its permissions follow.** The chart grants what the controller needs on Secrets, ConfigMaps and the kflare kinds
  with a Role and a RoleBinding in each namespace listed, and keeps its ClusterRole to what is cluster-wide:
  `CloudflareAccount`s, reading Namespaces (for `spec.allowedNamespaces`) and Leases (for other installations' scopes,
  see [Several installations in one cluster](#several-installations-in-one-cluster)), creating Events (a
  `CloudflareAccount`'s go to the `default` namespace), and the metrics reviews with `metrics.secure`. The namespaces
  must exist before the chart is installed: for namespaces created later, `rbac.namespaced: false` grants everything
  with the ClusterRole, as without `watchNamespaces`.
- **It manages the `CloudflareAccount`s whose token Secret is in a namespace it watches**, the only tokens it can read,
  so list the namespace of each token Secret too, such as `kflare` above. A resource that names another account
  reports reason `NotWatched`, and kflare makes no Cloudflare call for it. An account's `spec.allowedNamespaces` still
  applies on top.

To pick resources by their labels instead, or as well, set a selector in the syntax of `kubectl --selector`:

```yaml
watchSelector: kflare.dev/instance=team-a
```

The installation then manages only the kflare resources and `CloudflareAccount`s whose labels match it, and leaves
the others alone, their finalizers included. Label every resource it should manage, its `CloudflareAccount`s, `Zone`s
and `Tunnel`s among them: a resource whose account, Zone or other reference does not match reports reason
`NotWatched`, and kflare makes no Cloudflare call for it.

The controller logs its scope when it starts (`managing kflare resources`), and `NotWatched`'s message says what is
outside it, and why.

#### Several installations in one cluster

Installations whose scopes do not overlap can share a cluster, such as one for each team, each with its own API
token, permissions and blast radius:

```yaml
# helm install kflare-team-a oci://ghcr.io/jonathangraniero/charts/kflare --namespace kflare-team-a ...
watchNamespaces:
  - team-a          # its resources, and its CloudflareAccount's token Secret
crds:
  enabled: false    # another release installs and upgrades the CRDs
```

- **One release installs the CRDs**, which are cluster-wide: every other sets `crds.enabled: false`. Upgrade that one
  first, so that the CRDs are the newest release's, and uninstall it last: with `crds.keep: false`, its uninstall
  deletes the CRDs, and with them every installation's resources.
- **Each holds a leader election Lease of its own.** The chart names a scoped installation's after the prefix of the
  release's resources, such as `kflare-team-a.kflare.dev`, so that installations in one namespace do not take turns;
  `leaderElectionID` names it yourself. An installation without `watchNamespaces` or `watchSelector` keeps
  `a634e97e.kflare.dev`, the name earlier releases used, so that upgrading it never runs two leaders at once. Scoping
  an installation that already runs changes its Lease: during that upgrade, the old pod and the new one may both
  reconcile the resources they share for a few seconds. To keep one leader throughout, set `leaderElectionID` to
  `a634e97e.kflare.dev`. Two releases in one namespace given the same `leaderElectionID` take turns: the second waits
  as a standby, managing nothing, for as long as the first runs. Its pods say so (below).
- **Their scopes must not overlap.** Installations that share namespaces need selectors that no labels match both:
  both reconcile what both select. With one Cloudflare account behind both, that still makes one object, which either
  deletes with the resource, but each writes the resource's status and calls Cloudflare for it. An installation
  without `watchNamespaces` or `watchSelector` manages everything, so it cannot share a cluster with another.
- **kflare warns when they do.** With leader election on (`leaderElection`, the default), the leader publishes its
  installation's scope on its Lease, as the label `kflare.dev/watch-scope` and the annotations
  `kflare.dev/watch-namespaces` and `kflare.dev/watch-selector`, and reads the other installations' every minute. When
  another's overlaps its own (a namespace in common, and labels that both selectors match, such as `team=a` and
  `tier=web`), it logs an error and records a Warning Event with reason `OverlappingInstallation` on its Lease, naming
  the other's Lease and both scopes, and `kflare_conflicting_installations` counts them (see [Monitoring](#monitoring)).
  Both installations warn, whichever started first: `kubectl get events -n <release namespace>` shows it. A standby
  whose Lease is held by an installation with another scope, two releases sharing a `leaderElectionID`, warns the same
  way with reason `SharedLeaderElection`. It is a warning, not a refusal: an overlap during a move may be deliberate.
  An installation without leader election, or of a release before this one, publishes nothing, and so is not compared.
- **Each keeps its own rate limit budgets.** Installations whose accounts use the same token, or tokens of one
  Cloudflare user, share Cloudflare's limit for it: split `cloudflareRateLimit` between them (see
  [Cloudflare's API rate limit](#cloudflares-api-rate-limit)), or give each installation its own account API token.
- **kflare keeps two installations apart only as far as one can see the other.** A resource never takes over an
  object, or a zone's settings, that it did not create without the `kflare.dev/adoption-policy` annotation, so
  another installation's resource for the same object reports `AlreadyExists`, and names the `CloudflareAccount`
  through which the other installation may manage it: adopting it would have both manage it. Rules never collide,
  each resource's rule having a ref of its own, but each installation orders only its own rules in a phase and leaves
  the others' where they are. A rule resource whose phase holds rules kflare wrote for resources its installation
  does not manage records a Warning Event with reason `OtherKflareRules`. Give each installation its own zones.
  Installations in other clusters that share a zone need an `instanceID` (see
  [Several clusters sharing a zone](#several-clusters-sharing-a-zone)).
- **A resource moves to another installation with its finalizer**, when its labels change, or the installations'
  scopes do: the installation that now selects it carries on, its deletion included. One that no installation selects
  keeps its finalizer, so deleting it waits until one does. Move a parent, a `Zone` or a `Tunnel`, together with what
  uses it, and the `CloudflareAccount` too: a resource being deleted whose account or parent is outside its
  installation's scope is released, its Cloudflare object left as it is, with a Warning Event with reason
  `NotWatched`. Label it back into the installation that can use its account to have the object deleted with it.
- **Metrics are each installation's own**: `kflare_resources` counts what it manages.

#### Several clusters sharing a zone

Installations in different clusters may write rules to the same Cloudflare zone, such as a staging cluster's
`auth-staging.example.com` and a production cluster's `auth.example.com` in `example.com`. A rule's ref, which is how
kflare finds the rule it wrote, is derived from the resource's kind, namespace and name
([Rules](../ARCHITECTURE.md#rules)), and nothing keeps two clusters from having a `WAFCustomRule` `web/block-admin`
each. Their installations then take one rule for their own: each writes its spec over the other's on every reconcile,
and deleting the resource in one cluster deletes the rule the other relies on. Give every installation but one an
`instanceID`, a DNS label of up to 63 characters that goes into its refs:

```yaml
# the staging cluster's values
instanceID: staging
```

Its rules' refs become `kflare-staging-<hash>` instead of `kflare-<hash>`, so neither installation takes the other's
rule for its own, and each reports the other's with a Warning Event with reason `OtherKflareRules`, leaving them where
they are. Each installation orders only its own rules in a phase, as installations in one cluster do. The ID applies to
the rule kinds alone: `WAFCustomRule`, `RateLimitRule`, `ManagedRuleset`, `TransformRule`, `RedirectRule`, `CacheRule`,
`ConfigurationRule` and `OriginRule`. The other kinds find their objects by ID or name, and never take over one they did
not create without `kflare.dev/adoption-policy`. A settings kind such as `ManagedTransform` configures the whole zone,
so keep it in one cluster. An `instanceID` keeps the installations from taking each other's rules by mistake; to keep
one of them, such as dev's, out of the other's part of the zone, see
[One zone for several environments](#one-zone-for-several-environments).

Without an `instanceID`, refs are the ones earlier releases wrote. Setting or changing it on an installation that has
written rules changes all of its refs:

- It writes a new rule for each resource, next to the old one, which it no longer recognizes: it leaves the old rule in
  place, never changing or deleting it, even when the resource is deleted, and reports it with `OtherKflareRules`.
  Until the old rule goes, both run.
- A new rule that needs what the old one holds is refused: a `ManagedRuleset` reports `RulesetConflict`, as a zone
  deploys a managed ruleset once, and on a Free zone, which holds one rate limiting rule, a `RateLimitRule` reports
  `TerminalError`.

So give the ID to the installation that has written the fewest rules, or none yet. Then delete its old rules in
Cloudflare: those in its zones whose ref is `kflare-` and 32 hex characters, and whose expression and description are
that installation's (the other installation's look the same, and must stay). A `ManagedRuleset` or `RateLimitRule`
waiting on one writes its rule at its next retry, or at its next change for `TerminalError`. To avoid the overlap
altogether, delete that installation's rule resources first, with the default `delete` policy, set the ID, and apply
them again: the zone then goes without those rules for a moment.

## Security model

- **The controller reads and writes Secrets only in the namespaces it is given.** By default that is the release
  namespace alone: a Role there grants its permissions on Secrets, its ClusterRole grants none, and it caches no other
  Secret. `secretNamespaces` adds namespaces, each with a Role of its own. On a default install,
  `kubectl auth can-i get secrets -n kube-system --as=system:serviceaccount:kflare:kflare` answers `no`. kflare uses
  Secrets in three places, each of which must be in one of those namespaces:
  - a `CloudflareAccount`'s token Secret, `spec.tokenSecretRef`, which kflare reads and protects with a finalizer;
    keep token Secrets in the release namespace
  - a `Tunnel`'s token Secret, which kflare writes in the Tunnel's namespace, where cloudflared reads it
  - a `WorkerScript`'s secret bindings, read from the WorkerScript's namespace. A binding cannot name a
    `CloudflareAccount`'s token Secret (`BindingSecretNotAllowed`): a Worker's code can hand out what it binds, and
    permission to apply a WorkerScript is not permission to read the token

  Anything else reports reason `SecretNamespaceNotAllowed`, which names the namespace, and kflare makes no Cloudflare
  call for it: list the namespace in `secretNamespaces`. With `watchNamespaces`, the controller uses Secrets in the
  namespaces it watches instead (see [Scoping an installation](#scoping-an-installation)).
  `rbac.clusterWideSecrets: true` grants Secrets in every namespace and caches them all, as releases up to 0.5 did,
  for clusters with Tunnels or Workers in more namespaces than a list can keep up with: anyone who holds the
  controller's ServiceAccount token can then read and write every Secret in the cluster.
- **A CloudflareAccount is open to every namespace until it says otherwise.** Any namespaced resource can reference any
  `CloudflareAccount` by name, unless the account sets `spec.allowedNamespaces`. Without it, treat permission to create
  kflare resources as permission to use every account's token. See
  [Limiting which namespaces may use an account](#limiting-which-namespaces-may-use-an-account).
- **A Zone is its namespace's alone until it says otherwise.** A `DNSRecord` or a `WorkerRoute` in another namespace
  can use it only for the hostnames its `spec.allowedReferences` allows that namespace. See
  [Sharing a Zone with other namespaces](#sharing-a-zone-with-other-namespaces).
- **A token reaches the whole of each zone it is for.** Installations in two clusters that share a zone, such as dev
  and prod, can each change anything the other has in it. See
  [One zone for several environments](#one-zone-for-several-environments).
- **Aggregated roles.** With `rbac.aggregateToDefaultRoles` (default), the built-in `view` role can read all
  kflare kinds, and `edit`/`admin` can manage the namespaced ones. `CloudflareAccount` is never added to
  `edit`: an account can point the controller at a token Secret in any namespace where it may use Secrets, so only
  cluster administrators should create one.
- **Metrics** are served over HTTPS on port 8080, and only to callers the API server authenticates and authorizes: a
  request needs a bearer token, such as a ServiceAccount's, whose user may `get` the `/metrics` non-resource URL,
  which the `kflare-metrics-reader` ClusterRole grants. The controller checks a token with a TokenReview and a
  SubjectAccessReview, which its ClusterRole may create, and trusts an allowed token for a minute.
  `metrics.secure: false` serves plain HTTP to anyone who can reach the port instead.

### Limiting which namespaces may use an account

On a shared cluster, or a management cluster serving several Cloudflare accounts, set `spec.allowedNamespaces` on each
`CloudflareAccount`. With the chart's default `rbac.aggregateToDefaultRoles`, anyone with the built-in `edit` role in a
namespace can create kflare resources there. Without this, one team could name another team's account, and then adopt
and delete that account's objects with its token.

```yaml
apiVersion: kflare.dev/v1alpha1
kind: CloudflareAccount
metadata:
  name: payments
spec:
  accountID: <your account ID>
  tokenSecretRef:
    name: payments-token
    namespace: kflare
  allowedNamespaces:
    from: Selector
    selector:
      matchExpressions:
        - key: kubernetes.io/metadata.name
          operator: In
          values: [payments, payments-staging]
```

`from` is `All`, the default, or `Selector`. A `selector` only goes with `from: Selector`, and the API server refuses
one without it, since an account that looks restricted would otherwise be open to every namespace.

- **A resource in any other namespace reports reason `AccountNotAllowed`, and kflare makes no Cloudflare call for it.**
  That covers every kind: a rule reaches its account through a `Zone` in its own namespace, and so does a `DNSRecord`
  or a `WorkerRoute`, unless it names a Zone in another namespace. The account is then asked about the Zone's
  namespace, and the Zone about the resource's
  ([Sharing a Zone with other namespaces](#sharing-a-zone-with-other-namespaces)).
- **A change takes effect straight away, both ways**, whether to the selector or to a namespace's labels.
- **A namespace that loses access stops managing its objects, and they stay in Cloudflare.** Deleting a resource there
  removes the resource and leaves its object, with a Warning Event that says so. Clean the object up from a namespace
  the account allows, or in Cloudflare.
- **The selector trusts whoever may label namespaces.** The built-in `edit` role cannot, but anyone who can `patch`
  namespaces can move one into a selector. To name namespaces, as above, match `kubernetes.io/metadata.name`, which the
  API server sets and nobody can change. An empty selector (`selector: {}`) matches every namespace.
- **It limits who may use a token, not what the controller can reach.** The controller still reads every Secret it
  may use, and namespaces an account allows can adopt each other's objects in it. Give each team its own account where
  that matters. For a tenant that must not share a controller at all, give it an installation of its own (see
  [Several installations in one cluster](#several-installations-in-one-cluster)), or a cluster of its own.

### Sharing a Zone with other namespaces

A zone usually belongs to a platform team, and its records to application teams, each in its own namespace. A `Zone`
in every team's namespace would give each team the whole zone: its rules, its settings, every hostname, and, with the
`delete` deletion policy, the zone itself. Instead, keep one `Zone` in the platform team's namespace and list in its
`spec.allowedReferences` which namespaces may use it, and for which hostnames:

```yaml
apiVersion: kflare.dev/v1alpha1
kind: Zone
metadata:
  name: example-com
  namespace: platform-dns
spec:
  accountRef:
    name: main
  name: example.com
  allowedReferences:
    - namespaces:
        from: Selector
        selector:
          matchLabels:
            kubernetes.io/metadata.name: team-a
      hostnames: ["team-a.example.com", "*.team-a.example.com"]
---
apiVersion: kflare.dev/v1alpha1
kind: DNSRecord
metadata:
  name: api
  namespace: team-a
spec:
  zoneRef:
    name: example-com
    namespace: platform-dns
  name: api.team-a.example.com
  type: A
  content: 192.0.2.1
```

[examples/share-a-zone/](../examples/share-a-zone/) is this setup as manifests to apply.

- **`zoneRef.namespace` is for a `DNSRecord` and a `WorkerRoute`.** Rules and settings (`WAFCustomRule`, `CacheRule`,
  `ManagedTransform` and the others) apply to the whole zone, so they stay in the Zone's namespace, with its owner.
  Without `namespace`, a `zoneRef` names a Zone in the resource's own namespace, as before.
- **An entry allows its namespaces its hostnames.** `namespaces` is `from: All`, or `from: Selector` with a `selector`,
  as for an account. A hostname allows itself alone. One that starts with `*.` allows every name below the rest, at any
  depth, but not the rest itself: `*.team-a.example.com` allows `api.team-a.example.com` and
  `v2.api.team-a.example.com`, not `team-a.example.com`, so list both to give a team a subdomain and what is below it.
  Names ignore case.
- **A hostname is a `DNSRecord`'s `name`, or what a `WorkerRoute`'s `pattern` has before its path.** A name with a
  wildcard of its own needs an entry that covers every name it stands for: the record `*.team-a.example.com` and the
  route `*.team-a.example.com/*` need `*.team-a.example.com`, and the route `*team-a.example.com/*`, which also
  matches `not-team-a.example.com`, needs `*.example.com`.
- **Anything else reports reason `ZoneReferenceNotAllowed`, and kflare makes no Cloudflare call for it.** A Zone
  without `allowedReferences` allows no other namespace. The message says whether it is the namespace or the hostname
  that no entry allows.
- **A change takes effect straight away, both ways**, whether to the Zone's entries or to a namespace's labels.
- **A namespace that loses access stops managing its objects, and they stay in Cloudflare.** Deleting a resource there
  removes the resource and leaves its record or route, with a Warning Event that says so.
- **The hostname is checked on the object too, not only on the spec.** Before kflare changes or deletes a record or a
  route for a resource in another namespace, it reads the object the resource's status or claim label names, and
  leaves one whose hostname the Zone does not allow that namespace. Whoever may edit a resource may write its labels,
  and could otherwise point one at any record of the zone.
- **The Zone's account is asked about the Zone's namespace.** With `spec.allowedNamespaces` on the
  `CloudflareAccount`, a team's namespace needs only the Zone's entry, not the account's. A `Tunnel` or a
  `WorkerScript` that the team's record or route references is the team's own, in its namespace, and its account must
  allow that namespace as for any resource; it must also be the Zone's account.
- **Deleting the Zone waits for the records and routes it allows**, in every namespace, as it waits for those in its
  own: it reports `InUse` and names them. One it does not allow does not hold it back.
- **The selector trusts whoever may label namespaces**, as an account's does: match `kubernetes.io/metadata.name` to
  name namespaces.
- **Not covered:** a `DNSRecord`'s `tunnelRef` and a `WorkerRoute`'s `workerScriptRef` still name a resource in their
  own namespace, so a platform team's `Tunnel` cannot serve other namespaces' hostnames yet. With several
  installations, the installation that manages the record must also watch the Zone's namespace
  ([Scoping an installation](#scoping-an-installation)); otherwise the record reports `NotWatched`.

### One zone for several environments

Many companies keep dev and prod hostnames in one zone, such as `dev.example.com` in `example.com`, with kflare in
each environment's cluster. Cloudflare scopes a token's DNS, rules and settings permissions to a whole zone, never to
part of one ([API token permissions](https://developers.cloudflare.com/fundamentals/api/reference/permissions/)), so
the dev installation's token can change anything prod has in the zone. **Only a separate zone is a boundary**: a
subdomain delegated as a zone of its own, which Cloudflare offers on Enterprise plans
([Subdomain setup](https://developers.cloudflare.com/dns/zone-setups/subdomain-setup/setup/)), or another domain,
ideally in another Cloudflare account.

Until then, [`config/kyverno/shared-zone.yaml`](../config/kyverno/shared-zone.yaml), a policy for Kyverno 1.19 or
newer, keeps a cluster's own manifests to its part of the zone. Take it and [`rbac.yaml`](../config/kyverno/rbac.yaml)
from the release you run (the first release after 0.6.3 has them), and again when you upgrade: the policy names that
release's kinds, so a newer kind would go unchecked, and one the cluster lacks makes every Zone for a shared zone fail
the check. Set the cluster's values in its `matchConditions` and first variables:

```yaml
  matchConditions:
    # kflare's ServiceAccount: system:serviceaccount:<release namespace>:<release name>
    - name: not-kflare
      expression: request.userInfo.username != 'system:serviceaccount:kflare:kflare'
  variables:
    # The records and routes this cluster may have
    - name: hostnames
      expression: "['dev.example.com', '*.dev.example.com']"
    # The zones it has to itself
    - name: ownedZones
      expression: "['example.dev']"
    # The zones it shares, which it may only observe as a whole
    - name: sharedZones
      expression: "['example.com']"
```

```sh
version=<version>
for f in rbac.yaml shared-zone.yaml; do
  curl -fsSLO "https://raw.githubusercontent.com/JonathanGraniero/kflare/v$version/config/kyverno/$f"
done
# edit shared-zone.yaml's values, then:
kubectl apply -f rbac.yaml -f shared-zone.yaml
```

It checks every request to create or update a kflare resource, but kflare's own, and refuses:

- **A record or route outside the cluster's hostnames.** A `DNSRecord`'s name and a `WorkerRoute`'s hostname must be
  ones `hostnames` covers, matched as a Zone's `spec.allowedReferences` matches them
  ([Sharing a Zone with other namespaces](#sharing-a-zone-with-other-namespaces)). That refuses a relative name such
  as `api` or `@`, which Cloudflare expands within the zone, and a record at one of prod's names, which kflare would
  otherwise add to prod's record set there ([Adoption](../ARCHITECTURE.md#adoption-and-ownership)).
- **What changes a shared zone as a whole, unless it is observed.** A rule kind, `ManagedTransform` or `CustomHostname`
  whose Zone is for a zone in `sharedZones` needs `kflare.dev/management-policy: observe`
  ([Observing without writing](#observing-without-writing)). One whose Zone does not exist is refused, since the policy
  cannot tell which zone it is for: create the Zone first, or let your GitOps tool retry.
- **A Zone the cluster may not have.** Zones for `ownedZones` and `sharedZones` only, and one for a shared zone
  observed, without `kflare.dev/deletion-policy: delete`. An observed Zone serves the cluster's records and routes
  once it is `InSync`, so give it the zone's type and plan. A Zone for a shared zone is also refused while a resource
  in its namespace that is not observed names it: otherwise a Zone deleted and created again for the shared zone
  would put that resource's rule there.
- **A claim label that anyone but kflare adds or changes.** `kflare.dev/record-id` and the other claim labels name a
  resource's Cloudflare object, and kflare takes the object a label names, if its key is the spec's, as one the
  resource created: it changes it without the adoption annotation, and deletes it with the resource. kflare deletes no
  object whose key differs from the spec's for a label alone, but the policy keeps the labels kflare's to write. A
  person may keep a claim label or remove it. A tool that restores resources with their labels, such as Velero, needs
  its own condition in `matchConditions`.
- **A `kflare.dev/creating` that anyone but kflare adds or changes.** kflare records in it the key of the object a
  resource is creating, or for a settings kind the ID of the zone it is configuring, and a resource whose status
  records none acts on what it names: a `ManagedTransform` deleted before its first sync resets the zone the
  annotation names, whatever zone its Zone is for. A person may keep it or remove it, as with a claim label.

kflare's own requests skip the policy, so kflare keeps reconciling and removing its finalizers whatever the policy
would say of a resource. A resource that existed before the policy and breaks it is still reconciled, but a person's
changes to it are refused until it complies. Deleting a resource is never checked.

`rbac.yaml` lets Kyverno's admission controller get and list kflare's resources, which the policy reads to find a
resource's Zone and what names a Zone: its label, `rbac.kyverno.io/aggregate-to-admission-controller`, adds the rules
to Kyverno's ClusterRole. Without it, Kyverno refuses every rule and every Zone for a shared zone with
`permission denied`.

What the policy does not cover:

- **Anything that does not go through the cluster's API server.** The token can still change anything in the zone: a
  leaked token, Terraform or `curl` goes around the policy, and so does a kflare bug after admission. So does anyone
  who can read the token Secret, change the policy or stop Kyverno.
- **Kyverno while it is stopped.** Kyverno removes its webhooks when its admission controller is scaled to 0 or
  deleted, and checks nothing until it is back. While its pods are unreachable for another reason, the policy's
  `failurePolicy: Fail` refuses people's changes to kflare resources, and kflare's own go through. Run Kyverno's
  admission controller with several replicas.
- **The account's objects.** Workers, KV namespaces, R2 buckets, D1 databases, tunnels and IP lists belong to the
  account, not to a zone, so two installations with tokens for one account reach each other's. The policy covers
  only their claim labels: give each environment an account of its own.

Without Kyverno, a `ValidatingAdmissionPolicy` can do the checks that read no other resource: the hostnames, the claim
labels, `kflare.dev/creating`, and a Zone's own name and annotations. Finding a resource's Zone, and what names a
Zone, needs Kyverno's `resource.Get` and `resource.List`.

## Verifying a release

From v0.2.1, the release workflow signs the controller image and the chart with
[cosign](https://github.com/sigstore/cosign), keyless: Sigstore issues the signing certificate to kflare's release
workflow, for the tag it ran on, and records the signature in its public transparency log, so there is no key to
distribute. v0.1.0 and v0.2.0 are not signed.

Check both before you install a version. This needs cosign 2.6.5 or newer, and no login to `ghcr.io`:

```sh
version=<version>
identity="https://github.com/JonathanGraniero/kflare/.github/workflows/release.yml@refs/tags/v$version"
issuer=https://token.actions.githubusercontent.com
cosign verify "ghcr.io/jonathangraniero/kflare:$version" \
  --certificate-identity "$identity" --certificate-oidc-issuer "$issuer"
cosign verify "ghcr.io/jonathangraniero/charts/kflare:$version" \
  --certificate-identity "$identity" --certificate-oidc-issuer "$issuer"
```

cosign prints the digest it verified, as `docker-manifest-digest`. The image's is that of the image index, which
holds both platforms. To run exactly that image rather than whatever the tag points to later, set it as the chart's
`image.digest`:

```sh
digest="$(cosign verify "ghcr.io/jonathangraniero/kflare:$version" --certificate-identity "$identity" \
  --certificate-oidc-issuer "$issuer" | jq -r '.[0].critical.image."docker-manifest-digest"')"
helm install kflare oci://ghcr.io/jonathangraniero/charts/kflare --version "$version" \
  --namespace kflare --create-namespace --values kflare-values.yaml \
  --set image.digest="${digest:?the image did not verify}"
```

**SBOMs and provenance.** Each platform's image comes with an SPDX SBOM, which lists the Debian packages of the
distroless base and the Go modules in the binary, and SLSA provenance, which records how and from what it was built.
Both are stored in the image index, so its signature covers them:

```sh
docker buildx imagetools inspect "ghcr.io/jonathangraniero/kflare:$version" \
  --format '{{ json (index .SBOM "linux/amd64").SPDX }}'
docker buildx imagetools inspect "ghcr.io/jonathangraniero/kflare:$version" \
  --format '{{ json (index .Provenance "linux/amd64").SLSA }}'
```

The GitHub release has the same SBOMs as files, each with a Sigstore bundle to check it with:

```sh
cosign verify-blob "kflare-$version-linux-amd64.spdx.json" \
  --bundle "kflare-$version-linux-amd64.spdx.json.sigstore.json" \
  --certificate-identity "$identity" --certificate-oidc-issuer "$issuer"
```

**Admitting only signed images.** With Kyverno 1.19 or newer, this policy refuses a pod whose kflare image is not
signed by kflare's release workflow, and pins the pod to the digest it verified:

```yaml
apiVersion: policies.kyverno.io/v1
kind: ImageValidatingPolicy
metadata:
  name: kflare-signed
spec:
  validationActions: [Deny]
  matchConstraints:
    resourceRules:
      - apiGroups: [""]
        apiVersions: [v1]
        operations: [CREATE, UPDATE]
        resources: [pods]
  matchImageReferences:
    - glob: 'ghcr.io/jonathangraniero/kflare*'
  attestors:
    - name: kflare
      cosign:
        keyless:
          identities:
            - subjectRegExp: '^https://github\.com/JonathanGraniero/kflare/\.github/workflows/release\.yml@refs/tags/v'
              issuer: https://token.actions.githubusercontent.com
  validations:
    - expression: >-
        images.containers.map(image, verifyImageSignatures(image, [attestors.kflare])).all(e, e > 0)
      message: the kflare image is not signed by kflare's release workflow
```

The policy checks only the images its glob matches: for an install from a registry mirror, change the glob, and make
sure the mirror carries the signature too.

cosign 3 stores a signature as a Sigstore bundle, under the tag `sha256-<digest>` next to what it signs, rather than
in the older `.sig` format, so some tools need a setting to read it. Kyverno's `ClusterPolicy` `verifyImages` rules,
which Kyverno 1.19 deprecates, need `type: SigstoreBundle`. Sigstore's policy-controller (0.13 or newer) needs
`signatureFormat: bundle` on the authority. Flux (2.8 or newer) can check the chart itself: `verify` on its
`OCIRepository`, with `provider: cosign` and a `matchOIDCIdentity` entry whose `issuer` and `subject` regular
expressions match the issuer above and the policy's `subjectRegExp`.

## Running in production

### Scaling and resources

kflare runs one active controller. With leader election, the replica that holds the lease reconciles every resource,
and the others wait to take over within about 20 seconds if it goes: once the lease's 15 seconds have run out. **Replicas are standbys,
not capacity**: they add no reconcile capacity and do not make the leader's work go faster, at any count. For
throughput, see [Reconciles at once](#reconciles-at-once), under Cloudflare's rate limit whatever kflare does.

The chart's HorizontalPodAutoscaler is a way to hold those standbys. It keeps `autoscaling.minReplicas` (2)
replicas, so a default install has a standby at all times: it costs one idle pod, about 1m CPU and 9 MiB in use, and
100m and 64Mi in requests. Without one, reconciling waits for a new pod to start when the leader's goes. The
autoscaler adds a second standby, up to `autoscaling.maxReplicas` (3), while the pods' average CPU use is above
`autoscaling.targetCPUUtilizationPercentage` (80) percent of `resources.requests.cpu`. A standby uses almost no CPU,
so that average is the leader's use divided by the number of pods.

- **It needs the metrics API**, which metrics-server provides. Without it, `kubectl get hpa` shows the target as
  `<unknown>`, the Deployment keeps `autoscaling.minReplicas` replicas, and Argo CD reports the autoscaler Degraded
  (see [With Argo CD or Flux](#with-argo-cd-or-flux)).
- **The pods go on different nodes** where the cluster has them: while there can be more than one replica and
  `topologySpreadConstraints` is empty, the chart spreads them over nodes with `whenUnsatisfiable: ScheduleAnyway`,
  so that a node's loss does not take the standby with the leader, and a one-node cluster still runs both.
  `topologySpreadDefault: false` turns it off. A spread over zones (`topology.kubernetes.io/zone`) is yours to add,
  as in [Configuration](#configuration): many clusters have one zone, where a hard zone rule leaves a pod pending.
- **To run a single pod**, as a small or a test cluster may, set `autoscaling.minReplicas: 1`, or
  `autoscaling.enabled: false`, with which `replicaCount` (1) sets the replicas again: it is ignored while
  autoscaling is on.
- **Memory is left out by default.** The leader caches the Secrets it may use and a standby caches nothing, so
  on a cluster with many Secrets a memory target (`autoscaling.targetMemoryUtilizationPercentage`) adds standbys that
  stay, as the leader's memory does not go down when they start.
- **Tune it** with `autoscaling.behavior`, a HorizontalPodAutoscaler's [scaling behavior][hpa-behavior].
- **With Argo CD or Flux**, nothing fights the autoscaler: while it is on, the chart leaves `replicas` out of the
  Deployment.

[hpa-behavior]: https://kubernetes.io/docs/tasks/run-application/horizontal-pod-autoscale/#configurable-scaling-behavior

What the controller used in October 2026, measured with `hack/sizing`:

| What the leader was doing | CPU, mean | CPU, peak | Memory |
|---|---|---|---|
| Nothing: an empty cluster | 4m | 15m | 16 MiB |
| 1,000 Secrets of 4 KiB and 1,000 resources, each reconciled once a minute | 15m | 234m | 43 MiB |
| 5,000 Secrets of 4 KiB and 5,000 resources, each reconciled once a minute | 49m | 298m | 124 MiB |
| Creating those 5,000 resources at once: 500m to 750m for 40 seconds | 204m | 756m | 122 MiB |
| Taking over those 5,000 resources from a stopped leader: 1,100m for about 15 seconds | 85m | 1,102m | 115 MiB |
| 400 Secrets of 256 KiB (100 MiB, as Helm's release history can be) and 1,000 resources | 12m | 207m | 220 MiB |
| Waiting as a standby, in any of these | 0 to 1m | 14m | 9 MiB |

`hack/sizing` runs the controller image in Docker against an envtest API server, as a leader and a standby, and reads
what the kubelet reports, and so what the autoscaler sees, every 2 seconds: CPU, and memory as the working set. A peak
is the highest such sample. Its resources name a
`CloudflareAccount` that does not exist, so that each reconcile ends with `AccountNotFound` and is retried a minute
later, and none calls Cloudflare: Cloudflare's rate limit of 1,200 calls per five minutes keeps those to 4 a second,
while reconciles have no such bound. A resource that is `Ready` is reconciled again only when something changes, or
at each `driftCheckInterval`, so an installation whose resources are `Ready` uses less CPU than the table shows.

The chart's defaults follow from these numbers: requests of 100m CPU and 64Mi memory, and limits of 1 CPU and 512Mi
memory. Under those limits, the 100 MiB of Secrets with 5,000 resources took 281 MiB, and a takeover was done in
about 12 seconds, as without them.

- **CPU.** With 100m requested, an idle leader is at 4% of its request and one reconciling 5,000 resources a minute
  at about 50%, under the autoscaler's 80%. Bursts, such as creating many resources at once or taking over from a
  leader, last seconds to a minute, and the autoscaler waits 2 minutes above its target before it adds a replica
  (`autoscaling.behavior`). The limit of 1 CPU is above every burst but a takeover's peak of a few seconds, which it
  slows a little. Go sizes its threads from the limit: 2 under a limit of 1 CPU.
- **Memory** is mostly the cache of the Secrets the leader may use: those of the release namespace and
  `secretNamespaces`, of `watchNamespaces`, or the whole cluster's with `rbac.clusterWideSecrets`. The leader needs
  about 16 MiB, plus one and a half times the size of those Secrets as
  `kubectl get secrets -n <namespace> -o json | wc -c` counts them for each namespace (`-A` for the whole cluster),
  plus about 15 KiB for each kflare resource. Helm keeps each release's history in Secrets, often most of a cluster's,
  so a release namespace kept for kflare alone holds few. The 100 MiB of
  Secrets above came to 134 MiB that way, and the leader used 220 MiB of the 512Mi limit, which fits about 250 MiB of
  Secrets. For more, raise `resources.limits.memory` to at least a quarter above what the leader needs, and
  `resources.requests.memory` to what it needs, so that the scheduler places it on a node with that much free. The
  standbys use about 9 MiB but get the same requests.

#### Reconciles at once

Each controller reconciles one resource of its kind at a time by default, which suits most installations. A reconcile
that calls Cloudflare waits for the answers, though, and a kind's resources take turns across every account the
installation manages. So after a restart or a change of leader, when every resource is reconciled, an installation with
many accounts can take a while to get through them. To reconcile several resources of a kind at once:

```yaml
maxConcurrentReconciles: 8
```

How long reconciling every resource once took, measured with `hack/resync` in November 2026: the controller against an
envtest API server and a stand-in for Cloudflare's API that answers each call after 200 ms, with 1,000 `KVNamespace`s
in sync, spread over 20 `CloudflareAccount`s that each have an API token of their own, and the default
`cloudflareRateLimit`:

| At once | Time | Cloudflare calls a second |
|---|---|---|
| 1 | 3 min 24 s | 5 |
| 2 | 1 min 42 s | 10 |
| 4 | 51 s | 20 |
| 8 | 26 s | 40 |
| 16 | 13 s | 79 |

Each made the same 1,040 calls: a read of each namespace, and a token check and a read of each account. The controller
used 1.5 seconds of CPU for the whole resync one at a time, and under 1 second with more, and its memory peaked at 62 to
66 MiB whatever the setting: more at once do the same work in less time.

- **It shortens the wait for Cloudflare's answers, and nothing else.** A resync takes about the number of calls times
  the time Cloudflare takes to answer one, divided by the setting, here 1,040 × 200 ms ÷ the setting, but never less
  than each token's budget allows: every call still goes through its token's pacing (see
  [Cloudflare's API rate limit](#cloudflares-api-rate-limit)). With a single token, 300 resources took 1 min 31 s
  whatever the setting: its budget, 3 calls a second after a burst of 30, set the pace. Raise it when the installation
  manages many accounts with tokens of their own, or when Cloudflare answers slowly
  (`kflare_cloudflare_api_request_duration_seconds`), and `workqueue_depth` stays high for a kind after a restart
- **Some writes still go one at a time.** The rules of one zone and phase are written one at a time, whatever their
  kind, so that each goes where a fresh read of the ruleset puts it: many rules in one zone's phase gain nothing from
  the setting. Resources of a kind that find, adopt or create an object by the same key, in the same account or zone,
  also take turns, so that one creates it and the other reports the conflict
- **It costs Kubernetes API calls at a time.** Each reconcile reads from the controller's cache and writes the
  resource's status when it changes, so the setting multiplies the writes a resync sends the API server at once
- **Keep the pacing on.** With `cloudflareRateLimit: 0`, more at once reach Cloudflare's limit of 1,200 calls per five
  minutes sooner after a restart, and Cloudflare then refuses the token's calls for five minutes

### Monitoring

Every kflare resource reports a single `Ready` condition with a reason (see [Troubleshooting](#troubleshooting)), and
the `READY` column of `kubectl get` shows it. Each change of its status or reason is also recorded as an Event on the
resource, `Normal` when it turns True or the resource is paused and `Warning` when it turns False, so
`kubectl describe` shows the resource's history.

The controller serves controller-runtime's standard Prometheus metrics: `controller_runtime_reconcile_total`,
`controller_runtime_reconcile_errors_total` and `controller_runtime_reconcile_timeouts_total` (reconciles that ran
longer than `reconcileTimeout`), labelled by `controller`, `controller_runtime_reconcile_time_seconds`,
`workqueue_depth`, and the Go runtime's. Turn on `metrics.serviceMonitor.enabled` to have the Prometheus Operator scrape
them, or see [Datadog](#datadog) for its Agent. It also serves its own:

| Metric | What it counts |
|---|---|
| `kflare_cloudflare_api_requests_total{controller,method,code}` | Requests sent to Cloudflare, each retry among them, by HTTP status, or `code="error"` for one that got no response. A call kept back for the rate limit was never sent, so it does not count |
| `kflare_cloudflare_api_request_duration_seconds{controller,method}` | How long Cloudflare took to start answering, as a histogram. Time waiting for the rate limit does not count |
| `kflare_cloudflare_api_rate_limited_total{account}` | 429s from Cloudflare, for each `CloudflareAccount` using the token |
| `kflare_cloudflare_reconciles_deferred_total{account,reason}` | Reconciles put off because Cloudflare asked kflare to stop (`reason="hold"`), or because the token's budget was used up (`reason="budget"`). See [Cloudflare's API rate limit](#cloudflares-api-rate-limit) |
| `kflare_resources{kind,ready,reason}` | Resources by the status and reason of their `Ready` condition, as `kubectl get` shows them: `ready="Unknown"` with no reason for one no reconcile has reached. Only the leader serves it, so a sum across pods counts each resource once |
| `kflare_drift_corrections_total{kind}` | Writes made because Cloudflare differed from a spec that had not changed, so kflare undid a change made outside it (see [What each controller compares](../ARCHITECTURE.md#when-drift-is-detected)) |
| `kflare_account_token_expiry_timestamp_seconds{account}` | When each `CloudflareAccount`'s API token expires, in seconds since the Unix epoch, as Cloudflare last reported it (`status.tokenExpiresAt`); none for a token that never expires. Only the leader serves it |
| `kflare_conflicting_installations` | Other kflare installations whose scope overlaps this one's, on the leader; on a standby, 1 when the Lease it waits for is held by an installation with another scope. Above 0, see [Several installations in one cluster](#several-installations-in-one-cluster) |

`controller` is the name controller-runtime's metrics give the controller, the kind in lower case such as `dnsrecord`,
so the two can be read together. No label holds a resource's name, a zone ID or a URL, but `account`, the name of a
`CloudflareAccount`, of which there are few, so the number of series stays small: `kubectl get` finds the resources
behind a number.

The endpoint answers over HTTPS only, and to a bearer token allowed to `get` `/metrics`: a request gets 401 without a
token the API server accepts, and 403 with one that lacks the permission. The ServiceMonitor scrapes with Prometheus'
own ServiceAccount token. kube-prometheus-stack's Prometheus already has the permission; for another Prometheus, bind
its ServiceAccount to the chart's `kflare-metrics-reader` ClusterRole:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: prometheus-kflare-metrics-reader
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: kflare-metrics-reader
subjects:
  - kind: ServiceAccount
    name: prometheus          # your Prometheus' ServiceAccount
    namespace: monitoring
```

The ServiceMonitor reads that token with `bearerTokenFile`, which a Prometheus with
`arbitraryFSAccessThroughSMs.deny` refuses. To scrape by hand, with a token for a ServiceAccount bound to the role:

```sh
# The leader's pod: a standby serves the Go runtime's metrics, and no controller's.
leader=$(kubectl -n kflare get lease a634e97e.kflare.dev -o jsonpath='{.spec.holderIdentity}' | cut -d_ -f1)
kubectl -n kflare port-forward "pod/$leader" 8080 &
curl -k -H "Authorization: Bearer $(kubectl -n monitoring create token prometheus)" https://localhost:8080/metrics
```

A [scoped installation](#scoping-an-installation)'s Lease is named after its release, `<release>.kflare.dev`.

The controller's certificate is self-signed, and the ServiceMonitor skips verifying it, unless `metrics.certSecret`
names a Secret in the release namespace that holds one: `tls.crt` and `tls.key`, and `ca.crt` for the ServiceMonitor
to verify against. For example, from cert-manager, with an issuer whose Secrets carry `ca.crt` (a CA issuer does):

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: kflare-metrics
  namespace: kflare
spec:
  secretName: kflare-metrics-tls     # metrics.certSecret: kflare-metrics-tls
  dnsNames:
    - kflare-metrics.kflare.svc
  issuerRef:
    kind: ClusterIssuer
    name: my-ca-issuer
```

The controller reloads the certificate when it is renewed. `metrics.serviceMonitor.tlsConfig` replaces the
ServiceMonitor's TLS settings, for a CA kept elsewhere.

#### Alerts and a dashboard

The chart ships kflare's alerts as a Prometheus Operator PrometheusRule, and a Grafana dashboard as a ConfigMap, both
off by default. They read the series the ServiceMonitor scrapes, under its job (`<release>-metrics`), so they need
it too: without it, or with a scrape of your own under another job, `KflareDown` fires and the others cannot.

```yaml
metrics:
  serviceMonitor:
    enabled: true
  prometheusRule:
    enabled: true
    labels:
      release: prometheus       # match your Prometheus' ruleSelector
  grafanaDashboard:
    enabled: true
    namespace: monitoring       # for a sidecar that only looks in Grafana's namespace
```

The dashboard's ConfigMap carries the label `grafana_dashboard: "1"`, which the dashboard sidecar of
kube-prometheus-stack's Grafana loads; `metrics.grafanaDashboard.labels` sets another. It shows the resources by
`Ready` and reason, requests to Cloudflare by controller and status, rate limits, drift corrections, reconciles, errors
and time per controller, queue depth, the leader, and the manager's CPU and memory.

| Alert | Fires when | For | Severity |
|---|---|---|---|
| `KflareDown` | Prometheus has no kflare pod that is up | 5m | critical |
| `KflareReconcileErrors` | A controller's reconciles keep ending in errors, from Cloudflare or the Kubernetes API | 30m | warning |
| `KflareWorkqueueBacklog` | A controller's queue has not been empty | 1h | warning |
| `KflareCloudflareErrors` | Cloudflare answers a controller's requests with 5xx, or not at all | 30m | warning |
| `KflareRateLimited` | Cloudflare answered 429 to an account's API token in the last 15 minutes | | warning |
| `KflareResourcesNotReady` | Resources of a kind report `Ready=False` with one reason | 30m | warning |
| `KflareDriftCorrected` | kflare undid a change made outside it in the last hour | | info |
| `KflareTokenExpiresSoon` | An account's API token expires within 14 days, or has expired | | warning |

Each alert has a summary, a description and a `runbook_url` that links to what to do under
[When an alert fires](#when-an-alert-fires). To change one, set its `enabled`, `for` or `severity`:

```yaml
metrics:
  prometheusRule:
    alerts:
      KflareDriftCorrected:
        enabled: false
      KflareResourcesNotReady:
        for: 2h
```

For another expression, turn the alert off and write a rule of your own. Without the Prometheus Operator, this prints
the rules, for a Prometheus rule file:

```sh
helm template kflare oci://ghcr.io/jonathangraniero/charts/kflare --namespace kflare \
  --set metrics.prometheusRule.enabled=true --show-only templates/prometheusrule.yaml
```

What the alerts on kflare's own metrics tell apart:

- **Errors from Cloudflare that kflare retries** (5xx, network failures, timeouts): `KflareCloudflareErrors`.
  `controller_runtime_reconcile_errors_total`, which `KflareReconcileErrors` reads, rises too, but it also counts
  errors from the Kubernetes API, and does not tell them apart.
- **429s from Cloudflare**: `KflareRateLimited`. A rate limit counts as no error, since kflare waits it out, so it has
  its own alert. Reconciles deferred with `reason="budget"` are expected during a large change or after a restart. If
  they go on for hours, the account has more work than its budget: raise `cloudflareRateLimit` or lengthen
  `driftCheckInterval`. `sum(rate(kflare_cloudflare_api_requests_total[5m])) * 300` shows what kflare sends per five
  minutes, for all its tokens together.
- **Resources that are not `Ready`**: `KflareResourcesNotReady`. Errors kflare does not retry, such as a spec
  Cloudflare refuses or a missing token permission (`TerminalError`), and waits such as `AlreadyExists` or a parent
  that is not ready, do not count as reconcile errors. Its 30 minutes leave out what clears by itself, such as an
  `IPList` whose items Cloudflare is replacing.
- **Changes made outside kflare**: `KflareDriftCorrected`. Someone edits by hand what kflare manages, or another tool
  does. If it never stops, the two keep rewriting the same object. kflare finds such a change when it reconciles, so
  at each [drift check](#correcting-changes-made-outside-kflare), every hour by default.
- **An API token that expires soon**: `KflareTokenExpiresSoon`. Everything still works until the token expires, so its
  account stays `Ready`, and the alert gives the time a rotation needs. Once the token has expired, the account turns
  `READY=False` with `TokenExpired`, which `KflareResourcesNotReady` finds too.

The log is JSON by default, and each reconcile's lines name the resource's kind, namespace and name. Every response
from Cloudflare with an error status is logged with its `cfRay`, the ID Cloudflare support asks for. A 404, which kflare
expects when an object is gone, is logged only with the chart's `logging.level: debug`.

#### Datadog

The Datadog Agent does not read ServiceMonitors, and scrapes kflare only when told to. Its OpenMetrics check takes its
configuration from an annotation on the controller's pod, which the chart's `podAnnotations` sets. The Agent on the
pod's node then scrapes it, over HTTPS and with the Agent's own ServiceAccount token:

```yaml
podAnnotations:
  ad.datadoghq.com/manager.checks: |
    {
      "openmetrics": {
        "instances": [{
          "openmetrics_endpoint": "https://%%host%%:8080/metrics",
          "namespace": "kflare",
          "metrics": ["kflare_.*", "controller_runtime_.*", "workqueue_.*"],
          "tls_verify": false,
          "auth_token": {
            "reader": {"type": "file", "path": "/var/run/secrets/kubernetes.io/serviceaccount/token"},
            "writer": {"type": "header", "name": "Authorization", "value": "Bearer <TOKEN>"}
          }
        }]
      }
    }
```

`manager` is the name of the controller's container, `8080` is `metrics.port`, and `<TOKEN>` stays as written: the
Agent puts the token it read in its place. `tls_verify: false` is for the controller's self-signed certificate.

The Agent's ServiceAccount needs the same permission as a Prometheus', `get` on `/metrics`. An Agent installed with
Datadog's Helm chart already has it. To check yours, and to grant it if the answer is `no`, with the binding above and
the Agent's ServiceAccount as its subject:

```sh
kubectl auth can-i get /metrics --as=system:serviceaccount:datadog:datadog   # namespace:name of the Agent's ServiceAccount
```

`agent status`, run in the Agent's pod on the controller's node, lists the check as `openmetrics:kflare` with the number
of samples of its last run, or the error it got. With the chart's [NetworkPolicy](#network-access), list the Agent's
namespace in `networkPolicy.metricsFrom`.

Datadog names the metrics after the check's `namespace`, and changes the suffix of counters and histograms:

| In Prometheus | In Datadog |
|---|---|
| A gauge, such as `kflare_resources` | `kflare.kflare_resources` |
| A counter, such as `kflare_cloudflare_api_requests_total` | `kflare.kflare_cloudflare_api_requests.count`, the increase since the scrape before |
| A histogram, such as `kflare_cloudflare_api_request_duration_seconds` | `kflare.kflare_cloudflare_api_request_duration_seconds.bucket`, `.sum` and `.count` |

The labels become tags, next to those the Agent adds, such as `kube_namespace` and `pod_name`. So the alert on
resources that are not `Ready` becomes a monitor on `sum:kflare.kflare_resources{ready:false} by {kind,reason}`, and
the others follow the same way. Datadog bills each series as a custom metric: an idle controller serves about 950 with
the list above, half of them the buckets of the two `workqueue_*_duration_seconds` histograms for each kind, which
leaving `workqueue_.*` out of `metrics`, or naming the metrics you chart, takes away.

The Agent collects the controller's log like any container's when its log collection is on, and parses the JSON.

### Network access

The controller needs outbound HTTPS to `api.cloudflare.com` and access to the Kubernetes API server, and nothing
else; nothing connects to it but metrics scrapers and the kubelet's probes. Under a default-deny policy, turn on the
chart's NetworkPolicy, which allows just that:

```yaml
networkPolicy:
  enabled: true
  metricsFrom:                 # who may scrape the metrics port; empty allows any source
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: monitoring
```

It allows DNS to the cluster DNS (`networkPolicy.dns.to`: kube-system's pods labelled `k8s-app: kube-dns`), the API
server on ports 443 and 6443 at any address (`networkPolicy.apiServer.ports` and `.to`), and port 443 at any address
for Cloudflare, since a NetworkPolicy cannot select a hostname. Most CNIs apply a policy after translating the
`kubernetes` Service to the API server's own address and port, so `networkPolicy.apiServer.ports` must include the
port this lists, and `networkPolicy.apiServer.to`, if you narrow it, the addresses:

```sh
kubectl get endpointslices -n default -l kubernetes.io/service-name=kubernetes
```

The policy is off by default because one that misses the API server cuts the controller off, and that may not show
at once. The controller connects to the API server as it starts, sooner than a CNI applies a policy to a new pod, and
keeps that connection. To check the policy, connect from a pod under a copy of it, once the copy is in force:

```sh
kubectl -n kflare get networkpolicy kflare -o json \
  | jq '.metadata = {name: "kflare-probe"} | .spec.podSelector = {matchLabels: {run: "kflare-probe"}}' \
  | kubectl -n kflare apply -f -
kubectl -n kflare run kflare-probe --image=registry.k8s.io/e2e-test-images/agnhost:2.53 -- pause
kubectl -n kflare wait --for=condition=Ready pod/kflare-probe && sleep 10
kubectl -n kflare exec kflare-probe -- /agnhost connect kflare-metrics:8080 --timeout=5s  # TIMEOUT
kubectl -n kflare exec kflare-probe -- /agnhost connect kubernetes.default.svc:443 --timeout=5s
kubectl -n kflare exec kflare-probe -- /agnhost connect api.cloudflare.com:443 --timeout=5s
kubectl -n kflare delete pod/kflare-probe networkpolicy/kflare-probe
```

Each `connect` prints nothing when it gets through, and `TIMEOUT` when the policy blocks it. The first must time
out: the policy opens no egress to that port, so a connection there means the policy is not in force yet (wait and
retry) or the CNI does not enforce NetworkPolicies.

Behind an HTTP proxy, set the standard proxy variables with `extraEnv`. Both Cloudflare clients and the Kubernetes
client read them, so `NO_PROXY` must cover the API server, which the controller reaches at the `kubernetes` Service's
cluster IP:

```yaml
extraEnv:
  - name: HTTPS_PROXY
    value: http://proxy.internal.example:3128
  - name: NO_PROXY
    value: 10.96.0.0/12,.svc,.cluster.local   # your cluster's Service CIDR
```

With the NetworkPolicy on, add the proxy to `networkPolicy.extraEgress`, for example
`[{to: [{ipBlock: {cidr: 10.0.0.10/32}}], ports: [{port: 3128}]}]`.

A proxy that inspects TLS presents its own certificate for `api.cloudflare.com`, signed by your organization's CA.
The image trusts only the public roots, so every call to Cloudflare fails with
`x509: certificate signed by unknown authority` until the controller trusts that CA too. Put the CA's PEM bundle in a
ConfigMap (or a Secret) in kflare's namespace, and name it in `trustedCA`:

```sh
kubectl -n kflare create configmap corporate-ca --from-file=ca.crt=corporate-ca.pem
```

```yaml
trustedCA:
  configMap: corporate-ca   # or secret: <name>
  key: ca.crt
```

The chart mounts the bundle and sets `SSL_CERT_DIR`, so that the controller trusts the public roots and your CA. It
reads the bundle when it starts: restart it (`kubectl -n kflare rollout restart deployment/kflare`) after the
bundle changes. The connection to the Kubernetes API server uses the cluster's own CA and is not affected. For any
other file the controller needs, `extraVolumes` and `extraVolumeMounts` add volumes to the pod and mount them.

### Protecting objects that must outlive their manifests

These all delete the Cloudflare objects kflare created, as long as the controller runs: deleting a resource or its
namespace, deleting a CRD, and a GitOps tool pruning a resource that was removed from git. For anything you cannot
lose or recreate, annotate the resource `kflare.dev/deletion-policy: retain`, so that deleting it leaves the object in
Cloudflare:

- a `Zone` kflare created, since deleting a zone deletes every record in it
- a `KVNamespace` or `D1Database` holding data, since deleting one deletes its data
- an `R2Bucket` you want to keep (kflare never deletes objects in a bucket, but deletes an empty bucket)

Objects kflare adopted (`kflare.dev/adoption-policy`) are already kept when their resource is deleted.

To make keeping objects the rule for the whole cluster, set the chart's `defaultDeletionPolicy: retain`. Deleting
a resource then leaves the object it created in Cloudflare too, unless the resource is annotated
`kflare.dev/deletion-policy: delete`.

### Renaming a resource

Changing a resource's `metadata.name` makes a new resource and deletes the old one. Tools do it without being asked: a
kustomize `namePrefix` or `nameSuffix`, a Helm `fullnameOverride`, a cdk8s construct ID, moving a manifest to another
chart. kflare keeps the Cloudflare object through such a rename when the new resource is in the same namespace and its
spec still describes the same object:

| Kind | The new resource describes the same object when it has the same |
|---|---|
| `DNSRecord` | `zoneRef`'s zone, `name`, `type` and `content` (or `data`, or `tunnelRef`'s tunnel) |
| `WorkerRoute` | `zoneRef`'s zone and `pattern` |
| `CustomHostname` | `zoneRef`'s zone and `hostname` |
| `Tunnel`, `KVNamespace`, `D1Database`, `IPList`, `WorkerScript` | account and `name` (a KVNamespace's `title`) |
| `R2Bucket` | account, `name` and `jurisdiction` |
| `TunnelConfiguration` | `tunnelRef`'s tunnel |

What happens, in the order a GitOps tool that applies first and prunes afterwards does it (applying and deleting in one
step works the same way):

1. The new resource is created. It reports `Ready=False` with the kind's conflict reason (`NameConflict`,
   `TitleConflict`, `PatternConflict`, `HostnameConflict` or `TunnelAlreadyConfigured`) and changes nothing while the
   old one manages the object. Argo CD shows it Degraded and Flux as failed until the old resource is pruned
2. The old resource is deleted. Instead of deleting the object, kflare hands it to the new resource and records an Event
   with reason `HandedOff` on both. Nothing is written to Cloudflare: a DNS record keeps resolving and keeps its ID, a
   KV namespace or a D1 database keeps its data, a tunnel keeps its ID, token and connections
3. The new resource goes `Ready` within seconds, with the same ID in its status. A field that differs between the two
   manifests, such as a record's `ttl`, is then updated in place. A `WorkerScript` uploads its Worker once more, in
   place

A tool that deletes first keeps the object too. Argo CD prunes the old resource before it applies the new one, in
the same sync. So a resource that is deleted keeps the object kflare would delete with it for the rename grace period,
30 seconds by default, and records an Event with reason `AwaitingSuccessor`. When the new resource is created within
that time, the old one hands it the object at once, as in step 2. With no new resource, the object is deleted when the
time is over: every deletion that deletes an object takes that much longer, and `kubectl delete` waits for it. Set the
chart's `renameGracePeriod` to wait longer, for a tool that takes longer between the two, or to `0s` to delete at
once, where every tool applies first. Moving a resource from one Argo CD Application to another is two syncs, which
may be further apart than that: sync the Application that gets the resource first.

The new resource owns the object as the old one did: an object kflare created is deleted with it, and one the old
resource adopted is kept. The old resource's `kflare.dev/deletion-policy` does not stop the hand-off, `delete` included;
from then on the new resource's own annotation counts, so keep `kflare.dev/deletion-policy: retain` in the manifest if
it was there. The new resource needs no adoption policy.

Resources that reference each other can be renamed in one change, such as a Tunnel with its TunnelConfiguration and the
DNSRecords that point at it: kflare deletes them in the order they depend on each other, and each object goes to its new
resource. Two things to know about a Tunnel:

- cloudflared's Deployment mounts the Secret that `spec.credentialsSecretRef` names. Kubernetes deletes the old Tunnel's
  Secret with it, and the new Tunnel then writes its own, with the same token. Running pods keep working; a pod that
  starts in between waits for the Secret. Under a new Secret name there is no such moment
- a renamed Tunnel is `Ready` only once the old one is gone, and the old one waits for everything that references it.
  Rename the resources that reference it in the same change, or point them at the new Tunnel first

If several new resources describe the object, the oldest gets it and the others keep reporting the conflict.

kflare deletes and recreates the object, as before, when the rename also changes what the table lists, or moves the
resource to another namespace. And three kinds are not handed off:

- a **`Zone`** kflare created deletes its zone, and every record in it, once nothing references it: a renamed `Zone`
  reports `AlreadyExists` and does not take the zone over
- a **`ManagedTransform`** turns the zone's managed transforms off when it is deleted, and the new one turns them back
  on
- **rules** (`WAFCustomRule`, `RateLimitRule`, `TransformRule`, `RedirectRule`, `CacheRule`, `ConfigurationRule`,
  `OriginRule`) need nothing: the new resource writes its rule before the old one's is deleted. A `ManagedRuleset`
  is the exception among them: a zone deploys a managed ruleset once, so the new one reports `RulesetConflict` until
  the old one's deployment is deleted, and deploys its own on its next retry, up to a minute later

For a `Zone`, a `ManagedTransform`, a move to another namespace, and any kind with a release before this one, rename
in three steps:

1. Annotate the old resource `kflare.dev/deletion-policy: retain` and let it sync
2. Rename it, with `kflare.dev/adoption-policy: adopt` on the new resource, and let the old resource be pruned: its
   object stays, and the new resource adopts it
3. Take the adoption policy out of the manifest again, so that a fresh install of the same manifests does not adopt an
   object it finds. An adopted object is kept when its resource is deleted: annotate the new resource
   `kflare.dev/deletion-policy: delete` if kflare should delete it as before

See [Renaming a resource](../ARCHITECTURE.md#renaming-a-resource) for the rules.

### Pausing a resource

To stop kflare from changing one resource's Cloudflare object for a while, for example during an incident, while
someone fixes a record or a rule in the dashboard, or during a migration that changes an object by hand, annotate the
resource:

```sh
kubectl annotate dnsrecord my-record -n my-namespace kflare.dev/paused=true
```

kflare then makes no Cloudflare call for it: it neither reverts changes made in Cloudflare nor applies changes to the
spec. `kubectl describe` shows the `Ready` condition with the reason `Paused`, and an Event records the pause.
`Ready` keeps its status, so pausing a resource sets off no alert on `Ready` being `False`, and the resources that use
a paused one, such as a paused Zone's records, carry on. Pausing a Zone or an account does not pause them.

To resume, remove the annotation:

```sh
kubectl annotate dnsrecord my-record -n my-namespace kflare.dev/paused-
```

kflare reconciles the resource straight away and applies its spec, which reverts a change made in Cloudflare while it
was paused: to keep such a change, put it in the spec first. Deleting a paused resource changes nothing in Cloudflare
either: the resource keeps its finalizer until the annotation is removed, so `kubectl delete` waits for that (pass
`--wait=false` not to). See [Pausing a resource](../ARCHITECTURE.md#pausing-a-resource) for the details.

### Observing without writing

kflare can watch a Cloudflare object and only report how it differs from a resource's spec, without creating,
changing or deleting anything (the kinds that support it are below). Annotate the resource:

```yaml
metadata:
  annotations:
    kflare.dev/management-policy: observe
```

kflare finds the object as `kflare.dev/adoption-policy: adopt` does, by its name, records its ID in status, and
reports one of:

| `Ready` | Reason | Meaning |
|---|---|---|
| `True` | `InSync` | The object matches the spec |
| `False` | `DriftDetected` | The object differs; the message names the spec fields, never their values |
| `False` | `NotFound` | Cloudflare holds no such object. kflare creates none |

kflare reads an observed resource's object again at the
[drift check interval](#correcting-changes-made-outside-kflare), and when its manifest changes. Without an interval,
it reads one that reports `DriftDetected` or `NotFound` again every minute, and one that is `InSync` not at all: set
an interval for more than a few hundred observed resources, since a read every minute for each spends the API
token's budget. Deleting an observed resource leaves its object in Cloudflare, whatever its deletion policy.

An observed Zone whose zone differs from its spec still serves the records kflare observes. A record kflare manages
waits (`ZoneNotReady`) until its Zone is `InSync` or managed. A DNSRecord whose `tunnelRef` names an observed Tunnel
is observed once that Tunnel is `InSync`. Every kind can be observed but `WorkerScript`, which reports
`ObserveNotSupported`, and kflare makes no Cloudflare call for it. A rule kind's resource observes a rule kflare did
not create once the annotation `kflare.dev/rule-id` names the rule's ID (the dashboard shows it, as does
`GET /zones/{zone_id}/rulesets/phases/{phase}/entrypoint`). Switching it to `manage` waits, with `AlreadyExists`,
until that rule is deleted: Cloudflare does not let a rule change hands in place. An observed settings resource never
configures its zone's settings, and does not keep a managed one from configuring them.

**Moving to kflare** from the dashboard, Terraform or another tool, without a manifest's mistake reaching production:

1. Write the manifests with the annotation, and apply them
2. Read the differences: `kubectl get kflare -A`, and `kubectl describe` for the fields
3. Fix the manifests until every resource is `InSync`
4. Remove the annotation, or set it to `manage`. kflare then manages the object as one it adopted, with no
   `adoption-policy` needed: it changes nothing while the object matches, corrects it from then on, and keeps it when
   the resource is deleted unless `kflare.dev/deletion-policy: delete` says otherwise. If another resource already
   manages the object, this one reports its kind's conflict reason, such as `NameConflict`, and leaves it alone,
   when deleted too. Switch a Zone before its records: a managed record waits for a Zone that still reports
   `DriftDetected`

**Auditing** that Cloudflare matches git: install a release with `observeOnly: true`. It observes every resource,
whatever its annotation says, and never writes to Cloudflare, so its API token needs only the read permissions of the
kinds it observes: Read where [step 1](#1-create-a-cloudflare-api-token) says Edit (no live run has used such a token
yet). Do not point it at resources another release manages: give it its own namespaces or labels
([Scoping an installation](#scoping-an-installation)), since both would write the same status.

### Moving to a new cluster

kflare keeps its record of what it owns in the cluster: the object's ID in the resource's status, and for some kinds
a claim label (see [Adoption and ownership](../ARCHITECTURE.md#adoption-and-ownership)). Rules are the exception: kflare
finds a rule by a ref stored in Cloudflare and derived from the resource's kind, namespace and name. Applied in a new
cluster, the same manifests carry no such record, so each resource whose object exists reports `AlreadyExists` and
changes nothing, while rules find their rules and carry on. To move kflare's resources to a new cluster:

1. **Stop the old installation**: uninstall it, or scale `deployment/kflare` to zero replicas and keep your GitOps tool
   from scaling it back. Two installations must never manage the same objects; for rules, both would find the same
   rule by its ref and keep rewriting it. To move only some resources, or to keep a way back, pause the old cluster's
   resources that move instead (`kflare.dev/paused: "true"`, see [Pausing a resource](#pausing-a-resource)): the old
   installation leaves them alone and goes on managing the rest. To move back, pause the new cluster's resources
   first, then unpause the old ones.
2. **In the new cluster, annotate the resources whose objects exist** with
   `kflare.dev/adoption-policy: adopt-or-create` (rules need nothing) and apply them. Each adopts its object and
   corrects it to the spec, which is what it already holds.
3. **Adopted objects are kept when their resource is deleted.** To have kflare delete an object with its resource, as
   it would have before the move, annotate the resource `kflare.dev/deletion-policy: delete`.
4. **Retire the old cluster.** Deleting the cluster leaves the Cloudflare objects alone. To keep the cluster, remove
   the finalizers from the old kflare resources by hand (see [Uninstalling](#uninstalling)), which also leaves the
   objects in place; never delete them while the old controller still runs, unless they are paused.

This procedure follows from the adoption rules above, but has not been run end to end yet: try it with a test zone
first.

## Upgrading

```sh
helm upgrade kflare oci://ghcr.io/jonathangraniero/charts/kflare --version <new-version> -n kflare \
  --values kflare-values.yaml
```

With Argo CD or Flux, change `targetRevision` or the `OCIRepository`'s tag in git instead.

An installation keeps the namespace it was installed in, such as `kflare-system`, which earlier releases' docs used:
`helm upgrade -n kflare-system` works as before, and kflare may use the Secrets of its release namespace whichever it
is.

The CRDs are part of the chart's templates, so `helm upgrade` upgrades them too. (Helm's `crds/` directory
would only install them once.) To manage CRDs yourself, for example through GitOps with a separate sync
wave, set `crds.enabled=false` and apply `config/crd/bases` from the matching release first.

kflare's API is `v1alpha1`: a minor release can change fields, so read its notes before upgrading, while a patch
release needs no change ([Versioning and support](versioning.md)). A change to a CRD that a manifest written for the
release before may not fit is listed under "Breaking changes" in the notes, with how to upgrade. Each release is
tested upgrading from the one before: CI installs that release's chart with a resource of each kind, upgrades it to
the new chart, and checks that every resource is kept, still applies, and is reconciled again. So to skip a minor
release, read its notes too.

## Uninstalling

Order matters, because kflare's finalizers need the controller running to clean up:

1. **Delete your kflare resources while the controller is still running.** Each one deletes the Cloudflare
   object it created, and keeps one it adopted or one annotated `retain`. The order does not matter: Zones
   wait for their records, routes, rules and managed transforms, Tunnels for their configurations and the
   records that point at them, KV namespaces and R2 buckets for the Workers bound to them, IP lists for the
   rules that use them, accounts until nothing uses them, and token Secrets until no account uses them. An R2
   bucket that still holds objects is not deleted: empty it, or annotate the R2Bucket `retain`.

   ```sh
   kubectl delete zones.kflare.dev,dnsrecords.kflare.dev,workerroutes.kflare.dev,customhostnames.kflare.dev,wafcustomrules.kflare.dev,ratelimitrules.kflare.dev,managedrulesets.kflare.dev,transformrules.kflare.dev,redirectrules.kflare.dev,cacherules.kflare.dev,configurationrules.kflare.dev,originrules.kflare.dev,managedtransforms.kflare.dev,iplists.kflare.dev,tunnels.kflare.dev,tunnelconfigurations.kflare.dev,workerscripts.kflare.dev,kvnamespaces.kflare.dev,r2buckets.kflare.dev,d1databases.kflare.dev --all -A
   kubectl delete cloudflareaccounts.kflare.dev --all
   ```

   With Argo CD or Flux, remove the resources from git and let the tool delete them, or delete their applications
   with cascading deletion.

2. **Uninstall the release.**

   ```sh
   helm uninstall kflare -n kflare
   ```

   With Argo CD or Flux, delete the kflare `Application` or `HelmRelease` instead.

   The CRDs stay (`helm.sh/resource-policy: keep`). Deleting a CRD deletes every resource of that kind,
   which, while a controller runs, deletes the matching Cloudflare objects.

3. **Remove the CRDs**, once no kflare resources are left:

   ```sh
   kubectl get crd -o name | grep '\.kflare\.dev$' | xargs kubectl delete
   ```

If the controller is already gone and resources are stuck in `Terminating`, remove the finalizer by hand.
Their Cloudflare objects are then left in place.

```sh
kubectl patch <kind>.kflare.dev <name> -n <namespace> --type=merge -p '{"metadata":{"finalizers":null}}'
```

## Troubleshooting

Every kflare resource reports a single `Ready` condition. Start with:

```sh
kubectl get <kind>.kflare.dev -A                      # READY column
kubectl describe <kind>.kflare.dev <name> -n <ns>     # condition reason and message; Events of Ready changes
kubectl -n kflare logs -l app.kubernetes.io/name=kflare --prefix --tail=-1   # the log (JSON) of every controller pod
```

| Reason | Meaning | What to do |
|---|---|---|
| `Synced`, `Validated` | In sync with Cloudflare | Nothing |
| `Paused` | The resource is annotated `kflare.dev/paused: "true"`: kflare leaves it and its Cloudflare object alone, and a deleted one keeps its finalizer. `Ready` keeps the status it had | Remove the annotation to resume (see [Pausing a resource](#pausing-a-resource)) |
| `TerminalError` | Cloudflare rejected the request (4xx): bad input or missing permission | Read the message, fix the spec or token; kflare retries on the next change. For Cloudflare support, the message ends in the ID of the first response that failed this way: `(cf-ray <id>)` |
| `APIError` | Transient failure (5xx, network, timeout) | Retried automatically with back-off. A message ending in `(reconciliation timeout)`: the reconcile ran longer than `reconcileTimeout`. One ending in `(cf-ray <id>)` gives the first failure's ID, and the log each attempt's; `Zone`, `TunnelConfiguration` and `WorkerScript`, and a `CloudflareAccount`'s read of its account, show a 5xx's only in the log |
| `RateLimited` | The resource has work to do, but its API token's budget is used up, or Cloudflare asked kflare to stop | Nothing: kflare carries on by itself. If it lasts, see [Cloudflare's API rate limit](#cloudflares-api-rate-limit) |
| `AccountNotFound`, `AccountNotReady` | The referenced `CloudflareAccount` is missing or not `Ready` | Check the account's own condition |
| `AccountNotAllowed` | The `CloudflareAccount`'s `spec.allowedNamespaces` leaves out the resource's namespace | Move the resource, or have a cluster administrator [allow the namespace](#limiting-which-namespaces-may-use-an-account) |
| `ZoneReferenceNotAllowed` | The resource's `zoneRef` names a `Zone` in another namespace whose `spec.allowedReferences` does not allow the resource's namespace, or its hostname. A resource being deleted then leaves its Cloudflare object, with a Warning Event | The message says which. Have the Zone's owner [allow the namespace and the hostname](#sharing-a-zone-with-other-namespaces), or change the resource |
| `SecretNamespaceNotAllowed` | A Secret the resource uses is in a namespace where its installation may not use Secrets: a `CloudflareAccount`'s token Secret, a `Tunnel`'s (in its own namespace) or a `WorkerScript`'s secret bindings (likewise). kflare makes no Cloudflare call for it | The message names the namespace: list it in the chart's `secretNamespaces` (see [Security model](#security-model)), or move the Secret or the resource |
| `NotWatched` | The resource's `CloudflareAccount`, or a resource it references, is outside what its installation watches: the account's token Secret is in a namespace it does not watch, or labels do not match its `watchSelector`. A resource being deleted then leaves its Cloudflare object, with a Warning Event | The message says which, and why: list the namespace in `watchNamespaces`, or label the resource (see [Scoping an installation](#scoping-an-installation)) |
| `InvalidAllowedNamespaces` | A `CloudflareAccount`'s `spec.allowedNamespaces.selector` is invalid, such as `In` with no values. Until it is fixed, it allows no namespace | Fix the selector |
| `SecretNotFound`, `TokenKeyMissing`, `InvalidToken` | The token Secret is missing, lacks the key, or is empty | Fix the Secret; the account re-validates immediately |
| `TokenExpired` | Cloudflare reports the account's API token as expired, at the time the message gives | Put a new token in the Secret, which kflare re-validates at once, or extend the token's expiry in Cloudflare, which shows at the next check (`tokenCheckInterval`) |
| `TokenDisabled` | Cloudflare reports the account's API token as disabled | Enable it again in Cloudflare, which shows at the next check (`tokenCheckInterval`), or put a new token in the Secret |
| `ZoneNotFound`, `ZoneNotReady`, `TunnelNotFound`, `TunnelNotReady` | The referenced parent is missing or not ready | Check the parent resource |
| `TunnelAlreadyConfigured` | Another `TunnelConfiguration` owns this tunnel | Keep one configuration per tunnel |
| `AlreadyConfigured` | Another resource of the kind, in any namespace, configures the same Cloudflare zone's settings | Keep one per zone; kflare checks again every minute, and when the other is deleted |
| `CredentialsSecretConflict` | A Secret with the tunnel's `credentialsSecretRef` name exists and kflare does not own it | Delete it or pick another name |
| `AlreadyExists` | The Cloudflare object the resource names (a zone, record, tunnel, Worker, bucket, ...) exists and kflare did not create it, or not this installation: the message then names the `CloudflareAccount` through which another installation may manage it | Annotate the resource `kflare.dev/adoption-policy: adopt` to manage it, or pick another name. Leave an object another installation manages to it: adopting it would have both manage it |
| `AlreadyExists` (DNSRecord, with an adoption policy) | The record is proxied and the resource's `proxied` is unset, which means DNS only: adopting it would turn its proxy off | Set `spec.proxied` to `true` to keep the record proxied, or to `false` to turn its proxy off |
| `NotFound` | The resource's adoption policy is `adopt` and there is nothing to adopt | Check the name, or use `adopt-or-create` to create one |
| `InvalidAdoptionPolicy` | `kflare.dev/adoption-policy` holds a value other than `adopt` and `adopt-or-create` | Fix or remove the annotation |
| `DriftDetected` | kflare only observes the resource, and its Cloudflare object differs from the spec in the fields the message names | Change the manifest, or the object, until they match ([Observing without writing](#observing-without-writing)) |
| `NotFound` (an observed resource) | kflare only observes the resource, and Cloudflare holds no object with its name | Check the name; an observed resource creates nothing |
| `ObserveNotSupported` | kflare only observes the resource, by its `kflare.dev/management-policy` annotation or the chart's `observeOnly`, and cannot observe its kind yet: `WorkerScript`. It makes no Cloudflare call for it | Remove the annotation to manage the resource, or leave it until the kind is supported |
| `InvalidManagementPolicy` | `kflare.dev/management-policy` holds a value other than `observe` and `manage`. kflare makes no Cloudflare call for the resource, and does not finish deleting it | Fix or remove the annotation |
| `PatternConflict` | Another `WorkerRoute` already manages a route with this pattern in the same Cloudflare zone | Keep one WorkerRoute per pattern. After a rename, the new resource reports it until the old one is deleted ([Renaming a resource](#renaming-a-resource)) |
| `TerminalError` (WorkerRoute) | A message with `Route pattern must include zone name` (10022): the pattern's hostname is not in the referenced zone | Fix `spec.pattern` or `spec.zoneRef` |
| `PendingValidation` | A `CustomHostname`'s hostname or certificate is not active yet: Cloudflare waits for its owner to prove control of the hostname and to let the certificate authority validate it. The message names each record, and `status.cloudflareMetadata` holds them: `ownershipVerification` (a TXT record `_cf-custom-hostname.<hostname>`, not needed once the hostname is a CNAME to the zone), or `ownershipVerificationHTTP` (a token at a URL of the hostname), and `sslValidationRecords` (a TXT record `_acme-challenge.<hostname>` with `ssl.method: txt`, or a token at a URL with `http`). A renewal may ask for new ones. The message opens with both statuses: `hostname pending, certificate active` is a certificate issued ahead of its hostname. When it says the hostname is proxied on another Cloudflare zone, Cloudflare reported that no ownership record or token can activate it | Have the hostname's owner create the records in their DNS (and point the hostname at the zone with a CNAME). A hostname proxied on another Cloudflare zone activates only once its DNS record there points to the SaaS zone: change it when you are ready to move its traffic, which the certificate, if already active, is ready for. kflare reads the hostname again every 5 minutes, and is `Ready` once Cloudflare reports both active. `verificationErrors` and `sslValidationErrors` say what Cloudflare found so far |
| `ValidationFailed` | Cloudflare gave up on a `CustomHostname`: the hostname is blocked, or moved (it no longer points at the zone), or the certificate's validation, issuance or deployment timed out, or it expired. The message gives Cloudflare's errors | Fix what they report (a missing or wrong TXT record, a CAA record that forbids the certificate authority, a CNAME that points elsewhere; a blocked hostname needs Cloudflare's support), then request the certificate again: change `spec.ssl`, for example its `method`, or delete and recreate the resource, which needs new records |
| `HostnameConflict` | Another `CustomHostname` already manages a custom hostname with this hostname in the same Cloudflare zone | Keep one CustomHostname per hostname. After a rename, the new resource reports it until the old one is deleted ([Renaming a resource](#renaming-a-resource)) |
| `TerminalError` (CustomHostname) | Cloudflare refused the custom hostname, for example because the zone does not have Cloudflare for SaaS or a fallback origin, its quota of custom hostnames is used, `customOriginServer` has no proxied A, AAAA or CNAME record in the zone, or `customOriginSNI` needs an entitlement the zone lacks or names a host Cloudflare does not take (a subdomain of the zone, the custom origin's name, or the hostname or a subdomain of it) | Read the message; enable Cloudflare for SaaS and set the zone's fallback origin, or fix the spec |
| `WorkerScriptNotFound`, `WorkerScriptNotReady`, `AccountMismatch` | The route's WorkerScript is missing, not uploaded yet, or in a different account than the zone | Check the WorkerScript; it must use the zone's account |
| `AccountMismatch` (DNSRecord) | The Tunnel the record's `tunnelRef` names uses another `CloudflareAccount` than the record's Zone | Use the zone's account for the Tunnel: Cloudflare routes a tunnel's traffic only for DNS records in the tunnel's account |
| `TitleConflict` | Another `KVNamespace` already manages a namespace with this title | Keep one KVNamespace per title. After a rename, the new resource reports it until the old one is deleted ([Renaming a resource](#renaming-a-resource)) |
| `KVNamespaceNotFound`, `KVNamespaceNotReady` | A WorkerScript's `kvNamespaceRef` names a missing or not-yet-ready KVNamespace | Check the KVNamespace; it must use the Worker's account |
| `NameConflict` | Another `R2Bucket` already manages a bucket with this name in the same Cloudflare account and jurisdiction, another `IPList` a list with this name, another `D1Database` a database with this name, or the account has a list of another kind with this name | Keep one R2Bucket per bucket, one IPList per list and one D1Database per database; list names are unique across list kinds. After a rename, the new resource reports it until the old one is deleted ([Renaming a resource](#renaming-a-resource)) |
| `R2BucketNotFound`, `R2BucketNotReady` | A WorkerScript's `r2BucketRef` names a missing or not-yet-ready R2Bucket | Check the R2Bucket; it must use the Worker's account |
| `ScriptConfigMapNotFound`, `ScriptKeyMissing` | A WorkerScript's `scriptConfigMapRef` names a missing ConfigMap, or a key that is missing or empty in it | Fix the ConfigMap or the reference |
| `BindingSecretNotFound`, `BindingSecretKeyMissing` | A WorkerScript binding's `secretKeyRef` names a missing Secret, or a key that is missing or empty in it | Fix the Secret or the reference |
| `BindingSecretNotAllowed` | A WorkerScript binding's `secretKeyRef` names a `CloudflareAccount`'s token Secret: one an account's `spec.tokenSecretRef` names, or one that still carries `kflare.dev/token-protection`. A Worker's code can hand out what it binds, so kflare neither reads the Secret for the binding nor uploads the Worker | Keep the binding's value in a Secret of its own. A Worker that calls Cloudflare's API gets a token of its own, with only the permissions it needs |
| `ReplacingItems` | Cloudflare is replacing an `IPList`'s items in the background | Nothing: kflare checks again every 2 seconds |
| `RulesetConflict` | Another rule in the zone already deploys the `ManagedRuleset`'s managed ruleset: another ManagedRuleset, or a rule made in the dashboard or the API | Keep one ManagedRuleset per ruleset and zone, or delete the other rule; kflare checks again every minute |
| `ListInUse` | A deleted `IPList`'s list is still used by a rule, and Cloudflare does not delete it until no rule does | Remove the `$name` from the rules that use it (a kflare rule's goes with its resource), or annotate the IPList `kflare.dev/deletion-policy: retain` to keep the list |
| `BucketNotEmpty` | A deleted `R2Bucket`'s bucket still holds objects; kflare does not delete them | Empty the bucket, or annotate the R2Bucket `kflare.dev/deletion-policy: retain` to keep it |
| `InUse` | A `CloudflareAccount`, `Zone`, `Tunnel`, `KVNamespace` or `R2Bucket` being deleted is still referenced | Delete the resources listed in the message |

### When an alert fires

What to do for each of the chart's alerts (see [Alerts and a dashboard](#alerts-and-a-dashboard)). Their
`runbook_url` links here. The commands are for a release named `kflare` in the namespace `kflare`, as the alerts'
labels are for yours.

#### KflareDown

Prometheus scrapes no kflare pod that is up. `kubectl -n kflare get pods` shows whether the pods run: for one that
does not, `kubectl -n kflare describe pod <pod>` and `kubectl -n kflare logs <pod> --previous` say why. If they run,
the scrape fails: Prometheus' Targets page gives the error. A 403 means Prometheus' ServiceAccount is not bound
to the `kflare-metrics-reader` ClusterRole, and a connection that times out can be the chart's NetworkPolicy, which
lets in only the sources `networkPolicy.metricsFrom` lists (see [Monitoring](#monitoring)).

#### KflareReconcileErrors

A controller's reconciles keep ending in errors kflare retries. The controller's log names each resource and its
error:

```sh
kubectl -n kflare logs -l app.kubernetes.io/name=kflare --tail=-1 | grep '"level":"error"'
```

With `KflareCloudflareErrors` firing too, the errors are Cloudflare's. Without it, they are the Kubernetes API's, such
as a permission the controller lacks after a change to its RBAC, or a webhook that refuses its writes.

#### KflareWorkqueueBacklog

A controller has had resources waiting for an hour: it reconciles more slowly than resources change. Look for slow
answers from Cloudflare (`kflare_cloudflare_api_request_duration_seconds`) and reconciles that time out, and see
[Reconciles at once](#reconciles-at-once) for `maxConcurrentReconciles`. It is not the rate limit: a reconcile kflare
keeps back for [Cloudflare's rate limit](#cloudflares-api-rate-limit) leaves the queue and comes back later, so a
restart paced over many minutes does not fire this alert. Resources that wait that way and were not `Ready` report
`RateLimited`.

#### KflareCloudflareErrors

Cloudflare answers with a 5xx, or kflare gets no answer. Check [Cloudflare's status](https://www.cloudflarestatus.com),
then the path from the pod to `api.cloudflare.com`: a proxy, a firewall or a NetworkPolicy (see
[Network access](#network-access)). kflare retries by itself, and resources that were `Ready` stay `Ready`. For
Cloudflare support, the log has each failed response's `cfRay`.

#### KflareRateLimited

Cloudflare answered 429 to an account's API token, and refuses every call with it for about five minutes. kflare
waits and carries on by itself. It keeps to three quarters of the limit, so something else spent the rest: another
tool or installation using the same token, or the same user's other tokens and dashboard use. Give kflare a token of
its own, or lower `cloudflareRateLimit` to leave the others room (see
[Cloudflare's API rate limit](#cloudflares-api-rate-limit)).

#### KflareResourcesNotReady

Resources have reported `Ready=False` for 30 minutes. The alert names the kind and the reason:
`kubectl get <kind>.kflare.dev -A` lists them, `kubectl describe` shows each message, and the table above says what
to do for the reason.

#### KflareDriftCorrected

kflare found an object in Cloudflare that differed from its spec, and wrote the spec back. Someone changed it in the
dashboard, or another tool manages the same object. Cloudflare's audit log shows who. If the change was right, put it
in the spec. To hold a resource while a change made by hand is needed, annotate it `kflare.dev/paused: "true"` (see
[Pausing a resource](#pausing-a-resource)). An alert that keeps firing for one kind means two tools rewrite the same
objects: take them out of one.

#### KflareTokenExpiresSoon

An account's API token expires within 14 days, at the time `kubectl get cloudflareaccount` shows. Extend its expiry
in Cloudflare, or create a new token with the same permissions and put it in the account's Secret, which kflare
validates at once. After the expiry, the account reports `TokenExpired` and kflare can do nothing for its resources.
