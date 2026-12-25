# Changelog

kflare follows [semantic versioning](https://semver.org), as [Versioning and support](docs/versioning.md) applies it
before 1.0.0: a patch release needs no change to upgrade, and a minor release can make breaking changes. The chart and
the controller image share one version.

Each release's section opens by saying whether manifests written for the release before apply unchanged. A breaking
change is listed under a `### Breaking changes` heading in the section of the release that makes it, with how to
upgrade, and one to a CRD names each kind it changes, which CI checks (`make crd-compat`). The steps to upgrade are
under "Upgrading from" the release before, and a deprecation is under "Deprecated", with the earliest release that may
remove it. Releases up to v0.4.2 describe their breaking changes in their opening paragraph and "Upgrading from".

## Unreleased

### Breaking changes

- **`WorkerScript`'s bindings check the API's names** ([#194](https://github.com/JonathanGraniero/kflare/issues/194)).
  Its CRD gains CEL rules, which `make crd-compat` reports, but no binding a v0.6.5 manifest holds is refused: the rules
  refuse only a binding that sets a field and its deprecated name, or a `type` that does not match its source, and
  v0.6.5 had neither. Nothing to do to upgrade.

### Added

- `WorkerScript`'s bindings take Cloudflare's names: `text`, `namespaceID` and `bucketName`, and an optional `type`
  (`plain_text`, `secret_text`, `kv_namespace` or `r2_bucket`) that must match the binding's source
  ([#194](https://github.com/JonathanGraniero/kflare/issues/194)). Renaming a field uploads nothing: a binding hashes as
  it did under its old name.
- A `WorkerScript` binds an R2 bucket in any jurisdiction: an `r2BucketRef` that names an `R2Bucket` in `eu`, `us`,
  `fedramp` or `fedramp-high` uploads with it, where it reported `R2BucketJurisdictionUnsupported`
  ([#134](https://github.com/JonathanGraniero/kflare/issues/134)). The reason is gone, and so is its line in the Argo
  CD and Flux health checks in [deploy.md](docs/deploy.md#health-checks-in-argo-cd-and-flux).

### Changed

- `Zone` calls Cloudflare through cloudflare-go v7
  ([#134](https://github.com/JonathanGraniero/kflare/issues/134)). Its manifests and what it sends Cloudflare stay
  the same; a failed call reports v7's error message, and is retried as the other kinds' calls are.
- `WorkerScript` uploads, lists and deletes Workers through cloudflare-go v7
  ([#134](https://github.com/JonathanGraniero/kflare/issues/134)). Its manifests stay the same, and so does what it
  uploads: a Worker an earlier release uploaded is not uploaded again. A failed call reports v7's error message, and
  is retried as the other kinds' calls are.

### Removed

- cloudflare-go v0.119, which kflare carried next to v7: every kind calls Cloudflare through v7 now, with one retry
  policy and one error type ([#134](https://github.com/JonathanGraniero/kflare/issues/134)). Nothing changes in
  manifests or in what kflare sends Cloudflare.

### Deprecated

- `WorkerScript`'s binding fields `plainText`, `kvNamespaceID` and `r2BucketName`: use `text`, `namespaceID` and
  `bucketName` ([#194](https://github.com/JonathanGraniero/kflare/issues/194)). They work as before until v0.8.0 at the
  earliest, which may remove them; a binding that sets both names is refused. Move to the new names once this release's
  manager runs: an earlier one, still leading during the upgrade or after a rollback, ignores them and would upload the
  Worker without the binding.

## v0.6.5 (alpha)

The fifteenth alpha release of kflare: the API is still `v1alpha1`, and it needs Kubernetes 1.34 or newer. It stops a
`WorkerScript` from binding a `CloudflareAccount`'s token Secret, which let whoever may apply one read the token.
**Manifests and Helm values written for v0.6.4 apply unchanged, unless a `WorkerScript` binds a token Secret**: read
[Upgrading from v0.6.4](#upgrading-from-v064).

```sh
helm upgrade kflare oci://ghcr.io/jonathangraniero/charts/kflare --version 0.6.5 -n kflare-system \
  --values kflare-values.yaml
```

Use the namespace you installed into. The image is `ghcr.io/jonathangraniero/kflare:0.6.5`, for `linux/amd64` and
`linux/arm64`. The deploy guide's [Verifying a release](docs/deploy.md#verifying-a-release) checks both signatures
before you install. To install kflare for the first time, follow the
[README's quickstart](README.md#quickstart-expose-a-service-through-a-cloudflare-tunnel).

### Upgrading from v0.6.4

- **No values changes.** The CRDs and the controller's permissions are the same as v0.6.4's
- **A `WorkerScript` that binds a token Secret stops being updated**, with reason `BindingSecretNotAllowed`, and its
  Worker keeps the token until you move the binding to a Secret of its own. "Security", below, has the commands that
  find one. No other manifest needs a change

### Security

- **A `WorkerScript` can no longer bind a `CloudflareAccount`'s token Secret.** A secret binding (`secretKeyRef`)
  could name the Secret that holds an account's API token, when both were in one namespace, and a Worker's code can
  return what it binds: whoever might apply a WorkerScript there could read the token without permission to read the
  Secret. kflare now refuses the binding with reason `BindingSecretNotAllowed`, without reading the Secret for it, and
  uploads nothing: for a Secret that any account's `spec.tokenSecretRef` names, and for one that still carries
  `kflare.dev/token-protection`. A WorkerScript that binds one reports the reason after the upgrade, and its Worker
  stays as last uploaded, the token still bound: move the binding's value to a Secret of its own, and give a Worker
  that calls Cloudflare's API a token of its own. A Secret that both commands list is one to change, and if you did
  not mean a Worker to hold its token, roll the token:

  ```sh
  kubectl get workerscripts.kflare.dev -A -o json | jq -r '.items[] | .metadata.namespace as $ns
    | .spec.bindings[]?.secretKeyRef.name // empty | "\($ns)/\(.)"' | sort -u
  kubectl get cloudflareaccounts.kflare.dev -o json \
    | jq -r '.items[].spec.tokenSecretRef | "\(.namespace)/\(.name)"' | sort -u
  ```

## v0.6.4 (alpha)

The fourteenth alpha release of kflare: the API is still `v1alpha1`, and it needs Kubernetes 1.34 or newer. It stops
a claim label from having kflare delete an object the resource's spec does not describe, takes an API token stored
with a trailing newline, and adds a Kyverno policy for a zone shared between clusters. **Manifests and Helm values
written for v0.6.3 apply unchanged**: read [Upgrading from v0.6.3](#upgrading-from-v063).

```sh
helm upgrade kflare oci://ghcr.io/jonathangraniero/charts/kflare --version 0.6.4 -n kflare-system \
  --values kflare-values.yaml
```

Use the namespace you installed into. The image is `ghcr.io/jonathangraniero/kflare:0.6.4`, for `linux/amd64` and
`linux/arm64`. The deploy guide's [Verifying a release](docs/deploy.md#verifying-a-release) checks both signatures
before you install. To install kflare for the first time, follow the
[README's quickstart](README.md#quickstart-expose-a-service-through-a-cloudflare-tunnel).

### Upgrading from v0.6.3

- **No manifest or values changes.** The CRDs and the controller's permissions are the same as v0.6.3's

### Security

- **The controller is built with `golang.org/x/net` v0.64.0**, which fixes
  [GO-2026-7051](https://pkg.go.dev/vuln/GO-2026-7051) and [GO-2026-7052](https://pkg.go.dev/vuln/GO-2026-7052),
  excessive CPU use in IDNA and HTTP/2 trailer handling. `govulncheck` finds both reachable from the controller's
  client for the Cloudflare API.
- **A Kyverno policy for a zone shared between clusters**, such as a dev cluster that keeps `dev.example.com` in
  prod's `example.com`. Cloudflare scopes a token to whole zones, so the dev installation's token can change anything
  prod has there. [`config/kyverno/shared-zone.yaml`](config/kyverno/shared-zone.yaml), for Kyverno 1.19 or newer,
  keeps the dev cluster's own manifests to its part: it refuses records and routes outside its hostnames, rules and
  settings on the shared zone unless they are observed, Zones it may not have, and claim labels or
  `kflare.dev/creating` that anyone but kflare adds or changes. It guards the cluster's API server, not the token:
  [One zone for several environments](docs/deploy.md#one-zone-for-several-environments) says what it leaves out.
- **kflare no longer deletes an object that a resource names only by its claim label unless the spec describes it**
  ([#232](https://github.com/JonathanGraniero/kflare/issues/232)). A resource whose status recorded no object, such as
  one whose spec Cloudflare refused, or one deleted before its first reconcile, was deleted with the object its claim
  label (`kflare.dev/<kind>-id`) named whenever no other resource claimed it. Whoever may edit a resource can write
  that label, so they could have kflare delete any object of the zone or account that the installation does not
  manage, such as another cluster's record or KV namespace, or a zone. kflare now finds the object by the spec's key
  first (a record's name, type and content, a KV namespace's title, a route's pattern), and leaves one that is not the
  label's, or that an `IPList` may not take (a list of another kind), with a Warning Event of the kind's conflict
  reason, as it does for an object another resource claims. A `DNSRecord` also no longer takes the member of its
  record set that its label names, whatever that member's content: it went on to overwrite it, and then delete it with
  the resource. It finds its record by its content, as without a label.

### The controller

- **An API token stored with a trailing newline now works.** A token Secret made from a file, with
  `kubectl create secret --from-file` or `echo ... | base64`, often ends in a newline, which no HTTP header may hold:
  every call failed before it left the controller, with `invalid header field value for "Authorization"`, and the
  `CloudflareAccount` retried forever. kflare now trims the whitespace around the token it reads.

### Known limitations

v0.6.0's, unchanged. [ARCHITECTURE.md](ARCHITECTURE.md#known-limitations) explains each.

## v0.6.3 (alpha)

The thirteenth alpha release of kflare: the API is still `v1alpha1`, and it needs Kubernetes 1.34 or newer. A
`CustomHostname`'s `customOriginSNI` now takes the names Cloudflare takes. **Manifests and Helm values written for
v0.6.2 apply unchanged**: read [Upgrading from v0.6.2](#upgrading-from-v062).

```sh
helm upgrade kflare oci://ghcr.io/jonathangraniero/charts/kflare --version 0.6.3 -n kflare-system \
  --values kflare-values.yaml
```

Use the namespace you installed into. The image is `ghcr.io/jonathangraniero/kflare:0.6.3`, for `linux/amd64` and
`linux/arm64`. The deploy guide's [Verifying a release](docs/deploy.md#verifying-a-release) checks both signatures
before you install. To install kflare for the first time, follow the
[README's quickstart](README.md#quickstart-expose-a-service-through-a-cloudflare-tunnel).

### Upgrading from v0.6.2

- **No manifest or values changes.** The upgrade drops one rule from the `CustomHostname` CRD, so it takes every
  manifest v0.6.2 took. The controller's permissions are the same

### Fixes

- **A `CustomHostname`'s `customOriginSNI` takes any name Cloudflare takes.** The CRD took only
  `:request_host_header:`, the hostname or a subdomain of it, and refused a subdomain of the zone such as the custom
  origin's name, which Cloudflare's API takes. It now leaves the name to Cloudflare, and reports a refusal as
  `TerminalError` ([#229](https://github.com/JonathanGraniero/kflare/pull/229)).

### Known limitations

v0.6.0's, unchanged. [ARCHITECTURE.md](ARCHITECTURE.md#known-limitations) explains each.

## v0.6.2 (alpha)

The twelfth alpha release of kflare: the API is still `v1alpha1`, and it needs Kubernetes 1.34 or newer. The new
`CustomHostname` kind adds your customers' hostnames to a Cloudflare for SaaS zone. **Manifests and Helm values written
for v0.6.1 apply unchanged**: read [Upgrading from v0.6.1](#upgrading-from-v061).

```sh
helm upgrade kflare oci://ghcr.io/jonathangraniero/charts/kflare --version 0.6.2 -n kflare-system \
  --values kflare-values.yaml
```

Use the namespace you installed into. The image is `ghcr.io/jonathangraniero/kflare:0.6.2`, for `linux/amd64` and
`linux/arm64`. The deploy guide's [Verifying a release](docs/deploy.md#verifying-a-release) checks both signatures
before you install. To install kflare for the first time, follow the
[README's quickstart](README.md#quickstart-expose-a-service-through-a-cloudflare-tunnel).

### Upgrading from v0.6.1

- **No manifest or values changes.** The upgrade adds the `CustomHostname` CRD and the controller's permissions on it.
  Your token needs the new permission only if you use the kind
- If you copied the Argo CD or Flux health checks, copy them again (see below)

### New kinds

- **`CustomHostname`**: a Cloudflare for SaaS custom hostname in a Zone, with the domain-validated certificate
  Cloudflare issues for it (`spec.hostname`, immutable; `customOriginServer`; `customOriginSNI`, which takes
  `:request_host_header:`, the hostname or a subdomain of it; `ssl.method` `txt` or `http`, and optionally its bundle
  method, certificate authority and TLS settings). Its status records the records the hostname's owner must create
  (`ownershipVerification`, `sslValidationRecords`) and Cloudflare's statuses and errors. It is `Ready` once the
  hostname and its certificate are active; until then it reports `PendingValidation`, with both statuses and the
  records in its message (for a hostname still proxied on another Cloudflare zone, that only its DNS pointing to the
  SaaS zone activates it), and checks again every 5 minutes, and `ValidationFailed` once Cloudflare gives up. It
  adopts by hostname and reports `HostnameConflict`, as the other kinds do. A change of `spec.ssl` is sent alone, and
  restarts the certificate's validation. Deleting it takes the hostname off Cloudflare. The token needs Zone · SSL and
  Certificates · Edit ([permissions](docs/deploy.md#1-create-a-cloudflare-api-token)). Tested live up to
  `PendingValidation`, with a certificate change, adoption and deletion: no live hostname has been taken to active
  ([#220](https://github.com/JonathanGraniero/kflare/pull/220),
  [#221](https://github.com/JonathanGraniero/kflare/pull/221))
- The Argo CD and Flux health checks report `ValidationFailed` and `HostnameConflict` as Degraded and Failed: update
  the copies in your Argo CD or Flux configuration from the deploy guide's
  [Health checks in Argo CD and Flux](docs/deploy.md#health-checks-in-argo-cd-and-flux)

### Known limitations

v0.6.0's, unchanged. [ARCHITECTURE.md](ARCHITECTURE.md#known-limitations) explains each.

## v0.6.1 (alpha)

The eleventh alpha release of kflare: the API is still `v1alpha1`, and it needs Kubernetes 1.34 or newer. Installations
in several clusters can now write rules to the same Cloudflare zone without taking each other's rules for their own.
**Manifests and Helm values written for v0.6.0 apply unchanged**: read
[Upgrading from v0.6.0](#upgrading-from-v060).

```sh
helm upgrade kflare oci://ghcr.io/jonathangraniero/charts/kflare --version 0.6.1 -n kflare-system \
  --values kflare-values.yaml
```

Use the namespace you installed into. The image is `ghcr.io/jonathangraniero/kflare:0.6.1`, for `linux/amd64` and
`linux/arm64`. The deploy guide's [Verifying a release](docs/deploy.md#verifying-a-release) checks both signatures
before you install. To install kflare for the first time, follow the
[README's quickstart](README.md#quickstart-expose-a-service-through-a-cloudflare-tunnel).

### Upgrading from v0.6.0

- **No manifest or values changes.** With the values you have, the chart renders what v0.6.0's did, and the CRDs and
  the controller's permissions are the same. Rules keep their refs unless you set the new `instanceID`

### Scoping an installation

- **Installations in several clusters can share a zone's rules**: the chart's `instanceID` (the manager's
  `--instance-id`), a DNS label such as `staging`, goes into the ref of every rule the installation writes,
  `kflare-<id>-<hash>`. Two clusters with a rule resource of the same kind, namespace and name derived one ref, so
  their installations wrote over each other's rule in a shared zone and phase, and deleting the resource in one
  deleted the other's rule. Without `instanceID` the refs are unchanged. Setting it on an installation that has written
  rules makes it write new ones and leave the old ones in Cloudflare, which you delete:
  [Several clusters sharing a zone](docs/deploy.md#several-clusters-sharing-a-zone) has the steps
  ([#217](https://github.com/JonathanGraniero/kflare/pull/217)).

### Known limitations

v0.6.0's, unchanged. [ARCHITECTURE.md](ARCHITECTURE.md#known-limitations) explains each.

## v0.6.0 (alpha)

The tenth alpha release of kflare: the API is still `v1alpha1`, and it needs Kubernetes 1.34 or newer. A resource can
now be observed without kflare writing to Cloudflare, the chart checks every resource against Cloudflare every hour,
runs a standby, and ships alerts and a dashboard, and kflare keeps its Secrets to the namespaces you list.
**Manifests written for v0.5.0 apply unchanged, but some Helm values need changes**: read the breaking changes below,
and [Upgrading from v0.5.0](#upgrading-from-v050).

```sh
helm upgrade kflare oci://ghcr.io/jonathangraniero/charts/kflare --version 0.6.0 -n kflare-system \
  --values kflare-values.yaml
```

Use the namespace you installed into (v0.5.0's docs said `kflare-system`). The image is
`ghcr.io/jonathangraniero/kflare:0.6.0`, for `linux/amd64` and `linux/arm64`. The deploy guide's
[Verifying a release](docs/deploy.md#verifying-a-release) checks both signatures before you install. To install kflare
for the first time, follow the [README's quickstart](README.md#quickstart-expose-a-service-through-a-cloudflare-tunnel),
which now lists the example's namespace in `secretNamespaces`.

### Upgrading from v0.5.0

No manifest changes, and `make crd-compat` finds no breaking change to the CRDs: `TunnelConfiguration`'s gains optional
fields. If you manage the CRDs yourself (`crds.enabled=false`), apply `config/crd/bases` first. Before you upgrade:

1. List the namespaces of your token Secrets, Tunnels and WorkerScripts with secret bindings in `secretNamespaces`, or
   set `rbac.clusterWideSecrets: true` (the first breaking change below). Installations with `watchNamespaces` skip
   this.
2. An installation in `default` sets `allowDefaultNamespace: true`.
3. Values that set `autoscaling.minReplicas` above 3 set `autoscaling.maxReplicas` too.
4. Set `driftCheckInterval: ""` if a change made outside kflare must not be reverted within the hour.
5. Copy the deploy guide's Argo CD and Flux health checks again if you use them: they know the new reasons.

### Breaking changes

- **kflare reads and writes Secrets only in its release namespace and the chart's new `secretNamespaces`**
  ([#152](https://github.com/JonathanGraniero/kflare/issues/152)). The controller's ClusterRole no longer grants
  Secrets: a Role in each of those namespaces does, and the controller caches no other Secret. A `CloudflareAccount`
  whose token Secret, a `Tunnel`, or a `WorkerScript` with secret bindings elsewhere reports the new reason
  `SecretNamespaceNotAllowed`, which names the namespace, and kflare makes no Cloudflare call for it: a Tunnel's token
  Secret is no longer updated, and a Worker is no longer uploaded, until the namespace is listed. No manifest changes,
  and installations with `watchNamespaces` are unchanged: they use the Secrets of the namespaces they watch, as before.

  To upgrade, list the namespaces of your token Secrets, Tunnels and WorkerScripts with secret bindings, but the release
  namespace, in your values, and create them first if the chart is not the one that does:

  ```sh
  kubectl get tunnels.kflare.dev -A --no-headers -o custom-columns=NS:.metadata.namespace
  kubectl get workerscripts.kflare.dev -A -o json \
    | jq -r '.items[] | select(any(.spec.bindings[]?; .secretKeyRef)) | .metadata.namespace'
  kubectl get cloudflareaccounts.kflare.dev -o custom-columns=NS:.spec.tokenSecretRef.namespace --no-headers
  ```

  ```yaml
  secretNamespaces:
    - kflare-example
  ```

  Or keep the earlier behavior, Secrets in every namespace, with `rbac.clusterWideSecrets: true`.
- **The chart refuses to install into the `default` namespace** unless `allowDefaultNamespace: true`. Helm installs
  there when `--namespace` is left out, and the release namespace is now where kflare may write Secrets. An
  installation in `default` sets the value to upgrade.
- **The chart checks every resource against Cloudflare every hour** (`driftCheckInterval: 1h`, which was empty:
  [#135](https://github.com/JonathanGraniero/kflare/issues/135)). A change made outside kflare to an object it
  manages, in the dashboard, through the API or by Terraform, is now reverted at the object's next check, at most 66
  minutes later, not at the 10-hour resync. That includes a fix made by hand during an incident, whose check can be
  seconds away: annotate the resource `kflare.dev/paused: "true"` first, then make the fix, or put the fix in the
  spec. An installation that already sets `driftCheckInterval` is unchanged.

  A check takes one Cloudflare API call for most kinds (two for a `Tunnel`, more for a large `IPList`), so `1h` keeps
  the checks to about a quarter of Cloudflare's rate limit, on average, for up to 3,600 resources per API token (a
  user's token used for several accounts is one budget). With more, set a longer interval. kflare paces its calls
  and waits out a 429 either way, so checks that do not fit run late rather than fail
  ([Cloudflare's API rate limit](docs/deploy.md#cloudflares-api-rate-limit)). `driftCheckInterval: ""` turns the
  checks off, as before. The `--drift-check-interval` flag's own default stays `0`.

### Observing without writing

- **A resource annotated `kflare.dev/management-policy: observe` is only observed**
  ([#82](https://github.com/JonathanGraniero/kflare/issues/82)): kflare finds its Cloudflare object by name, records it
  in status and reports `InSync`, `DriftDetected` with the spec fields that differ, or `NotFound`. It never creates,
  updates or deletes the object, and deleting the resource leaves it. Every kind supports it but `WorkerScript`
  ([#191](https://github.com/JonathanGraniero/kflare/issues/191),
  [#195](https://github.com/JonathanGraniero/kflare/issues/195)): a resource of it
  reports `ObserveNotSupported`, and kflare makes no Cloudflare call for it. A `DNSRecord` whose `tunnelRef` names an
  observed `Tunnel` is observed too, and an `IPList` compares its items. Removing the annotation
  manages the object as one kflare adopted. For moving to kflare a manifest at a time: see
  [Observing without writing](docs/deploy.md#observing-without-writing).
- **A rule kflare did not create can be observed** with the annotation `kflare.dev/rule-id: <the rule's ID>` on a
  rule kind's resource ([#195](https://github.com/JonathanGraniero/kflare/issues/195)). Switching it to `manage`
  reports `AlreadyExists` until that rule is deleted: Cloudflare does not let a rule's ref change, so kflare cannot
  take it over in place.
- **The chart's `observeOnly`** (`--observe-only`) runs a whole installation that way, for an audit with a read-only
  token.
- New `Ready` reasons, which the Argo CD and Flux health checks in `docs/deploy.md` now list: copy them again if you
  use them. `InSync` (healthy), and `DriftDetected`, `ObserveNotSupported` and `InvalidManagementPolicy` (degraded).

### Resources

- **A `TunnelConfiguration` rule sets cloudflared's timeouts to its origin**: `originRequest.connectTimeout`,
  `tlsTimeout`, `tcpKeepAlive` and `keepAliveTimeout`, in seconds. Its calls moved to cloudflare-go v7, whose integer
  timeouts lift the limitation of v0.119 ([#134](https://github.com/JonathanGraniero/kflare/issues/134)). Nothing
  changes for existing manifests: a configuration kflare wrote reads as unchanged, and is not written again

### The Helm chart

- **Alerts and a Grafana dashboard** ([#76](https://github.com/JonathanGraniero/kflare/issues/76)), both off by
  default. `metrics.prometheusRule.enabled` creates a Prometheus Operator PrometheusRule with eight alerts:
  `KflareDown`, `KflareReconcileErrors`, `KflareWorkqueueBacklog`, `KflareCloudflareErrors`, `KflareRateLimited`,
  `KflareResourcesNotReady`, `KflareDriftCorrected` and `KflareTokenExpiresSoon`. Each has a runbook in the deploy
  guide, and its `enabled`, `for` and `severity` are values. `metrics.grafanaDashboard.enabled` creates a ConfigMap
  with kflare's dashboard, labelled for the sidecar kube-prometheus-stack's Grafana runs. Both read what the
  ServiceMonitor scrapes (`metrics.serviceMonitor.enabled`). See
  [Alerts and a dashboard](docs/deploy.md#alerts-and-a-dashboard).
- **`kflare_cloudflare_api_rate_limited_total` starts at 0** for each `CloudflareAccount`, with the account's first
  call. It first appeared with the account's first 429, at 1, which `increase()` does not see, so an alert on it
  missed that one.
- **A default install runs two pods, a leader and a standby**
  ([#136](https://github.com/JonathanGraniero/kflare/issues/136)): `autoscaling.minReplicas` is now `2` (it was `1`)
  and `autoscaling.maxReplicas` `3` (it was `10`). With one pod, reconciling waited for a new pod to start when the
  leader's went; the standby takes over within about 20 seconds. It costs one idle pod: about 1m CPU and 9 MiB in use,
  100m and 64Mi requested. Only the leader reconciles, so the replicas the autoscaler added up to 10 were idle
  requests, not capacity: `maxConcurrentReconciles` is what raises throughput. `autoscaling.minReplicas: 1` runs a
  single pod as before. **Values that set `autoscaling.minReplicas` above 3 without `maxReplicas` no longer render**
  ("minReplicas cannot be above maxReplicas"): set `autoscaling.maxReplicas` too. Other values that set either number
  are unchanged. With two pods, `kubectl logs deploy/kflare` and a port-forward to the metrics Service reach either:
  the deploy guide's commands now read every pod's log, and the leader's metrics.
- **The pods go on different nodes** where the cluster has them
  ([#192](https://github.com/JonathanGraniero/kflare/issues/192)): while there can be more than one replica and
  `topologySpreadConstraints` is empty, the chart spreads them over nodes (`kubernetes.io/hostname`,
  `whenUnsatisfiable: ScheduleAnyway`), so that a node's loss does not take the standby with the leader. A one-node
  cluster still runs both. Your own `topologySpreadConstraints` replace it, and `topologySpreadDefault: false` turns it
  off. A spread over zones is yours to add ([Configuration](docs/deploy.md#configuration)).
- **The docs install into `kflare`** (`--namespace kflare --create-namespace`), not `kflare-system`, and so does
  `config/default`'s kustomization, which still said `cloudflare-operator-system`. An existing installation keeps its
  namespace: `helm upgrade -n kflare-system` works as before.
- **A smaller cache.** The controller caches the Secrets of the namespaces it may use, not the whole cluster's, so
  Helm's release Secrets elsewhere no longer count toward its memory (deploy.md's Scaling and resources).

### Fixes

- **An `IPList` no longer starts a second replacement of its items** while Cloudflare is still applying the first,
  which a reconcile could do when the controller's cache had not yet seen the status that records the running one
  ([#190](https://github.com/JonathanGraniero/kflare/issues/190)).
- **A `ManagedTransform` with `kflare.dev/adoption-policy: adopt-or-create` no longer marks itself adopted** for the
  settings it wrote itself, which a reconcile could do on the same lag. A resource marked so kept its settings when it
  was deleted, rather than reset them. One you created with `adopt-or-create` in a zone nobody had configured, and
  that carries `kflare.dev/adopted: "true"`, may be one: annotate it `kflare.dev/deletion-policy: delete` to have its
  settings reset when it goes ([#190](https://github.com/JonathanGraniero/kflare/issues/190)).

### Security

- **kflare no longer deletes another resource's object for a resource that names it only by its claim label**
  ([#189](https://github.com/JonathanGraniero/kflare/issues/189)). A resource whose status recorded no object was
  deleted with the object its claim label (`kflare.dev/<kind>-id`) named, and anyone who may create a resource can
  write that label: someone allowed one namespace could have kflare delete a KV namespace, an R2 bucket or a tunnel
  that a resource in another namespace manages, through the same Cloudflare account. kflare now leaves such an object,
  with a Warning Event, when another resource claims it.

### Known limitations

v0.5.0's, and one more. [ARCHITECTURE.md](ARCHITECTURE.md#known-limitations) explains the others.

- **`R2Bucket` is not tested live** since 2026-11-17, when the test account's R2 subscription ended: it is tested
  against envtest only, and its live specs come back once the account has R2 again
  ([#193](https://github.com/JonathanGraniero/kflare/issues/193)).

## v0.5.0 (alpha)

The ninth alpha release of kflare: the API is still `v1alpha1`, and it needs Kubernetes 1.34 or newer. A `Zone` can now
be shared with other namespaces, for the hostnames it allows, a renamed resource keeps its Cloudflare object even when
the old resource is deleted first, as Argo CD does, and two resources no longer adopt one object when the manager's
cache is behind. **Manifests and Helm values written for v0.4.3 apply unchanged**: read
[Upgrading from v0.4.3](#upgrading-from-v043) for what the new controller does differently with them.

```sh
helm upgrade kflare oci://ghcr.io/jonathangraniero/charts/kflare --version 0.5.0 -n kflare-system \
  --values kflare-values.yaml
```

The image is `ghcr.io/jonathangraniero/kflare:0.5.0`, for `linux/amd64` and `linux/arm64`. The deploy guide's
[Verifying a release](docs/deploy.md#verifying-a-release) checks both signatures before you install. To install kflare
for the first time, follow the [README's quickstart](README.md#quickstart-expose-a-service-through-a-cloudflare-tunnel).

### Upgrading from v0.4.3

No manifest or values changes. With the values you have, the chart renders what v0.4.3's did but for one new flag on
the controller, `--rename-grace-period=30s`, and the CRDs of `Zone`, `DNSRecord` and `WorkerRoute`, which gain optional
fields: if you manage the CRDs yourself (`crds.enabled=false`), apply `config/crd/bases` first. The controller's
permissions are the same.

Two things the new controller does differently:

- **Deleting a resource takes 30 seconds longer** when kflare would delete its Cloudflare object, so that a resource
  that replaces it can take the object over. Set the chart's `renameGracePeriod` to `0s` to delete at once, as before
  ([Renaming a resource](docs/deploy.md#renaming-a-resource))
- **A `DNSRecord` that adopts a proxied record must say `proxied`.** One with an adoption policy and no `proxied` in
  its spec used to adopt a proxied record and turn its proxy off; it now reports `AlreadyExists` until the spec sets
  `proxied: true` or `proxied: false`. Records kflare created or already manages are not affected

The Argo CD and Flux health checks in the deploy guide know the new reason `ZoneReferenceNotAllowed`: update your
copies of them if you share a Zone.

### Resources

- **A `Zone` can be shared with other namespaces, for the hostnames it allows.** A `DNSRecord` or a `WorkerRoute` can
  name a Zone in another namespace with `zoneRef.namespace`, and the Zone's new `spec.allowedReferences` lists which
  namespaces may, by a label selector, and for which hostnames, exact or below a `*.` wildcard. A platform team can
  then keep a zone in its namespace while application teams manage their own records, without a `Zone` of their own
  that could act on the whole zone. A resource the Zone does not allow reports reason `ZoneReferenceNotAllowed`, and
  kflare makes no Cloudflare call for it. Rules and settings stay in the Zone's namespace. Nothing changes for
  manifests without `zoneRef.namespace`
  ([Sharing a Zone with other namespaces](docs/deploy.md#sharing-a-zone-with-other-namespaces),
  [#78](https://github.com/JonathanGraniero/kflare/issues/78))

### The controller

- **Adopting a proxied DNS record no longer turns its proxy off by omission.** A `DNSRecord` whose spec leaves
  `proxied` unset asks for a DNS-only record, so one with an adoption policy that found a proxied record adopted it
  and turned its proxy off, which publishes the origin's address and takes the zone's WAF, rules and cache out of the
  traffic's path. It now reports `AlreadyExists`, with a message that says why, and leaves the record alone until its
  spec sets `proxied: true`, to keep it proxied, or `proxied: false`. Nothing changes for a record kflare created or
  already manages, or for one with a `tunnelRef`, which is always proxied
  ([Manage Cloudflare resources](docs/deploy.md#4-manage-cloudflare-resources))
- **A rename keeps its Cloudflare object when the old resource is deleted first.** kflare handed a deleted resource's
  object to the resource that replaces it only if that one existed already. Argo CD prunes before it applies, so a
  renamed `DNSRecord` could still have its record deleted and created again, and resolvers that asked in between
  cached the missing record for the zone's negative TTL. A deleted resource now keeps the object kflare would delete
  with it for 30 seconds (the chart's new `renameGracePeriod`, the controller's `--rename-grace-period`), with an
  Event with reason `AwaitingSuccessor`, and hands it over as soon as the new resource is created. Every other
  deletion of an object takes that much longer; `0s` deletes at once, as before
  ([Renaming a resource](docs/deploy.md#renaming-a-resource))
- **Two resources no longer adopt one object when the manager's cache is behind.** A resource with an adoption policy
  looked for another resource's claim on the object in the manager's cache, which may not hold a claim written a
  moment before. Two resources with one key, such as two KVNamespaces with one title and `adopt-or-create`, could then
  both own the object, and deleting either would have deleted it for the other. The kinds of the shared CRUD
  reconciler now read the claims from the API server, within the namespaces and the selector of the installation
  ([#132](https://github.com/JonathanGraniero/kflare/issues/132))

### Monitoring

- **Scraping kflare's metrics with Datadog.** The deploy guide has the annotation that has the Datadog Agent scrape
  the controller over HTTPS with its own token, the permission it needs, and the names the metrics get in Datadog
  ([Datadog](docs/deploy.md#datadog))

### Known limitations

v0.4.3's, unchanged. [ARCHITECTURE.md](ARCHITECTURE.md#known-limitations) explains each.

## v0.4.3 (alpha)

The eighth alpha release of kflare: the API is still `v1alpha1`, and it needs Kubernetes 1.34 or newer. A renamed
resource now keeps its Cloudflare object, where the rename used to delete it and create it again. An installation can
be limited to some namespaces or to the resources that carry some labels, so that several can share a cluster, a
`CloudflareAccount` shows when its API token expires and warns before it does, and each controller can reconcile
several resources at once. **Manifests and Helm values written for v0.4.2 apply unchanged**: read
[Upgrading from v0.4.2](#upgrading-from-v042) for what the new controller does differently with them.

```sh
helm upgrade kflare oci://ghcr.io/jonathangraniero/charts/kflare --version 0.4.3 -n kflare-system \
  --values kflare-values.yaml
```

The image is `ghcr.io/jonathangraniero/kflare:0.4.3`, for `linux/amd64` and `linux/arm64`. The deploy guide's
[Verifying a release](docs/deploy.md#verifying-a-release) checks both signatures before you install. To install kflare
for the first time, follow the [README's quickstart](README.md#quickstart-expose-a-service-through-a-cloudflare-tunnel).

### Upgrading from v0.4.2

No manifest or values changes. With the values you have, the chart renders what v0.4.2's did but for three new flags
on the controller, at their defaults, and two optional status fields and a printed column on `CloudflareAccount`'s
CRD: if you manage the CRDs yourself (`crds.enabled=false`), apply `config/crd/bases` first. The controller's
permissions are the same.

Three things the new controller does differently:

- **Deleting a resource can keep its Cloudflare object.** When another resource of the same kind, in the same
  namespace, describes the same object and manages none, the object goes to it, whatever the deleted resource's
  `kflare.dev/deletion-policy` says. That is what a rename looks like. If you relied on a rename to delete an object
  and create it again, such as to get a tunnel a new token, delete the old resource before you create the new one
  ([Renaming a resource](docs/deploy.md#renaming-a-resource))
- **Each `CloudflareAccount` is validated every hour,** with two Cloudflare API calls, counted in its token's budget.
  Set the chart's `tokenCheckInterval` to change that, or to `0s` to turn it off
- **An expired or disabled token reports `TokenExpired` or `TokenDisabled`,** not `TerminalError`: check any alert
  that matches an account's reason. The deploy guide's Argo CD and Flux health checks know the new reasons
  (`NotWatched` too): update your copies of them
  ([Health checks in Argo CD and Flux](docs/deploy.md#health-checks-in-argo-cd-and-flux))

`watchNamespaces`, `watchSelector` and `maxConcurrentReconciles` change nothing until you set them.

### Renaming a resource

- **A renamed resource keeps its Cloudflare object.** Changing a resource's `metadata.name`, as a kustomize
  `namePrefix`, a Helm `fullnameOverride` or a cdk8s construct ID does, used to delete the object with the old resource
  and create it again for the new one, up to a minute later: a DNS record left its zone, a tunnel got a new ID and
  token, and a KV namespace or a D1 database lost its data. kflare now hands the object to the new resource when the old
  one is deleted, if the new one is in the same namespace and describes the same object. Nothing is written to
  Cloudflare, the object keeps its ID, and the new resource is `Ready` within seconds. It applies to `DNSRecord`,
  `WorkerRoute`, `Tunnel`, `TunnelConfiguration`, `WorkerScript`, `KVNamespace`, `D1Database`, `R2Bucket` and `IPList`.
  An Event with reason `HandedOff` on both resources records it ([deploy guide](docs/deploy.md#renaming-a-resource),
  [#153](https://github.com/JonathanGraniero/kflare/issues/153))
- **The new resource owns the object as the old one did**: one kflare created is deleted with it, one it adopted is
  kept. The old resource's `kflare.dev/deletion-policy` does not stop the hand-off, `delete` included
- **A resource waiting for another's object no longer waits a minute.** When the resource it conflicts with is deleted,
  a resource reporting `NameConflict`, `TitleConflict`, `PatternConflict` or `TunnelAlreadyConfigured` is reconciled at
  once. A renamed `IPList` whose list a rule uses no longer blocks the old one's deletion with `ListInUse`
- **Not handed off:** a `Zone` and a `ManagedTransform`, and a rename that moves a resource to another namespace. The
  deploy guide gives the steps for those

### Scoping an installation

- **An installation can be limited to some namespaces.** The chart's `watchNamespaces` lists them (the controller's
  `--watch-namespaces`): the controller neither watches nor caches anything elsewhere, Secrets included, and the chart
  grants its permissions on Secrets, ConfigMaps and the kflare kinds with a Role in each of them, keeping its
  ClusterRole to `CloudflareAccount`s, reading Namespaces and creating Events (`rbac.namespaced`, on by default). It
  manages the `CloudflareAccount`s whose token Secret is in one of them
  ([deploy guide](docs/deploy.md#scoping-an-installation), [#79](https://github.com/JonathanGraniero/kflare/issues/79))
- **Or to the resources that carry some labels.** With `watchSelector` (`--watch-selector`), such as
  `kflare.dev/instance=team-a`, an installation manages only the kflare resources and `CloudflareAccount`s whose labels
  match, and leaves the others alone, their finalizers included
- **Several installations can share a cluster**, each scoped to namespaces or labels of its own, for a team's or an
  environment's own token, permissions and blast radius. Every release but one sets `crds.enabled: false`, and the
  chart names a scoped installation's leader election Lease after its release, so that installations sharing a
  namespace each lead: `leaderElectionID` (`--leader-election-id`) names it yourself
  ([deploy guide](docs/deploy.md#several-installations-in-one-cluster))
- **A new reason, `NotWatched`,** reports a resource whose `CloudflareAccount`, `Zone` or other reference is outside
  its installation's scope, and kflare makes no Cloudflare call for it. The deploy guide's Argo CD and Flux health
  checks report it Degraded and Failed: update your copies of them before you scope an installation
- **Where two installations of one Cloudflare account meet, kflare says so.** `AlreadyExists` names the
  `CloudflareAccount` through which another installation may manage the object, rather than only advising to adopt
  it, which would have both manage it. A rule resource whose phase holds rules kflare wrote for resources its
  installation does not manage records a Warning Event with reason `OtherKflareRules`: kflare orders only its own rules
  in a phase. Any installation records it, for another cluster's rules or those a deletion with the retain policy kept
- **Nothing else changes without them.** An installation with neither value renders as before, and keeps its leader
  election Lease, so upgrading it never runs two leaders

### API token checks

- **A `CloudflareAccount` shows its token's status and expiry.** `status.tokenStatus` (`active`, `disabled` or
  `expired`) and `status.tokenExpiresAt`, which `kubectl get cloudflareaccounts` shows as `TOKEN EXPIRES`, come from
  Cloudflare's token verification, for account-owned and user tokens alike, which takes no permission beyond the token
  ([deploy guide](docs/deploy.md#3-connect-your-cloudflare-account),
  [#74](https://github.com/JonathanGraniero/kflare/issues/74))
- **An expired or disabled token turns its account `Ready=False`** with a reason of its own, `TokenExpired` or
  `TokenDisabled`, where it was `TerminalError` with Cloudflare's "Invalid access token". The deploy guide's Argo CD
  and Flux health checks report both Degraded and Failed: update your copies of them
- **Each account is validated again every hour** (`tokenCheckInterval`, the controller's `--token-check-interval`;
  `0s` turns it off), and just after its token expires, so a token disabled, expired or deleted in Cloudflare shows
  within the hour, where it could take until the 10-hour resync. Each check makes two Cloudflare API calls
- **A warning before the token expires.** From 14 days before (`tokenExpiryWarning`, `--token-expiry-warning`; `0s`
  turns it off), each check records a `TokenExpiresSoon` Warning Event on the account, and the new metric
  `kflare_account_token_expiry_timestamp_seconds{account}` holds the expiry for an alert of your own
  ([Monitoring](docs/deploy.md#monitoring))

### Reconciles at once

- **Each controller can reconcile several resources at once.** The chart's `maxConcurrentReconciles` (the
  controller's `--max-concurrent-reconciles`), 1 by default as before, sets how many resources of one kind a controller
  reconciles at once. A restart or a change of leader then gets through many accounts' resources sooner: measured
  against a stand-in for Cloudflare answering in 200 ms, 1,000 resources over 20 accounts with tokens of their own took
  3 minutes 24 seconds one at a time and 13 seconds 16 at once. Every call still goes through its token's budget, so it
  never sends more than `cloudflareRateLimit` allows ([deploy guide](docs/deploy.md#reconciles-at-once),
  [#70](https://github.com/JonathanGraniero/kflare/issues/70))
- **The rules of one zone and phase are still written one at a time,** whatever their kind, so that each goes where a
  fresh read of the ruleset puts it, and resources of a kind that find, adopt or create an object by the same key take
  turns, so that only one creates it and the other reports the conflict
- **`hack/resync` (`make resync`) times a full resync** with each setting, running the manager against an envtest API
  server and a stand-in for Cloudflare's API reached through a proxy, as the deploy guide's table was measured

### Releases

- **Merging a version bump releases it.** Once CI and E2E pass on the merge commit, the `Tag release` workflow tags
  it, and the `Release` workflow publishes the GitHub release after checking the image's and the chart's signatures as
  the deploy guide's [Verifying a release](docs/deploy.md#verifying-a-release) does. The notes now keep each paragraph
  on one line and link to CHANGELOG.md at the tag: a release page shows every line break, and gives its headings no
  anchors for a link to go to
- **Upgrades from the last release are tested in CI.** The `E2E` workflow installs the last release's chart with a
  resource of each kind, upgrades it to the new chart and checks that every resource is kept, still applies as a GitOps
  sync would, and is reconciled again. A release is tagged only once it passes. The `Live E2E` workflow runs it against
  Cloudflare too, where the new controller must find each resource in sync and write nothing to Cloudflare
- **A breaking change to a CRD is listed under "Breaking changes".** CI compares the CRDs with the last release's and
  fails on a change that a manifest written for it may not fit, such as a field removed or a tighter enum, unless the
  release notes name its kind under that heading and say how to upgrade
- **A versioning and support policy.** [Versioning and support](docs/versioning.md) says what a patch and a minor
  release may change, which Kubernetes versions a release supports (the four newest minors), how long a release gets
  fixes (the minor before the latest gets security fixes for three months after the latest comes out), how kflare's API
  versions are deprecated, and what a kind needs to become `v1beta1`
  ([#87](https://github.com/JonathanGraniero/kflare/issues/87))
- **Security fixes for the minor release before the latest.** Its patch releases come from a `release-0.Y` branch,
  protected as `main` is, whose pull requests CI, the dependency review and the E2E tests check, the upgrade from the
  minor release's last patch included. The weekly scan of the released images now covers the newest patch of the minor
  release before the latest during its three months of security fixes, and the `Release` workflow refuses a tag on a
  commit that is on neither `main` nor its minor release's branch
  ([#157](https://github.com/JonathanGraniero/kflare/issues/157))

### GitOps

- **Argo CD without the metrics API.** On a cluster without metrics-server, Argo CD reports the application that
  installs kflare Degraded, though the controller runs: the chart's autoscaler cannot read its CPU. The deploy guide
  now says so, and how to avoid it ([deploy guide](docs/deploy.md#with-argo-cd-or-flux))

### Development

- **The live suite checks the Argo CD and Flux health checks.** Every resource the live specs wait for must be Healthy
  and Current for its current generation, and one Cloudflare refuses or that exists without an adoption policy
  Degraded and Failed, so both checks are tested on what kflare writes against Cloudflare. Their test inputs hold
  statuses from a run against Cloudflare ([#83](https://github.com/JonathanGraniero/kflare/issues/83))
- **A live run leaves no empty entry points in the test zone.** The live suite and the upgrade specs delete the
  ruleset entry points their rules made, once those are empty; one the zone had before the run, or one that holds a
  rule the run did not write, stays ([#57](https://github.com/JonathanGraniero/kflare/issues/57))

### Known limitations

v0.4.2's, with two changes. Each kind still reconciles one resource at a time unless you set
`maxConcurrentReconciles`. And an installation sees only its own scope: two whose scopes overlap both reconcile what
both select, and kflare does not detect it. [ARCHITECTURE.md](ARCHITECTURE.md#known-limitations) explains each.

## v0.4.2 (alpha)

The seventh alpha release of kflare: the API is still `v1alpha1`, and it needs Kubernetes 1.34 or newer. kflare now
keeps each API token within Cloudflare's rate limit, so one account past its limit no longer holds up the others. A
`CloudflareAccount` can limit which namespaces may use it, kflare has metrics of its own, the deploy guide has health
checks for Argo CD and Flux, and the chart can trust your organization's CA, for a proxy that inspects TLS. **Manifests
written for v0.4 apply unchanged**, but kflare now paces its calls: read
[Upgrading from v0.4.1](#upgrading-from-v041) before upgrading.

```sh
helm upgrade kflare oci://ghcr.io/jonathangraniero/charts/kflare --version 0.4.2 -n kflare-system \
  --values kflare-values.yaml
```

The image is `ghcr.io/jonathangraniero/kflare:0.4.2`, for `linux/amd64` and `linux/arm64`. The deploy guide's
[Verifying a release](docs/deploy.md#verifying-a-release) checks both signatures before you install. To install kflare
for the first time, follow the [README's quickstart](README.md#quickstart-expose-a-service-through-a-cloudflare-tunnel).

### Upgrading from v0.4.1

**kflare now paces its calls to Cloudflare**, to 900 requests per five minutes per API token by default. A large change
or a restart takes longer than before on an installation with more than a few hundred resources, and stays within
Cloudflare's limit. If Cloudflare raised your limit, set the chart's `cloudflareRateLimit`, or `spec.rateLimit` on the
`CloudflareAccount`. A 429 no longer shows as `APIError` or counts as a reconcile error: alert on the new
`kflare_cloudflare_api_rate_limited_total` instead. The deploy guide has
[an example](docs/deploy.md#monitoring).

No manifest changes. `spec.allowedNamespaces` changes nothing until you set it. A Cloudflare error's condition message
now ends in `(cf-ray <id>)`, so check anything that matches one exactly. The manager's ClusterRole gains `get`,
`list` and `watch` on Namespaces, and `CloudflareAccount`'s CRD gains two optional fields: if you manage the CRDs
yourself (`crds.enabled=false`), apply `config/crd/bases` first.

### The controller

- **kflare keeps to Cloudflare's API rate limit, per API token.** All of a token's calls share one budget, across both
  Cloudflare SDKs and every controller, where before each reconcile had a limiter of its own, on one SDK only. Set it
  with the chart's new `cloudflareRateLimit`, or `spec.rateLimit` on a `CloudflareAccount`, for an account whose limit
  Cloudflare raised ([deploy guide](docs/deploy.md#cloudflares-api-rate-limit)).
  ([#73](https://github.com/JonathanGraniero/kflare/issues/73))
- **An account past its limit no longer holds up the others.** A 429 could keep a kind's only worker asleep inside a
  reconcile for the length of Cloudflare's block, up to the 5-minute reconcile timeout, for every account the manager
  serves. kflare now stops calling with that token and moves on, and also gives way when Cloudflare reports that a
  limit is nearly spent. Reconciles that wait take turns, with resources that have a change to make ahead of those
  only being checked, so a restart's backlog does not delay a change
- **A rate limit no longer turns resources `Ready=False`.** A resource that was `Ready` stays so, a
  `CloudflareAccount` included, whose going not-ready used to stop everything using it. Any other reports the new reason
  `RateLimited`
- Two metrics: `kflare_cloudflare_api_rate_limited_total` and `kflare_cloudflare_reconciles_deferred_total`, by account
- **kflare's own metrics.** `kflare_cloudflare_api_requests_total` and
  `kflare_cloudflare_api_request_duration_seconds` show what each controller sends to Cloudflare and how it answers, for
  both SDKs, `kflare_resources` how many resources are `Ready` and why not, by kind, and
  `kflare_drift_corrections_total` how often kflare undoes a change made outside it. So an alert no longer needs
  kube-state-metrics to see a resource that is not `Ready`, and can tell Cloudflare failing from the Kubernetes API
  failing. The deploy guide's [alert examples](docs/deploy.md#monitoring) use them.
  ([#75](https://github.com/JonathanGraniero/kflare/issues/75))
- **A failure now gives Cloudflare's `cf-ray` ID,** which Cloudflare support asks for: the log for each response with an
  error status, and a `TerminalError` or `APIError` condition for the first response that failed that way
- **A `CloudflareAccount` can limit which namespaces may use it.** With `spec.allowedNamespaces`, a label selector picks
  the namespaces, the way a Gateway API listener's `allowedRoutes` does. A resource in any other namespace reports
  reason `AccountNotAllowed`, and kflare makes no Cloudflare call for it, so a team that can edit its own namespace can
  no longer use another team's token
  ([deploy guide](docs/deploy.md#limiting-which-namespaces-may-use-an-account)).
  ([#77](https://github.com/JonathanGraniero/kflare/issues/77))

### The Helm chart

- **Trust your organization's CA, for a proxy that inspects TLS.** Behind an egress proxy that presents its own
  certificate for `api.cloudflare.com`, every call failed with `x509: certificate signed by unknown authority`, since
  the image trusts only the public roots. `trustedCA` names a ConfigMap or Secret holding a PEM bundle, which the
  controller trusts besides the public roots. `extraVolumes` and `extraVolumeMounts` are new too
  ([deploy guide](docs/deploy.md#network-access), [#89](https://github.com/JonathanGraniero/kflare/issues/89))

### GitOps

- **Health checks for Argo CD and Flux.** Argo CD judged no kflare resource, and Flux's default check took one for
  ready before kflare had reconciled it. The deploy guide now has a health check for every kflare kind in Argo CD (a
  Lua script for `argocd-cm`) and in Flux (`healthCheckExprs`, Flux 2.9 or newer for one entry): a resource is Healthy
  once `Ready` is `True` for its current spec, Degraded when Cloudflare refused it or a conflict or setting needs a
  person, Suspended while paused, and Progressing otherwise. So an application turns Degraded when Cloudflare refuses a
  record, and sync waves and `dependsOn` wait for a `Zone` to be ready
  ([deploy guide](docs/deploy.md#health-checks-in-argo-cd-and-flux),
  [#83](https://github.com/JonathanGraniero/kflare/issues/83))

### Development

- **`local/setup.sh` installs Argo CD and Prometheus too.** Argo CD comes with kflare's health check, to watch kflare
  resources sync in its UI, and Prometheus and Grafana with a kflare dashboard, which shows an e2e run as it goes
  however the suite runs the manager. `INSTALL_ARGOCD=0` and `INSTALL_PROMETHEUS=0` leave them out
  ([CONTRIBUTING.md](CONTRIBUTING.md#running-kflare-against-a-real-account))

### Known limitations

v0.4.1's, and two of the rate limit's: a token's budget lives in one manager's memory, and each kind still reconciles
one resource at a time. [ARCHITECTURE.md](ARCHITECTURE.md#known-limitations) explains each.

## v0.4.1 (alpha)

The sixth alpha release of kflare: the API is still `v1alpha1`, and it needs Kubernetes 1.34 or newer. It fixes a race
in the shared CRUD reconciler that v0.4.0 shipped with, which could upload a Worker twice, or mark an object kflare
created as adopted.

```sh
helm upgrade kflare oci://ghcr.io/jonathangraniero/charts/kflare --version 0.4.1 -n kflare-system \
  --values kflare-values.yaml
```

The image is `ghcr.io/jonathangraniero/kflare:0.4.1`, for `linux/amd64` and `linux/arm64`. The deploy guide's
[Verifying a release](docs/deploy.md#verifying-a-release) checks both signatures before you install. To install kflare
for the first time, follow the [README's quickstart](README.md#quickstart-expose-a-service-through-a-cloudflare-tunnel).

### Upgrading from v0.4.0

The CRDs, the controller's permissions and the chart's defaults are v0.4.0's, so the upgrade itself needs nothing.

A resource with `adopt-or-create` that v0.4.0 marked `kflare.dev/adopted` for an object it created stays marked, and
deleting it keeps the object, as for any adopted object. To have such an object deleted with its resource, set
`kflare.dev/deletion-policy: delete` on the resource first.

### The controller

- **A resource no longer acts on a stale read of itself.** The manager's cache can lag behind the status a reconcile
  wrote last, while that reconcile's own writes queue the next one. Reading no ID, the next reconcile found the object
  it had just created and wrote it again, or, with `adopt-or-create`, marked it adopted, so that deleting the resource
  would have kept it; reading a WorkerScript's previous hash, it uploaded the Worker a second time. The kinds of the
  shared CRUD reconciler now read the resource from the API server before they find, adopt, create or update an
  object, and wait for the cache when it is behind ([#131](https://github.com/JonathanGraniero/kflare/pull/131))

### Known limitations

v0.4.0's, unchanged: [ARCHITECTURE.md](ARCHITECTURE.md#known-limitations) explains each.

## v0.4.0 (alpha)

The fifth alpha release of kflare: the API is still `v1alpha1`, and it needs Kubernetes 1.34 or newer. Every kind but
`CloudflareAccount` now runs on a shared reconciler. `IPList`, `Tunnel` and `DNSRecord` are generated by kflare's code
generator, on Cloudflare's generated Go SDK; `Zone`, `TunnelConfiguration` and `WorkerScript` get their types and
wiring from it, while their fields and calls stay hand-written on cloudflare-go v0.119. **Manifests written for v0.3
apply unchanged**, but these kinds behave as the generated kinds do, and the chart now creates a
HorizontalPodAutoscaler, on by default: read [Upgrading from v0.3.0](#upgrading-from-v030) before upgrading. It is a
minor release because of those changes.

```sh
helm upgrade kflare oci://ghcr.io/jonathangraniero/charts/kflare --version 0.4.0 -n kflare-system \
  --values kflare-values.yaml
```

The image is `ghcr.io/jonathangraniero/kflare:0.4.0`, for `linux/amd64` and `linux/arm64`. The deploy guide's
[Verifying a release](docs/deploy.md#verifying-a-release) checks both signatures before you install. To install kflare
for the first time, follow the [README's quickstart](README.md#quickstart-expose-a-service-through-a-cloudflare-tunnel).

### Upgrading from v0.3.0

No manifest changes, and the controller's permissions are v0.3.0's. Of the CRDs, only `Tunnel`'s and `WorkerScript`'s
change, as [Every kind on a shared reconciler](#every-kind-on-a-shared-reconciler) says. If you manage the CRDs yourself
(`crds.enabled=false`), apply `config/crd/bases` from v0.4.0 first. Each existing resource keeps its Cloudflare object:
it records its claim at its first reconcile, without being marked adopted, and no Worker is uploaded again.

**The chart creates a HorizontalPodAutoscaler**, on by default, which then owns the Deployment's replica count:

- **`replicaCount` is ignored while `autoscaling.enabled` is `true`.** If you set `replicaCount: 2` to keep a standby,
  set `autoscaling.minReplicas: 2` instead, or `autoscaling.enabled: false` to go on using `replicaCount`
- **The autoscaler needs the metrics API**, which metrics-server provides. Without it, the Deployment keeps
  `autoscaling.minReplicas` replicas, one by default
- **The controller's resources change**: its CPU request from 10m to 100m, which the autoscaler's target is a share
  of, a CPU limit of 1, and its memory limit from 256Mi to 512Mi. Values that set `resources` replace only the keys
  they set

### Every kind on a shared reconciler

`IPList`, `Tunnel`, `DNSRecord`, `Zone`, `TunnelConfiguration` and `WorkerScript` move onto the shared CRUD reconciler.
They keep their spec fields, and now behave as the generated kinds do:

- **A Tunnel's `spec.name` can change.** It renames the tunnel in place, which cloudflare-go v0.119 could not do
- **Status gains `status.cloudflareMetadata.scriptName` on a WorkerScript**, set by its next upload
- **Tunnel, TunnelConfiguration and WorkerScript claim their objects**, in the labels `kflare.dev/tunnel-id`,
  `kflare.dev/tunnel-configuration-id` and `kflare.dev/worker-name`. A resource that would take over an object another
  one claims reports `NameConflict`, or `TunnelAlreadyConfigured`, rather than sharing it. A Zone records its zone in
  `kflare.dev/zone-id`, but two Zones may still name one Cloudflare zone, as they could before
- **A DNSRecord reports `NameConflict` for an identical record another DNSRecord manages**, where it used to try a
  create that Cloudflare refuses
- **A new Tunnel sends no `tunnel_secret`.** It is the password of a locally-managed tunnel; `cloudflared` runs a
  remotely-managed one with the token, which Cloudflare issues all the same (checked 2026-10-30)
- **A resource whose status was never written still deletes its object**, through its claim, as only IPList did
- **`ListInUse`'s message is the shared one**: the list, what to do and how to keep it. Its reason does not change

### The Helm chart

- **A HorizontalPodAutoscaler** (`autoscaling`), on by default: from 1 to 10 replicas, adding them once the pods'
  average CPU use has been above 80% of their request for 2 minutes. Only the leader reconciles, so the replicas it
  adds are standbys, which take over sooner if the leader goes; they add no reconcile capacity. Memory is left out
  by default, since the leader caches every Secret and the standbys nothing. The deploy guide's
  [Scaling and resources](docs/deploy.md#scaling-and-resources) says how it behaves and how to tune it
- **Resources from measurements**: requests of 100m CPU and 64Mi memory, limits of 1 CPU and 512Mi memory. The
  deploy guide lists what the controller uses idle, with 1,000 and 5,000 resources, while taking over from a leader
  and with many Secrets, and how to size its memory for a cluster's Secrets
  ([#70](https://github.com/JonathanGraniero/kflare/issues/70), its sizing part)
- **The PodDisruptionBudget** is created whenever the Deployment can run more than one replica: with autoscaling on,
  when `autoscaling.maxReplicas` is above 1, so a default install gets one. With `maxUnavailable: 1` it never blocks
  a drain of a single replica
- The chart refuses autoscaling with `maxReplicas` above 1 and `leaderElection: false`, since every replica would
  then reconcile, and a CPU or memory target without the matching request

### Development

- `hack/sizing` measures the controller's CPU and memory: it runs the image in Docker against an envtest API server,
  as a leader and a standby, while it adds Secrets and kflare resources and stops the leader
- Go code that builds these kinds' specs changes: their fields moved into inline structs, such as
  `DNSRecordSpecExtras`, so a composite literal names them. Reading `spec.tunnelRef` from Go does not change
- The samples of IPList, Tunnel and DNSRecord are generated now, so `config/samples` names other objects

### Known limitations

v0.2.0's, but for Tunnel renames, which now work: [ARCHITECTURE.md](ARCHITECTURE.md#known-limitations) explains each.
The limits of cloudflare-go v0.119 now apply only to `Zone`, `TunnelConfiguration` and `WorkerScript`.

## v0.3.0 (alpha)

The fourth alpha release of kflare: the API is still `v1alpha1`, and it needs Kubernetes 1.34 or newer. Five more kinds
are now generated by kflare's code generator, on Cloudflare's generated Go SDK, as the Rules products' kinds already
were: the three security rule kinds, `WAFCustomRule`, `RateLimitRule` and `ManagedRuleset`, so that every rule kind is
generated, and `R2Bucket` and `WorkerRoute`, the first of the kinds written before the generator to move onto it.
**The rule kinds' fields take the names of Cloudflare's API, so manifests written for v0.2 change**: read
[Upgrading from v0.2.1](#upgrading-from-v021) before upgrading. It is a minor release because of that change.
`R2Bucket` and `WorkerRoute` apply manifests unchanged, but behave differently in the ways their sections list. The
other kinds written before the generator (`Zone`, `DNSRecord`, `Tunnel`, `TunnelConfiguration`, `WorkerScript` and
`IPList`) are unchanged: they move onto it in later releases, whose notes list their changes the same way. The chart
also gains an Artifact Hub page with its license, CRDs and security report.

```sh
helm upgrade kflare oci://ghcr.io/jonathangraniero/charts/kflare --version 0.3.0 -n kflare-system \
  --values kflare-values.yaml
```

The image is `ghcr.io/jonathangraniero/kflare:0.3.0`, for `linux/amd64` and `linux/arm64`. The deploy guide's
[Verifying a release](docs/deploy.md#verifying-a-release) checks both signatures before you install. To install kflare
for the first time, follow the [README's quickstart](README.md#quickstart-expose-a-service-through-a-cloudflare-tunnel).

### Upgrading from v0.2.1

The chart's values and the controller's permissions are v0.2.1's, and so are the other CRDs but `R2Bucket`'s and
`WorkerRoute`'s, whose manifests need no change. Only the `WAFCustomRule`, `RateLimitRule` and `ManagedRuleset`
resources do; if this lists none, they need nothing:

```sh
kubectl get wafcustomrules,ratelimitrules,managedrulesets -A
```

Check your R2Buckets before upgrading as well. `spec.storageClass` defaults to `Standard`, and kflare now sets a
bucket's storage class: **a bucket whose class was set to `InfrequentAccess` outside kflare goes back to `Standard`**
unless its R2Bucket says `InfrequentAccess`. Pause such an R2Bucket before upgrading
(`kubectl annotate r2bucket <name> kflare.dev/paused=true`), apply its manifest with `storageClass: InfrequentAccess`
after the chart, then remove the annotation (`kubectl annotate r2bucket <name> kflare.dev/paused-`). An alert on a
WorkerRoute's `PatternOutsideZone` reason needs changing too ([`WorkerRoute`](#workerroute)).

For the three rule kinds:

1. **Rewrite their manifests in the new shape**, from the sections below, each with a manifest before and after. Keep
   them back for now: the v0.2.1 CRDs refuse the new fields (`unknown field "spec.ratelimit"`)
2. **Pause each `WAFCustomRule` with a `blockResponse`**, with `kubectl annotate wafcustomrule <name>
   kflare.dev/paused=true`. Upgraded, such a rule loses its response, and kflare would write it again without one
3. **Upgrade the chart**, which upgrades the CRDs. If you manage the CRDs yourself (`crds.enabled=false`), apply
   `config/crd/bases` from v0.3.0 first
4. **Apply the rewritten manifests right away**, then remove the annotations from step 2, with
   `kubectl annotate wafcustomrule <name> kflare.dev/paused-`. With Argo CD or Flux, sync them after the chart

Between steps 3 and 4, a stored resource has lost its old fields: the API server drops the fields the new CRD does not
know when it reads the resource. The `RateLimitRule` and `WAFCustomRule` sections below say what kflare does with
their Cloudflare rules until you apply the new shape. Until then a change to the resource's spec is refused
(`spec.id: Required value`), but one to its metadata or status is not, so it can still be paused, report its status
and be deleted.

### `ManagedRuleset`

- **`rulesetID` is now `id`**, the API's name for the ruleset an execute rule runs. A ManagedRuleset stored with
  `rulesetID` has no `id` after the upgrade, and cannot be updated until it gets one: apply your ManagedRuleset
  manifests with `id` right after upgrading
- `id` can change in place, which updates the deployment's rule to run the other ruleset; it was immutable
- The category and rule overrides are sent in the spec's order rather than sorted. Cloudflare keeps that order, so
  reordering them in the spec writes the rule again
- An empty `overrides.categories` or `overrides.rules` is refused: leave it out
- For Go clients: `ManagedRulesetCategoryOverride` and `ManagedRulesetRuleOverride` are now
  `ManagedRulesetOverridesCategory` and `ManagedRulesetOverridesRule`, and an override's `action` is a `string`

Before:

```yaml
spec:
  zoneRef:
    name: example-zone
  rulesetID: 77454fe2d30c4220b5701f6fdfb893ba
  expression: "true"
  overrides:
    categories:
      - category: wordpress
        action: log
```

After:

```yaml
spec:
  zoneRef:
    name: example-zone
  id: 77454fe2d30c4220b5701f6fdfb893ba
  expression: "true"
  overrides:
    categories:
      - category: wordpress
        action: log
```

### `RateLimitRule`

- **The rate limit moves under `ratelimit`**, the API's name for it: `characteristics`, `period`, `requestsPerPeriod`,
  `mitigationTimeout`, `countingExpression` and `requestsToOrigin`. **`blockResponse` is now `response`.** A
  RateLimitRule stored with the old fields has no rate limit after the upgrade, and cannot be updated until it gets
  one: apply your RateLimitRule manifests in the new shape right after upgrading. Until then its Cloudflare rule is
  left as it was
- Nothing defaults any more: set `action` (was `block`), `ratelimit.characteristics` (was `[ip.src]`),
  `ratelimit.period` (was 10), `ratelimit.mitigationTimeout` (was the period; 0 throttles, on Enterprise plans) and
  `response.statusCode` (was 429)
- `ratelimit.characteristics` must list `cf.colo.id`, which kflare no longer adds for you, and at least one other
  field. They are sent sorted
- For Go clients: `RateLimitRuleBlockResponse` is now `RateLimitRuleResponse`, the rate limit is a
  `RateLimitRuleRatelimit`, its characteristics are `[]string`, and its integers are `int64`, the optional ones
  pointers

Before:

```yaml
spec:
  zoneRef:
    name: example-zone
  expression: 'starts_with(http.request.uri.path, "/api/")'
  requestsPerPeriod: 100
  blockResponse:
    contentType: application/json
    content: '{"error":"rate limited"}'
```

After:

```yaml
spec:
  zoneRef:
    name: example-zone
  expression: 'starts_with(http.request.uri.path, "/api/")'
  action: block
  ratelimit:
    characteristics: [cf.colo.id, ip.src]
    period: 10
    requestsPerPeriod: 100
    mitigationTimeout: 10
  response:
    statusCode: 429
    contentType: application/json
    content: '{"error":"rate limited"}'
```

### `WAFCustomRule`

- **A skip rule's parameters move to the spec's root**, as the API names them: `skip.remainingRules: true` is now
  `ruleset: current`, and `skip.phases` and `skip.products` are `phases` and `products`. **`skip.log` is now
  `logging.enabled`**, and **`blockResponse` is now `response`**
- A WAFCustomRule stored with the old fields loses them after the upgrade:
  - A skip rule then has no parameters, which Cloudflare refuses (20115): kflare reports `TerminalError` and leaves
    the Cloudflare rule as it was until you apply the manifest in the new shape
  - A block rule with a `blockResponse` becomes a plain block rule, and kflare writes its Cloudflare rule again
    without the response. Pause such rules (`kflare.dev/paused: "true"`) before upgrading, apply them in the new
    shape, then remove the annotation
- Nothing defaults any more: set `response.statusCode` (was 403). A skip rule without `logging` still logs its
  matches, Cloudflare's default, which kflare no longer sends itself
- New: `phase: current` skips the rest of the phase, the custom rulesets that run later in it included. It combines
  with `products`, but not with `phases` or `ruleset`
- For Go clients: `WAFCustomRuleSkip`, `WAFCustomRuleSkipPhase`, `WAFCustomRuleSkipProduct` and
  `WAFCustomRuleBlockResponse` are gone. The phases and products are `[]string`, the response is a
  `WAFCustomRuleResponse` whose `statusCode` is an `int64`, and logging is a `WAFCustomRuleLogging`

Before:

```yaml
spec:
  zoneRef:
    name: example-zone
  expression: 'http.request.uri.path eq "/healthz"'
  action: skip
  skip:
    remainingRules: true
    phases: [http_ratelimit]
    log: false
---
spec:
  zoneRef:
    name: example-zone
  expression: 'http.request.uri.path wildcard "/admin*"'
  action: block
  blockResponse:
    contentType: text/plain
    content: Blocked
```

After:

```yaml
spec:
  zoneRef:
    name: example-zone
  expression: 'http.request.uri.path eq "/healthz"'
  action: skip
  ruleset: current
  phases: [http_ratelimit]
  logging:
    enabled: false
---
spec:
  zoneRef:
    name: example-zone
  expression: 'http.request.uri.path wildcard "/admin*"'
  action: block
  response:
    statusCode: 403
    contentType: text/plain
    content: Blocked
```

### `R2Bucket`

- **`jurisdiction`**: `default`, `eu` or `us` keep the bucket's objects in that jurisdiction (`fedramp` and
  `fedramp-high` need a FedRAMP account). Each jurisdiction has buckets of its own, so two R2Buckets can name buckets
  of the same name in different jurisdictions. It defaults to `default`, the only jurisdiction kflare reached before,
  and cannot change
- **`storageClass`**: `Standard` or `InfrequentAccess`, the class of objects uploaded to the bucket without one of
  their own, changed in place. It defaults to `Standard`, **so a bucket whose class was set to `InfrequentAccess`
  outside kflare is set back to `Standard`** unless its R2Bucket says `InfrequentAccess`
- A WorkerScript does not bind an R2Bucket outside the default jurisdiction yet: it reports
  `R2BucketJurisdictionUnsupported` (it still uploads through the legacy SDK, whose binding has no jurisdiction)
- Status: `cloudflareMetadata.bucketName` records the bucket kflare created or adopted, and `creationDate` is
  Cloudflare's timestamp as a string. `kubectl get r2buckets` shows the jurisdiction, the bucket and its location
- The claim label stays `kflare.dev/r2-bucket-name`, so an upgraded R2Bucket keeps its bucket
- For Go clients: `R2BucketNameLabel` is now `R2BucketIDLabel`, and `R2BucketCloudflareMetadata.CreationDate` a
  `string`

Before and after: a v0.2.1 manifest, such as

```yaml
spec:
  accountRef:
    name: example-account
  name: example-assets
  locationHint: weur
```

reads back with the defaults:

```yaml
spec:
  accountRef:
    name: example-account
  name: example-assets
  locationHint: weur
  jurisdiction: default
  storageClass: Standard
```

### `WorkerRoute`

- The spec and status are unchanged: `zoneRef`, `pattern` and an optional `workerScriptRef`, and `routeID`, `zoneID`
  and `script` in `status.cloudflareMetadata`. A v0.2.1 manifest applies and reads back as it is
- **A pattern outside the zone is reported as Cloudflare's refusal**: `TerminalError`, with Cloudflare's message
  ("Route pattern must include zone name: example.com", 10022), where kflare reported `PatternOutsideZone` before
  calling Cloudflare. An alert on `PatternOutsideZone` needs changing
- A claim on a route counts only from a WorkerRoute whose Zone is for the same Cloudflare zone, through any Zone
- The sample in `config/samples` is generated: one route, kept on deletion. The exclusion route it showed is a
  WorkerRoute without `workerScriptRef`, as before

### Generated kinds

- A claim on a `KVNamespace`'s, `D1Database`'s or `R2Bucket`'s Cloudflare object counts only from a resource that uses
  the same Cloudflare account, through any `CloudflareAccount`, and on a `WorkerRoute`'s from one in the same
  Cloudflare zone, through any `Zone`. One whose `CloudflareAccount` or `Zone` is gone no longer keeps another
  resource from adopting the object

### The Helm chart

- **The chart's Artifact Hub page** lists its license, its CRDs with an example of each, each release's changes, and
  the controller image, which Artifact Hub now scans for its security report. It found no image before: it renders a
  chart for Kubernetes 1.29 to find them, which the chart refuses
  ([#90](https://github.com/JonathanGraniero/kflare/issues/90))

### The controller

- A Ready condition no longer ends in a blank message when Cloudflare's error holds only spaces: it names the HTTP
  status, as it does for an error without a message. Found by the new fuzz tests
  ([#108](https://github.com/JonathanGraniero/kflare/issues/108))

### Known limitations

v0.2.0's, unchanged: [ARCHITECTURE.md](ARCHITECTURE.md#known-limitations) explains each.

## v0.2.1 (alpha)

The third alpha release of kflare: the API is still `v1alpha1`, and it needs Kubernetes 1.34 or newer. It is the first
signed release, with SBOMs and provenance for the image, and any resource can now be paused with an annotation.

```sh
helm upgrade kflare oci://ghcr.io/jonathangraniero/charts/kflare --version 0.2.1 -n kflare-system \
  --values kflare-values.yaml
```

The image is `ghcr.io/jonathangraniero/kflare:0.2.1`, for `linux/amd64` and `linux/arm64`. The deploy guide's
[Verifying a release](docs/deploy.md#verifying-a-release) checks both signatures before you install. To install kflare
for the first time, follow the [README's quickstart](README.md#quickstart-expose-a-service-through-a-cloudflare-tunnel).

### Upgrading from v0.2.0

Nothing to change: the CRDs, the controller's permissions and the chart's defaults are v0.2.0's.

### Releases

- **The controller image and the chart are signed** with cosign, keyless: Sigstore issues the signing certificate to
  kflare's release workflow, for the release's tag, and records the signature in its public transparency log. Each
  platform's image comes with an SPDX SBOM and SLSA provenance, stored in the signed image index, and the GitHub
  release has the SBOMs as files, each with a Sigstore bundle. The deploy guide's
  [Verifying a release](docs/deploy.md#verifying-a-release) has the commands, and a Kyverno policy that admits only
  signed kflare images ([#84](https://github.com/JonathanGraniero/kflare/issues/84))

### The Helm chart

- **`image.digest`** runs the controller image by digest instead of by tag: set it to the digest whose signature you
  verified

### The controller

- **Pausing a resource**: with the annotation `kflare.dev/paused: "true"`, kflare leaves the resource and its Cloudflare
  object alone, neither reverting changes made in Cloudflare nor applying changes to the spec, until the annotation is
  removed. A paused resource being deleted keeps its finalizer until then. `Ready` keeps its status and takes the
  reason `Paused` ([#81](https://github.com/JonathanGraniero/kflare/issues/81))

### Known limitations

v0.2.0's, unchanged: [ARCHITECTURE.md](ARCHITECTURE.md#known-limitations) explains each.

## v0.2.0 (alpha)

The second alpha release of kflare: the API is still `v1alpha1`, and it needs Kubernetes 1.34 or newer. It hardens
the Helm chart for production ([#67](https://github.com/JonathanGraniero/kflare/issues/67)), bounds every call to
Cloudflare with timeouts, can check every resource for drift on a schedule, records Kubernetes Events, and adds a
new kind, `ManagedTransform`. v0.1.0's notes announced the chart hardening as v0.1.1; it ships as a minor release
instead, because upgrading changes how Prometheus scrapes kflare (see below).

```sh
helm upgrade kflare oci://ghcr.io/jonathangraniero/charts/kflare --version 0.2.0 -n kflare-system \
  --values kflare-values.yaml
```

The image is `ghcr.io/jonathangraniero/kflare:0.2.0`, for `linux/amd64` and `linux/arm64`. To install kflare for
the first time, follow the [README's quickstart](README.md#quickstart-expose-a-service-through-a-cloudflare-tunnel).

### Upgrading from v0.1.0

**Metrics are served over HTTPS, and only to callers allowed to read them.** A scrape set up for v0.1.0 fails with
401 or 403 until it changes, on the same port (8080):

- **With the chart's ServiceMonitor**, nothing changes in your values: it scrapes over HTTPS with Prometheus' own
  ServiceAccount token. kube-prometheus-stack's Prometheus is already allowed; any other needs its ServiceAccount
  bound to the `kflare-metrics-reader` ClusterRole (the deploy guide's
  [Monitoring](docs/deploy.md#monitoring) has the binding)
- **Any other scraper** must use HTTPS, send a bearer token whose user is bound to `kflare-metrics-reader`, and either
  skip verifying the self-signed certificate or trust one from `metrics.certSecret`
- **To keep v0.1.0's plain HTTP**, set `metrics.secure: false`

**If you manage the CRDs yourself** (`crds.enabled=false`), apply `config/crd/bases` from v0.2.0 before upgrading
the chart: it adds the `ManagedTransform` CRD, which the controller watches, and puts every CRD in the `kflare`
category.

### The Helm chart

- **Metrics over HTTPS with authentication and authorization**, on by default (`metrics.secure`). A request needs a
  bearer token that the API server authenticates and authorizes for `get` on `/metrics`, which the new
  `kflare-metrics-reader` ClusterRole grants. The controller's ClusterRole may create TokenReviews and
  SubjectAccessReviews to check them. `metrics.certSecret` serves a certificate from a Secret, such as one
  cert-manager issues, instead of a self-signed one, and the ServiceMonitor then verifies it
- **A PodDisruptionBudget** with `maxUnavailable: 1` when `replicaCount` is above 1, so that a node drain evicts one
  controller pod at a time (`podDisruptionBudget`). A single replica gets none, so it never blocks a drain
- **An opt-in NetworkPolicy** (`networkPolicy`): scrapes of the metrics port in, from the sources you select; DNS, the
  Kubernetes API server and port 443 (Cloudflare) out

### The controller

- `--metrics-secure` also authenticates and authorizes each request now, with a TokenReview and a SubjectAccessReview;
  an allowed token is trusted for a minute. Before, it only turned on TLS
- `--metrics-cert-path` serves the metrics certificate and key from a directory (`tls.crt`, `tls.key`), reloaded
  when they change
- `--default-deletion-policy`, the chart's `defaultDeletionPolicy`: `retain` keeps the Cloudflare objects of deleted
  resources, unless a resource says `kflare.dev/deletion-policy: delete`. The default, `delete`, keeps v0.1.0's
  behavior ([#80](https://github.com/JonathanGraniero/kflare/issues/80))
- Every change of a resource's Ready condition to another status or reason is recorded as an Event, `Normal` when
  it turns True and `Warning` when it turns False, so `kubectl describe` shows the resource's history. The
  controller's ClusterRole may create and patch `events.k8s.io` Events
  ([#56](https://github.com/JonathanGraniero/kflare/issues/56))
- **Timeouts on every call to Cloudflare**, so that one that gets no answer cannot stall a controller: 10 seconds for
  a TLS handshake, a minute for a response to start, two for a whole request, and an HTTP/2 connection that goes 30
  seconds without a word is pinged and closed if the ping gets no answer. Before, a call could wait forever
  ([#72](https://github.com/JonathanGraniero/kflare/issues/72))
- `--reconcile-timeout`, the chart's `reconcileTimeout` (5 minutes by default): a reconcile that runs longer ends with
  reason `APIError` and is retried with back-off, and its controller goes on to the next resource
- `--drift-check-interval`, the chart's `driftCheckInterval`, off by default: every resource is checked against
  Cloudflare that long after each successful reconcile, give or take a tenth, so that a change made outside kflare is
  corrected within about the interval instead of at the 10-hour resync. The deploy guide says how to pick one for the
  number of resources ([#55](https://github.com/JonathanGraniero/kflare/issues/55))

### Resource kinds

- **`ManagedTransform`**: a zone's managed transforms, the request and response headers Cloudflare adds or removes,
  turned on and off by ID. One ManagedTransform configures a zone, and deleting it turns them all off unless it
  adopted them. It needs Zone · Managed Headers · Edit
- **Every kind is in the `kflare` category**, so `kubectl get kflare` lists the resources of all of them, in one
  namespace (`-n`) or in all (`-A`) ([#54](https://github.com/JonathanGraniero/kflare/issues/54))

### Known limitations

Those of v0.1.0, except the two this release fixes (no Kubernetes Events, and metrics over plain HTTP).
[ARCHITECTURE.md](ARCHITECTURE.md#known-limitations) explains each:

- **Drift is corrected promptly only with a drift check interval** (`driftCheckInterval`). Without one, the default,
  a change made outside kflare waits for the next reconcile, at worst the 10-hour resync
- **Adoption goes by key** (a name, a title, a pattern), never by ID. Tunnel names are not unique: a Tunnel adopts the
  first one listed with its name
- **Ownership is recorded in the cluster**, except for rules, which carry a ref in Cloudflare. A cluster rebuilt from
  git sees its existing objects as `AlreadyExists` until they are adopted; the deploy guide's
  [Moving to a new cluster](docs/deploy.md#moving-to-a-new-cluster) describes how
- **Rule order covers kflare's rules only.** Rules created outside kflare keep their place
- **Some limits of cloudflare-go v0.119**, which most controllers still use (the generated kinds and the rule kinds
  use v7): Tunnels cannot be renamed, `originRequest` timeouts are not exposed, and R2 buckets live in the default
  jurisdiction only

## v0.1.0 (alpha)

The first release of kflare, a Kubernetes operator that manages Cloudflare through custom resources. It is an alpha:
the API is `v1alpha1`, and fields can still change between releases. It needs Kubernetes 1.34 or newer.

```sh
helm install kflare oci://ghcr.io/jonathangraniero/charts/kflare \
  --version 0.1.0 --namespace kflare-system --create-namespace
```

The image is `ghcr.io/jonathangraniero/kflare:0.1.0`, for `linux/amd64` and `linux/arm64`. Start with the
[README's quickstart](README.md#quickstart-expose-a-service-through-a-cloudflare-tunnel), and the
[deploy guide](docs/deploy.md) for installing with Argo CD or Flux and running kflare in production.

### Resource kinds

| Area | Kinds |
|---|---|
| Accounts | `CloudflareAccount` (cluster-scoped; a token Secret per account) |
| DNS | `Zone`, `DNSRecord` (`tunnelRef` points a hostname at a `Tunnel`) |
| Tunnels | `Tunnel` (its token written to a Secret for `cloudflared`), `TunnelConfiguration` |
| Workers and storage | `WorkerScript`, `WorkerRoute`, `KVNamespace`, `R2Bucket`, `D1Database` |
| Security | `WAFCustomRule`, `RateLimitRule`, `ManagedRuleset`, `IPList` |
| Rules | `TransformRule`, `RedirectRule`, `CacheRule`, `ConfigurationRule`, `OriginRule` |

Every kind is tested live against a real Cloudflare account on the Free plan, with a token holding only the
permissions the deploy guide lists.

### Adoption and deletion

- kflare creates the Cloudflare objects its resources describe, and **never takes over an existing object** unless the
  resource is annotated `kflare.dev/adoption-policy: adopt` (adopt it, never create one) or `adopt-or-create`.
  Otherwise the resource reports `AlreadyExists` and changes nothing.
- Deleting a resource deletes the object kflare created, and **keeps an object it adopted**.
  `kflare.dev/deletion-policy: retain` keeps any object, and `delete` deletes even an adopted one.
- Deleting a `KVNamespace` or `D1Database` deletes its data. kflare never deletes objects in an R2 bucket.
- Resources can be deleted in any order, a whole namespace included: parents wait for the resources that need them.

See [Adoption and ownership](ARCHITECTURE.md#adoption-and-ownership) and [Deletion](ARCHITECTURE.md#deletion).

### The Helm chart

- Installs and upgrades the CRDs as templates, and keeps them on uninstall (`helm.sh/resource-policy: keep`)
- Runs the controller under the restricted Pod Security Standard, with leader election, so extra replicas stand by
- Adds kflare's namespaced kinds to the built-in `edit` and `admin` roles, and every kind to `view`;
  `CloudflareAccount` is left to cluster administrators
- Serves Prometheus metrics, with an optional ServiceMonitor; `values.schema.json` validates the values

### Known limitations

- **Drift is not corrected promptly.** A change made outside kflare is corrected on the next reconcile, which can be up
  to 10 hours away. Changing the resource, even an annotation, reconciles it straight away.
- **Adoption goes by key** (a name, a title, a pattern), never by ID. Tunnel names are not unique: a Tunnel adopts the
  first one listed with its name.
- **Ownership is recorded in the cluster**, except for rules, which carry a ref in Cloudflare. A cluster rebuilt from
  git sees its existing objects as `AlreadyExists` until they are adopted; the deploy guide's
  [Moving to a new cluster](docs/deploy.md#moving-to-a-new-cluster) describes how.
- **Rule order covers kflare's rules only.** Rules created outside kflare keep their place.
- **Some limits of cloudflare-go v0.119**, which most controllers still use: Tunnels cannot be renamed, `originRequest`
  timeouts are not exposed, and R2 buckets live in the default jurisdiction only.
- **No Kubernetes Events yet**: the `Ready` condition and the controller's log say what happened.
- **Metrics are served over plain HTTP** without authentication, inside the cluster.

### Coming in v0.1.1

The chart will serve metrics over HTTPS with authentication and authorization by default, which changes how
Prometheus scrapes kflare. It will also create a PodDisruptionBudget when `replicaCount` is above 1, and gain an opt-in
NetworkPolicy. The release notes will say what to change.
