# kflare — Cloudflare Kubernetes Operator

## Project Overview

kflare is a production-grade Kubernetes operator for Cloudflare, enabling fully declarative, GitOps-driven management of Cloudflare resources via Kubernetes CRDs.

The goal is to fill a gap in the ecosystem: existing community projects (adyanth/cloudflare-operator, containeroo/cloudflare-operator, replicatedhq/kubeflare) are narrowly scoped and inconsistently maintained. kflare targets production-grade quality with the intent to pursue official or CNCF-adjacent backing.

**Key differentiator:** Code-generate CRDs and controllers from Cloudflare's generated Go SDK and its [OpenAPI spec](https://github.com/cloudflare/api-schemas), driving broad API coverage with consistent patterns.

---

## Code Quality Standards

This is a **public, production-grade repository**. Every line of code must meet production standards — no hacks, no test shortcuts, no stubs.

- **No shortcut implementations:** If a function needs real logic, write real logic. Do not write placeholder implementations that satisfy tests without being correct.
- **Tests must reflect real behaviour:** Tests exist to verify correctness, not to inflate coverage metrics. Fake/mock objects must faithfully represent the contracts they replace.
- **Readability over cleverness:** Code will be read by contributors unfamiliar with the codebase. Prefer explicit, well-documented patterns.
- **Consistent patterns across controllers:** Each new controller must follow the same structure as existing ones. Extract shared logic into `pkg/` before duplicating it.
- **Test coverage target:** Aim for ≥95% meaningful coverage on all `pkg/` and `internal/controller/` packages. `cmd/` and generated files are excluded.

---

## Architecture & Key Decisions

### API Group
```
kflare.dev
```
`apiVersion: kflare.dev/v1alpha1`. The project owns `kflare.dev`; finalizers, annotations and labels use
the same prefix (`kflare.dev/finalizer`, `kflare.dev/deletion-policy`, ...). The group was
`cloudflare.cloudflare.k8s.io` until October 2026, which sat in the Kubernetes-reserved `*.k8s.io` space.

### Language & Frameworks
- **Go** (1.26+; required by the Kubernetes 0.37 libraries)
- **Kubernetes 1.34+** is the support floor: kflare supports the four newest minors, and drops the oldest only in a
  minor release, the first after each new Kubernetes minor ([docs/versioning.md](docs/versioning.md), and
  CONTRIBUTING.md's Releasing for the files it changes). Client libraries track the newest release (k8s.io/* v0.37,
  controller-runtime v0.25); envtest runs on 1.34.1 (`ENVTEST_K8S_VERSION`) and 1.37.0 in CI, and the e2e
  workflow on kind node images 1.34 and 1.37. No compatibility code for older clusters
- **controller-runtime** for reconciler scaffolding
- **kubebuilder** for CRD/RBAC/webhook generation
- **operator-sdk** for OLM compatibility (later phases)

### Code Generation Strategy
Decided 2026-10-13. kflare-gen's design and as-built notes are in
[generator/CLAUDE.md](generator/CLAUDE.md#code-generator-kflare-gen); [Adding a kind](#adding-a-kind) is the recipe.
- `kflare-gen` reads a per-kind `generator.yaml`, the Go types of cloudflare-go v7 (the SDK Cloudflare generates from
  its OpenAPI spec) and a pinned subset of that spec (`api-schemas` repo). It generates CRD types and each kind's
  controller glue for a shared reconciler. It generates no client code: v7 is the client
- What the API description cannot express, such as behavior verified live, goes into the kind's entry: validations,
  CEL rules, ignores with their reasons, and test specs. Logic an entry cannot express goes into Go hooks, in a
  hand-written `<kind>_hooks.go`
- Every kind is generated, the ones written before the generator included (the user, 2026-10-27): no kind stays
  custom. [Generate every kind](#generate-every-kind) moves them

### Authentication Model
- Per-namespace `Secret` containing `CF_API_TOKEN`
- Cluster-scoped `CloudflareAccount` resource that references the secret
- Support for external-secrets operator integration

### Reconciler Pattern
Every controller follows:
```
Desired State (CRD spec) → Observed State (Cloudflare API) → Delta → Reconcile
```
With:
- `status.conditions` using standard Kubernetes condition types
- `status.cloudflareMetadata` (ID, zone ID, timestamps)
- Finalizer-based deletion protection: `kflare.dev/finalizer`
- `AdoptedResource` CRD for importing pre-existing Cloudflare resources
- `FieldExport` CRD for piping resource fields into ConfigMaps/Secrets

### Repo Structure
```
.
├── api/v1alpha1/          # CRD type definitions + generated deepcopy
├── cmd/main.go            # Manager entrypoint; registers every controller
├── internal/controller/   # One reconciler per CRD (+ credentials.go), envtest suites alongside
├── pkg/
│   ├── cloudflare/        # Client wrapper, error classification, each API token's rate limit and the API metrics
│   ├── metricsauth/       # Authenticates and authorizes metrics requests (TokenReview, SubjectAccessReview)
│   └── reconciler/        # Conditions, finalizer, deletion-policy and list helpers
├── config/
│   ├── crd/               # Generated CRDs (make manifests) + kustomization
│   ├── rbac/              # Generated role.yaml + kustomize RBAC
│   ├── default/           # Kustomize base used by make deploy
│   ├── argocd/, flux/     # Health checks for Argo CD (health.lua) and Flux (healthCheckExprs), with their tests
│   ├── kyverno/           # A Kyverno policy for a zone shared between clusters, and its tests (make test-kyverno)
│   └── samples/           # Example CRs
├── test/e2e/              # e2e suite on kind: the chart's smoke specs and the live specs (make test-e2e), and
│                          #   the upgrade from the last release (make test-e2e-upgrade, testdata/upgrade.yaml)
├── test/gitopshealth/     # Runs the Argo CD and Flux health checks as those tools do, for their tests and the specs
├── local/                 # kind cluster setup for running the controller with make run; Argo CD and Prometheus
│                          #   (prometheus.sh: Grafana with the chart's dashboard, scraping the e2e suite's manager)
├── helm/kflare/           # Helm chart; templates/crds and files/manager-rules.yaml generated (make helm)
├── helm/artifacthub-repo.yml  # Artifact Hub metadata; the Artifact Hub workflow pushes it (verified publisher)
├── generator/             # kflare-gen: generator.yaml, SDK and OpenAPI readers, emitters (make codegen);
│                          #   its CLAUDE.md holds the generator's design
├── hack/                  # sync-helm-chart.sh, chartannotations (Artifact Hub annotations), releasenotes (a
│                          #   GitHub release's notes), crdcompat (breaking CRD changes since the last release),
│                          #   supportedreleases (the releases that get fixes, for the release scan), chartrbac
│                          #   (the chart's rules for a scoped installation), sizing (CPU and memory), resync (a
│                          #   full resync's time, by reconciles at once), mutate.sh (mutations), e2e-live.sh
│                          #   (live e2e), license header
├── docs/deploy.md         # Deploy guide (Helm install, accounts, upgrade, uninstall, troubleshooting)
├── docs/design-notes.md   # What was decided and verified live, per phase and kind
├── ARCHITECTURE.md        # How the controllers behave: drift, adoption, errors, deletion, known limitations
├── CHANGELOG.md           # Release notes; a release's section is its GitHub release's notes
├── GOVERNANCE.md          # Roles, decision making, becoming a maintainer; MAINTAINERS.md lists them
├── CODE_OF_CONDUCT.md     # Contributor Covenant 2.1; reports to conduct@kflare.dev
├── ADOPTERS.md            # Who runs kflare, added by pull request
├── CLAUDE.md              # This file
└── Makefile
```
Planned, not yet present: the Docusaurus site under `docs/` (Phase 4).

---

## Operator Conventions

1. **Conditions** — every resource has a single `Ready` condition. Reasons: `Synced`/`Validated` (True);
   `TerminalError` (Cloudflare 4xx, not requeued until something changes); `APIError` (retryable, the error
   is returned so controller-runtime backs off); `RateLimited` (waiting for the token's budget, and only on a resource
   that was not `Ready`: see `internal/controller/ratelimit.go`); credential reasons from `credentials.go`
   (`AccountNotFound`, `AccountNotAllowed`, `AccountNotReady`, `SecretNotFound`, `TokenKeyMissing`, requeued after a
   minute); `ZoneReferenceNotAllowed` (a `DNSRecord` or `WorkerRoute` naming a Zone in another namespace whose
   `spec.allowedReferences` leaves out its namespace or hostname, `zonereference.go`);
   `TokenExpired`/`TokenDisabled` (a CloudflareAccount whose token Cloudflare reports so, checked again at
   `--token-check-interval`); `NotWatched` (an account or a reference outside the installation's scope,
   `watchscope.go`: a reference is read with `getReference`); `SecretNamespaceNotAllowed` (a Secret in a namespace
   where the installation may not use Secrets, `--secret-namespaces`, checked by `secretNamespaceNotAllowed`);
   `Paused` (the status kept, see convention 11); observe mode's `InSync` (True), `DriftDetected`,
   `ObserveNotSupported` and `InvalidManagementPolicy` (convention 15). A new
   reason goes into `readyReasons` (`test/gitopshealth`), and, if a person must act on it, into the Argo CD and Flux
   health checks' lists (`config/argocd/health.lua`, `config/flux/health-check-exprs.yaml`, and deploy.md's copies);
   its test finds a reason the controllers set that the table lacks
2. **Status fields** — every CRD status has `conditions []metav1.Condition` and a `cloudflareMetadata` block
3. **References** — foreign-key relationships use `*Ref` fields (e.g., `zoneRef`, `tunnelRef`) not raw IDs
4. **Adoption** — a resource creates its Cloudflare object, and takes over an existing one with its key only when its
   `kflare.dev/adoption-policy` annotation says `adopt` or `adopt-or-create` (`internal/controller/adoption.go`:
   `mayAdopt`, `mayCreate`; otherwise `AlreadyExists` or `NotFound`). kflare marks an adopting resource
   `kflare.dev/adopted`, and records a key in `kflare.dev/creating` before each create (`markCreating`), so a reconcile
   that lost the record of a create finds the object as its own
5. **FieldExport** (planned, Phase 4) — `FieldExport` CR pipes `.status.*` fields into ConfigMaps for cross-namespace consumption
6. **Deletion policy** — annotation `kflare.dev/deletion-policy: retain | delete` controls whether the
   Cloudflare resource is deleted on CR deletion. Without it, an adopted object is kept and a created one deleted,
   unless the manager's `--default-deletion-policy` is `retain`; check it with `reconciler.RetainOnDelete`
7. **Immutability** — fields that identify the Cloudflare resource (names, refs) are immutable via CEL
   `self == oldSelf`, with an envtest case per field
8. **Status helpers** — set conditions and report errors through `internal/controller/status.go`
   (`updateReady`, `updateNotReady`, `handleCloudflareError`, `notReadyRetryAfter`, `updatePaused`); API types implement
   `GetConditions/SetConditions`. The helpers record each change of Ready's status or reason as an Event. A
   successful reconcile ends with `readyWithDriftCheck`, which also schedules the next drift check
   (`--drift-check-interval`, `reconciler.NextDriftCheck`). CloudflareAccount alone schedules its own
   (`nextValidation`: the token check, the drift check or just after its token expires, whichever comes first)
9. **Prefix** — every finalizer, annotation and label kflare owns starts with `kflare.dev/`
10. **ARCHITECTURE.md** — a new controller, or a change to drift detection, adoption, error handling or deletion,
    updates the matching section and tables in `ARCHITECTURE.md`
11. **Pause** — kflare leaves a resource annotated `kflare.dev/paused: "true"` alone, its deletion included: every
    `Reconcile` checks `reconciler.Paused` right after reading its resource, before deletion and the finalizer, and
    returns `updatePaused`. The shared reconcilers do it for the generated kinds (`startReconcile`); a new hand-written
    controller does it itself, and gets an entry in `pausedKinds` (`internal/controller/paused_test.go`)
12. **Rate limits** — a hand-written path to Cloudflare calls `admit` once it has its token, before any SDK, and
    returns `rateLimited` when told to wait (`cleanupDeferred` in a deletion's cleanup), so that it gives its worker
    back. Every call goes through the transport regardless (`pkg/cloudflare/ratelimit.go`; ARCHITECTURE.md's Rate
    limits)
13. **Metrics** — a path that writes to Cloudflare on a difference calls `recordDriftCorrection` once the write
    succeeds; a write that follows something other than the spec, as a Worker's follows its ConfigMap, stays out of it
    (`crudHooks.sourceChanged`). A controller's `Complete` goes through `withControllerName`. No label holds a
    resource's name, an ID or a URL (`internal/controller/metrics.go`; ARCHITECTURE.md's Metrics)
14. **Condition messages** — a message stays the same from one attempt to the next: no times, counts or request IDs. A
    status write that changes something reconciles the resource at once, past its back-off, so a message that changes
    on each attempt calls Cloudflare in a loop (`withRayID`; docs/design-notes.md's Metrics)

15. **Observe mode** — kflare writes nothing to Cloudflare for a resource that `reconciler.Observed` reports: its
    `kflare.dev/management-policy` annotation says `observe`, or the manager runs with `--observe-only`.
    `startReconcile` takes whether the kind can be observed, and reports `ObserveNotSupported` otherwise (the shared
    CRUD reconciler reports it itself, so that a deletion still waits for dependents); a new hand-written controller
    checks it itself. A CRUD kind's `differences`, which kflare-gen writes, names the spec fields an object differs
    in, never their values; a kind whose hooks replace the comparison (`matches`) can be observed only with
    `differences` hooks too (`observable`, `observeOnly` in `crudresource_controller.go`; ARCHITECTURE.md's Observing a
    resource)

---

## Development workflow

- Every new controller needs: unit tests, a live e2e spec, docs, and a mutation-testing run where all mutations are
  caught.
- Keep doc and markdown lines at 120 characters or fewer.
- Before pushing, run tests, the linter and codegen checks. Merge main and resolve conflicts if the branch is behind.
- Keep tooling such as the mutation runner in the repo (e.g. `hack/`), not in the scratchpad.
- Verify token-permission claims against live specs, not old notes.
- A new kind follows [Adding a kind](#adding-a-kind).
- A CRD change: `make crd-compat` (CI runs it) reports what a manifest written for the last release may not fit. While
  the API is `v1alpha1` such a change can ship once CHANGELOG.md's Unreleased lists it under `### Breaking changes`,
  naming each kind it reports, with how to upgrade (GOVERNANCE.md: an issue open a week, the lead's approval), and
  `test/e2e/testdata/upgrade.yaml` changes the kind's resource to the new shape (CONTRIBUTING.md, Changing a CRD)

---

## Adding a kind

Every kind is generated by kflare-gen ([generator/CLAUDE.md](generator/CLAUDE.md)); what kflare-gen cannot generate
yet is a capability to build first. One kind per PR, off `origin/main`, in its own worktree. Before changing an
existing kind, read its notes in [docs/design-notes.md](docs/design-notes.md): what was decided and verified live, and
why.

1. **Check the shape.** kflare-gen generates three:
   - CRUD kinds (`kinds:` in `generator/generator.yaml`, run by `crudresource_controller.go`): an account's
     (`scope: account`) or a zone's (`scope: zone`, a `zoneRef`) v7 service with `New`, `Get`, `Delete`, optionally
     `Update` or `Edit`, and either a `List` that pages with `V4PagePaginationArray` or returns one `SinglePage`, its
     objects identified by an ID, or objects whose key is their ID (`adopt.by` its `id.field`), read by it and never
     listed. New and Update may return types of their own if they hold Get's fields. Header params map too, and one
     that `Get` also takes names the object in every call (R2's jurisdiction); a string field can reference another
     kind's resource (`fields.<name>.ref`). Closest examples: `D1Database`, `KVNamespace`; `R2Bucket` for objects
     named by their key, header params (`reportedAs`) and `deletionBlockers`; `WorkerRoute` for a zone's objects, a
     single page and a reference
   - Rule kinds (`ruleKinds:`, run by `rulesetrule_controller.go`): one rule in a zone's Rulesets phase, typed by v7's
     `rulesets.<Action>RuleParam`, or one of several actions (`actions`), with the rule's own fields such as
     `ratelimit` unless ignored, and `conflicts`. Closest examples: `OriginRule` (small), `CacheRule` (CEL rules and
     `tests`), `ManagedRuleset` (`conflicts`, keyed lists, a `printColumn`); for several actions, `WAFCustomRule`
     (six actions, CEL rules between parameters) and `RateLimitRule` (rules on the rule's own `ratelimit`, `omitZero`)
   - Settings kinds (`settingsKinds:`, run by `settings_controller.go`): a zone's settings of one product, a v7 service
     without `New` whose read (`Get`, or a `List` that returns the settings), `Update` or `Edit`, and `Delete` (the
     reset) take only the zone's ID. Closest example: `ManagedTransform` (keyed lists); for enums,
     `generator/testdata/generator.yaml`'s TestURLNormalization. Or a service whose `Get` and `Edit` take a setting's
     ID, without a reset, as `zones.SettingService` does: a field per setting, reset by writing back its `unconfigured`
     value (`settings_byid.go`). Closest example: the test data's TestZoneSettings (`pickedBy`, `validation.integer`)

   A CRUD kind's `hooks` add what an entry cannot say, in a hand-written `<kind>_hooks.go`: closest examples `IPList`
   (a step after the sync, watches of its own), `Tunnel` (a deleted object that stays readable, a step before the
   delete), `DNSRecord` (a search of its own, a comparison, a union body finished by hand). Anything else needs a
   kflare-gen capability first ([Next wave](#next-wave-proposed-2026-10-17) lists them). A
   draft entry is the quickest check: `make codegen` refuses what it cannot generate, and says why.
2. **A new capability is its own PR, merged before the kind's.** Build it on a test kind in
   `generator/testdata/generator.yaml`, with golden tests. A new runtime, with no generated kind to run its shared
   specs yet, also gets a kind only the tests know, so that they run in CI (`SettingsFixture` and `SettingsByIDFixture`,
   whose CRDs controller-gen wrote into `internal/controller/testdata/crd`); generate the test kinds into a copy of the
   tree once to run their own tables too. The kind's PR is then its entry, the generated output, its live e2e spec and
   docs. A kflare-gen fix the kind turns up can go in it; new mapping or runtime code cannot.
3. **Check the token permission first.** The OpenAPI operation's `x-api-token-group` names it, but is not always right
   (for managed transforms it names one that is refused). Try it with `CF_API_TOKEN`: a `?dry_run=true` write for a
   rule kind, a throwaway `kflare-probe-*` object otherwise. Adding a permission to the token needs the user's OK.
4. **Write the entry** from the closest example, then run `make sync-spec` (copies the kind's operations and schemas
   into `generator/openapi`; downloads 27 MB) and `make generate manifests helm`. Fields are opt-out: the kind gets
   every field v7 has unless the entry ignores it, with a reason. The five Rules products' phases all refuse
   `logging` (20018), `ratelimit` (20131) and `exposed_credential_check` (20189), so a new rule kind can ignore those
   up front and confirm it with one dry run.
5. **Probe the live API, then narrow the entry.** Try each field, and each variant of a union, on the Free zone in
   `CF_E2E_ZONE`: rule kinds with `?dry_run=true` (the same authorization, plan and quota checks as a write, but
   nothing is stored), CRUD kinds with `kflare-probe-*` objects, deleted afterwards. Only create or delete objects
   named `kflare-probe-*` or `kflare-e2e-*`: the account holds others.
   - A field Free refuses ("not entitled") or the phase refuses: ignore it, with the error code and date as reason
   - A constraint of the spec that the live API contradicts: replace it (`fields.<path>.validation`), with the reason
   - A refusal the schema does not describe: a CEL rule (`rules`), with its reason and an `invalid` spec
   - Dry-run every expression a sample or the e2e spec uses: one naming no real field fails the whole live run
     (`cf.colo.name`, 20087)
6. **Tests.** kflare-gen writes the kind's envtest table, which the shared specs run (`crudresource_specs_test.go`,
   `rulesetrule_specs_test.go`, `settings_specs_test.go`). Written by hand:
   - The live e2e spec, in `test/e2e/cloudflare_test.go`. A rule kind's follows OriginRule's: a phase constant, a key,
     a `cleanupRules` line in the suite's `DeferCleanup`, and a spec that writes the sample's rule, checks the JSON
     Cloudflare stores, changes a field in place and expects an idle reconcile (`expectIdle`). A settings kind's
     follows ManagedTransform's: a key, a spec that checks that nobody has configured the zone's settings, writes some
     and changes them in place, a line in the all-at-once deletion spec that checks the reset, and a cleanup line that
     resets the settings if the run changed them. Keep the suite within the Free limits
     ([docs/design-notes.md](docs/design-notes.md#deferred-paid-plan-add-on-or-account-setup)), and never run two live
     runs at once
   - The upgrade manifests: a resource of the kind in `test/e2e/testdata/upgrade.yaml`, in the shape its live spec
     checks for an idle reconcile, so that upgrades from the next release on are tested with it
     (`TestUpgradeManifests` fails without one)
   - The mutation check: `MUTATE_FOCUS=<Kind> hack/mutate.sh <mutations.json>`, until every mutation is caught. The
     rule kinds so far took 21 to 40, of: the generated conversion (each field), the phase and action, the kind's name
     and registration, the CRD's bounds, patterns, enums, required fields and CEL rules, and any kflare-gen code the
     PR changed. A survivor is a gap in the generated specs: close it in kflare-gen, for every kind
   - The live run: `hack/e2e-live.sh` runs the manager on this machine against the current kind cluster, runs the
     suite against it and leaves the cluster as it found it (its header says how). Afterwards, check that Cloudflare
     holds nothing the run made. The suite deletes the entry points its rules made in the zone's phases (#57); a new
     rule kind's phase goes into `keptEntrypointPhases` for that.
     The pull request runs the same suite in GitHub Actions (the `Live E2E` workflow, on every pull request and push
     to main since 2026-11-11; by hand, `gh workflow run live-e2e.yml --ref <branch>`). Never run the script while one
     of its runs is queued or running: the script's lock does not see a CI run
7. **Docs.** Every place that lists the kinds names the last one of the same shape, so
   `git grep -n OriginRule -- '*.md' '*.yml'` (or `D1Database`, `ManagedTransform`) finds them: README's kinds,
   deploy.md's permission row (the label Cloudflare's docs give it), kinds table and uninstall command,
   ARCHITECTURE.md's ownership tree, drift, adoption and deletion lists, plus a section on the kind's behavior
   (convention 10), CONTRIBUTING.md's generated kinds, the bug report template, CHANGELOG.md, ROADMAP.md, and Current
   Status below. In
   [docs/design-notes.md](docs/design-notes.md), add the kind's section (what was verified live: refusals and their
   codes, quota, what Cloudflare stores, the permission) and its rows in Phase 3's table and Token permissions.
8. **Before the PR:** `go fix -diff ./...` prints nothing, `make lint` passes, and `make generate manifests helm`
   leaves no diff (CI checks all three).

---

## Development Commands

```bash
# Generate CRDs and deepcopy functions (both run make codegen first: kflare-gen's kinds)
make generate manifests

# Generate only kflare-gen's kinds (API types, controllers, envtest tables, samples, registration), from
# generator/generator.yaml, cloudflare-go v7 and generator/openapi
make codegen

# Rewrite generator/openapi from Cloudflare's OpenAPI spec at API_SCHEMAS_COMMIT (after adding a kind or moving the SDK)
make sync-spec

# Install CRDs into current cluster context
make install

# Run controller locally (against current kubeconfig)
make run

# Run unit tests
make test

# go fix (make test runs it too)
make fix

# Lint (also run in CI)
make lint

# govulncheck on the code (also run in CI); VULNCHECK_ARGS="-mode=binary <file>" checks a built binary
make vulncheck

# Pinned kind (v0.30+ needed for 1.34 node images); local/setup.sh uses it
make kind

# e2e: deploys to the kind cluster in the current context ($KIND_CLUSTER, default "kind");
# runs the live Cloudflare specs when CF_API_TOKEN/CF_ACCOUNT_ID (and CF_E2E_ZONE) are set
make test-e2e

# The e2e suite's upgrade specs: the last release (UPGRADE_FROM), its manifests, then this checkout's chart; the
# resources reach Cloudflare when CF_API_TOKEN, CF_ACCOUNT_ID and CF_E2E_ZONE are set. Needs the tags
make test-e2e-upgrade

# Breaking changes to the CRDs since the last release, which CHANGELOG.md must list (also run in CI)
make crd-compat

# The same suite with the manager on this machine, against the current kind cluster (see the script's header)
hack/e2e-live.sh

# Time a full resync with one reconcile at a time and with several, against envtest and a stand-in for Cloudflare
make resync RESYNC_ARGS="-accounts 20 -resources 1000 -workers 1,4,16"

# Regenerate the Helm chart's CRDs/RBAC from config/ and its Artifact Hub annotations, and lint + render it
make helm
make helm-lint

# Unit-test the chart's alerts (metrics.prometheusRule) with promtool, from the Prometheus image
make test-alerts

# Build and push controller image
make docker-build docker-push IMG=ghcr.io/your-org/kflare:latest
```

---

## Environment Variables (for local development)

```bash
export CF_API_TOKEN=<your-cloudflare-api-token>
export CF_ACCOUNT_ID=<your-cloudflare-account-id>
export CF_E2E_ZONE=kflare.dev               # zone for the DNS e2e specs; adopted with retain, never deleted
```

---

## Cloudflare API Reference

- **OpenAPI Spec:** https://github.com/cloudflare/api-schemas
- **Go SDK:** https://github.com/cloudflare/cloudflare-go
- **Developer Docs:** https://developers.cloudflare.com/api/

---

## Plans in progress

### Generate every kind
**Status:** 🚧 Decided 2026-10-27: the user asked that every kind written before kflare-gen move onto it, so that no
kind is custom and the generated specs, the OpenAPI constraints and the mutation checks harden what those kinds already
do. PR 1 (`feat/generator-rule-actions`, #113), PR 2 (`ManagedRuleset`, #114) and PR 4 (`RateLimitRule`, #115, taken
before PR 3 by the user's call on 2026-10-27) and PR 3 (`WAFCustomRule`, #116) are merged: every rule kind is
generated. They ship as v0.3.0 (`docs/release-v0.3.0`), released before the other kinds move, at the user's request on
2026-10-28. PRs 5 and 6 (`feat/generate-r2-bucket`) are one pull request, the user's call on 2026-10-28 ("a couple of
them in the same PR"): R2Bucket and the capability it needs, built on it rather than on a test kind first. The user
also OK'd mapping R2's storage class then, with live Infrequent Access probes. PRs 9 and 10
(`feat/generate-worker-route`) are one pull request the same way, the user's next pair on 2026-10-29: WorkerRoute and
the capabilities it needs, which brought part of PR 7 along (calls that each return a type of their own) and one of the
Next wave's (lists that are never paged).

On 2026-10-30 the user asked for all the remaining kinds in one pull request (`feat/generate-remaining-kinds`, "do this
as one bulk PR"), for the same minor version, overriding "one kind per PR" and "a capability first" for this batch. A
draft entry showed that kflare-gen refused all six, so it took the capabilities below, and rows 7 to 20 changed:
- **Go hooks** (row 7), the capability the rest stand on: `crudHooks` on the shared CRUD reconciler, hand-written in
  `<kind>_hooks.go`, with fields the API does not describe in `<kind>_extras.go`, embedded inline
- **Generated from v7:** `IPList`, `Tunnel` and `DNSRecord` (rows 8, 11 to 14). No `x-sensitive` capability was needed:
  a remotely-managed tunnel takes no secret (verified live 2026-10-30), and a union body goes through its flat variant
- **Hooked kinds:** `Zone`, `TunnelConfiguration` and `WorkerScript` (rows 15 to 20, not done as planned) run on the
  shared CRUD reconciler, with generated types and wiring, but their fields and calls stay hand-written. v7 has no
  `jump_start` or `plan_pending`, and the test account cannot create a zone to verify a move; a tunnel's
  configuration has no `New` or `Delete`; a Worker's upload is a multipart request with 30 binding variants. This was
  Claude's call, for the user to review. #134 moved their calls onto v7, inside their hooks (December 2026);
  generating them from v7 is what is left of this plan

**Decided (the user, 2026-10-27):**
1. Every hand-written kind is generated: the earlier plan's line that `Zone`, `DNSRecord`, `Tunnel`,
   `TunnelConfiguration`, `WorkerScript` and `WorkerRoute` stay hand-written (written into the kflare-gen plan, #27,
   never a decision of the user's) is withdrawn
2. Field names follow the API, as every generated kind's do, so manifests written for v0.2 change (WAFCustomRule's
   `blockResponse` becomes `response`, ManagedRuleset's `rulesetID` becomes `id`, ...). Each kind's PR lists its
   changes under CHANGELOG.md's Unreleased, with a manifest before and after; they ship together as v0.3.0.
   Changed on 2026-10-28, when the user asked for a release once the rule kinds were generated: v0.3.0 carries the
   rule kinds (PRs 1 to 4), and the kinds of PRs 5 to 20 ship in later releases, whose notes list their changes.
   Changed again on 2026-10-29, when the user found v0.3.0 unreleased and asked for its notes to cover everything
   merged: v0.3.0 also carries R2Bucket and WorkerRoute (PRs 5, 6, 9 and 10, #121 and #122) and the chart's Artifact Hub
   annotations (#119); PRs 7, 8 and 11 to 20 ship later. On 2026-10-30, when the user asked for v0.4.0: it carries what
   #125 did of PRs 7 to 20 (`docs/release-v0.4.0`), and the rest of rows 15 to 20 ship later

**Open, for the user (2026-10-30):** they expect v0.4.0's to be the last breaking CRD changes. Decision 2 above says
field names follow the API, and rows 16, 18 and 20 are still to do. Zone's and TunnelConfiguration's fields already take
v7's names (`plan` and `defaultService` are kflare's own, and would stay in their extras), but WorkerScript's bindings
do not: `plainText`, `kvNamespaceID` and `r2BucketName` against the API's `text`, `namespace_id` and `bucket_name`, with
a `type` that kflare infers. Row 20 as planned would break them, so it needs a decision before it starts: keep those
names as an exception to decision 2, or ship one more breaking change

`CloudflareAccount` is not a Cloudflare object: it holds the API token kflare calls Cloudflare with, as a provider
configuration does, and no part of Cloudflare's API describes it. It is the one kind kflare-gen has nothing to generate
from; it stays as it is unless the user decides otherwise.

**Order:** a capability, then the kinds that need it, one PR each and none stacked (Adding a kind, step 2). Each
kind's PR deletes its hand-written types, controller and tests, keeps its live e2e spec (adapted), and moves what its
controller did by hand into its entry (validations, CEL rules, ignores with their reasons) or, where an entry cannot
say it, into a hook. The later capabilities are sketched only; each is planned in detail when it starts.

| # | Branch | Change |
|---|--------|--------|
| 1 | `feat/generator-rule-actions` | Rule kinds of several actions (`actions`, an action without a v7 rule type), the rule's own fields (`logging`, `ratelimit`), and an entry's `conflicts` |
| 2 | `feat/generate-managed-ruleset` | `ManagedRuleset` generated (`execute`; conflict 20014) |
| 3 | `feat/generate-waf-custom-rule` | `WAFCustomRule` generated (block, challenges, skip, log; `logging` on skip) |
| 4 | `feat/generate-rate-limit-rule` | `RateLimitRule` generated (`ratelimit`; `cf.colo.id` and the mitigation timeout, verified live) |
| 5 | in `feat/generate-r2-bucket` | CRUD kinds: objects identified by their key (read by it, never listed, so no list beyond `V4PagePaginationArray` was needed), header params (jurisdiction) and an object's address, deletion blockers as data |
| 6 | `feat/generate-r2-bucket` | `R2Bucket` generated, onto v7 (gains jurisdictions and storage class) |
| 7 | in `feat/generate-remaining-kinds` | Go hooks (CRUD kinds whose New, Get and Update return different types came with PR 9) |
| 8 | `feat/generate-remaining-kinds` | `IPList` generated, its items' bulk operation a hook |
| 9 | in `feat/generate-worker-route` | Zone-scoped CRUD kinds, and references to other kinds (`workerScriptRef`); also `SinglePage` lists and New, Get and Update returning types of their own with the same fields (custom lists too, now generated in the test data) |
| 10 | `feat/generate-worker-route` | `WorkerRoute` generated, onto v7 (a pattern outside the zone becomes Cloudflare's refusal) |
| 11 | in `feat/generate-remaining-kinds` | Union bodies in CRUD kinds (a DNS record's types), through the variant that holds every field |
| 12 | `feat/generate-remaining-kinds` | `DNSRecord` generated (`tunnelRef` a hook's reference) |
| 13 | dropped | `x-sensitive` fields: a remotely-managed tunnel takes no secret, and its token is a hook's. Turnstile and Hyperdrive will need them |
| 14 | `feat/generate-remaining-kinds` | `Tunnel` generated (its token in a Secret, a hook) |
| 15 | to do | Settings kinds keyed by another kind's object rather than a zone |
| 16 | hooked in `feat/generate-remaining-kinds` | `TunnelConfiguration` on the shared CRUD reconciler, its hooks' calls on v7 since #134; generated from v7 to do |
| 17 | to do | CRUD kinds whose account is a body param and whose ID is a param |
| 18 | hooked in `feat/generate-remaining-kinds` | `Zone` on the shared CRUD reconciler, its hooks' calls on v7 since #134; generated from v7 to do, once a zone's creation can be verified |
| 19 | to do | Uploads (a Worker's modules and bindings) |
| 20 | hooked in `feat/generate-remaining-kinds` | `WorkerScript` on the shared CRUD reconciler, its hooks' calls on v7 since #134; generated from v7 to do |
| 21 | `docs/release-v0.3.0` | v0.3.0's notes, for PRs 1 to 4: every field change, with manifests before and after |
| 22 | a release branch per release | The notes of the releases that carry PRs 5 to 20: every field change, as in v0.3.0's |

Done when: `api/v1alpha1` holds no hand-written kind but `CloudflareAccount` and the shared types, every kind's
envtest table runs the shared specs, and the live suite passes on main. Not yet: the three hooked kinds keep
hand-written fields, and TunnelConfiguration's and WorkerScript's specs are their own rather than the shared specs.

### Launch readiness
**Status:** 🚧 In progress: L1 (but for one rerun) to L6 are done, v0.1.0 is released and on ArtifactHub; L7 is on
hold (the user, 2026-10-21).
Goal: announce kflare on Reddit (r/kubernetes first, then r/CloudFlare) as a v0.1 alpha, to find its first users. The
audience, as the user put it on 2026-10-21: companies running Kubernetes, so the docs lead with Helm and GitOps
installs and with keeping kflare easy to maintain. kflare is a standalone project: the user docs do not compare it
with ACK, and ARCHITECTURE.md credits ACK once, for the adoption and deletion annotations

**Where it stands** (checked 2026-10-19 against main, `7005841`):
- No tag and no GitHub release, so the release workflow has never run: no image or chart is published, and the
  README's `helm install ... --version <version>` cannot work yet
- Adoption is implicit and adopted objects are deleted with their resource by default (ARCHITECTURE.md, "Adoption and
  ownership"). Someone trying kflare on their real account can delete a zone, a record or a database they already had
- Exposing a Service through a Tunnel, the first thing most people will try, needs the tunnel's ID copied by hand from
  status into a DNSRecord (the TunnelConfiguration sample says so), against convention 3, and a cloudflared Deployment
  that nothing in the repo provides
- The README is written for contributors (kind and `make run`), opens with a 15-item feature list, and links this
  file as the roadmap. This file also states operational details about the maintainer's own Cloudflare account
- The repo page: 1 star, no topics, no website, no CONTRIBUTING.md. A stray `.golangci.bck.yml` sits at the root
- The engineering is not the gap: 19 resource kinds, live e2e against a real account, mutation testing, a Helm chart
  with a deploy guide and least-privilege token permissions verified live

**Order:** L1 to L5 come before the announcement, in order; L6 and L7 go with it. L2, L3 and L4 can be built side by
side but merge one at a time (no stacked PRs). L5 waits for all of them.

**Decisions for the user** (answered 2026-10-19, each as proposed):
1. L1: OK to create a short-lived token with deploy.md's permissions for one live run: yes
2. L2: whether adopted objects are kept on deletion by default (proposed) or deleted, as ACK does: kept
3. L3: before the announcement (proposed), or after it, with the quickstart showing the copy step meanwhile: before
4. L4: where the operational details removed from this file are kept (private notes): the maintainer's private notes

#### L1. Finish the live checks
**Status:** ✅ 2026-10-19 but for a rerun of the least-privilege run. No branch unless a run fails: one did, so
`fix/zone-watches-generated-rule-kinds` carries the fix and these notes.
- [x] Run OriginRule's live e2e spec against main, its last open item: run `2748f8`, 20 of 20 with the dev token, no
  error in the manager's log but optimistic-concurrency conflicts, which are retried
- [x] Run the whole suite with a short-lived token holding only deploy.md's permissions and Zone Read, as in
  [Token permissions](docs/design-notes.md#token-permissions-for-phase-3), so the `ConfigurationRule` and
  `OriginRule` rows are checked on their own too.
  The token needs the user's OK, and is deleted after the run: run `e79693` (OK given 2026-10-19,
  token deleted), 19 of 20, with no refusal. The all-at-once deletion spec failed: the Zone stayed, reporting `InUse`
  for a TransformRule that was already gone. The Zone controller watched only the hand-written kinds a Zone waits for,
  so nothing re-triggered it when a generated rule kind went last; run `2748f8` passed only because a hand-written
  dependent happened to go last. `SetupWithManager` now watches every kind in `zoneDependents`, and the generated rule
  kinds' shared specs run the Zone controller in a manager and check that deleting the rule releases its Zone (they
  fail without the fix). With the fix, run `f1f17f` passed, 20 of 20, with the dev token
- [x] Record the run IDs here and drop deploy.md's caveat ("before `ConfigurationRule` and `OriginRule` were added")
- [ ] Optional, needs the user's OK for another short-lived token: rerun the least-privilege suite with the fix, so
  that its deletion spec passes too
- Done when: both runs pass with no refusal in the manager's log

#### L2. Adoption on opt-in, ACK style (`feat/adoption-policy`)
**Status:** ✅ Merged 2026-10-20 (#53). Conventions 4 and 6 state the rules; the design and as-built notes are in
[docs/design-notes.md](docs/design-notes.md#l2-adoption-on-opt-in-ack-style-featadoption-policy).

#### L3. A DNSRecord points at a Tunnel by reference (`feat/dnsrecord-tunnel-ref`)
**Status:** ✅ Merged 2026-10-21 (#60), and the first live CI run passed (GitHub run 39530820711, e2e run `f7dccb`,
24 of 24). The design and as-built notes are in
[docs/design-notes.md](docs/design-notes.md#l3-a-dnsrecord-points-at-a-tunnel-by-reference-featdnsrecord-tunnel-ref).

#### L4. Launch docs (`docs/launch`)
**Status:** ✅ Merged 2026-10-21 (#61). Its done-when held in L5's quickstart run, since the README installs the
released chart (`--version 0.1.0`) and applies the example from the `v0.1.0` tag.
- [x] README, rewritten for someone arriving from Reddit:
  - What kflare is, in two sentences, and its status: alpha, API `v1alpha1`, Kubernetes 1.34+
  - A quickstart: install the released chart, connect an account, run `examples/expose-a-service/`
  - The resource kinds as a short table, each linking its sample and naming its token permission
  - "Why kflare", one paragraph, fair to the alternatives: adyanth/cloudflare-operator for tunnels and DNS,
    external-dns for DNS, Terraform or Crossplane for everything. kflare is Kubernetes-native and also covers Workers,
    storage, WAF and the Rules products
  - "How it's built", stated plainly rather than left for commenters to find: developed with AI assistance (Claude
    Code), and kept honest by the live e2e suite against a real Cloudflare account, mutation testing on every
    controller, and a record of what was verified live
  - Links to ROADMAP.md, ARCHITECTURE.md and docs/deploy.md; contributor setup moves to CONTRIBUTING.md
- [x] ROADMAP.md, short and written for users: done, next (the [Next wave](#next-wave-proposed-2026-10-17)), and
  deferred with the reason (paid plans, Zero Trust setup). The README links it instead of this file
- [x] CONTRIBUTING.md (build, test, `make codegen`, the live e2e and the token it needs, branch and PR conventions),
  a bug report template (kflare and Kubernetes versions, the resource's status and conditions), and 3 to 5 good first
  issues from the Next wave and the known limitations (#54 to #57, created 2026-10-20)
- [x] Take out of this file the three operational details about the maintainer's own account: the dev token's extra
  permissions (Release and CI), a database on the dev account that is not kflare's (D1Database notes) and the
  domain's renewal setting (Release and CI). None is a secret, so git history stays as it is
- [x] Delete `.golangci.bck.yml` (nothing references it) and add a CI badge
- [x] Added for the audience above: deploy.md's "With Argo CD or Flux" (an `Application` and an
  `OCIRepository`/`HelmRelease`, CRD ownership, sync order) and "Running in production" (monitoring with the
  controller-runtime metrics and the `Ready` condition, egress and proxies, `retain` for objects that must outlive
  their manifests, moving to a new cluster). deploy.md's kind section and the chart README's maintenance notes moved to
  CONTRIBUTING.md; the chart README, written for ArtifactHub, links with absolute URLs. Not run: the Argo CD and Flux
  manifests, the proxy settings and the cluster move; deploy.md says the move is untested
- Done when: someone who has never seen the repo gets from the README to a working tunnel without opening another
  file, and the README links no file written for agents

#### L5. Release v0.1.0 (`docs/release-v0.1.0`)
**Status:** ✅ Released 2026-10-21: [v0.1.0](https://github.com/JonathanGraniero/kflare/releases/tag/v0.1.0), the
latest release. #62 added CHANGELOG.md, whose v0.1.0 section is the release's notes. Checked before tagging: the
Dockerfile cross-compiles (`--platform=$BUILDPLATFORM`, no `RUN` in the final stage), so the release workflow's
`linux/arm64` build needs no QEMU (a local arm64 build passed); `helm package` gives `kflare-0.1.0.tgz` with the 19
CRDs and `ghcr.io/jonathangraniero/kflare:0.1.0`, the tag the workflow pushes; the workflow's four SHA-pinned actions
resolve to the versions their comments name.
- [x] Once L2, L3 and L4 are merged: tag `v0.1.0` (Chart.yaml is at 0.1.0) and check the release workflow is green.
  Annotated tag on #62's merge commit `6ec72bd` (the user's OK); `Release` run 39607073566 passed every step
- [x] Both packages on GHCR (`ghcr.io/jonathangraniero/kflare` and `charts/kflare`) are public: the image pull and
  `helm install` work from a machine not logged in to ghcr.io. Both answered anonymously minutes after the run:
  `docker pull` and `helm pull` with empty credential configs, and the image is an index of `linux/amd64` and
  `linux/arm64`. GitHub's docs say a personal account's new packages start private and only the package's settings
  page makes one public (irreversibly); which happened here is not known, since the gh token lacks `read:packages`
- [x] Run the README's quickstart verbatim on a new kind cluster against a real account, then upgrade and uninstall as
  deploy.md describes. Kind `kindest/node:v1.34.11`, an account-owned token holding only the README's four permissions
  (zone ones on `kflare.dev`; created with the user's OK, deleted afterwards), Helm with an empty registry config.
  The account was Ready with Account Settings Read alone; the example was Ready about 30 s after `kubectl apply`, and
  `curl https://hello.kflare.dev` answered through the tunnel (8 connections). With the example running, deploy.md's
  upgrade (its production values without the ServiceMonitor: 2 replicas, 512Mi) rolled out, a new pod held the lease
  about 10 s later, and the hostname kept answering. README step 5 deleted the record and the tunnel and kept the
  zone; deploy.md's uninstall kept the 19 CRDs through `helm uninstall`, then removed them. No error line and no 401
  or 403 in the manager's log. A third kind cluster needs `fs.inotify.max_user_instances` above 128 (CONTRIBUTING.md)
- [x] A GitHub release with notes: the resource kinds, the alpha status, adoption and deletion (L2), and the known
  limitations from ARCHITECTURE.md. CHANGELOG.md's section with its links made absolute to the tag, marked latest
  (the user's choice), through the REST API (`make_latest`), since the local gh 2.18 has no `--latest`
- Done when: the quickstart works on a clean machine with nothing but the README. Holds, and so does L4's done-when

#### L6. Repository settings
**Status:** ✅ 2026-10-21: About and Discussions (#64), and the chart on ArtifactHub as a verified publisher (#65):
[artifacthub.io/packages/helm/kflare/kflare](https://artifacthub.io/packages/helm/kflare/kflare).
- [x] About: a description that says what kflare manages, topics (`kubernetes`, `kubernetes-operator`, `cloudflare`,
  `gitops`, `crd`, `cloudflare-tunnel`, `dns`, `waf`), and a website once `kflare.dev` serves one. Set with
  `gh repo edit`: "Kubernetes operator that manages Cloudflare as custom resources: zones, DNS records, tunnels,
  Workers, KV, R2, D1, WAF and Rules. Installs with Helm.", the eight topics plus `helm` (the Helm-first audience). No
  website: `kflare.dev` and `www.kflare.dev` serve nothing (checked 2026-10-21)
- [x] Discussions on, so questions from the announcement do not land in issues (optional). Turned on through the REST
  API (`has_discussions`; the local gh 2.18 has no flag for it), with GitHub's default categories. The issue chooser
  (`.github/ISSUE_TEMPLATE/config.yml`) sends questions to Q&A and vulnerability reports to private vulnerability
  reporting, which was already on
- [x] The chart listed on ArtifactHub (a Phase 4 item, cheap once v0.1.0 exists). The user added the repository from
  their account on 2026-10-21: kind Helm charts, URL `oci://ghcr.io/jonathangraniero/charts/kflare` (ArtifactHub's
  format for OCI: registry, namespace and chart name; it indexes the semver tags), repository ID
  `1c4eabd6-0faa-410f-9686-2c80a7bb4ecd`, not yet tracked that day. Verified publisher, at the user's request:
  `helm/artifacthub-repo.yml` holds that ID (no `owners`: the user's account already owns the repository), and the
  `Artifact Hub` workflow (`.github/workflows/artifacthub.yml`) pushes it to the chart's `artifacthub.io` tag with ORAS
  1.3.4 when it changes on main, as publishing goes through Actions. The command was checked first against a local
  registry: config `application/vnd.cncf.artifacthub.config.v1+yaml`, one layer
  `application/vnd.cncf.artifacthub.repository-metadata.layer.v1.yaml`. ArtifactHub applies the metadata the next
  time it processes the repository. After #65 merged, the workflow's first run (39660384701) pushed it, the tag read
  back anonymously with that ID, and ArtifactHub's first pass (19:45 UTC) listed kflare 0.1.0 with
  `verified_publisher` true. Its record shows no license, CRDs or image security report: Chart.yaml has none of
  ArtifactHub's annotations yet (#90 adds them, below)

#### L7. Announcement
**Status:** ⏸️ On hold: the user is holding off on the announcement (2026-10-21).
- [ ] r/kubernetes first, r/CloudFlare a few days later. r/selfhosted asks that promoted projects be production-ready
  with docs (its rule 2, checked 2026-10-19), so wait for a later release there
- [ ] Frame it as a v0.1 alpha looking for early users, not as production-grade. Ask for specific feedback: which
  resources people need next, and how adoption and deletion should behave
- [ ] Lead with the quickstart and what kflare covers that the alternatives do not; mention the AI assistance and the
  verification behind it in the post itself
- [ ] Be around for the first hours to answer comments, and file issues for the bugs people report

**After the announcement**, not blocking it: the drift correction period (Known limitations), bounded since #55 by
`--drift-check-interval` (`1h` in the chart since #135). The live e2e suite has run in GitHub Actions since 2026-10-21 (Release and
CI below).

#### Chart hardening for v0.2.0 (`feat/chart-hardening`)
**Status:** ✅ Merged 2026-10-22 for [#67](https://github.com/JonathanGraniero/kflare/issues/67) (#68), and the e2e suite
installs the chart since #71; ships in v0.2.0 (CHANGELOG.md's v0.2.0 section says how to upgrade). Not in it: the
issue's section 4 (no HorizontalPodAutoscaler; sizing guidance and `MaxConcurrentReconciles` are a later proposal, since
rule kinds reconciling at once share a phase's ruleset). The autoscaler and the sizing came later, in
[Autoscaling and resources](#autoscaling-and-resources-featchart-autoscaling)
- [x] Metrics over HTTPS with authentication and authorization **on by default** (the user's choice), `metrics.secure`.
  The filter is kflare's own, `pkg/metricsauth`, the user's choice on 2026-10-22: controller-runtime's
  `filters.WithAuthenticationAndAuthorization` pulls in `k8s.io/apiserver` (26 more modules, among them gRPC,
  OpenTelemetry and CEL; a stripped manager of 64.5 MB instead of 39.6 MB). `pkg/metricsauth` sends the same
  TokenReview and SubjectAccessReview through client-go's typed clients, which the manager linked already: 41 KB more,
  no new module, the image still 58.5 MB. It trusts an allowed token for a minute, remembers no refusal, and rate
  limits its reviews (5 a second, bursts of 10) apart from the controllers' client. Its envtest tests run against a
  real API server; 31 of 31 mutations caught. The chart adds the two review rules to the controller's ClusterRole
  while `metrics.secure` is on (not through markers, so a plain-HTTP install holds no extra permission), and a
  `<fullname>-metrics-reader` ClusterRole. The ServiceMonitor scrapes over HTTPS with Prometheus' own ServiceAccount
  token (`bearerTokenFile`). `metrics.certSecret` mounts a certificate from a Secret (`--metrics-cert-path`), which
  the ServiceMonitor then verifies with the Secret's `ca.crt`; otherwise self-signed and `insecureSkipVerify`. The
  port stays 8080, so that `metrics.secure: false` alone restores v0.1.0
- [x] PodDisruptionBudget, `maxUnavailable: 1` (`podDisruptionBudget.maxUnavailable`), created by default only when
  `replicaCount` > 1 (the user's choice), with `unhealthyPodEvictionPolicy: AlwaysAllow`
- [x] NetworkPolicy, opt-in (`networkPolicy.enabled`): ingress to the metrics port from `metricsFrom` (any source when
  empty), egress to DNS (`dns.to`, kube-system's `k8s-app: kube-dns`), the API server (`apiServer.ports` 443 and 6443,
  any address unless `apiServer.to`) and 443 anywhere, plus `extraEgress`
- [x] values.yaml, values.schema.json, the chart README, NOTES.txt, deploy.md (install list, Configuration, Security
  model, Monitoring, Network access), ROADMAP.md, CHANGELOG.md; `make helm-lint` renders the new values
- Checked 2026-10-22 on a new kind cluster (kindest/node v1.34.11, one control plane and two workers, kindnet
  `v20260820`, which enforces NetworkPolicies: a deny-all egress policy cut a probe pod off), with the image built
  from the branch, then deleted:
  - Default install: `/metrics` over plain HTTP 400, HTTPS without a token or with an invalid one 401, a
    ServiceAccount token without the role 403, with the role 200; no PDB or NetworkPolicy
  - `metrics.certSecret` with a test CA: curl verified the certificate and got 200; a new certificate in the Secret
    was served 45 s later without a restart. `certSecret` without `secure` fails to render
  - kube-prometheus-stack 92.2.0: its Prometheus scraped kflare (target up) with no binding of its own (its
    ClusterRole already grants get on `/metrics`), both verifying the CA from `certSecret` and skipping verification
    of the self-signed certificate
  - `replicaCount: 2`, both pods on one worker: the PDB showed 1 allowed disruption, and `kubectl drain` evicted one
    pod and was refused 3 times for the other until its replacement was ready on the other worker; the lease moved
    to a new pod. Back at one replica the PDB was gone
  - NetworkPolicy on: a `CloudflareAccount` with the dev token turned `Ready` (`Validated`), created a minute after
    the policy; metrics answered from the allowed namespaces (curl 200, Prometheus up) and timed out from another; a
    probe pod under the same egress rules reached api.cloudflare.com and the API server (172.19.0.6:6443), and timed
    out on ports 80 and 8443. The log's only error line was an optimistic-concurrency conflict, retried. A restarted
    controller taking the lease proves nothing about the API server rule (found later the same day): kindnet applies
    a policy to a new pod about a second after it starts (a pod polling the API server from its start got through 3
    times, then never), and the controller keeps the connection it opened in that second. With the rule broken
    (`apiServer.ports: [1]`), a restarted controller still took the lease; a probe pod under the same policy did not
    get through
  - `metrics.secure: false`: plain HTTP 200 without a token, no metrics-reader role and no review rules
- [x] CI keeps checking it: the e2e suite installs the chart (`helm install`, no longer `make deploy`), with the
  NetworkPolicy on and `metrics.certSecret` from a CA the suite makes. Smoke specs check `/metrics` (plain HTTP 400,
  no or an invalid token 401, a token without the role 403, with it 200, the certificate verified), that the
  running pod holds the lease, and the policy's rules from an agnhost probe pod under a copy of it (for the reason
  above): a port it does not open is blocked first, then the API server, DNS and api.cloudflare.com:443 get through.
  The live specs reach Cloudflare under the policy
- Done when: a default install answers `/metrics` only over HTTPS to a token bound to the metrics-reader role, and a
  two-replica install gets a PDB that a node drain respects. Both hold (above)

#### Autoscaling and resources (`feat/chart-autoscaling`)
**Status:** ✅ Merged 2026-10-30 (#124); ships in v0.4.0, and CI's E2E passed on 1.34 and 1.37 on its merge commit.
The user asked for a HorizontalPodAutoscaler on 2026-10-30, from 1 to 10
replicas, on by default with values to tune it, and for CPU and memory limits; told first that only the leader
reconciles (#67's section 4), so that the replicas it adds are standbys, they chose it as asked. Its targets and the
resources were left to me, from measurements. Covers [#70](https://github.com/JonathanGraniero/kflare/issues/70)'s
sizing guidance; its concurrent reconciles came later, in
[Reconciles at once](#reconciles-at-once-70-featconcurrent-reconciles)
- [x] `autoscaling` values and `templates/horizontalpodautoscaler.yaml` (autoscaling/v2): CPU at 80% of the request;
  memory off by default, since the leader caches every Secret and the standbys nothing, so a memory target would add
  standbys that stay; `behavior.scaleUp.stabilizationWindowSeconds: 120`, so that bursts of start-up, a takeover or a
  batch of new resources (seconds to a minute, measured) add none. The Deployment leaves `replicas` out while it is
  on, so Argo CD and Flux do not undo the autoscaler; the PDB is created when `maxReplicas` > 1. The chart refuses
  `minReplicas` > `maxReplicas`, `maxReplicas` > 1 without leader election, and a target without its request
- [x] Resources: requests 100m CPU and 64Mi, limits 1 CPU and 512Mi (were 10m, 64Mi and 256Mi with no CPU limit), in
  the chart and `config/manager`. Go 1.25+ sets GOMAXPROCS to max(2, ceil(CPU limit)), read in go1.26.10's
  `runtime/cgroup_linux.go`
- [x] `hack/sizing` measures them: the image built from `97b5037` in Docker (`--network host`) against an envtest
  1.34.1 API server, a leader and a standby, docker stats every 2 seconds (the kubelet's working set). Its resources
  are config/samples' with no CloudflareAccount, so every reconcile ends with `AccountNotFound` and requeues after a
  minute, without calling Cloudflare. Leader idle 4m mean, 16 MiB; standby about 1m, 9 MiB in every run. 1,000 Secrets
  of 4 KiB and 1,000 resources: 15m mean, 234m peak, 43 MiB. 5,000 of each: 49m mean, bursts to 300m for about 30 s
  each minute, 124 MiB; creating them 500m to 750m for 40 s; a takeover 1,100m for about 15 s. 400 Secrets of 256 KiB
  (100 MiB; 134 MiB as `kubectl get secrets -A -o json`) and 1,000 resources: 220 MiB, of which the Go heap's room to
  grow is a large part. Hence deploy.md's rule: 16 MiB, plus 1.5 times the Secrets' JSON, plus 15 KiB a resource.
  With the default limits (`-cpus 1 -memory 512m`), the heaviest load (100 MiB of Secrets, 5,000 resources): 281
  MiB, where the rule says 290, and no restart; a takeover reached the CPU limit in one sample and was done in about
  12 s, as without the limit
- [x] e2e: the suite installs metrics-server v0.9.0 (July 2026; v0.9.1 was a day old) unless the cluster serves the
  metrics API, and removes only what it installed. A smoke spec checks that the autoscaler reads the controller's CPU,
  below its target, and keeps one replica (two since #136)
- [x] A standby by default (#136, `feat/chart-standby-default`, 2026-11-16): `minReplicas: 2` and `maxReplicas: 3`,
  the autoscaler described as a way to hold standbys. The e2e suite's `runningController` returns the pod that holds
  the lease, of two; a smoke spec deletes it and waits for the standby to take the lease (17 and 19 seconds in CI: a
  leader that goes does not release the lease, so the standby waits out its 15 seconds), and the metrics spec reads
  the leader's pod, since a standby serves no controller's metrics
- Checked here: the chart's guards; a server-side dry run of the rendered chart (defaults, autoscaling options, and
  autoscaling off with `replicaCount: 2`) against envtest's API server; `make helm-lint`. Not here: kind cannot start
  pods in this session's container (runc cannot set `oom_score_adj`), so the e2e spec first runs in CI
- Done when: CI's E2E passes on 1.34 and 1.37, the autoscaler reading the controller's CPU

### Scoping an installation (#79, `feat/watch-namespaces`)
**Status:** 🚧 Built 2026-11-09 at the user's request ("a param in the helm chart to be able to list namespaces pretty
easily"), as one pull request; awaits review. On 2026-10-31 #79 was out of scope (one management cluster serving many
accounts, #73 and #77); the user picked it up now. The issue's two decisions as it proposed them: labels, not a field,
pick an installation's resources, and the namespaced RBAC comes with the namespace list
([design notes](docs/design-notes.md#scoping-an-installation))
- [x] The controller: `--watch-namespaces`, `--watch-selector`, `--leader-election-id` (`cmd/main.go`); a
  `WatchScope` (`internal/controller/watchscope.go`) sets the cache (`DefaultNamespaces`, a label filter on every kind
  but CloudflareAccount) and reaches reconciles through the manager's `BaseContext`. An installation manages the
  accounts whose token Secret it watches and whose labels match (the issue had the selector alone decide, under which
  two namespace-scoped installations would both validate every account), and a resource uses only those. `NotWatched`,
  one reason for an account or reference outside the scope (`getReference`), needs a person in the health checks; a
  deletion whose account or parent is outside the scope leaves the object, as `AccountNotAllowed` does
- [x] The chart: `watchNamespaces`, `watchSelector`, `rbac.namespaced` (a Role per namespace; the ClusterRole keeps
  CloudflareAccounts, Namespaces, Events and the reviews; `hack/chartrbac` splits the markers' rules) and
  `leaderElectionID` (a scoped release's Lease is named after it, an unscoped one keeps `a634e97e.kflare.dev`). The
  default render is byte-identical to main's
- [x] Tests: envtest managers scoped by namespaces and by a selector, two at once as users holding only the chart's
  rules; `NotWatched` in the shared specs of every generated kind, TunnelConfiguration's and the WorkerScript bindings';
  47 of 47 mutations; an e2e smoke spec installs a scoped release beside the suite's, which passed in CI's E2E on
  1.34 and 1.37 (#162's d6b1f2d; its first run had failed on its own reading of `kubectl auth can-i`, which prints a
  warning before the answer for a cluster-scoped resource asked about in a namespace)
- [x] On kind (`kflare-dev`, 1.34.11): two releases in one namespace with namespaced RBAC, both healthy, each with its
  own Lease and accounts; details in the design notes
- [x] Where installations meet (the user's request on 2026-11-09, after the review): `AlreadyExists` names the
  accounts for the same Cloudflare account through which another installation may manage the object
  (`accountsElsewhere`), and a rule resource records a Warning Event, `OtherKflareRules`, when its phase holds rules
  kflare wrote for resources its installation does not manage. Overlapping scopes stayed undetected until #189.
  Checked: the shared specs, two managers holding only the chart's rules, 31 of 31 mutations; CI passed on #162's
  `000c16d`
- [x] Overlapping installations (#189, `feat/overlap-189`, 2026-12-24, after #208 took cases 1, 2, 4 and 5): specs for
  a namespace relabelled out of a Zone's `allowedReferences` with two installations (case 3) and two releases sharing
  a `leaderElectionID` (case 6), and the warning: `InstallationCheck` (`installations.go`) publishes the scope on the
  leader election Lease and records `OverlappingInstallation` or `SharedLeaderElection` with
  `kflare_conflicting_installations`; `WatchScope.overlaps` compares scopes exactly. The ClusterRole reads Leases
  (`hack/chartrbac`). Left: case 5's spec for the kinds of a zone, across two `Zone`s for one Cloudflare zone
- Left: the merge. A Reconciler error seen on kind, `not found` on an account being deleted, is `RemoveFinalizer` on
  a stale cached copy, a path unchanged since main (`pkg/reconciler`), retried and harmless

### Reconciles at once (#70, `feat/concurrent-reconciles`)
**Status:** 🚧 Built 2026-11-09 at the user's request ("pickup #70"), as one pull request; awaits review. The sizing
half of #70 came with #124; this is the rest ([design notes](docs/design-notes.md#reconciles-at-once))
- [x] `--max-concurrent-reconciles` (`cmd/main.go`, every controller through `ctrl.Options.Controller`) and the chart's
  `maxConcurrentReconciles`, 1 by default
- [x] Rule kinds stay safe with a lock rather than pinned to 1, the issue's second option: `lockEntrypoint`
  (`rulesetrule.go`, `keylock.go`) lets one sync or deletion at a time write to a zone's entry point for a phase,
  whatever the kind. The issue's live probe was already in the design notes: concurrent rule POSTs both land
  (2026-10-12)
- [x] The CRUD kinds too, found by checking every shared reconciler: two resources with one key could each create an
  object, or both own one through `kflare.dev/creating`; `lockObjectKey` runs the search, create and claim one at a
  time. Settings kinds and accounts need none (design notes)
- [x] Specs: the issue's envtest spec (six rules of one phase reconciled at once, one call at a time, in order, no
  move), a shared CRUD spec for every generated kind, the lock's own; 17 of 17 mutations
- [x] `hack/resync` (`make resync`) and deploy.md's [Reconciles at once](docs/deploy.md#reconciles-at-once): the real
  manager against envtest and a stand-in for Cloudflare through a proxy that inspects TLS. 1,000 resources over 20
  tokens at 200 ms a call: 204 s one at a time, 13 s at 16
- Left: the merge. Not done, for its own pull request: caching only the Secrets kflare reads (the issue says
  "consider"; the design notes weigh a label selector against a metadata-only watch)

### Renames (#153, `feat/rename-handoff`)
**Status:** 🚧 Built 2026-11-10 at the user's request ("pickup #153"), as one pull request; awaits review. The issue's
four decisions went as it proposed, or as the [design notes](docs/design-notes.md#renames) say
- [x] The hand-off, in the shared CRUD reconciler's `reconcileDelete` (`handOff`, `successor`, `handClaim`): a deleted
  resource's object goes to the resource in its namespace that describes it, with its created or adopted state, and
  no call to Cloudflare. Covers every kind on that reconciler but `Zone` (`sharedObjects`); a `describes` hook for
  `DNSRecord` (name, type and value) and `TunnelConfiguration` (its tunnel), and `sameTunnel` for a Tunnel renamed
  with what points at it
- [x] A kind's controller watches its own deletions and reconciles the resources reporting its conflict reason; the
  Tunnel's watches the deletion of the Secret its `credentialsSecretRef` names. Events with reason `HandedOff`
- [x] A rename that deletes first, as Argo CD prunes before it applies (2026-11-13, `fix/rename-delete-first`): a
  resource with no successor keeps its object for `--rename-grace-period` (30s, `reconciler.SetRenameGracePeriod`,
  `successorWait`), and the kind's controller watches its own creations to end the wait (`resourcesBeingDeleted`).
  The specs leave the period at 0 unless they set it; 16 of 16 mutations caught
- [x] Specs: shared ones for every generated CRUD kind (the hand-off, its states and policies, the watch in a manager,
  and each case that must still delete), DNSRecord's, TunnelConfiguration's and WorkerScript's own; 53 of 53
  mutations caught
- [x] Docs: ARCHITECTURE.md's and deploy.md's Renaming a resource, with the three-step sequence for a `Zone`, a
  `ManagedTransform`, a move across namespaces and earlier releases
- [ ] The live spec (a `DNSRecord` renamed, its record listed under its ID on every poll) has not run: a `/live-e2e`
  review on the pull request, or `hack/e2e-live.sh`, both the user's call
- Left: the merge. Not done, for later: a `Zone`'s hand-off (it must carry the Zone's children), the settings kinds,
  and a `kflare.dev/replaces` annotation for moves across namespaces

### A Zone shared with other namespaces (#78, `feat/zone-allowed-references`)
**Status:** 🚧 Built 2026-11-12 at the user's request ("start with implementation on this"), as one pull request;
awaits review ([design notes](docs/design-notes.md#a-zone-shared-with-other-namespaces))
- [x] The API: `zoneRef.namespace` on `DNSRecord` and `WorkerRoute` (`ZoneReference`, same schema as before plus the
  field, so `make crd-compat` reports nothing), and `spec.allowedReferences` on `Zone` (entries of `namespaces`, the
  account's `AllowedNamespaces` type, and `hostnames`)
- [x] kflare-gen: an entry's `zoneHostname` (`field`, `routePattern`, `reason`) makes the kind's `zoneRef` a
  `ZoneReference` and writes the descriptor's `zoneNamespace`, `hostname` and `objectHostname`, the table's
  `inZoneNamespace` and a `sharedZoneDependents` entry
- [x] The shared CRUD reconciler: `zoneKey`, `checkZoneReference` before the Zone's readiness, the account asked about
  the Zone's namespace, the object's hostname checked before an update or a delete (`checkObjectHostname`), watches
  on Zones in any namespace and on the labels of the resource's namespace. `dependentsOf` counts the resources in
  other namespaces that the Zone allows
- [x] Specs: `describeCRUDSharedZone` for both kinds, tables for the hostname and namespace matching, the Zone's CRD;
  the live spec (a `DNSRecord` in a second namespace) runs with the pull request's Live E2E
- [x] Mutations: 47 of the reconciler's new paths, the matching, `dependentsOf` and both kinds' generated accessors,
  all caught. The first run left one alive, an equivalent: a clause for a missing selector, which matches nothing
  anyway, now gone
- Left: the merge. Not done, for later: `tunnelRef` and `workerScriptRef` across namespaces

### Secrets in the release namespace (#152, `feat/secret-namespaces`)
**Status:** 🚧 Built 2026-11-15 at the user's request ("pickup this issue"), as one pull request; awaits review. The
issue's four decisions went as proposed, or as the [design notes](docs/design-notes.md#secrets-in-the-release-namespace)
say: docs and kustomize default to `kflare` with a guard against `default`; `tokenSecretRef.namespace` stays required;
the new default ships as the release's breaking change; the markers stay, and `hack/chartrbac` splits the Secret rule
- [x] `--secret-namespaces`, `WatchScope.WithSecretNamespaces` (a Secret informer per namespace), reason
  `SecretNamespaceNotAllowed` on the account's token, the Tunnel's Secret (its `resolve` hook) and the bindings
- [x] Chart: `secretNamespaces`, `allowDefaultNamespace`, `rbac.clusterWideSecrets`; `files/manager-rules.yaml`
  without Secrets and `files/manager-secret-rules.yaml`, both from `hack/chartrbac`
- [x] envtest: a manager as a user holding the chart's default rules syncs and reconciles, an account elsewhere and a
  Tunnel in an unlisted namespace report the reason; the e2e suite installs into `kflare` with `secretNamespaces`, and a
  smoke spec checks the ServiceAccount against `kube-system` and `default`
- [ ] Left for the release that carries it: README's quickstart installs with
  `--set 'secretNamespaces={kflare-example}'` (0.5.0's schema refuses the value, so it waits for the version bump)

### Observe-only resources (#82, `feat/observe-only`)
**Status:** 🚧 Built 2026-11-16 at the user's request ("start working on" #82), as one pull request; awaits review.
The issue's decisions went as it proposed: the annotation `kflare.dev/management-policy: observe | manage`,
`Ready=False` for drift, and field names without values
- [x] `reconciler.Observed`, `--observe-only` and the chart's `observeOnly`, which no annotation overrides
- [x] The shared CRUD reconciler's `observeOnly`, for the kinds whose hooks have `differences`: `Zone` (type, plan) and
  `DNSRecord`. Every other kind, on any shared reconciler, reports `ObserveNotSupported` and makes no call, so that
  `--observe-only` never writes
- [x] An observed object that is not the resource's own marks the resource `kflare.dev/adopted`, which is how a switch
  to `manage` keeps it on deletion; `isZoneReady` takes an observed Zone that reports `DriftDetected`, for observed
  resources only
- [x] After the review (2026-11-17): the switch to `manage` looks for another resource's claim first, observed
  resources are read again at the drift check, an unsupported kind's deletion waits for its dependents, and
  CHANGELOG.md's section, pasted into six released versions, is in Unreleased alone
- [x] Specs: shared ones for every generated CRUD kind (`observe_test.go`), and one each in the rule and settings
  kinds' shared specs
- [x] Every CRUD kind but `WorkerScript` (#191, `feat/observe-crud-kinds`): kflare-gen generates `differences`, and
  `matches` derives from it; `TunnelConfiguration` and `IPList` (its items) name their own fields
- [x] The settings kinds (#195, `feat/observe-settings-kinds`): the shared settings reconciler's `observeOnly` and a
  generated `fields` map; an observed resource never becomes its zone's owner, and resets nothing
- [x] The rule kinds (#195, `feat/observe-rule-kinds`): by their ref, or by `kflare.dev/rule-id`; a generated
  `fields` map for the action's parameters; observed rules are not ordered. A switch to `manage` cannot take over a
  rule kflare did not create (Cloudflare refuses a ref change, 20023): `AlreadyExists` until it is deleted
- [ ] Left: `WorkerScript`, once it reads a Worker back (v7.16.0 panics reading a Worker's settings: the R2Bucket
  design notes)

### A zone shared between clusters (#211, `feat/kyverno-shared-zone-policy`)
**Status:** 🚧 Built 2026-12-10 at the user's request ("pickup the kyverno task"), as one pull request; awaits review
([design notes](docs/design-notes.md#one-zone-for-several-environments))
- [x] `config/kyverno/shared-zone.yaml` (a `ValidatingPolicy`) and `rbac.yaml`; deploy.md's One zone for several
  environments
- [x] `make test-kyverno` in CI (the Kyverno CLI's image, with kflare's CRDs), and specs that keep the policy's kind
  and label lists in step with the kinds (`kyvernopolicy_test.go`, and one in each generated CRUD kind's specs)
- [x] On kind, with Kyverno 1.20.0's admission controller (kflare-dev, 2026-12-10, the user's OK; removed afterwards)
- [x] The claim label's spec: in its Zone's namespace, a label alone deletes an object no resource claims; filed as
  #232, the user's OK
- [x] Merged as #233 (2026-12-12). #232, a claim label alone deleting an object the spec does not describe:
  `fix/claim-label-delete-232`

### Next wave (proposed 2026-10-17)
**Status:** 🚧 The user picked `ManagedTransform` on 2026-10-22, generated: capability 1 below was built first
(`feat/generator-singletons`, #92), then the kind (`feat/managed-transform-controller`, #96), verified live on
2026-10-23. On 2026-10-26 they picked zone settings next, as one `ZoneSettings` kind with a field per setting (not a
kind per group of settings, nor a generic kind per setting), and OK'd Zone Settings Write on the dev and CI tokens
(added that day): capability 1 for settings that go by their IDs first (`feat/generator-zone-settings`), then the
kind. The rest is still proposed, not decided

Phase 3's table ([docs/design-notes.md](docs/design-notes.md#phase-3--expanded-api-surface)) ends with the Rules
kinds. Below is what else this account can build and live-test, checked on
2026-10-17. The probes created a `kflare-probe-*` queue, Vectorize index and Turnstile widget and deleted each. Each
row also says what kflare-gen needs before it can generate the kind.

| Candidate | What it manages | Free, on this account | Dev token | What kflare-gen needs first |
|---|---|---|---|---|
| `ManagedTransform` (planned above) | the zone's managed request and response headers | ✔ all six, read live | ✔ Managed headers Write, added 2026-10-23 | ✅ the settings kinds (capability 1); generated in `feat/managed-transform-controller` |
| `ZoneSettings` (one kind, the user's choice on 2026-10-26) | SSL mode, Always Use HTTPS, minimum TLS version, HSTS, and the other settings a zone has | 37 of v7's 67 editable on kflare.dev (read 2026-10-26), each to probe | ✔ Zone Settings Write, added 2026-10-26 | ✅ settings by ID (capability 1, `feat/generator-zone-settings`) |
| `Queue` | a Workers queue (consumers later) | ✔ probe queue created and deleted | ✔ Queues Write | `SinglePage` lists: the shared CRUD reconciler pages only `V4PagePaginationArray` |
| `VectorizeIndex` | a Vectorize index | ✔ probe index (dimensions 32 to 1,536) | ✔ Vectorize Write | ✅ objects identified by name (no ID, like R2 buckets; `feat/generate-r2-bucket`) |
| `TurnstileWidget` | a Turnstile widget | ✔ probe widget | ✔ Turnstile Sites Write | lists of strings in CRUD kinds (domains); the widget's secret written to a Kubernetes Secret; adoption without unique names |
| `WorkerDomain` | a Worker on a custom domain, next to `WorkerRoute` | not probed: needs a hostname in the zone | ✔ Workers Scripts Write | a service without `New` (a PUT attaches), `SinglePage` lists |
| `HyperdriveConfig` | a Hyperdrive connection to a database | not probed: a create checks that the database answers | ✔ Hyperdrive Write | an input secret (the password, from a Secret) |
| Bulk Redirects (`RedirectList` and a rule kind) | account-level redirects from lists | per the docs: 15 rules, 5 lists, 10,000 redirects | ✔ Mass URL Redirects Write; the list permission to check | account-level phases in the Rulesets foundation; a redirect list like `IPList` |
| `ManagedRulesetException` (planned above) | skip rules in the managed phase | ✔ skip rules accepted (2026-10-14) | ✔ Zone WAF Write | a rank per kind in the foundation's rule ordering |

Not on this table: Zero Trust (waits on enabling Access, still off on 2026-10-17), load balancing (a paid add-on),
and products Free zones lack (custom error pages, Page Shield, Logpush).

kflare-gen capabilities, in the order the candidates above need them:
1. **A runtime for settings-style singletons** (v7 services with `Get` and `Update` or `Edit`, without `New` or
   `Delete`, 90 of them): one resource owns the configuration, the oldest per zone, as with TunnelConfiguration; the
   others report `AlreadyConfigured`; deletion resets the settings unless retain. ManagedTransform, zone settings, URL
   normalization and DNSSEC have this shape (DNSSEC only on a zone that is not the e2e zone). ✅ Built for services
   whose `Delete` resets the settings (`feat/generator-singletons`, see
   [generator/CLAUDE.md](generator/CLAUDE.md)), and for zone settings, named by an ID and without a reset
   (`feat/generator-zone-settings`)
2. **`SinglePage` lists and objects identified by name** in the shared CRUD reconciler: queues, Vectorize indexes,
   Workers custom domains. ✅ Objects identified by name, read by it rather than listed (`feat/generate-r2-bucket`),
   and `SinglePage` lists (`feat/generate-worker-route`)
3. **Secrets:** an `x-sensitive` field written to a Kubernetes Secret (the Turnstile secret), or read from one (the
   Hyperdrive password)
4. **Services without `New`** (a PUT that creates or replaces), and **zone-scoped CRUD kinds** (✅
   `feat/generate-worker-route`)
5. For rule kinds, when a plan that can use them can also check them: maps of lists (a cache key's `header.contains`)
   and union variants told apart by a number or a bool

Cross-cutting, from ARCHITECTURE.md's known limitations:
- **Drift correction period:** ✅ `--drift-check-interval` (#55; the chart's `driftCheckInterval`, `1h` by default since #135;
  the flag's own default stays `0`):
  a successful reconcile requeues after the interval, give or take a tenth, which deploy.md sizes against
  Cloudflare's rate limit
- **R2Bucket and Tunnel onto v7:** jurisdictions and storage class for buckets, renames for tunnels, as SDK decision
  step 3 foresees. ✅ R2Bucket, generated (`feat/generate-r2-bucket`); ✅ Tunnel, generated
  (`feat/generate-remaining-kinds`)

### Release and CI
**Status:** 🔲 Open, alongside Phase 3

- [x] Run the live e2e suite in GitHub Actions. The workflow is ready since L3 (`feat/dnsrecord-tunnel-ref`): a
  review comment starting with `/live-e2e`, by the owner, a member or a collaborator, runs it on the pull request as
  reviewed (branches of this repo only: a fork gets no secrets), one run at a time and never cancelled halfway. The
  secrets `CF_API_TOKEN` (a dedicated CI token holding deploy.md's permissions with Zone Read, see
  [Token permissions](docs/design-notes.md#token-permissions-for-phase-3)) and `CF_ACCOUNT_ID`, and the variable
  `CF_E2E_ZONE=kflare.dev`, were set on 2026-10-21. First run, by hand on main: GitHub run 39530820711, e2e run
  `f7dccb`, 24 of 24 passed. A Free zone holds one rate limiting rule and a Free account one IP list, so local runs
  must not overlap with a CI run
- [x] Tag `v0.1.0`: L5 of [Launch readiness](#launch-readiness). The release workflow publishes the image and chart;
  its first run, on 2026-10-21, passed
- [x] v0.2.0's pre-tag checks (#104), a minor release since upgrading changes how Prometheus scrapes kflare:
  - The live suite on the release branch, the first live run in GitHub Actions since v0.1.0: run 40254222769, e2e run
    `5a099c`, 27 of 27 with the CI token (exactly deploy.md's permissions), ManagedTransform included. Afterwards the
    zone's managed transforms were all off, no IP list was left, and nine phases held empty entry points (#57)
  - An upgrade from 0.1.0 on an envtest API server (1.34.1, no pods): `helm install` from GHCR, a resource, then
    `helm upgrade` to the branch's chart: 20 CRDs, all in the `kflare` category, the resource kept, the review and
    Events rules applied. The first `kubectl get kflare` after it hit the stale discovery cache, as deploy.md says
  - The tag goes on #104's merge commit
- [x] Vulnerability scanning and OpenSSF Scorecard (#85, `feat/security-scans`). CI's build job runs `make vulncheck`
  (govulncheck, pinned in the Makefile like the other tools) and scans the image it builds with Grype
  (`anchore/scan-action`, failing on a fixable vulnerability of high or critical severity). `release-scan.yml` scans
  the latest release's image every Monday (Grype's SARIF to code scanning, category `release-image`) and checks its
  binary with govulncheck's binary mode, which knows the Go project's advisories first. `scorecard.yml` publishes the
  README badge's score. Grype rather than Trivy: `aquasecurity/trivy-action`'s tags were rewritten to steal CI secrets
  in March 2026 (CVE-2026-33634). Checked 2026-10-25: govulncheck found GO-2026-6809 (crypto/x509) in go1.26.9, the
  toolchain go.mod pinned for local builds (now go1.26.10), and in CI, whose setup-go took the runner image's cached
  go1.26.9 for `"1.26"` (now `check-latest: true`: the PR's first CI run failed on it). v0.1.0 and v0.2.0 were built
  with go1.26.10 by the Dockerfile's golang:1.26 (`go version` on the binaries in their images), and Grype found
  nothing in them or in main's image (78 packages, Debian 13.7)
- [x] Signed releases (#84, `feat/signed-releases`). `release.yml` builds with BuildKit's attestations (`sbom: true`,
  `provenance: mode=max`: SPDX 2.3 and SLSA v1 per platform, in the image index), signs the index's digest and the
  chart's (which `helm push` prints) with cosign 3.1.3, keyless, and drafts the GitHub release with each platform's SBOM
  and its Sigstore bundle (`cosign sign-blob`); a maintainer then sets the notes and publishes it. The job holds
  `packages`, `id-token` and `contents: write`; the workflow, only `contents: read`. The format, checked 2026-10-26:
  cosign 3 signs a Sigstore bundle, which GHCR (no referrers API) keeps under the tag `sha256-<digest>`. Its legacy
  `.sig` format is deprecated, and cosign 3 writes it without the certificate chain: Kyverno's `ClusterPolicy`
  `type: Cosign` check refused such a signature (x509: unknown authority) and accepted one cosign 2 made, with the
  chain, so only the bundle is published. With Kyverno 1.19.2's CLI (not its admission controller: a third kind cluster
  needs the inotify limit raised), deploy.md's `ImageValidatingPolicy`, the identity swapped, admitted Flux 2.10.0's
  `flux-cli` image (keyless, bundle only) and refused it with kflare's identity, and refused v0.2.0, unsigned. cosign is
  pinned to 3.1.3 because the installer's default, 3.0.6 (Flux's), types the bundle's entry in GHCR's referrers index as
  empty, and `ClusterPolicy` `type: SigstoreBundle` then found nothing; it found github-mcp-server's, made by 3.1.3,
  which types it as a bundle (as did the dry run). Artifact Hub's code reads bundles through the referrers fallback tag.
  A dry run against a local `registry:2` ran the chart step under Helm 4.3.1, signed and verified the image and the
  chart with a key, and read the SBOMs (80 packages each) and the provenance back. The keyless signatures, `cosign
  verify` without a GHCR login and Artifact Hub's signed badge were checked on v0.2.1 (below), and #84 closed
- [x] Scorecard's first results (#85's last part, `ci/scorecard-triage`): 6.7 on `c6eccf0`, 2026-10-26. Fixed:
  Token-Permissions (0: `artifacthub.yml`'s workflow-level `packages: write` moved to its job; `release.yml`'s job
  keeps `contents: write`, which drafts the release, and Scorecard warns about it), Pinned-Dependencies (7: the 15
  references to GitHub's own actions pinned to commits, `actions/checkout` v7.0.1, `actions/setup-go` v7.0.0 and
  `actions/dependency-review-action` v5.0.0, whose `v5` is a branch) and Vulnerabilities (9: GO-2026-6094, fixed by
  cel-go v0.30.0, which only the generator imports; tests and codegen unchanged). Left: the Dockerfile's base images
  on tags, so that a release gets the newest Go patch without waiting on Dependabot's week; Fuzzing (0) is #108;
  Code-Review (0) and Branch-Protection (3) come from one maintainer, whom required approvals would block (admins
  can't bypass), and requiring CI's checks before a merge is the user's call, as is the optional CII-Best-Practices
  badge (0); Signed-Releases (-1) is scored once a release has files (#84). The release scan's first run, by hand
  (40387436013): v0.2.0's image, Grype 0 matches in 78 packages, its SARIF in code scanning, the binary clean
- [x] v0.2.1, released 2026-10-26: its pre-tag checks, the user's version (a pause annotation, a chart value and
  signing, so a minor by #87's proposed rule), and the first release `release.yml` signs:
  - An upgrade from 0.2.0 needs nothing: the chart pulled anonymously from GHCR and the branch's render the same 30
    objects with the default values, and 33 with two replicas, the NetworkPolicy, the ServiceMonitor, a drift check
    interval and `retain`, but for the version (no CRD, RBAC or template change since v0.2.0 but `kflare.image`)
  - The live suite on the release branch, with the manager on this machine (`hack/e2e-live.sh` on the dev cluster,
    the dev token, the user's OK), the first live run since the pause annotation (#105): e2e run `12fa0f`, 23 of 27,
    the other 4 being the specs that need the manager in the cluster (CI's E2E ran those on the branch). The
    manager's 11 error lines were optimistic-concurrency conflicts, retried, and writes refused in the example's
    namespace while it was being deleted. Afterwards Cloudflare held no DNS record, tunnel, IP list, managed
    transform or e2e object, and the nine phases' entry points were empty (#57)
  - The tag is on #110's merge commit `4f29936`, whose tree is the live-tested commit's. `Release` run 40401402321
    passed; the workflow's draft got CHANGELOG.md's section as notes and was published as latest
  - #84's checks, with cosign 3.1.3 from its image (no credentials): the image index (`sha256:b4dbae37…`) and the
    chart (`sha256:4fb3a22e…`, `helm push`'s digest) verify against the workflow's identity for `refs/tags/v0.2.1`,
    and the image is refused for `refs/tags/v0.2.0`. The SBOMs (SPDX 2.3, 80 packages per platform) and the SLSA
    provenance (this run as builder, `4f29936`, `golang:1.26` by digest) read back; `mode=max` puts the push event's
    payload in the provenance, which holds only noreply addresses, and the build has no build arguments or secrets.
    The release's SBOM files pass `cosign verify-blob`, match the image's SBOMs, and a changed copy is refused.
    Kyverno 1.19.2's CLI, with deploy.md's policy, admits a pod running `0.2.1@<digest>` and refuses v0.2.0's (the
    CLI needs a digest: mutating a tag to its digest is the admission webhook's step, not run). Artifact Hub listed
    0.2.1 with `signed: true`, `signatures: ["cosign"]` at 21:31 UTC, about 20 minutes after the run, so it reads
    cosign's bundles. The release scan, by hand (40402475027): Grype 0 matches in 78 packages, the binary clean
- [x] Fuzz tests (#108, `test/fuzzing`), for Scorecard's Fuzzing check (0 on `475bff1`, a score of 7.5). Go's native
  fuzzing, no new tool: `FuzzReview` sends `pkg/metricsauth`'s filter any method, path and Authorization header, with
  fake reviews that know two tokens, and checks that only a request the access review allowed reaches the handler,
  that a request without a token the API server authenticates gets a 401 and no access review, that the reviews are
  asked about the header's trimmed bearer token and the request's own verb and path, and that a reviewer that has
  already allowed a scrape answers every request as a new one does. `FuzzV7ErrorClassification` gives cloudflare-go v7
  any status and body through a `RoundTripper` (no server, about 80,000 inputs a second) and checks that
  `ErrorMessage` is never blank, a rate limit never terminal, and a not-found or an error `HasErrorCode` matches always
  terminal. metricsauth's envtest now starts with the first test that needs it (`apiServer`), since every fuzz worker
  runs `TestMain`. Fuzzed 2026-10-27: the error target found in 2 seconds a 403 whose only message was a space, without
  a code (v7 reads JSON leniently: the body was malformed), for which `ErrorMessage` returned `" "`; it now trims
  Cloudflare's messages, and the input is kept in `testdata/fuzz`. Then 11.3 million inputs in 3 minutes for it, and
  4.1 million in 3 for `FuzzReview`'s final properties, without a failure. A mutation check of 19 hand-written bugs against the seeds alone
  (`hack/mutate.sh` with `run`) left 4 alive in the first version: the access review's verb and path and a refused
  token went unchecked, so those properties were added, and then all 19 were caught. The issue's third item, a
  round-trip property for the generated conversions, is left for later
- [x] Branch-Protection (3 on `bf97313`, a score of 8), 2026-10-28: `main` has two rulesets. `protect main`, which no
  one bypasses, also requires CI's checks from GitHub Actions, by name (`Build & Test`, `Test (newest Kubernetes)`,
  both `E2E Tests` jobs, `review`, and since 2026-11-06 `Upgrade from the last release (Kubernetes v1.37.0)`), on a
  branch up to date with `main`. `require reviews` asks for two approvals, one
  a code owner's (`.github/CODEOWNERS`), a new one after the last push, and dismisses stale ones; the repository
  admin role bypasses it on a pull request (the merge box's "bypass rules"). Scorecard v5.6.0 scores this 9. 10
  needs no bypass actor in any ruleset (it reads one as "doesn't apply to admins"), and one maintainer, who can't
  approve their own pull requests, could then merge nothing: the user chose 9. Renaming a required job or changing
  E2E's Kubernetes versions means changing `protect main`'s checks too. Code-Review stays 0: a bypassed merge has
  no approval
- [x] v0.3.0, released 2026-10-29: its pre-tag checks (`docs/release-v0.3.0`), a minor release: WAFCustomRule,
  RateLimitRule and
  ManagedRuleset moved onto kflare-gen (#114 to #116), which renames fields. Done on the branch:
  - An upgrade from 0.2.1 on an envtest API server (1.34.1; no Helm in that session, so v0.2.1's CRDs and samples
    from the tag, then the branch's CRDs applied over them): v0.2.1's samples, a block rule with `blockResponse` and
    finalizers, then the upgrade. The stored objects read back without their old fields; metadata changes (the pause
    annotation, removing the finalizer of a deleted resource) and status updates still pass, with the CEL rules'
    warnings; a spec change is refused (`spec.id: Required value`) until the new shape is applied, which then
    passes. The new samples are refused by v0.2.1's CRDs (`unknown field "spec.ratelimit"`), so CHANGELOG.md's
    upgrade steps apply them after the chart
  - An upgrade of the chart from 0.2.1 on an envtest API server passed. The live suite was not run again: main's
    non-Markdown tree was the one run 40915815475 passed, 27 of 27
  - The tag is on #123's merge commit `97b5037`. `Release` run 40968424408 passed; the image (`sha256:dc3718b1…`) and
    the chart (`sha256:9724dc23…`) verify with cosign 3.1.3 for `refs/tags/v0.3.0`, and the SBOM passes `verify-blob`
- [x] v0.4.0, released 2026-10-31: its pre-tag checks (`docs/release-v0.4.0`), a minor release: #125 moves six kinds
  onto the shared reconciler, and #124 adds the autoscaler. Done on the branch:
  - The CRDs against v0.3.0's, without descriptions or list order: 18 of 20 are identical. `Tunnel`'s `spec.name` can
    change, and `WorkerScript` gains `status.cloudflareMetadata.scriptName`
  - An upgrade from 0.3.0 on an envtest API server (1.34.1, no pods): the chart from GHCR, anonymously, with
    `replicaCount: 2` and a memory limit, v0.3.0's samples (26 resources of 20 kinds), a Tunnel and a WorkerScript with
    v0.3.0's status, then `helm upgrade` to the branch's chart. Every resource's spec and status read back unchanged,
    the 5 roles' rules are the same, the autoscaler is created and the memory limit merges with the new defaults. A
    Tunnel's rename is refused before it and accepted after it, a Zone's name stays immutable, and the branch's 24
    samples pass a server-side dry run
  - A WorkerScript of v0.3.0 is not uploaded again. It owns its Worker through `modifiedOn`, which v0.3.0 wrote, and
    its hash has the same inputs in both releases (read in both). The spec "from an earlier release" did not show it:
    its fixture had no hash and listed no Worker, so it uploaded. It now starts from a real upload and strips what
    v0.3.0 leaves out, and fails when ownership is keyed on `scriptName`. The other kinds take the path in `sync`
    for an ID in status, which claims without adopting (read, not run)
  - Left, both for the user: the live suite with the CI token (a `/live-e2e` review comment, never alongside a local
    run; none has run on #125's code, whose last live run was local, 30250c, 23 of 23), and v0.3.0's manager handing
    real objects to the branch's. The auto mode classifier refused the second on 2026-10-30 as a change to shared
    resources. Then the tag on the release PR's merge commit, the release workflow, and #84's checks
  - Tagged on `298c8f7` (#130's merge commit); `Release` run 41141606560 passed and drafted the release. Main's CI was
    red there, and on #125's merge commit: Test (newest Kubernetes) failed WorkerScript's spec in a running manager on
    every run, a race between the manager's cache and the status a reconcile wrote last, not a flake (it failed locally
    on 1.34 too). #131 fixed it, after the tag
  - Published 2026-10-31 as tagged, so without #131 (the user's choice): the image and chart were already public and
    on Artifact Hub, and moving the tag would have replaced signed digests. Its notes open with the known issue, and
    v0.4.1 carries the fix. Neither item left for the user above was recorded as run. The image (`sha256:84623619…`)
    and the chart (`sha256:eabd818d…`) verify with cosign 3.1.3 for `refs/tags/v0.4.0`, and the image is refused for
    `refs/tags/v0.3.0`; the SBOMs pass `verify-blob`, and Artifact Hub lists 0.4.0 with `signed: true`. The release
    scan, by hand (41244936180): Grype 0 matches in 78 packages, the binary clean
- [x] v0.4.1, released 2026-11-01: its pre-tag checks (`docs/release-v0.4.1`), a patch release: #131, and nothing
  else. Done on the branch:
  - An upgrade from 0.4.0 needs nothing: since v0.4.0, nothing changed under `api`, `cmd`, `config` or `helm`, nor in
    `go.mod`. The chart pulled anonymously from GHCR and the branch's render the same 32 objects with the default
    values, and 33 with two replicas, the NetworkPolicy, the ServiceMonitor, a drift check interval and `retain`, but
    for the version, on Kubernetes 1.34 and 1.37. A resource v0.4.0 marked adopted by mistake stays marked (read in
    `RetainOnDelete`), so the notes say how to have its object deleted
  - Left, for the user: the live suite with the CI token (a `/live-e2e` review comment, never alongside a local run).
    None has run on #125's or #131's code. Then the tag on the release PR's merge commit, the release workflow, and
    #84's checks
  - Tagged on `4c3600c` (#133's merge commit), without a live run; `Release` run 41255722059 passed, and the draft
    was published as latest. The image (`sha256:68abbe00…`) and the chart (`sha256:d6a30428…`) verify with cosign
    3.1.3 for `refs/tags/v0.4.1`, and both are refused for `refs/tags/v0.4.0`; the SBOMs pass `verify-blob`, and
    Artifact Hub lists 0.4.1 with `signed: true`. The release scan (41256230985) passed. The first live run on #125's
    and #131's code came later, on #142's branch (v0.4.2's checks, below)
- [ ] v0.4.2's pre-tag checks (`docs/release-v0.4.2`), the user's version: #137, #138, #139, #142 and #146 add a CRD's
  fields, a ClusterRole rule, chart values and metrics, and break no manifest (a minor by #87's proposed rule, as
  v0.2.1 was). Done on the branch:
  - The chart pulled anonymously from GHCR (0.4.1, `sha256:d6a30428…`) and the branch's render the same 32 objects
    with the default values, and 33 with two replicas, the NetworkPolicy, the ServiceMonitor, a drift check interval
    and `retain`, on Kubernetes 1.34 and 1.37. Versions normalized, they differ only in `CloudflareAccount`'s CRD
    (`spec.rateLimit`, `spec.allowedNamespaces`), the manager ClusterRole's `namespaces` and the Deployment's
    `--cloudflare-rate-limit=900`; the other 19 CRDs are the same
  - An upgrade from 0.4.1 on an envtest API server (1.34.1, no pods): the chart from GHCR, v0.4.1's CloudflareAccount
    sample, then `helm upgrade` to the branch's chart. The account's spec reads back unchanged. An account with
    `rateLimit` and `allowedNamespaces`, refused by v0.4.1's CRD (strict decoding: unknown fields), is accepted after
    it, the ClusterRole gets, lists and watches Namespaces, and the branch's 26 samples pass a server-side dry run
  - The live suite: run 41379410100 (a `/live-e2e` review on #142, the CI token, Kubernetes 1.37) passed 28 of 28 on
    `f7e173f`, whose non-Markdown tree is #142's merge commit `70f8abe`, with #127, #131, #137, #138 and #139 before
    it. Since then nothing under `api`, `cmd`, `pkg` or `internal` changed but a test, and the chart renders as it
    did at `70f8abe` with the default values and with the e2e suite's, but for the version. #146's `trustedCA`, off
    in both, was checked on kind behind mitmproxy (#146)
  - `gopher-lua`, new in `go.mod` for the Argo CD health check's tests, is not among the manager's dependencies
    (`go list -deps ./cmd`)
  - Left, for the user: the merge. Then the tag on its merge commit, once main's CI and E2E pass there, the release
    workflow, and #84's checks
  - Tagged on `06602d9` (#149's merge commit) and published as latest on 2026-11-04; `Release` run 41871302474
    passed, and #84's checks did too
- [ ] v0.4.3's pre-merge checks (`docs/release-v0.4.3`), the user's version: #162, #163, #164 and #165 add chart
  values, flags, two status fields, condition reasons and a metric, and break no manifest. It is the release
  `release-0.4` is cut from (#157), and the first that `Tag release` makes: merging the pull request releases it.
  Done on the branch:
  - `make crd-compat`: no breaking change to the CRDs since v0.4.2
  - The chart pulled anonymously from GHCR (0.4.2, `sha256:5e8f4c23…`) and the branch's render the same 32 objects
    with the default values, and 34 with two replicas, the NetworkPolicy, the ServiceMonitor, a drift check interval
    and `retain`, on Kubernetes 1.34. Before the version bump they differed only in `CloudflareAccount`'s CRD
    (`status.tokenStatus`, `status.tokenExpiresAt` and the `Token Expires` column) and the Deployment's
    `--token-check-interval=1h`, `--token-expiry-warning=336h` and `--max-concurrent-reconciles=1`; the ClusterRole
    is the same
  - The live suite: run 42945092871 (a `/live-e2e` review on #166, the CI token, Kubernetes 1.37) passed 32 of 32
    and the upgrade from v0.4.2 9 of 9 on `8a1ded8`, whose tree is that of #166's merge commit `0e02a75`, the commit
    this branch starts from. The branch changes no code
  - What an upgrade changes without a new value is in the notes' "Upgrading from v0.4.2": a deleted resource's
    object goes to a successor (#165), an account's hourly token check, and `TokenExpired` and `TokenDisabled` where
    an expired or disabled token reported `TerminalError` (#163)
  - Left, for the user: the merge, which releases it. Then `release-0.4` can be cut from the tag, and #157 closed
- [ ] v0.5.0's pre-merge checks (`docs/release-v0.5.0`), the user's version, off `ba00742` (#179's merge): `main` holds
  #168 to #173 and #174 to #179 since v0.4.3. Done on the branch:
  - `make crd-compat`: no breaking change to the CRDs since v0.4.3 (`Zone.spec.allowedReferences` and
    `zoneRef.namespace` are optional additions)
  - The chart pulled anonymously from GHCR (0.4.3, `sha256:db478b29…`) and the branch's render the same 32 objects
    with the default values, on Kubernetes 1.34; they differ only in `DNSRecord`'s, `WorkerRoute`'s and `Zone`'s CRDs
    and the new `--rename-grace-period=30s` flag. `make helm-lint` passes on 1.34 and 1.37 and `go test ./hack/...`
    passes
  - Not run on the branch: a separate live run. Live E2E runs on every pull request (#170), and #179 and #173
    passed it before they merged; the branch changes only Markdown, `Chart.yaml`'s version and its annotations
  - Left, for the user: the merge, which releases it (Tag release). `release-0.4` is not cut yet: cut it from the
    v0.4.3 tag (CONTRIBUTING.md, "Patch releases from a release branch") before v0.4 stops being the latest minor's
    only fix path, and close #157
- [ ] v0.6.0's pre-merge checks (`docs/release-v0.6.0`), the user's version, off `f57118b`: `main` holds #181 to
  #208 and #205 since v0.5.0. Done on the branch:
  - `make crd-compat`: no breaking change to the CRDs since v0.5.0 (`TunnelConfiguration` gains optional fields)
  - The README's quickstart lists `kflare-example` in `secretNamespaces`: #182 left a default install without Secrets
    there, so the example's Tunnel would report `SecretNamespaceNotAllowed`. Live E2E runs the example that way
  - `make helm`, `make helm-lint`, `go test ./hack/...` and `go run ./hack/releasenotes` pass
  - Left, for the user: the merge, which releases it (Tag release)
- [ ] Releases from the merge (`ci/release-on-merge`), the user's request on 2026-11-04: a release took a maintainer's
  tag, a draft's notes and #84's checks by hand. `tag-release.yml` runs on a push to `main` that changes `Chart.yaml`,
  and releases only when that push changed the version (a later CRD change also touches the file). It checks the
  version (X.Y.Z, `appVersion` the same, untagged and newer than every tag) and its notes, waits for every job of CI's
  and E2E's runs on the commit, tags it through the API and starts `Release` on the tag: a tag the workflow token makes
  starts no workflow. Jobs rather than runs, since during GitHub's Actions incident that day CI's run on `06602d9`
  showed in progress for about 40 minutes after its last job passed. A dispatched run keeps the signing identity,
  `release.yml@refs/tags/vX.Y.Z`, which names the ref, not the event. `release.yml` writes the notes
  (`hack/releasenotes`) before it publishes anything, refuses a branch and a published release, checks the
  signatures as deploy.md's Verifying a release does, without a login, publishes as latest unless a newer version is
  tagged, and starts the release scan. Checked:
  - `hack/releasenotes`: its tests, and 24 of 24 mutations caught. A release page gives its headings no anchors (read in
    v0.4.0's HTML), so its two links to headings went nowhere; they now go to CHANGELOG.md at the tag, whose headings
    have them. It also shows every line break: GitHub's Markdown API renders v0.4.1's notes from it as published but
    for 11 line breaks, and v0.4.0's but for 34, those two links and the known issue written into it by hand
  - The steps' scripts, run here against the repository and its runs with writes blocked: the version check (the
    v0.4.2 bump found; a push that kept the version, v0.4.1's tagged bump, an older version and a mismatched
    `appVersion` refused), the wait (`06602d9` passes on its jobs while its run still showed in progress, and
    `298c8f7`, whose `Test (newest Kubernetes)` failed, is refused), the tag and dispatch steps' paths for a tag made
    by hand, Release's tag check (a branch, a published release and a mismatched tag refused), the signature checks
    with cosign 3.1.3 on v0.4.1's image, chart and SBOM files (a digest the run did not push, an unsigned v0.2.0 and a
    changed SBOM refused), and the choice of latest
  - Left: actionlint and shellcheck, which the auto mode classifier refused to fetch, and the calls that write (the tag,
    the dispatch, publishing), which only a release makes; the first release after the merge runs them
- [x] Artifact Hub annotations (#90, `feat/artifacthub-annotations`). Why the page showed none, read in Artifact Hub's
  tracker (`internal/tracker/source/helm`, 2026-10-28): it finds a chart's images by a dry-run install for Kubernetes
  1.29, which `kubeVersion: ">=1.34.0-0"` refuses (Helm 4.3.1: "incompatible with Kubernetes v1.29"), and the license
  in a `LICENSE` file in the chart. Chart.yaml now holds the license, category (`networking`), operator level (`Basic
  Install`, not the issue's `Seamless Upgrades`: upgrading to v0.3.0 needs manifests rewritten by hand) and links by
  hand, and `make helm` writes the rest with `hack/chartannotations` (CONTRIBUTING.md, The Helm chart). Artifact Hub
  refuses a whole version over one annotation it cannot read (`EnrichPackageFromAnnotations`), so the command fails
  rather than write one, and its tests check the committed annotations as the tracker does; 35 of 35 mutations
  caught. v0.3.0's CHANGELOG.md section gives 15 changes. Left: check the page after the first release that carries
  the annotations (license, CRDs with examples, a security report), then close #90
- [ ] Upgrade tests and breaking CRD changes ([#86](https://github.com/JonathanGraniero/kflare/issues/86),
  `ci/upgrade-test`): CI installed only the branch's chart, never an upgrade, which is what users do most
  - `hack/crdcompat` (`make crd-compat`, a step of CI's Build & Test, whose checkout now fetches the history for the
    tags) compares `config/crd/bases` with the CRDs of the newest vX.Y.Z tag in HEAD's history, for each version that
    release served: what is removed, a new type, kind or scope, a field newly required without a default, a default
    added, changed or removed, a tighter enum, bound, length or count, a pattern, format or CEL rule added or changed,
    null or unknown fields no longer accepted, and list or map types or keys that change. The issue's decision, to
    fail or to ask for a changelog entry while the API is an alpha, GOVERNANCE.md had made: a breaking change to a
    released CRD ships once CHANGELOG.md lists it with how to upgrade. So an alpha's change passes when a `### Breaking
    changes` section above the release's own section names each kind, and a beta's or GA version's always fails.
    OpenShift's crd-schema-checker, the issue's other option, checks no pattern, bound or CEL rule, has no tagged
    release, and would add k8s.io/apiserver, cli-runtime, cobra and OpenShift's admission server to go.mod. Against
    v0.2.1, it reports v0.3.0's three rule kinds, as that release's notes do, and nothing since v0.3.0
  - The e2e suite's upgrade specs (`upgrade_test.go`, `make test-e2e-upgrade`): with KFLARE_E2E_UPGRADE_FROM,
    BeforeSuite installs that release's chart from GHCR, and the specs apply its copy of
    `test/e2e/testdata/upgrade.yaml` (a resource of each kind; this checkout's copy until a release has the file),
    upgrade to the branch's chart and check the served CRDs, the branch's image holding the lease, a server-side apply
    of the branch's copy with strict field validation, a dry-run create of it (validation ratcheting lets an update
    through that a create fails), and a pause and resume of every resource, after which each keeps the labels,
    annotations, finalizers, spec and status the release stored. With credentials, each is Ready before and after, the
    new manager's `kflare_cloudflare_api_requests_total` counts nothing but GETs for a kind whose resource did not
    change, and deleting them leaves nothing in Cloudflare. A resource the branch changes or adds is applied after the
    upgrade, as the migration its notes describe, and only checked to reconcile
  - E2E: the job `Upgrade from the last release (Kubernetes v1.37.0)` on pull requests and pushes; Live E2E: a step
    after the suite in the live job, as a job of its own would join the `e2e-cloudflare` group, which keeps one pending
    job and cancels the one before. Tag release waits for every job of CI, E2E and Live E2E, a cancelled one counting as
    failed (#188; from the move to `live-e2e.yml` until then it did not wait for Live E2E).
    Not required by `protect main` at first, the user's call; required since 2026-11-06, at the user's request
  - Checked on an envtest API server (1.34.1, no pods): v0.4.2's chart from GHCR takes the suite's values, the 21
    resources apply to its CRDs with strict validation, and after `helm upgrade` the served CRDs are
    `config/crd/bases`; the reapply and the dry-run create pass. With `spec.comment` removed from DNSRecord's CRD, the
    reapply is refused (`field not declared in schema`) and the stored value reads back without it. For a stored
    DNSRecord that a tightened CRD refuses, ratcheting lets its reapply, metadata patches, status writes and deletion
    through, and refuses a create; a new CEL rule on `spec` also refuses a change to another of its fields, as the
    rule's object changed, and a `maxLength` on `spec.content` does not. The API server warns of the rule it let
    through, which controller-runtime logs at info level
  - Checked in CI: `hack/crdcompat`'s tests (every field of each of the 20 CRDs removed in turn, 603, is the one change
    reported) and 80 of 80 mutations; the upgrade specs' helpers, 18 of 18. On `4ca4c7d` every check passed: the CRD
    check said "No breaking change to the CRDs since v0.4.2" (CI run 41953587389), and the upgrade job ran its 8
    specs without credentials (E2E run 41953587375). A deliberately breaking commit (`dbde485`, reverted in
    `95206a4`), a CEL rule on CloudflareAccount that only the upgrade specs' namespaces fail, failed Build & Test at
    the CRD check, which named CloudflareAccount (CI run 41955570160), and the upgrade job at the create of the
    same manifests, after the reapply passed (E2E run 41955570097); every other job passed
  - The first live run (E2E run 41959507810): the suite passed, 28 specs; the upgrade specs stopped at
    ManagedTransform's `kflare.dev/creating`, gone after the new manager's reconcile. A settings kind has no claim
    label, so it drops the annotation on the reconcile after the one whose status records the zone, which v0.4.2's
    had not come to; the check lets that annotation go, and now reports every resource and controller at once.
    Nothing was left in Cloudflare. On `f2332ca` the live run passed (E2E run 42151057925): the suite's 28 specs,
    then the upgrade's 9, with credentials
  - That review's run also skipped the upgrade job, whose name had the version written out, so the pull request
    showed it skipped instead of the push's pass: GitHub shows the latest check of a name. A matrix of one gives a
    skipped job the unexpanded name, as the smoke job's has
  - The live job then moved to a workflow of its own, `live-e2e.yml` (`ci/live-e2e-workflow`). In one workflow, a run
    made a check for each job, so a pull request showed the live job skipped, and each `/live-e2e` review the smoke and
    upgrade jobs, two skipped checks under unexpanded names, which read as a run that had not finished, though it had
    passed (E2E run 42258172292: the suite's 28 specs, then the upgrade's 9). Without them, the upgrade job's name
    needs no matrix. A review without `/live-e2e` still makes one skipped `Live E2E` check: no trigger filters a
    review's body
- [ ] Release branches ([#157](https://github.com/JonathanGraniero/kflare/issues/157), `ci/release-branches`), before
  v0.5.0: #87's policy gives the minor release before the latest three months of security fixes, as patch releases
  from its `release-0.Y` branch, which CI, the release scan and branch protection did not cover
  - CI and the dependency review run on pull requests to `release-*` and on pushes to them, and E2E on pushes too. A
    branch runs the workflows its own files hold, so a release branch runs its tag's CI, and its upgrade job and
    `make crd-compat` compare with the newest tag in its history, the minor release's newest patch. v0.4.2's
    workflows run CI on `main` only: the user chose, on 2026-11-08, a v0.4.3 from `main` once this merges and before
    anything breaking lands (`main` has no product change since v0.4.2), so that `release-0.4` is cut from it
  - `release-scan.yml` is a matrix from `hack/supportedreleases`: the published releases (drafts, prereleases and
    tags other than vX.Y.Z left out), the latest by version, and the newest patch of the minor before it until three
    months after the latest minor's first published release (`AddDate`, so November 30 runs to March 2), none before
    v0.4. Categories `release-image` and `release-image-previous-minor`; once a window ends, the second keeps its last
    report until the next minor's. 38 of 38 mutations caught
  - `release.yml`'s first step refuses a tag whose commit is in the history of neither `main` nor `release-X.Y` (the
    compare API: `identical` or `behind`), and one on `main` that is older than the newest tag, the likeliest
    backport mistake; the draft gets `--target <branch>`. Every release so far recorded `main`, and Scorecard's
    Branch-Protection reads only branches a release names, so it reads `release-0.4` once a release comes from it
    (cert-manager's releases show that GitHub stores a target given for an existing tag)
  - Rulesets, applied 2026-11-08 at the user's OK through `gh api`: `protect release branches` (id 26821783) has
    `protect main`'s rules and its 6 required checks on `refs/heads/release-*`, with `do_not_enforce_on_create`, since
    a tag's commit never has the `review` check; `require reviews` (26086768) also includes `release-*`. One ruleset
    for release branches rather than `release-*` in `protect main`: the checks' names hold Kubernetes versions, which
    a release branch keeps from its tag while `main`'s change. Two release branches whose checks are named otherwise
    need a ruleset each. Rollback: delete 26821783, drop `release-*` from 26086768
  - Checked: `hack/supportedreleases`' tests, and the command on the live releases (v0.4.2 alone today; with a v0.5.0
    page added, v0.4.2 too until 2027-04-10 and not after). Release's new step, taken from the YAML and run against this
    repository with only "not published" faked: a tag on `main`, one in a release branch's history, one on neither, and
    one on `main` older than a newer tag faked in. A dry run on 2026-11-08, the user's OK: `release-0.4-dryrun` pushed
    from the branch's head, which the ruleset let through; a direct push to it was refused ("Changes must be made
    through a pull request", "6 of 6 required status checks are expected"), and so was its deletion ("Cannot delete this
    branch"). Draft PR #161 against it, a fix cherry-picked with `-x` and a 0.4.3 bump, ran the six required checks,
    each `isRequired`, and stayed `BLOCKED` until they passed, then on `require reviews`' approvals, as `main` does. Its
    CRD check said "No breaking change to the CRDs since v0.4.2", and its upgrade job installed v0.4.2's chart and
    passed 8 of 8. CodeQL's default setup ran no analysis on #161, only on pull requests to `main`, which SECURITY.md
    now says. #161 was closed unmerged and both branches deleted, the ruleset's exclude set for the delete and then
    restored. Not run: a force-push to the branch (the auto mode classifier refused it), actionlint and shellcheck, and
    a release from a branch, which v0.4's first backport makes
  - Left: the merge, then v0.4.3 from `main` (the first release through Tag release), after which #157 can close
- [ ] Open question: a Terraform `infra/` root for `kflare.dev` (zone, CI token, GitHub secrets)

---

### Phase 4 — Ecosystem & Graduation
**Status:** 🔲 Not started

- [ ] Full `FieldExport` implementation (export any CRD field → ConfigMap/Secret)
- [ ] `AdoptedResource` full implementation (import existing CF resources into management)
- [x] Helm chart (`helm/kflare`) with deploy guide (`docs/deploy.md`); `.github/workflows/release.yml` publishes
  the image and chart to `ghcr.io` on a `vX.Y.Z` tag matching `Chart.yaml`, signs both with cosign (#84), checks the
  signatures and publishes the GitHub release with the SBOMs; `tag-release.yml` tags a merge that bumps the version
  and starts it (Release and CI, `ci/release-on-merge`)
  - CRDs are templates (upgraded by `helm upgrade`, `helm.sh/resource-policy: keep`), generated from
    `config/crd/bases` with the manager ClusterRole rules by `make helm`; CI fails if they drift
  - `view`/`edit` aggregated ClusterRoles; CloudflareAccount is never in `edit` (it can point at any Secret)
  - Verified by installing on kind with a live token: account Ready, Secret protection finalizer, upgrade,
    uninstall keeping CRDs
- [x] Chart listed on ArtifactHub (L6, 2026-10-21; verified publisher)
- [x] Argo CD and Flux health checks (#83, `feat/argocd-health-checks`, finished in `test/gitops-health-live`):
  deploy.md's Lua script for `argocd-cm` and `healthCheckExprs` for Flux, tested in CI in Argo CD's format and on the
  conditions the shared specs' controllers write, and on each live run on what kflare writes against Cloudflare. Tried
  on an Argo CD and a Flux on kind on 2026-11-01, against a stand-in for Cloudflare's API, and on 2026-11-06 on
  Kubernetes 1.34.11 against Cloudflare itself, kflare installed by deploy.md's Argo CD `Application`
  ([design notes](docs/design-notes.md#health-checks-in-argo-cd-and-flux)). Contributing the script to Argo CD waits
  until the API is `v1beta1` (the maintainer, 2026-11-06)
- [ ] Kustomize component overlays for common patterns (tunnel + DNS combo, zero-trust stack)
- [ ] Docusaurus documentation site
  - Getting Started
  - CRD Reference (auto-generated from kubebuilder markers)
  - GitOps patterns (FluxCD + ArgoCD examples)
  - Migration guide from existing community operators
- [ ] OperatorHub / OLM bundle (via operator-sdk)
- [ ] Engage Cloudflare developer relations for official backing
- [ ] CNCF landscape submission


---

## Current Status

> **Phases 1 and 2 complete. Phase 3 in progress: `KVNamespace`, `R2Bucket`, `WAFCustomRule`, `RateLimitRule`, `IPList`,
> `ManagedRuleset`, `D1Database`, `TransformRule`, `RedirectRule`, `CacheRule`, `ConfigurationRule` and `OriginRule`
> done.**
> cloudflare-go is at v7.16.0, kflare's only SDK since #134. Every kind
> but `CloudflareAccount` runs on a shared reconciler: the shared CRUD reconciler, the shared rule controller or the shared
> settings controller. `kflare-gen` generates all of them from v7, but for those three, whose fields and calls stay
> hand-written while it writes their types and wiring ([Generate every kind](#generate-every-kind)). Next:
> [Launch readiness](#launch-readiness) (Phase 3), L1 to L7 in order; L1 is done but for one rerun, L2 to L6 are done:
> v0.1.0 is released and on ArtifactHub; L7 is on hold. v0.5.0 is the latest release (v0.6.0 is prepared in `docs/release-v0.6.0`).
> The [Next wave](#next-wave-proposed-2026-10-17) has started: `ManagedTransform`, the first settings kind, is
> generated and verified live.
> deploy.md's permissions are verified on their own for every kind (ManagedTransform since v0.2.0's live run). Zero
> Trust still waits on account setup. Items
> needing a paid plan, add-on or account setup are tracked under
> [Deferred](docs/design-notes.md#deferred-paid-plan-add-on-or-account-setup) in docs/design-notes.md.
> Last updated: November 2026
