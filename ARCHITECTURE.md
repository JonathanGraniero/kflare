# kflare architecture

This document explains how kflare's controllers behave and why: how they find and own Cloudflare resources, when they
notice drift, how they handle errors, and what happens on deletion. It describes the code as it is today, including
its known limitations. What may come next is in [ROADMAP.md](./ROADMAP.md).

## Resource model

```
Secret (API token)
  └─ CloudflareAccount (cluster-scoped)
       ├─ Zone (namespaced)
       │    ├─ DNSRecord (same namespace, via zoneRef; tunnelRef points it at a Tunnel)
       │    ├─ WorkerRoute (same namespace, via zoneRef; runs a WorkerScript)
       │    ├─ CustomHostname (same namespace, via zoneRef; a Cloudflare for SaaS zone)
       │    ├─ WAFCustomRule (same namespace, via zoneRef)
       │    ├─ RateLimitRule (same namespace, via zoneRef)
       │    ├─ ManagedRuleset (same namespace, via zoneRef)
       │    ├─ TransformRule (same namespace, via zoneRef)
       │    ├─ RedirectRule (same namespace, via zoneRef)
       │    ├─ CacheRule (same namespace, via zoneRef)
       │    ├─ ConfigurationRule (same namespace, via zoneRef)
       │    ├─ OriginRule (same namespace, via zoneRef)
       │    ├─ ManagedTransform (same namespace, via zoneRef; one per Cloudflare zone)
       │    └─ ZoneSettings (same namespace, via zoneRef; one per Cloudflare zone)
       ├─ Tunnel (namespaced)
       │    ├─ TunnelConfiguration (same namespace, via tunnelRef)
       │    └─ DNSRecord (same namespace, via tunnelRef: a proxied CNAME to the tunnel)
       ├─ WorkerScript (namespaced; binds KVNamespaces via kvNamespaceRef, R2Buckets via r2BucketRef)
       ├─ KVNamespace (namespaced)
       ├─ R2Bucket (namespaced)
       ├─ D1Database (namespaced)
       └─ IPList (namespaced; rule expressions use it as $<name>)
```

Every namespaced resource resolves its credentials through this chain at reconcile time: a DNSRecord reads its Zone, the
Zone's CloudflareAccount, and the account's token Secret. Nothing caches a token between reconciles, so rotating the
Secret takes effect on the next reconcile.

A `CloudflareAccount` is cluster-scoped, so by default a resource in any namespace can name it. Its
`spec.allowedNamespaces` limits that to the namespaces a label selector picks. `resolveAccountToken` is the one way a
resource reaches a token, and it checks the namespace first, before the account's readiness or its Secret, so a
resource elsewhere reports `AccountNotAllowed` and kflare makes no Cloudflare call for it. The resources that reach an
account through a parent, a Zone or a Tunnel, use one in their own namespace, so the namespace asking is theirs either
way. It fails closed: a selector kflare cannot read, or a namespace it cannot read, allows nothing, and an invalid
selector also turns the account `Ready=False` with reason `InvalidAllowedNamespaces`, since the CRD's schema cannot
check one. A kind that names its account follows the account and the labels of its namespace through watches. A zone's
kind follows its Zone, which does the same. Without a selector, relabelling a namespace reconciles nothing.

A `Zone` is namespaced, and a rule or a settings resource names one in its own namespace. A `DNSRecord` or a
`WorkerRoute` may name one in another namespace (`zoneRef.namespace`), so that a platform team keeps the Zone and
application teams their records. The Zone's `spec.allowedReferences` then decides: each entry allows some namespaces,
by a label selector, some hostnames, exact or below a `*.` wildcard. `checkZoneReference`
(`internal/controller/zonereference.go`) asks it for the resource's namespace and the hostname its spec holds (a
record's name, the host of a route's pattern) on every reconcile, before the Zone's readiness and before any
Cloudflare call; a resource no entry allows reports `ZoneReferenceNotAllowed`. It fails closed, as the account's check
does. Two things follow from the Zone being the grant:

- The Zone's account is asked about the Zone's namespace (`spec.allowedNamespaces`), not the resource's: the account
  is used through the Zone
- The hostname of the Cloudflare object is checked as well as the spec's. A resource names its object by an ID, in its
  status or its claim label, and whoever may edit the resource may write that label. So before kflare updates or
  deletes an object for a resource in another namespace, it reads the object and leaves one whose hostname the Zone
  does not allow. An object a resource finds, adopts or creates is found by its spec's hostname, which the Zone
  already allowed

The same goes for any resource being deleted that does not claim, in both its status and its claim label, the object
it would delete: a reconcile that failed before it wrote status leaves the object in the claim label alone, and so may
a person, and an observed resource switched to `manage` keeps in status an object another resource manages (see
[Observing a resource](#observing-a-resource)). kflare deletes that object only when no other resource claims it, and
otherwise leaves it with a Warning Event of the kind's conflict reason, so that someone who may edit resources in one
namespace cannot have kflare delete an object a resource elsewhere manages. When only the claim label names it, the
object must also be the one the spec describes: the one the resource finds by its key (a record's name, type and
content, a KV namespace's title, a route's pattern), as a resource that claims and adopts nothing would. Any other is
left the same way, in the Zone's own namespace too, and for the account's kinds, which have no hostname: nothing in a
cluster claims the objects of another cluster that shares its zone or account. So is the object of a resource whose
spec cannot be resolved, because a resource it references is gone or not ready, with that reference's reason.

Such a resource follows its Zone, in whichever namespace, and its own namespace's labels through watches. A Zone being
deleted waits for the resources in other namespaces that it allows, as for those in its own; one it does not allow has
no call to make through it, and does not hold it back, which any namespace could otherwise do to any Zone.

An installation can be scoped, so that several share a cluster: to the namespaces `--watch-namespaces` lists, and to
the resources whose labels match `--watch-selector` (`internal/controller/watchscope.go`). The manager's cache then
holds only the kflare resources of its scope, and the Secrets and ConfigMaps of the namespaces it watches, so its
controllers never see another installation's resources, nor their finalizers. Every installation caches every
`CloudflareAccount`, and manages those whose labels match its selector and whose token Secret is in a namespace it
watches: the tokens it can read. Two installations whose scopes do not overlap therefore never manage one account. A
resource uses only an account its installation manages, which `resolveAccountToken` checks first: so the account's
deletion, which waits for every resource that uses it, sees them all, and releasing its token Secret sees every account
of every installation that uses the Secret. A reference to a resource the selector leaves out, which the cache does not
hold, is told from a missing one by a read past the cache (`getReference`). Either way the resource reports
`NotWatched`, and kflare makes no Cloudflare call for it. The scope reaches every reconcile and watch handler through
their context, which derives from the manager's base context.

Apart from that scope, an installation reads and writes Secrets only in the namespaces `--secret-namespaces` lists,
which the chart sets to the release namespace and its `secretNamespaces`, and for which it grants the Secret rules in a
Role each and none in the ClusterRole (`hack/chartrbac` splits them from the markers' rules). The manager's cache then
holds a Secret informer for those namespaces alone (`cache.Options.ByObject`): a cluster-wide one would be refused, and
the cache would never sync. A cached read of a Secret elsewhere fails with an error that is not a NotFound, so each of
the three paths that use a Secret checks the namespace first (`secretNamespaceNotAllowed`) and reports
`SecretNamespaceNotAllowed`, with no Cloudflare call: an account's token Secret (`accountToken`, which every
resource's credentials go through), a Tunnel's token Secret in its own namespace (its `resolve` hook, before the tunnel
is created), and a WorkerScript's secret bindings (`bindingSecret`). Unlike `NotWatched`, a deletion that meets it is
retried, as `SecretNotFound` is: the installation is missing a namespace in its list, which an upgrade from a release
that used Secrets everywhere most likely left out, rather than another installation's token. Token protection leaves a
Secret it may not use alone. Without the flag, as with the chart's `rbac.clusterWideSecrets` or `watchNamespaces`, the
installation uses Secrets wherever it watches.

A WorkerScript's secret binding never reads a `CloudflareAccount`'s token Secret. A Worker's code can return what it
binds, so the binding would hand the API token to whoever may apply a WorkerScript in the Secret's namespace, with no
permission to read the Secret. `bindingSecret` refuses it with reason `BindingSecretNotAllowed`, and nothing is
uploaded: before the read, a Secret that any account names (`isTokenSecret`: its `spec.tokenSecretRef`, or
`status.protectedTokenSecret` while it still protects one it named before), and after it, one that still carries
`kflare.dev/token-protection`, which an account that is gone or out of reach left on a Secret that may still hold a
token. Should the accounts not be listed, the binding is refused and asked for again after a minute.

Each controller declares a narrow interface over the Cloudflare SDK (for example `DNSRecordAPI`) holding only the calls it
makes. Each is part of a cloudflare-go v7 service, built from the production client's v7 options
(`pkg/cloudflare.Client`), or the client itself for `CloudflareAccountAPI`. Tests inject fakes.

## The reconcile loop

Every controller follows the same shape:

1. Stop if the resource is paused, reporting it, before anything else (see [Pausing a resource](#pausing-a-resource)).
2. Handle deletion if the resource is being deleted (see [Deletion](#deletion)).
3. Add the `kflare.dev/finalizer` finalizer and return; the update re-triggers the reconcile.
4. Resolve the parent resource and credentials. If the parent is missing or not ready, report `Ready=False` and wait
   for the parent's watch event; if it, or the account, is outside the installation's scope, report `NotWatched`
   (see [Resource model](#resource-model)).
5. Observe: fetch the Cloudflare resource by the ID stored in status (a rule: by its ref, see [Rules](#rules)). If there
   is no ID, or Cloudflare says it no longer exists, look for an existing resource with the same key: the resource's
   own, one to adopt if its adoption policy allows, or none, and then create one (see
   [Adoption and ownership](#adoption-and-ownership)).
6. Compare the spec with what Cloudflare reported, and write to Cloudflare only when they differ.
7. Record IDs and metadata in status and set `Ready=True`.

A DNSRecord with a `tunnelRef` has a second parent, its Tunnel. It waits until the Tunnel is ready with an ID
(`TunnelNotFound`, `TunnelNotReady`), and refuses a Tunnel that uses another CloudflareAccount than its Zone
(`AccountMismatch`): Cloudflare routes a tunnel's traffic only for DNS records in the tunnel's account. The record is
then a CNAME to `<tunnel ID>.cfargotunnel.com`, always proxied. Checked live on 2026-10-20: Cloudflare accepts an
unproxied CNAME to a tunnel, but it resolves to a private IPv6 address the internet cannot reach, so the CRD refuses
`proxied: false` with a `tunnelRef`. Cloudflare also accepts a CNAME to a tunnel ID that does not exist, so the check is
kflare's. And a proxied record's TTL is always automatic: Cloudflare stores 1 whatever it is sent, so the CRD refuses
another `ttl` on any proxied record, which would otherwise be written again on every reconcile.

Every kind but CloudflareAccount runs this loop through a shared reconciler: KVNamespace, D1Database, R2Bucket,
WorkerRoute, CustomHostname, IPList, Tunnel, DNSRecord, Zone, TunnelConfiguration and WorkerScript through the shared
CRUD reconciler
(`internal/controller/crudresource_controller.go`), what a kind does beyond the loop being its hooks
(`internal/controller/<kind>_hooks.go`), WAFCustomRule,
RateLimitRule, ManagedRuleset, TransformRule, RedirectRule, CacheRule, ConfigurationRule and OriginRule through the
shared rule controller (see [Rules](#rules)), and ManagedTransform and ZoneSettings through the shared settings
controller (see [Settings](#settings)). A generated kind only describes its Cloudflare calls, its adoption key, what it
compares, what keeps its object from being deleted and what depends on it. A CRUD kind's object is in an account, or in
a zone, which a resource names with its `zoneRef` and reaches its account through, as WorkerRoute does. Its adoption
finds the object in the parent's list by its key, then reads it by its ID: a list may show less than a read, as D1's
does. A list comes in pages, or in one, as a zone's Worker routes do. An object whose key is its ID (an R2 bucket's
name) is read by its key instead, and never listed. Where something besides the parent and the ID names the object in
every call (an R2 bucket's jurisdiction), every call sends it. A field that names a resource of another kind in the
namespace, as WorkerRoute's `workerScriptRef` names a WorkerScript, makes the resource wait until that resource is ready
(`WorkerScriptNotFound`, `WorkerScriptNotReady`) and uses its own CloudflareAccount (`AccountMismatch`), then sends
what it gives: the Worker's name. Unset, it sends nothing. kflare-gen writes that description from the
kind's entry in `generator/generator.yaml`, cloudflare-go v7
and Cloudflare's OpenAPI spec: its API types (`api/v1alpha1/zz_generated.<kind>_types.go`), its controller
(`internal/controller/zz_generated.<kind>.go`), and a table of envtest specs that the shared specs of its shape run on
(`zz_generated.<kind>_test.go`). The generated kinds register together (`SetupGeneratedReconcilers`), and each counts as
a user of its CloudflareAccount or its Zone.

Step 6 is deliberate: an idle reconcile makes read calls only. The live e2e suite checks this for DNSRecord,
WAFCustomRule, RateLimitRule, ManagedRuleset, TransformRule (each type), RedirectRule, CacheRule, ConfigurationRule,
OriginRule, IPList and TunnelConfiguration, whose comparison ignores what Cloudflare adds on its own (an empty
`originRequest`, `warp-routing` disabled) so an unchanged config does not bump its version. A zone's managed transforms
carry no version to check this by, so ManagedTransform's envtest specs check it instead.

## When drift is detected

kflare corrects drift whenever a resource is reconciled, unless it is paused (see
[Pausing a resource](#pausing-a-resource)), but **a change made in the Cloudflare dashboard or API does not by itself
trigger a reconcile**. Reconciles are triggered by:

- a change to the resource itself, including a metadata-only change such as an annotation;
- a change to a watched dependency (for example a Zone becoming ready re-triggers its DNSRecords; a ConfigMap or Secret
  change re-triggers WorkerScripts that use it);
- a scheduled retry after an error (see below);
- a drift check, when the manager has a drift check interval (`--drift-check-interval`, the chart's
  `driftCheckInterval`): every successful reconcile schedules the next one that long later, moved by up to a tenth of
  the interval either way at random, so that resources synced together, as after a restart, spread their checks;
- for a CloudflareAccount, its token check (`--token-check-interval`, the chart's `tokenCheckInterval`, an hour by
  default), and a check just after its token expires (see [API tokens](#api-tokens));
- the informer resync, which re-reconciles every resource. kflare does not set a sync period, so it uses
  controller-runtime's default of **10 hours**.

With a drift check interval, a record edited in the dashboard is checked at most 1.1 times the interval later: 66
minutes with the chart's default of `1h`, or longer while kflare holds calls back for the rate limit. Without one (the chart's `driftCheckInterval: ""`, and the flag's own
default, as under `make run`), a successful reconcile does not schedule another one, and the record can stay changed
for up to about 10 hours before kflare reverts it. A drift check is an ordinary reconcile, idle when nothing changed (see
[The reconcile loop](#the-reconcile-loop)). It reads the object from Cloudflare and writes only what differs. The
reads are one call for most kinds and two for a Tunnel (the tunnel and its token). An IPList takes two, plus one per
500 items past the first 500. The short requeues stay as they are: an IPList whose items Cloudflare is replacing checks
every 2 seconds, and a rule that moved other rules checks their order again 10 seconds later, whatever the interval. A
CloudflareAccount's drift check validates its token again, and so does its token check, whichever comes first.

To force a reconcile, change the resource's metadata:

```sh
kubectl annotate dnsrecord my-record kflare.dev/reconcile-at="$(date +%s)" --overwrite
```

What each controller compares when it does reconcile:

| Resource | Drift detected on |
|---|---|
| `CloudflareAccount` | The token's status and expiry, as Cloudflare's token verification reports them, and the account read with the token, on every reconcile (see [API tokens](#api-tokens)) |
| `Zone` | Zone type and `spec.plan`; recreated if deleted externally |
| `DNSRecord` | Content, TTL, proxied, priority (when set), comment, tags, structured data; recreated if deleted externally. With a `tunnelRef`, the content is the Tunnel's hostname, `<tunnel ID>.cfargotunnel.com`, and proxied is on: a Tunnel recreated with a new ID re-triggers the record, which updates its content in place |
| `Tunnel` | Name (renamed in place); existence (recreated if deleted externally); token Secret contents |
| `TunnelConfiguration` | The full ingress configuration |
| `WorkerScript` | Cloudflare's `modified_on` timestamp, because its etag does not change for binding-only edits; the IDs of bound KVNamespaces, so a recreated namespace re-uploads the Worker |
| `KVNamespace` | Title (renamed in place); recreated, empty, if deleted externally |
| `IPList` | Description, updated in place, and items, compared as a set in canonical form (Cloudflare stores 203.0.113.7/32 as 203.0.113.7, IPv6 in lowercase and compressed) and replaced as a whole. Cloudflare applies a replace in the background: the IPList reports `ReplacingItems` and checks every 2 seconds until it is done. Recreated if deleted externally |
| `D1Database` | Existence only: recreated, empty, if deleted externally. Its name, jurisdiction and location hint are fixed at creation |
| `R2Bucket` | Storage class (changed in place); recreated, empty, if deleted externally. Its name and jurisdiction cannot change and its location is fixed at creation. Workers bind a bucket by name, so they keep working with the recreated bucket without a re-upload (verified live) |
| `WorkerRoute` | Pattern and the Worker it runs; recreated if deleted externally, including when Cloudflare deletes it together with its Worker |
| `CustomHostname` | Custom origin server and SNI, when set, changed in place; the certificate's validation method, and its bundle method, certificate authority and TLS settings when set, changed in place by sending the `ssl` object alone, which restarts the certificate's validation. Recreated if deleted externally. Also reads the hostname's and the certificate's status on each reconcile, and every 5 minutes until both are active (see [Custom hostnames](#custom-hostnames)) |
| `ManagedTransform` | Whether each managed transform its spec lists is on, by ID. The transforms it does not list are neither compared nor changed |
| `ZoneSettings` | Each setting its spec sets, read and written by its ID; an object setting (`securityHeader`, `nel`) field by field. The settings it does not set are neither compared nor changed. `ssl` counts as changed once `ssl_automatic_mode` is no longer `auto` |
| `WAFCustomRule`, `RateLimitRule`, `ManagedRuleset`, `TransformRule`, `RedirectRule`, `CacheRule`, `ConfigurationRule`, `OriginRule` | The rule's whole definition: expression, action and its parameters, enabled, description, for a rate limiting rule how it counts (characteristics, period, requests per period, mitigation timeout, counting expression, origin requests only), for a managed ruleset deployment the ruleset and its overrides, and for a transform rule its URL rewrite or header changes. Also its place among kflare's rules in the zone and phase (see [Rules](#rules)). Recreated if deleted externally |

`kflare_drift_corrections_total` counts what these comparisons correct: a write for a resource that was `Ready` at its
current generation, whose spec therefore has not changed since kflare last wrote it (`recordDriftCorrection`). That
takes in an object recreated after it was deleted outside kflare, rules moved back into order, an IPList's items and a
Zone's plan, each write once, so an IPList recreated with its items counts twice. A Worker uploaded because its
ConfigMap or a Secret changed does not count: nothing changed in Cloudflare (`crudHooks.sourceChanged`). A new value
from a reference does: a Tunnel recreated with a new ID corrects its DNSRecords, as nothing records what the reference
gave before.

## Pausing a resource

The annotation `kflare.dev/paused: "true"` makes kflare leave a resource alone, for example while someone fixes its
object in the dashboard during an incident, or changes it by hand during a migration:

```sh
kubectl annotate dnsrecord my-record kflare.dev/paused=true
```

Every controller checks for it first: the reconcile of a paused resource returns before it reads credentials or calls
Cloudflare, so kflare neither corrects drift nor applies changes to the spec, and schedules no drift check. Any other
value, `"false"` included, counts as none. No controller filters out metadata changes, so adding or removing the
annotation reconciles the resource straight away; once it is removed, kflare applies the spec, which reverts a change
made in Cloudflare meanwhile unless the spec was changed to match.

- **Status.** `Ready` takes the reason `Paused`, with a `Normal` Event, but keeps its status and its
  `observedGeneration`: the Cloudflare object is as the last reconcile left it, so a Ready Zone, Tunnel or account
  still serves the resources that use it, and a spec changed while paused shows as not observed yet. A resource that
  was paused before kflare reconciled it reports `Ready=Unknown`.
- **Deletion.** Deleting a paused resource changes nothing in Cloudflare: it keeps its finalizer, and its condition
  says the deletion waits, until the annotation is removed. kflare then deletes or keeps the object as the deletion
  policy says (see [Deletion](#deletion)). A resource created paused gets no finalizer, since kflare made nothing for
  it.
- **One resource at a time.** Pausing a Zone or a CloudflareAccount does not pause the resources that use it. A paused
  rule keeps its place in its phase, as a rule created outside kflare does: the other rules' reconciles order kflare's
  rules around it, and it takes its place again once unpaused (see [Rules](#rules)).

## Observing a resource

kflare only observes a resource annotated `kflare.dev/management-policy: observe`, and every resource of an
installation started with `--observe-only` (the chart's `observeOnly`), whatever its annotation says. The default,
`manage`, is everything else this document describes. Any other value reports `InvalidManagementPolicy`: kflare then
makes no Cloudflare call for the resource, and does not finish deleting it, as nobody said what to do with its object.

The shared CRUD reconciler observes every kind that can name the spec fields an object differs in: kflare-gen writes
each generated kind's `differences` from the fields it compares, and a kind's `matches` is that list being empty, so
the two cannot disagree. A kind whose hooks compare an object themselves (`crudHooks`' `matches`) can be observed only
with `differences` hooks too, as `Zone` and `DNSRecord` have; a step after the sync that corrects what a read of the
object does not show names its fields through `syncedDifferences`, as an IPList's items do. `WorkerScript` compares
only the hash of what kflare uploaded last, which says nothing of a Worker kflare did not upload, so it reports
`ObserveNotSupported` without a call to Cloudflare.

A rule kind's resource observes the rule it wrote, found by its ref, or a rule kflare did not create, named by its ID
with the annotation `kflare.dev/rule-id`. It reports the spec fields that differ (`rulesetRuleKind.fields`, which
kflare-gen writes for the action's parameters) and never compares or changes the rule's position: observed resources
are left out of the order kflare keeps among its rules. Cloudflare refuses to change a rule's ref (code 20023), so a
switch to `manage` cannot take over a rule kflare did not create: the resource reports `AlreadyExists` while that rule
exists, and writes its own once it is deleted.

A settings kind's resource is observed by reading its zone's settings and naming the spec fields whose settings
differ (`settingsKind.fields`, which kflare-gen writes). It never configures the zone: it is left out when the resource
that configures the zone is chosen, records no zone in status, and resets nothing when it is deleted. Settings
configured outside kflare mark it adopted, so that a switch to `manage` takes them over without an adoption policy and
keeps them on deletion; settings it configured itself before it was observed stay its own.

- **What it reads.** The object its status names, or else the parent's object with its key, found as the `adopt`
  policy finds it (a DNSRecord: the record holding its content, or the only record of its name and type). It takes no
  lock and claims nothing: it sets no claim label, and another resource's claim does not stop it.
- **What it reports.** The object's ID and metadata in status, and `Ready=True` with reason `InSync`, or `Ready=False`
  with `DriftDetected` and the spec fields that differ, or `NotFound`. A message names fields and never values, which
  can be secret. Every observed resource is read again at the drift check interval, as a managed one is. Without an
  interval, `DriftDetected` and `NotFound` are read again every minute and `InSync` not at all: a migration starts
  with most resources differing, and reading each every minute would spend the token's budget.
- **Its Zone and references.** A Zone that reports `DriftDetected` still serves the observed resources that name it:
  the zone is there, and reading it changes nothing. A managed resource waits (`ZoneNotReady`), as for any Zone that
  is not `Ready`, so nothing writes to a zone whose Zone was never adopted. A resource that references one that is
  not `Ready`, as a DNSRecord's `tunnelRef` may, waits for it (`TunnelNotReady`), an observed Tunnel that differs
  from its spec included: the record's content is the tunnel's ID.
- **What it never does.** Create, update or delete an object, or run a kind's step after the sync (a Zone's plan is
  compared instead).
- **Deletion.** The object stays, whatever the deletion policy, and nothing is handed to a successor. A resource
  still waits for the resources that use it, one of a kind kflare cannot observe included.
- **Switching to manage.** An observed resource whose object is not its own is marked `kflare.dev/adopted`. Once the
  policy is `manage`, the resource reads the object by the ID in status, claims it and corrects it, with no adoption
  policy asked for, and keeps it on deletion as an adopted object (see [Deletion](#deletion)). It first holds its key
  and looks for another resource's claim on the object, as a resource that adopts does: if one manages it, the
  resource reports the kind's conflict reason and claims nothing, and its deletion leaves the object, whatever its
  deletion policy. A resource that created its object and is then
  observed is not marked, nor is one observed while it was creating its object (`kflare.dev/creating`), so the
  object is still deleted with it once it is managed again.

## Adoption and ownership

A resource creates its Cloudflare object. When an object with the resource's key already exists and kflare did not
create it, kflare leaves it untouched unless the resource asks to take it over, with the `kflare.dev/adoption-policy`
annotation:

| `kflare.dev/adoption-policy` | An existing object | No existing object |
|---|---|---|
| unset | left alone: `Ready=False`, reason `AlreadyExists`, checked again every minute | created |
| `adopt` | adopted | `Ready=False`, reason `NotFound`, checked again every minute; never created |
| `adopt-or-create` | adopted | created |

Any other value reports `InvalidAdoptionPolicy` and changes nothing. Adding or changing the annotation reconciles the
resource straight away. When another `CloudflareAccount` for the same Cloudflare account is outside the installation's
scope (see [Resource model](#resource-model)), `AlreadyExists` names it: another installation may have created the
object through it, and adopting the object would have both manage it.

```yaml
metadata:
  annotations:
    kflare.dev/adoption-policy: adopt
```

Adopting means kflare takes the object over: it overwrites it to match the spec and marks the resource with
`kflare.dev/adopted: "true"`. **An adopted object is kept when its resource is deleted**, unless the resource says
`kflare.dev/deletion-policy: delete` (see [Deletion](#deletion)), because deleting something kflare did not create is
the one step that cannot be undone. If an adopted object is
deleted outside kflare, `adopt-or-create` creates a new one, which is kflare's own from then on (the `adopted` mark
goes), and `adopt` reports `NotFound`.

One overwrite is held back. A `DNSRecord` whose spec leaves `proxied` unset asks for a DNS-only record, so adopting a
proxied record would turn its proxy off: the origin's address is published, and the zone's WAF, rules and cache no
longer see the traffic, for a field the manifest never mentions. Such a resource reports `AlreadyExists`, with a
message that says so, and leaves the record as it is until its spec sets `proxied` to `true` or `false`
(`refuseUnproxying`, the kind's `refuseAdoption` hook). A `tunnelRef` keeps a record proxied, so it adopts one. A
record the resource already manages is not held back: there an unset `proxied` is corrected to DNS only, as any drift
is.

A reconcile that created an object but failed before recording it must still know the object as its own, not report
`AlreadyExists`. So just before the create call, kflare records the object's key in the `kflare.dev/creating`
annotation, and an object found with that key is the resource's own. The annotation goes once the resource records the
object: with its claim label, in the same patch (see below), or, for kinds without one, on the next reconcile that
finds the object by the ID in status. An object a resource finds by its key is its own too when its claim label names
it. The label alone picks no object, a DNS record of the set included, as whoever may edit the resource may write it.

A reconcile reads its resource from the manager's cache, which can lag behind what the previous reconcile wrote: that
reconcile's own writes (the `creating` annotation, the claim) queue the next one, and its status may reach the cache
last. So before the shared CRUD reconciler finds, adopts or creates an object, and before it updates one, it reads the
resource from the API server too (`upToDate`). If that copy is newer, or the resource is gone, it stops, and the watch
event that brings the cache up to date reconciles the resource again. Otherwise a reconcile that read no ID would find
the object it had just created and write it again, or, with `adopt-or-create`, take it for one to adopt, and a
WorkerScript that read its previous hash would upload its Worker a second time. The same check comes before a kind's
step after the sync when that step decides from status (`readsStatus`): an IPList that read no running replacement
would replace its items a second time while Cloudflare is still applying the first. A settings kind checks before it
decides from its status whether the settings are its own: a read from before it recorded the zone would take the
settings it just wrote for configured outside kflare, and, with `adopt-or-create`, mark itself adopted, so that
deleting it would keep them rather than reset them. A status write from a stale read fails on its resource version and
is retried, so it needs no such check.

The claims of other resources are read from the API server as well (`claimant`). Two resources with one key take turns
(`lockObjectKey`), and the second looks for claims a moment after the first wrote its own: from a cache that did not
hold that claim yet, a resource with an adoption policy would adopt the object too, and deleting either resource would
then take the object from the other. A scoped installation lists only the namespaces it watches and the resources its
selector picks, each namespace on its own, which its namespaced permissions allow. It is one more call to the API
server for each resource that finds an object and has no ID in status: a new resource that adopts, or one whose
reconcile failed before it recorded its object.

| Resource | What counts as an existing object |
|---|---|
| `Zone` | A zone with `spec.name` in the referenced account. Zones in other accounts the token can reach are never adopted. |
| `DNSRecord` | Without a policy, a record with the same name, type and content (or data). A record of the same name and type with other content is left alone, and the DNSRecord creates its own next to it, as a member of a record set (several MX, TXT or A records). Where a name holds only one such record, Cloudflare refuses the second (for a CNAME: 400, code 81053, verified live), and the DNSRecord reports `TerminalError`: set a policy to take the existing record over. With a policy, a matching record is preferred; otherwise the only record with that name and type is adopted and corrected, and with several, `adopt` reports `NotFound` while `adopt-or-create` creates a new one. Records another DNSRecord manages are never adopted. |
| `Tunnel` | The first non-deleted tunnel named `spec.name` in the account. |
| `TunnelConfiguration` | The tunnel's configuration, when it routes anything (more than the catch-all rule) and this TunnelConfiguration has not written it. Adopting it replaces it whole. A new tunnel's empty configuration, or one kflare reset, counts as none. When several TunnelConfigurations point at one Tunnel, the oldest owns it and the others report `TunnelAlreadyConfigured`. |
| `WorkerScript` | A Worker with `spec.name` that this WorkerScript has not uploaded. Adopting it means the first upload replaces it. |
| `KVNamespace` | The namespace with the same title in the account (titles are unique per account), unless another KVNamespace manages it, in which case it reports `TitleConflict` and retries every minute. |
| `IPList` | The IP list named `spec.name` in the account (names are unique per account, across list kinds) unless another IPList manages it, or the name belongs to a list of another kind: either way it reports `NameConflict` and retries every minute. |
| `D1Database` | The database named `spec.name` in the account (names are unique per account) unless another D1Database manages it, in which case it reports `NameConflict` and retries every minute. An adopted database keeps its jurisdiction and location; `spec.jurisdiction` and `spec.primaryLocationHint` only apply when kflare creates the database. |
| `R2Bucket` | The bucket named `spec.name` in `spec.jurisdiction` (names are unique per account and jurisdiction) unless another R2Bucket in that jurisdiction for the same Cloudflare account manages it, in which case it reports `NameConflict` and retries every minute. An adopted bucket keeps its location, and takes the spec's storage class; `spec.locationHint` only applies when kflare creates the bucket. |
| `WorkerRoute` | The route with the same pattern in the zone (patterns are unique per zone) unless another WorkerRoute for the same Cloudflare zone manages it, through any Zone, in which case the WorkerRoute reports `PatternConflict` and retries every minute. An adopted route takes the spec's Worker, or none. |
| `CustomHostname` | The custom hostname with the same hostname in the zone (hostnames are unique per zone), found with Cloudflare's `hostname.exact` filter, unless another CustomHostname for the same Cloudflare zone manages it, through any Zone, in which case the CustomHostname reports `HostnameConflict` and retries every minute. An adopted custom hostname takes the spec's origin and certificate settings: one whose certificate differs gets the spec's `ssl` object, which restarts its validation. |
| `ZoneSettings` | The zone's settings, when any setting the spec sets holds another value than Cloudflare's default (for `ssl`, when `ssl_automatic_mode` is not `auto`) and this ZoneSettings did not write it. A setting the spec adds after the first sync is checked the same way: `status.cloudflareMetadata.settings` lists those already checked, and adopting one makes the whole resource adopted. Adopting them leaves the settings the spec does not set as they are. Several ZoneSettings for one Cloudflare zone share it as ManagedTransforms do. |
| `ManagedTransform` | The zone's managed transforms, when any of them is on and this ManagedTransform did not turn it on: a zone with all of them off counts as none. Adopting them leaves the transforms the spec does not list as they are. When several ManagedTransforms point at one Cloudflare zone, across namespaces, the one that configures it keeps it, and otherwise the oldest takes it; the others report `AlreadyConfigured` and check again every minute. |
| `WAFCustomRule`, `RateLimitRule`, `ManagedRuleset`, `TransformRule`, `RedirectRule`, `CacheRule`, `ConfigurationRule`, `OriginRule` | Nothing, whatever the policy. A rule is kflare's only if it carries the ref kflare derives for the resource (see [Rules](#rules)); rules created outside kflare are never touched. A zone deploys a managed ruleset at most once, so while a rule kflare does not manage deploys it, the ManagedRuleset reports `RulesetConflict` and checks again every minute. |

A conflict with another resource of the kind comes first: it is reported whatever the policy.

The adoption and deletion policy annotations are modelled on those of AWS Controllers for Kubernetes.

### Ownership of the shared CRUD reconciler's kinds

DNSRecord stores the Cloudflare record ID it manages in the `kflare.dev/record-id` label, WorkerRoute its route ID in
`kflare.dev/route-id`, CustomHostname its custom hostname's ID in `kflare.dev/custom-hostname-id`, KVNamespace its
namespace ID in `kflare.dev/kv-namespace-id`, D1Database its database ID in `kflare.dev/d1-database-id`, IPList its list
ID in `kflare.dev/ip-list-id`, Tunnel its tunnel ID in `kflare.dev/tunnel-id`, TunnelConfiguration its tunnel's ID in
`kflare.dev/tunnel-configuration-id` and WorkerScript its Worker's name in `kflare.dev/worker-name`; each claims the
object before doing anything else with it (`internal/controller/ownership.go`, and `claimant` in the shared CRUD
reconciler). A Zone records its zone in `kflare.dev/zone-id` too, but claims nothing by it: two Zones in different
namespaces can point at one Cloudflare zone. A resource whose status never recorded its object still deletes it, through
this label. Adoption skips any object another resource of the same kind already carries in its label, across all
namespaces, because two Zone resources in different namespaces can point at the same Cloudflare zone. Cloudflare record
tags would be a Cloudflare-side alternative, but they are only available on paid plans.

An R2 bucket has no ID, so R2Bucket claims the bucket name in `kflare.dev/r2-bucket-name`. Bucket names are only unique
within an account and its jurisdiction, so a claim blocks another R2Bucket only when both name the same jurisdiction and
point at the same Cloudflare account, through the same CloudflareAccount or two that share an account ID. The shared
CRUD reconciler counts the claims of KVNamespace and D1Database the same way, though their IDs are unique anyway, and
WorkerRoute's and CustomHostname's within a Cloudflare zone: through the same Zone, or two Zones for the same zone, in
any namespace. A resource whose CloudflareAccount or Zone is gone manages nothing, so its claim does not count. An
R2Bucket that never claimed its bucket, for example one reporting `NameConflict`, leaves the bucket alone when it is
deleted.

A resource finds, adopts or creates its object, and claims it, while no other resource of its kind does so with the
same key in the same account or zone (see [Reconciles at once](#reconciles-at-once)).

This prevents two DNSRecords from fighting over one record. Records created outside kflare are protected by the
adoption policy above: without one, a DNSRecord never takes over a record it did not create. Tools such as external-dns
keep a TXT ownership registry in the zone instead; kflare keeps its claims in the cluster.

### Renaming a resource

A resource's name is not what names its Cloudflare object: `spec.name`, a title or a pattern does. So a rename, a new
resource with the old one's spec followed by the old one's deletion, describes no change in Cloudflare, and generated
manifests rename often: a kustomize `namePrefix`, a Helm `fullnameOverride`, a cdk8s construct ID. While the old
resource is there, the new one reports the kind's conflict reason (`NameConflict`, `TitleConflict`, `PatternConflict`,
`HostnameConflict`, `TunnelAlreadyConfigured`), whatever its adoption policy. Deleting the object with the old resource,
for the new one to create it again, would take a DNS record out of its zone for a while, and a KV namespace's or a D1
database's data for good.

So when a resource of the shared CRUD reconciler's kinds is deleted, kflare first looks for its successor (`handOff` and
`successor` in `internal/controller/crudresource_controller.go`): another resource of the kind

- in the same namespace, and not being deleted itself
- that describes the same object: the same key (`spec.name`, a KVNamespace's title, a WorkerRoute's pattern, a
  CustomHostname's hostname), and for an
  R2Bucket the same jurisdiction. A DNSRecord's name does not tell the members of a record set apart, so its successor
  has the same name, type and content (or data, or Tunnel). A TunnelConfiguration's has the same Tunnel
- whose object is in the same Cloudflare account or zone, through the same `CloudflareAccount` or `Zone` or another one
  for it
- that manages no other object: its claim label and its status are empty, or name this one

If there is one, kflare writes the object's ID into the successor's claim label and removes the old resource's
finalizer, without a call to Cloudflare. The successor inherits what the old resource knew: an object kflare created is
still deleted with the successor, and an adopted one is still kept (`kflare.dev/adopted` is set or removed to match).
The old resource's `kflare.dev/deletion-policy` does not apply, `delete` included: the successor's spec asks for the
object, so deleting it is never what the rename means. The policy that counts from then on is the successor's own
annotation. Both resources get a Normal Event with reason `HandedOff`.

The claim is written before the finalizer goes, so the object always has an owner, and a hand-off that fails halfway is
made again. Each kind's controller watches the deletion of its own resources and reconciles those that report its
conflict reason, so the successor finds the object by its claim at once rather than on its retry a minute later, and
goes `Ready` with the object's ID. What differs between the two specs besides the key is then updated in place, as any
spec change is. A WorkerScript uploads its Worker once more, in place, since the new resource has no record of the last
upload.

A successor may also come after the deletion: Argo CD prunes the old resource of a rename before it applies the new
one. So a resource that has no successor, and whose object would be deleted, keeps the object and its finalizer for
the rename grace period (`--rename-grace-period`, the chart's `renameGracePeriod`, 30 seconds by default), counted
from its deletion, and records a Normal Event with reason `AwaitingSuccessor` (`successorWait`). Each kind's
controller watches the creation of its own resources too, and reconciles those being deleted in the new resource's
namespace (`resourcesBeingDeleted`), so the hand-off is made when the successor is created rather than when the wait
is over. With no successor by then, the object is deleted. An object that is kept anyway, retained or adopted, waits
for nothing, nor does a `Zone`'s zone, which no resource takes over. `0` turns the wait off.

A paused successor takes the claim too, since the deletion that makes the hand-off is not its own, and finds the
object once it is unpaused.

Of several successors the oldest takes the object, the name breaking ties, and the others report the conflict reason
against it, as resources created with one key do. A resource in another namespace is never a successor: its owner may be
someone else, and deleting a resource must not give them its object. That rename deletes and recreates the object, as
does one that changes the key.

Resources that reference each other can be renamed together. A Tunnel waits for the DNSRecords and TunnelConfigurations
that point at it, so they go first, while the renamed Tunnel still waits for the tunnel and has no ID to compare. A
DNSRecord or TunnelConfiguration that points at another Tunnel is therefore a successor too when both Tunnels name one
tunnel of one `CloudflareAccount` and do not manage two (`sameTunnel`): the renamed Tunnel takes the tunnel when the old
one goes, and its record and rules were never touched. A renamed Tunnel under the same `spec.credentialsSecretRef`
reports `CredentialsSecretConflict` until the garbage collector has deleted the old Tunnel's Secret, whose deletion it
watches, and then writes its own with the same token.

Not handed off:

- **`Zone`**: two Zones may name one Cloudflare zone, so nothing waits for a Zone's zone, and a renamed Zone reports
  `AlreadyExists`. A Zone kflare created deletes its zone when it is deleted; rename it with the retain policy
  (deploy.md, Renaming a resource)
- **The rule kinds**: a rule's ref is derived from its resource's kind, namespace and name, so a renamed resource writes
  a second rule and the old one's deletion removes the first, with an overlap rather than a gap. A ManagedRuleset's
  waits with `RulesetConflict` instead, and deploys on its retry after the old one's is deleted
-  **The settings kinds** (`ManagedTransform`, `ZoneSettings`): deleting the resource that configures the zone resets
  its settings, and the next resource then writes them again

### Custom hostnames

A `CustomHostname` adds a hostname of a customer's domain to a Cloudflare for SaaS zone (`POST
/zones/{zone_id}/custom_hostnames`), with a domain-validated certificate. Cloudflare serves the hostname only once its
owner has proven control of it and its certificate is issued, which takes records in the owner's DNS that kflare
cannot create: the hostname is in their zone, not the SaaS zone. So a synced CustomHostname is not yet ready:

- Its status records what Cloudflare reports: `hostnameStatus` and `sslStatus`, the TXT record that verifies ownership
  (`ownershipVerification`) or the HTTP token that does (`ownershipVerificationHTTP`), the certificate's validation
  records (`sslValidationRecords`: a TXT name and value with `ssl.method: txt`, a URL and body with `http`), and
  Cloudflare's errors (`verificationErrors`, `sslValidationErrors`)
- `Ready` is `True` (`Synced`) once the hostname is `active` (or `active_redeploying`) and its certificate `active`.
  Until then it is `False` with `PendingValidation`, and kflare reads the hostname again every 5 minutes: Cloudflare
  activates it by itself once the records are in place. Argo CD shows it Progressing, Flux InProgress. The message
  opens with both statuses (`hostname pending, certificate active`), so a certificate issued ahead of its hostname
  shows, then says what activates the hostname: its DNS pointing to the SaaS zone, or the ownership TXT record before
  that. Then the records the certificate waits for, and Cloudflare's errors
- A hostname still proxied on another Cloudflare zone cannot be activated by the ownership TXT record or HTTP token:
  Cloudflare reports so in `verificationErrors` ("The hostname is using Cloudflare and cannot be activated with an TXT
  or HTTP validation token. To activate the custom hostname, the DNS target needs to point to the SaaS zone"), with no
  code, and its certificate can still become `active` through its own TXT record. kflare finds those words in the
  errors, and the message then says that only the hostname's DNS pointing to the SaaS zone activates it, and leaves
  the ownership record out
- Once Cloudflare gives up (a hostname `blocked`, `pending_blocked`, `moved`, `test_blocked` or `test_failed`, or a
  certificate whose initialization, validation, issuance or deployment timed out, or that expired), `Ready` is `False`
  with `ValidationFailed` and Cloudflare's errors, which a person must act on (Degraded, Failed). kflare does not ask
  for a new certificate by itself, as it does not retry a `TerminalError`: changing `spec.ssl` does, or deleting and
  recreating the resource. It keeps reading the hostname every 5 minutes, without writing
- A certificate's renewal may need new validation records, with `txt` (Cloudflare's docs): the resource reports
  `PendingValidation` with them again while the old certificate still serves

The certificate's settings are the custom hostname's `ssl` object. Cloudflare validates the certificate again on any
`ssl` object it is sent (its docs say to send the same one again to retry), so kflare never sends it with a change of
the origin: the generated update sends the origin alone, and the kind's hooks (`customhostname_hooks.go`) compare
`spec.ssl` on their own and send the whole object, alone, only when it differs. The validation method is always
compared; the bundle method, certificate authority and TLS settings only when the spec sets them, as Cloudflare fills
in its own. The custom origin server and SNI are compared only when set too: removing one from the spec leaves
Cloudflare's as it is. A change of the origin sends the SNI the spec sets with it. The SNI (`customOriginSNI`,
Cloudflare's SNI rewrites, which need an entitlement) needs a custom origin and a hostname that is no wildcard, which
the CRD checks. It is `:request_host_header:` or a name: Cloudflare takes a subdomain of the zone, the custom origin's
name, or the hostname or a subdomain of it. Cloudflare checks the name, as the CRD does not know the zone's, and
kflare reports a refusal as `TerminalError`. An Origin Rule's SNI override takes precedence over it. The hostname is
immutable, and its CRD takes it in lowercase only, as adoption compares it with the hostname Cloudflare lists.
Adoption asks Cloudflare for the hostname alone (`hostname.exact`), as a SaaS zone may hold thousands, and checks what
it is given. An observed CustomHostname records the statuses too, and names the `ssl` fields its certificate differs
in.

### Rules

Each rule kind manages one rule per resource in its zone's entry point ruleset for a Rulesets API phase: `WAFCustomRule`
in `http_request_firewall_custom`, the zone's WAF custom rules, `RateLimitRule` in `http_ratelimit`, its rate limiting
rules, `ManagedRuleset` in `http_request_firewall_managed`, where an `execute` rule deploys a managed ruleset, and
`TransformRule` in the phase its immutable `spec.type` picks: `http_request_transform` for a URL rewrite,
`http_request_late_transform` for request headers, `http_response_headers_transform` for response headers,
`RedirectRule` in `http_request_dynamic_redirect`, the zone's single redirects, `CacheRule` in
`http_request_cache_settings`, `ConfigurationRule` in `http_config_settings`, and `OriginRule` in `http_request_origin`.
They share one controller (`internal/controller/rulesetrule.go`, `rulesetrule_controller.go`). kflare-gen generates
every rule kind, WAFCustomRule, RateLimitRule, ManagedRuleset, TransformRule, RedirectRule, CacheRule, ConfigurationRule
and OriginRule, from cloudflare-go v7's rule types for the kind's actions: their action parameters become the spec's
fields, sets sorted, as Cloudflare keeps a list in the order it is sent, and their unions a struct whose CEL rules say
which combinations Cloudflare takes. A zone has one entry point per phase, shared by every rule in that phase, kflare's
or not, so kflare:

- Marks each rule it manages with a ref, `kflare-` and the first 32 hex characters of the SHA-256 of
  `<kind>/<namespace>/<name>`, and finds its rule by that ref. The marker is on the Cloudflare side, and because it is
  derived from the resource's identity rather than its UID, a resource restored from a backup finds its rule again.
  A rule without such a ref is never adopted, changed or deleted.
- Puts the installation's instance ID, when `--instance-id` gives one, in that ref: `kflare-<id>-` and the same hash.
  Installations in different clusters can write to one zone and phase, such as a zone holding both a staging and a
  production hostname, and their resources can have the same kind, namespace and name, which would give them one ref:
  each would then take the other's rule for its own, write over it on every reconcile and delete it with its own
  resource. The ID is a DNS label, so a ref splits one way only (the hash is its last 32 characters, and a ref without
  an ID holds no other `-`): no ID gives the ref of another ID, or of none. It is in the ref as it is, not hashed, so
  that the dashboard shows which installation wrote a rule. Without an ID the ref is the one kflare always wrote, so
  existing rules keep theirs. Setting or changing the ID on an installation that has written rules changes every
  ref: the installation writes new rules, and its old ones become rules kflare wrote for resources it does not
  manage, which it leaves in place, deletion included, and reports with `OtherKflareRules` (below). Where the old
  rule holds something the new one needs, Cloudflare refuses the new one until the old one is deleted: a
  ManagedRuleset's managed ruleset (`RulesetConflict`), or a Free zone's only rate limiting rule (`TerminalError`). The
  deploy guide's [Several clusters sharing a zone](docs/deploy.md#several-clusters-sharing-a-zone) has the steps.
- Writes one rule at a time, and creates the entry point only when the zone has none. It never replaces an entry point
  as a whole: that would replace the rules it does not manage.
- Compares the rule as Cloudflare returns it, as JSON, with the rule it would send: the fields Cloudflare sets (ID,
  version, last update) aside, and Cloudflare's defaults counted as set (a rule is enabled, a skip rule logs its
  matches, an execute rule runs the managed ruleset's latest version). A field set outside kflare is a difference too.
  A rate limiting rule's `requestsToOrigin` is sent only when true: Cloudflare stores false as absent (verified live),
  so a rule that sent it would differ on every reconcile. Its `mitigationTimeout` is sent only when not 0, which
  Cloudflare reads a missing one as.
- Keeps its own rules in a zone and phase in order of `spec.priority`, lower first, with ties broken by namespace and
  name, across namespaces (two Zones in different namespaces can point at the same Cloudflare zone). Each phase is
  its own list: a WAF custom rule's priority does not order rate limiting rules. Rules created outside kflare keep
  their place, and so do the rules of paused resources (see [Pausing a resource](#pausing-a-resource)), and the rules
  kflare wrote for resources its installation does not manage, which the ref tells: another installation's, or rules
  kept by a deletion with the retain policy. A resource whose phase holds those records a Warning Event with reason
  `OtherKflareRules`, as nothing keeps their order with its rule. Reordering
  moves rules without changing them: Cloudflare keeps a moved rule's definition and version (verified live). A
  reconcile that moved rules checks the order again 10 seconds later, in case another resource was reordering the
  same rules at the same time from an older view of the cluster.
- Writes to a zone's entry point for a phase one reconcile at a time, whatever the kind, however many reconciles run
  at once (see [Reconciles at once](#reconciles-at-once)).
- Leaves the entry point in place when its last rule is deleted, as Cloudflare does, except in the managed phase (see
  below).
- Writes a rule that uses a custom list (`$name`, managed by an `IPList`) once the list exists. Cloudflare refuses the
  rule until then (400, code 20127), a terminal error; every IPList change re-triggers the rules whose expression names
  the list, so a rule and its list can be applied together.

#### Managed rulesets

Cloudflare deploys its Free Managed Ruleset to Free zones by default, but only while the zone has **no entry point** in
`http_request_firewall_managed`. Any entry point there, even one holding only an unrelated exception, or none at all,
replaces that default with what its rules deploy: the ruleset stops running within seconds, and comes back within
seconds once the entry point is deleted (verified live on `kflare.dev`, with a request carrying a Log4j string). So:

- A ManagedRuleset deploys its ruleset explicitly, which keeps it running on a zone that had it by default. To turn it
  off, keep the ManagedRuleset and set `enabled: false`, or override the rules' `enabled` or `action`.
- When deleting a ManagedRuleset leaves the phase's entry point without rules, kflare deletes the entry point, which
  hands the zone back to Cloudflare's default. It does so even when the entry point was there, empty, before kflare,
  and had turned the default off: keeping every entry point kflare did not create would leave a zone without managed
  rules once its other rules were gone, and turning the default back on is the safer mistake. It keeps an emptied
  entry point while another kflare rule in the phase is about to be written to it, and every deletion re-triggers the
  zone's other ManagedRulesets, so one whose rule was written in the moment before the entry point went writes it
  again.
- A zone deploys a managed ruleset at most once (400, code 20014). A ManagedRuleset whose ruleset another rule already
  deploys reports `RulesetConflict` and checks again every minute, or as soon as another ManagedRuleset goes, so that a
  ManagedRuleset replaced by one with another name hands over within seconds.
- Cloudflare runs the ruleset's latest version and refuses any other (code 20055). It keeps overrides in the order
  sent, which is the spec's: reordering categories or rules in the spec writes the rule again, in the new order. Each
  category and rule is listed once: the API server refuses a second.

### Settings

A settings kind configures one product's settings in a zone, which always exist: `ManagedTransform`, the zone's
managed transforms, and `ZoneSettings`, the zone's settings (SSL/TLS, HTTPS, caching, security level and the rest), each
read and written by its ID. Its resource writes the settings its spec sets, and resets them when it is deleted; it never
creates or deletes anything. The settings kinds share one controller (`internal/controller/settings_controller.go`),
and kflare-gen generates them from cloudflare-go v7's service for the product: the write's body becomes the spec. So:

- One resource configures a zone's settings of a kind. Of the resources whose Zones point at the Cloudflare zone, in
  any namespace, the one whose status records the zone keeps it, and otherwise the oldest takes it (by creation time,
  then namespace and name). The others report `AlreadyConfigured`, and check again every minute and when one of them
  is deleted. A resource keeps the zone even from an older one whose Zone becomes ready later.
- Settings that hold other values than a zone nobody has configured were configured outside kflare, and a resource
  takes them over only as its adoption policy allows (see [Adoption and ownership](#adoption-and-ownership)). A zone
  nobody has configured has all of its managed transforms off, and each setting at Cloudflare's default (the entry's
  `unconfigured` values in `generator/generator.yaml`).
- A ZoneSettings reads only the settings its spec sets, so its status records their IDs
  (`status.cloudflareMetadata.settings`) before it writes any. A setting that is not recorded, because the spec adds it
  later or sets it again after leaving it out, is checked like the first ones: at another value than Cloudflare's
  default it takes the adoption policy, and until then the resource reports `AlreadyExists` and writes nothing. Adopting
  it makes the whole resource adopted, so deleting it then keeps every setting.
- kflare compares what the spec sets with Cloudflare's copy, as JSON, and writes only when they differ. What the spec
  leaves out is not compared: a ManagedTransform lists transforms by ID, and those it does not list keep their state,
  whoever turned them on.
- Deleting the resource that configures the zone resets the settings with the product's reset: for managed transforms,
  all of them off, those the spec did not list included. Zone settings have no reset of their own: kflare writes each
  setting the spec sets and status records back to its default, an object setting (`securityHeader`, `nel`) with all of
  its fields, and `ssl` by handing the mode back to Automatic SSL/TLS
  (`ssl_automatic_mode: auto`), which picks it again in its own time. A resource that adopted the settings, or whose
  deletion policy is `retain`, leaves them as they are.
- Cloudflare lists only the managed transforms a zone's plan has (six on a Free zone), and its documentation says it
  refuses to turn on one that conflicts with one that is on, such as `add_true_client_ip_headers` and
  `remove_visitor_ip_headers`. kflare reports such a refusal as `TerminalError`, with Cloudflare's message. A Free
  zone's six transforms have no conflicts, so this has not been seen live.

## Error handling

`pkg/cloudflare.IsTerminalError` sorts Cloudflare errors into two groups, and `handleCloudflareError` acts on them:

| Error | Classification | Behavior |
|---|---|---|
| 401, 403, other 4xx | Terminal | `Ready=False` with reason `TerminalError`; no retry. A spec or credential change re-triggers the reconcile. |
| 404 on a known resource ID | Handled first | The resource was deleted externally; kflare recreates it, or adopts another with its key, as the adoption policy allows. |
| 404 elsewhere | Terminal | As above. |
| 429, and a call kflare kept back for a rate limit | Waited out | The resource comes back after the wait, with no error. One that was `Ready` stays so, and any other reports reason `RateLimited` (see [Rate limits](#rate-limits)). |
| 5xx, network errors, timeouts | Retryable | `Ready=False` with reason `APIError`; the error is returned so controller-runtime retries with exponential back-off (5 ms doubling up to about 16 minutes per resource). |

cloudflare-go v7 returns one error type, `*cloudflare.Error`, for every status, and `pkg/cloudflare/errors.go`
classifies it by status. A condition gives Cloudflare's messages and codes, such as `namespace not found (10013)`
(`cfpkg.ErrorMessage`); the returned error, which controller-runtime logs, also names the request.

A failure's condition ends in the response's `cf-ray` ID, which Cloudflare support asks for, and keeps the first one for
as long as the resource fails the same way (`withRayID`). This is not a detail: kflare's watches have no generation
predicate, so a change to status reconciles the resource at once, past its back-off. A write that changes nothing is
dropped by the API server and starts nothing, which is what stops a failing resource, so every message must be the same
from one attempt to the next. With a new ID in the message each time, one refused call became a loop of hundreds of
calls a second (`docs/design-notes.md`, [Metrics](docs/design-notes.md#metrics)). The transport logs each attempt's
ID.

Every controller reconciles one resource at a time, unless `--max-concurrent-reconciles` says more (see
[Reconciles at once](#reconciles-at-once)), so a call that never returns would stall its kind. Two timeouts prevent
that:

- **Each request.** cloudflare-go sends its requests through one HTTP client in `pkg/cloudflare` (shared, so that
  connections are reused across reconciles), whose transport is a copy of Go's default: it keeps the standard proxy
  variables and HTTP/2, and its 30-second dial timeout. On top, a TLS handshake may take 10 seconds, the response may
  take a minute to start once the request is sent, and a whole request two minutes, so a stalled upload or response
  body ends too. An HTTP/2 connection that goes 30 seconds without a frame from Cloudflare gets a ping, and is closed
  if the ping gets no answer within 15 seconds: without the ping, a request that times out leaves a dead connection
  in use for the next ones. cloudflare-go v7 retries a request that timed out twice, as it does a connection error.
- **Each reconcile.** controller-runtime cancels a reconcile's context after the manager's `--reconcile-timeout` (5
  minutes; the chart's `reconcileTimeout`), which cloudflare-go and the Kubernetes client honor. The Cloudflare call it
  cuts short fails, and the resource reports `APIError`, with the context's cause, `reconciliation timeout`, in the
  message: the status write gets a context of its own (`statusContext`), since the reconcile's has run out. The
  error is returned, so the resource is retried with back-off, and the controller goes on to the next resource.
  `controller_runtime_reconcile_timeouts_total` counts these reconciles per controller.

The Rulesets API reports what the zone's plan does not allow (a regular expression, the Log action, a custom block
response in a WAF custom rule, a rate limiting period other than 10 seconds, a paid managed ruleset, more rules than the
plan allows) as a 400, often without an error code. These are terminal like any other 4xx, and the condition carries
Cloudflare's message.

Failures caused by something a resource does not watch, such as a missing account or token Secret, retry every minute
with reason `AccountNotFound`, `AccountNotReady`, `SecretNotFound` or `TokenKeyMissing`, and so does an account outside
the installation's scope, with reason `NotWatched`. So does a managed ruleset that
another rule already deploys, with reason `RulesetConflict`, and a ManagedTransform whose zone another one configures,
with reason `AlreadyConfigured`. Terminal errors are also
retried by the 10-hour resync.

Every change of a resource's Ready condition to another status or reason is also recorded as a Kubernetes Event, so
that `kubectl describe` and `kubectl get events` show the resource's history: `Normal` when Ready turns True or the
resource is paused, `Warning` when it turns False, with the condition's reason, and its message as the note (shortened
to the 1 kB an Event holds). A reconcile that leaves the condition's status and reason as they were records none, and
neither does a status write that fails. The manager's ClusterRole may create and patch Events (`events.k8s.io`).

GitOps tools read the same condition through the health checks the deploy guide gives them
([Health checks in Argo CD and Flux](docs/deploy.md#health-checks-in-argo-cd-and-flux)): `config/argocd/health.lua`
for Argo CD and `config/flux/health-check-exprs.yaml` for Flux. Each judges `Ready` for the resource's current
generation, by the condition's `observedGeneration`: `True` is healthy, `False` with a reason a person must act on
(a terminal error, a conflict, an adoption or a setting that does not fit) is failed, `Paused` is suspended for Argo
CD, and anything else is in progress. Both list the reasons a person must act on, so a new reason is classified there
and in `test/gitopshealth`'s `readyReasons`, whose test reads the controllers for the reasons they set and fails on one
it does not hold. The shared specs check both on the conditions the controllers write.

## API tokens

A `CloudflareAccount` first asks Cloudflare about its token (`cfpkg.Client.VerifyToken`): the endpoint of the
account's own tokens, then, when that one refuses the token, the user endpoint, since neither verifies the other kind.
Cloudflare answers a disabled or expired token with its status, where reading the account with it gets "Invalid
access token" (9109), so this is where kflare learns why a token stopped working. The account records the token's status
and expiry in `status.tokenStatus` and `status.tokenExpiresAt`, and then reads the account with the token, which checks
the account ID and the token's permission to read it.

- **Expired or disabled.** `Ready=False` with `TokenExpired` or `TokenDisabled`, without reading the account. The
  message names the Secret, and the expiry, which stays the same from one check to the next, so the status is not
  written again while nothing changes.
- **Refused.** A token Cloudflare does not accept at all, deleted or mistyped, gets `TerminalError`, as any refusal
  does, and the account forgets the status and expiry it had recorded: they may be another token's. So does an account
  whose Secret no longer holds a token. An error to retry, such as a 5xx, keeps them.
- **Checked again.** A token disabled or expired in Cloudflare, or enabled again, changes nothing in the cluster, so
  every validation schedules the next: after `--token-check-interval` (an hour by default), or the drift check if
  sooner, or 30 seconds after the token expires if that is sooner still, so that `Ready` turns False when the token
  lapses rather than at the next check. A refused token is not checked again until something changes, as with any
  `TerminalError`. A check makes two calls, or three for a user's token, and writes the status only when it changed,
  so the resources that use the account are reconciled only when its state does.
- **Close to its expiry.** Everything still works, so `Ready` stays True. Each validation within
  `--token-expiry-warning` of the expiry (14 days by default) records a `TokenExpiresSoon` Warning Event: the API
  server keeps an Event for an hour by default, so one recorded once would be gone long before the token.
  `kflare_account_token_expiry_timestamp_seconds` holds the expiry for an alert (see [Metrics](#metrics)).

## Rate limits

Cloudflare counts API calls per user, across the dashboard, API keys and the user's tokens, or per account-owned token:
1,200 per five minutes
([Cloudflare's API limits](https://developers.cloudflare.com/fundamentals/api/reference/limits/)). Past that it refuses
every call for five minutes. One manager may serve many Cloudflare accounts, whose resources of a kind share that
kind's workers, one unless `--max-concurrent-reconciles` says more, so `pkg/cloudflare/ratelimit.go` has two jobs:
keep kflare under the limit, and keep one account's limit from holding up the others.

- **One budget per API token.** Every call goes through one HTTP client, whose transport finds each request's token in
  its `Authorization` header and keeps a budget by a hash of it, so no caller has to pass anything and a Client needs
  no cache. `CloudflareAccount`s sharing a token share its budget. That follows what Cloudflare counts: a budget per
  account would send N times the limit with a user's token that reaches N accounts. A rotated token gets a new budget,
  and a budget unused for an hour is dropped.
- **Pacing.** A budget is a token bucket of `--cloudflare-rate-limit` requests per five minutes (900; the chart's
  `cloudflareRateLimit`), or the `CloudflareAccount`'s `spec.rateLimit`, the lowest if several share the token. It
  starts full, with a thirtieth of the limit, so a handful of changes never waits. A request waits in the transport for
  its turn, up to 10 seconds, which holds a worker of its kind only briefly. A longer wait fails it unsent.
- **Holds.** A 429 stops the token's calls for its `Retry-After`, or five minutes without one, and at most an hour. A
  response whose `Ratelimit` header shows a limit with a tenth of its quota or less left does the same for the header's
  `t` seconds, so that kflare gives way to whatever else spends the quota. Over 10 seconds, requests fail unsent rather
  than wait: a block is longer than a request's 2-minute timeout, and a waiting request would keep its worker from every
  other account's resources. For the same reason a 429 is passed on marked `x-should-retry: false`, since v7 otherwise
  sleeps for all of `Retry-After` inside the reconcile. v7 still retries a call the hold refuses, twice: the hold fails
  those unsent too, but such a call still takes over a second, so reconciles ask first.
- **Asking first.** Each reconcile calls `cfpkg.Admit` once it has its token, before any SDK (`admit`). During a hold,
  or with the budget spent, it returns with `RequeueAfter`, and the worker goes on to the next resource, which may be
  of another account. Each such reconcile gets a turn of its own, one per request the budget can pay for, so a backlog
  costs little CPU and does not all return when a hold ends. Whether it goes ahead is decided again when it returns.
- **Changes before checks.** A resource in sync (`Ready=True` at its current generation) only needs checking, so it
  takes turns apart from resources with a change to make, and goes ahead only when no change is waiting. The workqueue's
  priorities cannot do this: an item that waits for a rate limit leaves the queue at once and returns at its turn, so
  a restart's thousands of items would otherwise draw on the budget level with a change made meanwhile.
- **Status.** A rate limit says nothing about a resource and may touch thousands at once, so a resource that was `Ready`
  stays `Ready`, with no Event, and what depends on it carries on. That includes a `CloudflareAccount`: if it turned
  `Ready=False`, every resource using it would stop. Any other resource reports `Ready=False` with reason `RateLimited`,
  once: the message holds no time, and the status is not written again while it waits.

Cloudflare sends `Ratelimit` on most responses but not all: KV's carried none when checked. Its limits are named
`default` or for an operation, such as `list_zones`, and `r` stays near the quota over calls in a row, so a quota
refills as it is spent rather than in fixed windows. So the header only ever slows kflare down, and pacing does not
depend on it. A raised limit has to be set by hand, since the Free plan kflare is tested on cannot show one
(`docs/design-notes.md`, [Rate limits](docs/design-notes.md#rate-limits)).

## Reconciles at once

Each controller reconciles one resource at a time by default. `--max-concurrent-reconciles` (the chart's
`maxConcurrentReconciles`) lets every controller reconcile up to that many of its kind's resources at once;
controller-runtime never reconciles one resource in two places at once, and the controllers of different kinds always
ran side by side. So what it adds is resources of one kind acting together on the same thing in Cloudflare. Two
places do, and take turns through a lock in the manager's memory (`internal/controller/keylock.go`), which is enough
because only the leader reconciles:

- **A zone's entry point for a phase** (`lockEntrypoint` in `rulesetrule.go`). A rule's sync reads the entry point,
  creates its rule at a position worked out from that read, and moves kflare's rules into order. Cloudflare takes
  writes that arrive at once (two concurrent rule POSTs both land, verified live 2026-10-12), so two syncs at once
  would each place a rule by a read the other just made stale. One sync or deletion at a time writes to a zone's entry
  point for a phase, whatever its kind, so each new rule goes straight to its place.
- **Finding, adopting or creating a CRUD kind's object** (`lockObjectKey` in `crudresource_controller.go`). Two
  resources of a kind with one key, in one account or zone, would each find no object and create one, or the second
  would find the first's new object before its claim and, its `kflare.dev/creating` annotation naming the key, take it
  for its own: deleting either resource would then delete the object. The lock is held from the search until the sync
  ends, its claim and status written, so the second finds the claim and reports the conflict, as when one reconcile
  ran at a time.

The other kinds need no lock. A settings kind's owner (the resource whose status records the zone, else the oldest) is
worked out the same way by each reconcile, and an owner being deleted keeps the settings until it is gone, so a reset
cannot follow another resource's write. A `CloudflareAccount` writes its own status, and adds a finalizer to its token
Secret that a deletion can remove while another account using the Secret adds it: any change to the Secret brings
every account that references it back, and one adds the finalizer again. A reconcile waiting for a lock logs it at
debug level; the wait lasts as long as the other reconcile's calls, and `--reconcile-timeout` bounds it.

More reconciles at once never send more than a token's budget (see [Rate limits](#rate-limits)): every call is still
paced, so the resources of one token take as long as its budget allows. What they change is the wait for Cloudflare's
answers. With one reconcile at a time, a kind's resources take turns across every account, each waiting for its calls
to come back, so many accounts with tokens of their own leave most of their budgets unspent, and a slow answer holds up
every account. The deploy guide's [Scaling and resources](docs/deploy.md#scaling-and-resources) measures it.

## Metrics

kflare's own metrics are in `metrics.Registry`, so they are served with controller-runtime's on the authenticated
endpoint (deploy.md, [Monitoring](docs/deploy.md#monitoring)). No label holds a resource's name, a zone ID or a URL,
but a CloudflareAccount's (`account`): accounts are few, and an alert on a rate limit or a token must say which.

- **API calls.** `pkg/cloudflare`'s `instrumentedTransport` sits inside the rate limit, around the network, so it sees
  what reaches Cloudflare: every attempt of either SDK, retries included, and not a call kept back or the time one waits
  for its turn. Each controller's name reaches it in the request's context (`cfpkg.WithController`), which every
  shared reconciler's `setup` arranges with `withControllerName`; controller-runtime keeps its name in the logger alone.
  A duration runs to the response's headers, as `http.RoundTripper` returns there.
- **Resources.** `kflare_resources` counts when scraped, from the manager's cache, so nothing keeps counts between
  scrapes and they hold across restarts and deletions. Only the leader answers. A standby has none of these informers,
  and a list would start them all, on a pod meant to sit idle. The list reads the cache's objects without copying them,
  since nothing here keeps or changes them, and a Worker's inline script alone can be a megabyte. A kind that cannot be
  listed in 5 seconds, as a new leader's cache may be filling, is left out and logged: controller-runtime answers a
  scrape with an invalid metric with a 500, which would cost every other metric too.
- **Corrections.** See [When drift is detected](#when-drift-is-detected). The counter starts at 0 for every kind, so
  that a rule on its increase sees the first one.
- **Token expiries.** `kflare_account_token_expiry_timestamp_seconds` is read with `kflare_resources`, from the
  `status.tokenExpiresAt` of the cache's CloudflareAccounts, on the leader alone, and before the kinds are counted, so
  that a kind whose cache is late cannot use up the time an alert on a token depends on. An account outside the
  installation's scope, or whose token never expires, has no series.

## Deletion

Each resource carries `kflare.dev/finalizer`. On deletion, kflare deletes the Cloudflare object the resource created,
keeps one it adopted (see [Adoption and ownership](#adoption-and-ownership)), and then removes the finalizer. The
`kflare.dev/deletion-policy` annotation overrides that: `retain` keeps the object either way, and `delete` deletes it
either way, an adopted one included.

Before any of that, a resource whose object another resource in its namespace describes hands the object to that
one, whatever the policy: a renamed resource's object is neither deleted nor left without an owner (see
[Renaming a resource](#renaming-a-resource)).

A resource whose status records no object, because a reconcile failed before it wrote status, deletes the object its
claim label names only if no other resource claims it and it is the one the spec describes. Otherwise the object stays,
with a Warning Event (see [Resource model](#resource-model)).

```yaml
metadata:
  annotations:
    kflare.dev/deletion-policy: retain
```

A cluster can make keeping objects the rule: with the manager's `--default-deletion-policy=retain` (the chart's
`defaultDeletionPolicy`), a resource without the annotation keeps the object it created too, and only `delete`
deletes it. The default, `delete`, is the behavior above. Keeping an object only removes the finalizer.

A paused resource keeps its finalizer, and its object, until its `kflare.dev/paused` annotation is removed (see
[Pausing a resource](#pausing-a-resource)).

Per-resource details:

- **Tunnel** removes the tunnel's connections first, which immediately disconnects any running `cloudflared`, then deletes
  the tunnel.
- **TunnelConfiguration** resets the tunnel to its catch-all rule rather than deleting anything. One that adopted the
  tunnel's configuration leaves it as it is, unless its deletion policy says `delete`.
- **WorkerScript** deletes the Worker only if kflare uploaded it, and keeps a Worker it adopted unless its deletion
  policy says `delete`.
- **WorkerScript** deletion also removes the Worker's routes: Cloudflare deletes them with the Worker. A WorkerRoute that
  still references it reports `WorkerScriptNotFound` and recreates its route once the Worker is uploaded again.
- **KVNamespace** deletion deletes the namespace **and all of its data**. Set the retain policy on namespaces holding data
  you need to keep.
- **D1Database** deletion deletes the database **and all of its data**, likewise.
- **CustomHostname** deletion deletes the custom hostname, and with it its certificate: Cloudflare stops serving the
  hostname at once, so its owner's traffic, which still reaches the zone through their CNAME, fails until the hostname
  is added again, and a new custom hostname needs its ownership and certificate validated again, with new records. Set
  the retain policy on a hostname in use, for example while moving it to another resource (a rename is handed over
  without a call, see [Renaming a resource](#renaming-a-resource)).
- **WAFCustomRule**, **RateLimitRule**, **TransformRule**, **RedirectRule**, **CacheRule**, **ConfigurationRule** and
  **OriginRule** deletion deletes the resource's rule, found by its ref. The zone's other rules and its entry point
  stay.
- **ManagedRuleset** deletion deletes its `execute` rule, and with it the phase's entry point once no rule is left in
  it, which brings back Cloudflare's default deployment (see [Managed rulesets](#managed-rulesets)).
- **ManagedTransform** deletion turns all of the zone's managed transforms off, Cloudflare's reset, those its spec did
  not list included. One that adopted them leaves them as they are, unless its deletion policy says `delete`, and one
  that does not configure the zone (`AlreadyConfigured`) changes nothing.
- **ZoneSettings** deletion writes each setting its spec sets back to Cloudflare's default, and `ssl_automatic_mode`
  back to `auto` for `ssl`; the settings it did not set stay, and so does one it reports `AlreadyExists` for. Adopting
  and `AlreadyConfigured` work as for a ManagedTransform.
- **IPList** deletion deletes the list. Cloudflare refuses while a rule uses it (400, code 10041): the IPList keeps its
  finalizer and reports `ListInUse`, checking again every minute, and straight away when a kflare rule that uses it is
  deleted. A rule created outside kflare holds it until that rule changes or the retain policy is set. A renamed
  IPList is handed its list, which is not deleted, so a rule that uses the list does not hold the rename up.
- **R2Bucket** deletion deletes only an empty bucket: kflare never deletes objects. Cloudflare refuses to delete a bucket
  that holds objects (409, code 10008), so the R2Bucket keeps its finalizer and reports `BucketNotEmpty`, checking again
  every minute until the bucket is emptied or the retain policy is set. The refusal is a deletion blocker in R2Bucket's
  entry in `generator/generator.yaml`, which the shared CRUD reconciler handles for any generated kind.

Deleting resources in any order, for example a namespace or `kubectl delete -f` on a directory, must not strand a
resource that still needs its parent for its own cleanup. Parents therefore keep their finalizer, reporting
`Ready=False` with reason `InUse` and the resources they wait for, until their dependents are gone
(`internal/controller/protection.go`):

- A `CloudflareAccount` waits for the Zones, Tunnels, WorkerScripts and IPLists that reference it, and for the resources
  of every generated kind of an account, KVNamespaces and R2Buckets among them.
- A `Zone` waits for its DNSRecords and the resources of every generated kind of a zone: WorkerRoutes, CustomHostnames
  and every rule and
  settings kind,
  WAFCustomRules, RateLimitRules, ManagedRulesets, TransformRules, RedirectRules, CacheRules, ConfigurationRules,
  OriginRules, ManagedTransforms and ZoneSettings among them: a settings kind needs its Zone to reset the zone's
  settings.
- A `Tunnel` waits for its TunnelConfigurations, and for the DNSRecords that point at it through `tunnelRef`: deleting
  the tunnel first would leave their hostnames routing to nothing.
- A `KVNamespace` waits for the WorkerScripts bound to it through `kvNamespaceRef`. Cloudflare deletes a namespace a
  Worker is bound to, but every later upload of that Worker then fails. (Its entry in `generator/generator.yaml` lists
  the dependent kind and the hand-written function that finds the namespaces a WorkerScript binds.)
- An `R2Bucket` waits for the WorkerScripts bound to it through `r2BucketRef`, for the same reason: Cloudflare deletes a
  bucket a Worker is bound to, then refuses every upload of that Worker (code 10085, verified live).
- The account's token Secret carries `kflare.dev/token-protection` until no `CloudflareAccount` references it.

Each child therefore cleans up with its own deletion policy even when its parent is retained. The live e2e suite deletes
everything in one pass and checks Cloudflare afterwards.

A DNSRecord, WorkerRoute, CustomHostname, rule, settings kind or TunnelConfiguration whose parent is nevertheless
gone (its finalizer was removed by hand) cannot resolve credentials. It skips the Cloudflare call so its own deletion
does not hang, and leaves its Cloudflare object, or the zone's settings, as they are.

A resource in a namespace its account no longer allows ends the same way: no Cloudflare call, and its finalizer goes, so
its Cloudflare object stays. A Warning Event with reason `AccountNotAllowed` says so. Keeping the finalizer until
someone allows the namespace again would leave the namespace stuck terminating, and calling Cloudflare would use a token
the namespace has lost.

So does a `DNSRecord` or a `WorkerRoute` that names a Zone in another namespace, once the Zone's
`spec.allowedReferences` no longer allows its namespace and hostname, or when the object its ID names has a hostname
the Zone does not allow it: the Warning Event's reason is `ZoneReferenceNotAllowed`.

So does a resource whose account, or whose Zone or Tunnel, is outside its installation's scope, for the same reasons,
with a Warning Event with reason `NotWatched`: the installation has lost the token. A token Secret in a namespace the
installation no longer watches, which an account protected before its `spec.tokenSecretRef` moved, cannot be released
by it: the Secret keeps `kflare.dev/token-protection`, and a Warning Event on the account says so. The same goes for
a token Secret in a namespace where the installation may no longer use Secrets, with reason
`SecretNamespaceNotAllowed`.

## Known limitations

- **Drift is corrected at the drift check interval, not at once.** Out-of-band changes wait about the interval, an
  hour with the chart's default, and every resource's checks cost Cloudflare API calls, which count against
  Cloudflare's rate limit (see [When drift is detected](#when-drift-is-detected)). Without an interval (the chart's
  `driftCheckInterval: ""`), they wait for the next trigger, at worst the 10-hour resync.
- **A budget is one manager's.** Budgets live in memory, and only the leader calls Cloudflare, so one manager is exact.
  A new leader starts with full budgets, two installations sharing a token each spend their own, and two of a user's
  tokens have a budget each though Cloudflare counts them as one. All of these learn otherwise from `Ratelimit` and
  429s, or take a lower `--cloudflare-rate-limit`.
- **One reconcile at a time per kind, by default.** A held account gives its worker back, but each kind reconciles one
  resource at a time unless `--max-concurrent-reconciles` says more, so many busy accounts with tokens of their own
  reach that ceiling before they reach Cloudflare's limits. More at once does not help the rules of one zone and phase,
  which are written one at a time (see [Reconciles at once](#reconciles-at-once)).
- **Adoption goes by key only.** A resource adopts the object with its key (a name, a title, a pattern), and there is
  no way to name an object by its ID. Tunnel names are not unique: a Tunnel adopts the first one listed with its name.
- **No ownership marker on the Cloudflare side, except for rules.** kflare tracks what it owns only in Kubernetes, so if
  the cluster's resources are lost, it cannot tell its objects apart from anyone else's. Rules are the exception: their
  ref marks them (see [Rules](#rules)).
- **A CustomHostname leaves what it does not set.** Removing `customOriginServer` or `customOriginSNI` from the spec,
  or a setting of `spec.ssl`, keeps Cloudflare's value rather than reset it, and kflare creates none of the records
  its owner must create. Its per-hostname metadata, wildcard certificates, custom certificates and ciphers are not in
  the kind yet.
- **Rule order covers kflare's rules only.** A rule created outside kflare keeps its place, so it cannot be ordered
  relative to kflare's rules.
- **An installation sees its own scope only.** What keeps two resources from managing one Cloudflare object (claims,
  settings owners, a phase's rule order) compares resources of one installation. Without the adoption annotation, a
  resource still never takes over what another installation created: it reports `AlreadyExists`, naming the
  `CloudflareAccount` the other may use. With the annotation, though, two installations can each manage one object or
  one zone's settings, and each orders only its own rules in a phase, with a Warning Event (`OtherKflareRules`) where
  their rules share one. Overlapping scopes are not detected: both installations reconcile what both select, which
  through one Cloudflare account still makes one object.
