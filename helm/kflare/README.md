# kflare Helm chart

Installs [kflare](https://github.com/JonathanGraniero/kflare), a Kubernetes operator that manages Cloudflare through
custom resources: zones, DNS records, tunnels, Workers and their storage (KV, R2, D1), WAF rules and the Rules
products. kflare is an alpha: its API is `v1alpha1`.

```sh
helm install kflare oci://ghcr.io/jonathangraniero/charts/kflare \
  --version <version> --namespace kflare --create-namespace
```

Requires Kubernetes 1.34 or newer and Helm 3.8 or newer. Install one release per cluster, or several, each limited to
namespaces or labels of its own with `watchNamespaces` and `watchSelector`
([deploy guide](https://github.com/JonathanGraniero/kflare/blob/main/docs/deploy.md#scoping-an-installation)).

From 0.2.1, the chart and the controller image are signed with cosign, keyless, and the image comes
with SBOMs and provenance. The deploy guide's
[Verifying a release](https://github.com/JonathanGraniero/kflare/blob/main/docs/deploy.md#verifying-a-release) has
the commands, and a Kyverno policy that admits only signed images.

Then connect a Cloudflare account. The
[deploy guide](https://github.com/JonathanGraniero/kflare/blob/main/docs/deploy.md) covers API token permissions,
accounts, installing with Argo CD or Flux, running in production, upgrades and uninstalling.

## What the chart installs

- The kflare CRDs, as templates so that upgrades upgrade them, kept on uninstall (`crds.keep`)
- The controller Deployment and its ServiceAccount, under the restricted Pod Security Standard
- A ClusterRole for the controller, without Secrets, a Role for its Secrets in the release namespace and each of
  `secretNamespaces`, and a Role for leader election in the release namespace; with `watchNamespaces`, a Role in each
  of them instead for what is not cluster-wide
- Optionally, ClusterRoles that add kflare's kinds to the built-in `view`, `edit` and `admin` roles
- A Service for metrics, served over HTTPS to callers allowed by the `<release>-metrics-reader` ClusterRole, and
  optionally a Prometheus Operator ServiceMonitor
- A HorizontalPodAutoscaler, from 1 to 10 replicas on CPU, which needs the metrics API (metrics-server)
- A PodDisruptionBudget when the Deployment can run more than one replica
- Optionally, a NetworkPolicy

Before uninstalling, delete your kflare resources while the controller still runs, so it can clean up the Cloudflare
objects it created; see
[Uninstalling](https://github.com/JonathanGraniero/kflare/blob/main/docs/deploy.md#uninstalling).

## Values

All values are documented in [`values.yaml`](values.yaml) and validated by
[`values.schema.json`](values.schema.json). The most commonly changed:

| Key | Default | Description |
|---|---|---|
| `image.repository` | `ghcr.io/jonathangraniero/kflare` | Controller image |
| `image.tag` | chart `appVersion` | Image tag |
| `image.digest` | `""` | Image digest, run instead of the tag when set: the digest whose signature you verified |
| `imagePullSecrets` | `[]` | Secrets for pulling the image from a private registry or mirror |
| `replicaCount` | `1` | Replicas while `autoscaling.enabled` is `false`; leader election keeps one active |
| `autoscaling.enabled` | `true` | Create a HorizontalPodAutoscaler, which then owns the replica count. It holds standbys and adds no reconcile capacity |
| `autoscaling.minReplicas` | `2` | Fewest replicas; `2` keeps a standby at all times |
| `autoscaling.maxReplicas` | `3` | Most replicas; every one but the leader is a standby |
| `autoscaling.targetCPUUtilizationPercentage` | `80` | Average CPU use, as a share of `resources.requests.cpu`, above which replicas are added |
| `autoscaling.targetMemoryUtilizationPercentage` | unset | The same for memory, off by default |
| `autoscaling.behavior` | scale up after 2 minutes above target | The autoscaler's scale-up and scale-down behavior |
| `crds.enabled` | `true` | Install and upgrade the CRDs with the chart; `false` for every release but one in a cluster |
| `crds.keep` | `true` | Keep the CRDs on uninstall |
| `secretNamespaces` | `[]` | Namespaces, besides the release's, where kflare may read and write Secrets: those of Tunnels, WorkerScripts with secret bindings and token Secrets |
| `allowDefaultNamespace` | `false` | Allow installing into `default`, which the chart refuses otherwise |
| `watchNamespaces` | `[]` (all) | Namespaces whose kflare resources the release manages, and whose Secrets alone it reads |
| `watchSelector` | unset (all) | A label selector, such as `kflare.dev/instance=team-a`, that its resources and accounts must match |
| `instanceID` | unset | A name such as `dev` in the refs of the rules it writes, for installations in several clusters sharing a zone |
| `rbac.namespaced` | `true` | With `watchNamespaces`, grant the controller its permissions with a Role in each namespace |
| `rbac.clusterWideSecrets` | `false` | Grant Secrets in every namespace and cache them all, as releases up to 0.5 did |
| `rbac.aggregateToDefaultRoles` | `true` | Extend the built-in `view`/`edit`/`admin` roles |
| `leaderElection` | `true` | Run with leader election |
| `leaderElectionID` | the release's, when scoped | The leader election Lease's name |
| `defaultDeletionPolicy` | `delete` | `retain` keeps the Cloudflare objects of deleted resources, unless they say `delete` |
| `observeOnly` | `false` | `true` writes nothing to Cloudflare: every resource only reports how its object differs from its spec |
| `renameGracePeriod` | `30s` | How long a deleted resource keeps its Cloudflare object for a resource that replaces it, so a rename that deletes first keeps the object; `0s` deletes at once |
| `reconcileTimeout` | `5m` | How long a reconcile may run before it ends with `APIError` and is retried; `0s` turns it off |
| `driftCheckInterval` | `1h` | Check each resource against Cloudflare this often, to correct changes made outside kflare; `""` turns the checks off |
| `tokenCheckInterval` | `1h` | Validate each `CloudflareAccount` this often, so a token revoked, disabled or expired in Cloudflare shows; `0s` turns it off |
| `tokenExpiryWarning` | `336h` (14 days) | Record a `TokenExpiresSoon` Warning Event at each validation once the token expires within this; `0s` records none |
| `cloudflareRateLimit` | `900` | Requests per five minutes per API token, unless its `CloudflareAccount` sets `spec.rateLimit`; `0` turns the pacing off |
| `maxConcurrentReconciles` | `1` | Resources of one kind each controller reconciles at once; more speeds up a resync of many accounts' resources |
| `logging.level` | `info` | `debug`, `info` or `error` |
| `logging.format` | `json` | `json` or `console` |
| `metrics.enabled` | `true` | Serve Prometheus metrics on `metrics.port` |
| `metrics.secure` | `true` | HTTPS, only to tokens allowed `get` on `/metrics`; `false`: plain HTTP |
| `metrics.certSecret` | unset | Secret with the metrics certificate (`tls.crt`, `tls.key`, `ca.crt`) |
| `metrics.serviceMonitor.enabled` | `false` | Create a Prometheus Operator ServiceMonitor |
| `metrics.prometheusRule.enabled` | `false` | Create a Prometheus Operator PrometheusRule with kflare's alerts, which read what the ServiceMonitor scrapes |
| `metrics.prometheusRule.labels` | `{}` | Extra labels, to match your Prometheus' `ruleSelector` |
| `metrics.prometheusRule.alerts.<name>` | on | Each alert's `enabled`, `for` and `severity` |
| `metrics.grafanaDashboard.enabled` | `false` | Create a ConfigMap with kflare's Grafana dashboard, for Grafana's dashboard sidecar |
| `metrics.grafanaDashboard.namespace` | the release's | The ConfigMap's namespace |
| `metrics.grafanaDashboard.labels` | `grafana_dashboard: "1"` | Labels the sidecar selects ConfigMaps by |
| `podDisruptionBudget.enabled` | `true` | Create a PodDisruptionBudget (`maxUnavailable: 1`) when there can be several replicas |
| `networkPolicy.enabled` | `false` | Allow only metrics scrapes in, and DNS, the API server and port 443 out |
| `resources` | 100m/64Mi requests, 1/512Mi limits | Controller resources; raise memory for clusters with many Secrets |
| `topologySpreadDefault` | `true` | Spread the pods over nodes, softly, while `topologySpreadConstraints` is empty and there can be several replicas |
| `topologySpreadConstraints`, `affinity`, `nodeSelector`, `tolerations`, `priorityClassName` | unset | Pod scheduling; `topologySpreadConstraints` replaces the default spread |
| `extraEnv` | `[]` | Extra environment variables, such as `HTTPS_PROXY` and `NO_PROXY` |
| `trustedCA.configMap`, `trustedCA.secret`, `trustedCA.key` | unset, unset, `ca.crt` | A CA bundle to trust besides the public roots, for a proxy that inspects TLS |
| `extraVolumes`, `extraVolumeMounts` | `[]` | Extra volumes for the pod, and their mounts in the controller container |
| `extraArgs` | `[]` | Extra controller arguments |
