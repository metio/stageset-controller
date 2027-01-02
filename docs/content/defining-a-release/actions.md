---
title: Actions
description: Typed pre, post, and on-failure steps — jobs, HTTP gates, waits, patches, deletes, transient applies.
tags: [actions, stages, ready-checks]
---

Actions are typed steps the controller runs around a stage's apply. They turn an
ordered apply into an orchestrated rollout — run a migration before the app, gate
the stage on an external check, clean up on failure.

A stage has three action hooks:

- **`pre`** — run before the manifests are built and applied. A failure aborts the
  stage with nothing applied.
- **`post`** — run after the apply is verified. The stage is `Ready` only if these
  all succeed.
- **`onFailure`** — best-effort steps run on any failure from the apply onward.

A stage's `onFailure` fires at the *moment* of failure, before any rollback. For
cleanup that must run *after* the previous manifests are restored, use the
StageSet-level [`onRollback`](#post-rollback-cleanup-onrollback) hook instead.

Each action has a `name`, optional `timeout` and `retries`, and **exactly one**
operation type (`patch`, `http`, `wait`, `job`, `delete`, or `apply`) — enforced
by the validating admission webhook. Actions within a hook run in list order.

```yaml
spec:
  stages:
    - name: application
      sourceRef:
        name: my-app
      actions:
        pre:
          - name: db-migrate
            timeout: 10m
            job:
              sourceRef:
                name: my-app-migrations    # render & await Jobs from this artifact
        post:
          - name: smoke-test
            retries: 3
            http:
              url: https://my-app.internal/healthz
              expectedStatus: [200]
        onFailure:
          - name: page-oncall
            http:
              url: https://alerts.internal/stageset-failed
              method: POST
```

## The six action types

### `job`

Render and await Kubernetes Jobs from an artifact. The classic use is a database
migration that must complete before the app is applied.

```yaml
- name: db-migrate
  job:
    sourceRef:
      name: my-app-migrations
    path: ./jobs
```

### `http`

Call an HTTP endpoint and gate on the response — an approval webhook, a smoke
test, an external readiness probe. Hosts must be permitted by the controller's
`--allowed-action-hosts`; loopback and link-local are always denied. `method`
defaults to `POST`; `expectedStatus` defaults to any `2xx`. The body and headers
can be read from a `Secret` so tokens never sit in the spec:

```yaml
- name: smoke-test
  http:
    url: https://my-app.internal/healthz
    method: GET
    expectedStatus: [200]
    headersFrom:
      - name: gate-token       # Secret name
        key: authorization     # the key names the header; its value is the value
    bodyFrom:
      name: gate-payload       # Secret name
      key: body                # this key's value becomes the request body
```

### `wait`

Block for a fixed duration, until a [CEL](https://github.com/google/cel-spec)
expression holds against a target object, or both in that order.

```yaml
- name: settle
  wait:
    duration: 30s
- name: until-available
  wait:
    target:
      apiVersion: apps/v1
      kind: Deployment
      name: web
    expr: "status.availableReplicas >= 3"
    timeout: 5m
- name: settle-then-available
  timeout: 10m                # bounds the whole action, duration included
  wait:
    duration: 30s             # elapses first
    target:
      apiVersion: apps/v1
      kind: Deployment
      name: web
    expr: "status.availableReplicas >= 3"
    timeout: 5m               # bounds only the polling of expr; default 5m
```

With both `duration` and `expr`, the action sleeps for the duration and then polls
the expression until it holds. `wait.timeout` starts with the polling, so a long
`duration` does not use it up; the action's own `timeout` bounds the two together.
Each of the action's `retries` starts over and sleeps for the duration again.

A wait is rejected at admission when:

- it sets neither `duration` nor `expr`;
- it sets an `expr` without a `target`;
- the `expr` does not compile, or its type is known and is not a boolean, as in
  `size(spec.items)`;
- the `expr` is longer than 512 bytes, or nests deeper than 16 levels as the CEL
  parser counts them. Besides brackets and parentheses, a comparison on 16 field
  selections in a row (`spec.a.b…`) or a sum of 17 terms exceeds it; chains of `&&`
  and `||` do not.

Conditions joined by `&&` can be split into several waits when they exceed a limit.
The waits then check one after the other, so the conditions no longer have to hold
at the same moment. An `||` cannot be split this way.

The waits of a [migration ladder](/gating/versioned-migrations/) may hold at most
16 KiB of `expr` text together.

### `patch`

Patch an existing object — flip a feature flag, scale something, annotate. `type`
is `merge` (default) or `json6902` for a JSON Patch:

```yaml
- name: enable-traffic
  patch:
    target:
      apiVersion: v1
      kind: Service
      name: web
    type: merge               # default; or json6902
    patch: |
      { "spec": { "selector": { "release": "green" } } }
```

A `merge` patch is a strategic-merge patch wherever the API server supports one,
which covers the built-in kinds: lists such as a pod's `containers` are merged by
key. The API server supports none for custom resources, so there the same body is
applied as a JSON merge patch ([RFC 7386](https://www.rfc-editor.org/rfc/rfc7386)):

```yaml
- name: pause-podinfo
  patch:
    target:
      apiVersion: helm.toolkit.fluxcd.io/v2
      kind: HelmRelease
      name: podinfo
    patch: |
      { "spec": { "suspend": true } }
```

- **A list in the patch replaces the whole list of a custom resource**,
  `metadata.finalizers` and `metadata.ownerReferences` included. Carry every entry
  that should stay, or use `type: json6902` to change a single entry.
- Strategic-merge directives (`$patch`, `$retainKeys`, `$setElementOrder/…`,
  `$deleteFromPrimitiveList/…`) have no meaning in a JSON merge patch. A patch that
  holds one fails on a custom resource, without retries, and leaves the object
  unchanged; use `type: json6902` there.

Instead of a single `name`, the target can carry a `selector` to patch **every**
object of that kind whose labels match — applied to each in the namespace. Exactly
one of `name` or `selector` is set.

```yaml
- name: grow-data-volumes
  patch:
    target:
      apiVersion: v1
      kind: PersistentVolumeClaim
      selector:
        matchLabels:
          app: web            # label your StatefulSet's volumeClaimTemplates so its PVCs carry this
    patch: |
      { "spec": { "resources": { "requests": { "storage": "100Gi" } } } }
```

This is the missing half of resizing a StatefulSet's storage: the
`volumeClaimTemplates` are immutable and its existing per-ordinal PVCs aren't
touched by the StatefulSet, so a selector patch grows the existing volumes (the
StorageClass needs `allowVolumeExpansion: true`; storage can only grow, never
shrink), while a [`delete`](#delete) with `cascade: Orphan` plus a re-apply
recreates the StatefulSet so new ordinals pick up the larger template. Some CSI
drivers expand the filesystem only on pod restart, so this isn't always
zero-downtime.

### `delete`

Remove an existing object; a missing object counts as success.

```yaml
- name: drop-old-job
  delete:
    target:
      apiVersion: batch/v1
      kind: Job
      name: legacy-migration
```

`cascade` controls the target's dependents, mirroring `kubectl delete --cascade`:

- `Background` (default) — delete the object; garbage-collect dependents asynchronously.
- `Foreground` — delete dependents first, then the object.
- `Orphan` — delete the object but leave its dependents running (their controller `ownerReferences` are removed).

**Recreating an object whose immutable fields changed, without downtime.** Some
fields can't be `apply`d in place — a StatefulSet's `serviceName` or
`podManagementPolicy`, a Service's `clusterIP`, a Job's `template`. `cascade: Orphan`
is the building block: orphan-delete the object so its pods keep running, then let
the stage re-apply the new spec, which **adopts** the still-running pods by selector.

```yaml
stages:
  - name: app
    sourceRef:
      name: my-app          # carries the new StatefulSet spec
    actions:
      pre:
        - name: orphan-old-sts
          delete:
            target:
              apiVersion: apps/v1
              kind: StatefulSet
              name: web
            cascade: Orphan   # keep the pods; the apply below re-adopts them
```

Doing it in `pre` of the same stage that re-applies keeps the orphan window
tight — the pods are ownerless only between the delete and the stage's apply in the
same reconcile. (A delete in one stage and the re-apply in a later stage works too,
but the pods stay ownerless across the gate between them.)

Caveats: adoption needs the new object's selector to still match the running pods,
so this can't help when the **selector itself** is the immutable change. And
`Orphan` keeps existing PVCs — changing a StatefulSet's `volumeClaimTemplates`
this way leaves the old volumes in place for existing ordinals (it doesn't resize
storage).

### `apply`

Apply transient, rollout-scoped manifests that are **not** inventory-tracked and
are never pruned — a maintenance page, a one-shot canary, a temporary config. With
`wait: true` the action blocks until the applied objects report Ready (kstatus),
bounded by the action `timeout`, so a following `patch` can repoint traffic only
once the resource is serving.

Because the applied objects are never pruned by the inventory diff, stand a
resource up only for the duration of a rollout by pairing an `apply` in `pre` with
a matching `delete` in `post`, and guard a mid-run crash with an `onFailure`
delete:

```yaml
actions:
  pre:
    - name: stand-up-maintenance-page
      apply:
        sourceRef:
          name: maintenance-page    # an ExternalArtifact holding a Pod + Service
        wait: true                  # block until it is serving
  post:
    - name: tear-down-maintenance-page
      delete:
        target:
          apiVersion: v1
          kind: Pod
          name: maintenance-page
  onFailure:
    - name: tear-down-maintenance-page-on-failure
      delete:
        target:
          apiVersion: v1
          kind: Pod
          name: maintenance-page
```

The action ledger gates each step per pinned revision, so a retry or controller
restart never re-applies or re-deletes the resource for the same snapshot.

## Scope: revision, version, or lifetime

By default a pre/post action runs once per pinned **revision** — so any change
that produces a new artifact revision, including a ConfigMap-only edit, re-runs
it. For upgrade choreography (`enable-maintenance-mode` → `db-upgrade` →
`purge-caches`), that over-fires: the ladder is only meaningful when the deployed
*version* changes, yet a config push re-runs the whole thing.

Set `scope: Version` on the action to key it to the resolved `spec.version`
instead of the revision:

```yaml
stages:
  - name: app
    sourceRef: { name: moodle-app }
    actions:
      pre:
        - name: render-config-check
          scope: Revision          # default; re-runs on any revision change
          job: { sourceRef: { name: moodle-job-check } }
        - name: db-upgrade
          scope: Version           # runs once per version, not per revision
          job: { sourceRef: { name: moodle-job-upgrade } }
```

- `scope: Revision` (the default) — once per pinned revision, as above.
- `scope: Version` — once per **version episode**: a run of reconciles over which
  the resolved `spec.version` is unchanged. A config-only revision bump at a
  fixed version does not re-run it; crossing a version boundary does. It requires
  `spec.version` and is rejected without one.

`scope` is valid only on `pre` and `post` actions. `onFailure` and `onRollback`
are ledger-exempt (they run on every failure or rollback), and migration actions
are already keyed to their version transition — a `scope` on any of these is
rejected at admission.

Adoption is handled the same way versioning handles it: the first reconcile of a
versioned StageSet records the version and treats every `scope: Version` action
as already done, so migrating a running fleet in does not fire its maintenance
choreography. A version-scoped action first runs when the version next changes.

To deliberately re-run the version ladder at the *unchanged* version — the "no,
really, run the upgrade again" case — reset the version ledger once:

```shell
stagesetctl reconcile my-app --reset-scope=Version
```

A force-reconcile (`--stage`) resets only the revision ledger, so it never
re-triggers version-scoped choreography; `--reset-scope=Version` is the explicit
opt-in for that.

To run a `job` action only when the deployed version crosses a release boundary
(with dependency ordering and once-per-transition semantics), see
[versioned migrations](/gating/versioned-migrations/); `scope: Version` is the
lighter tool for recurring per-release choreography that has no boundary to name.

### Run once ever (`scope: Lifetime`)

Some actions must run exactly once for a system and never again — install a
database, create a schema, seed initial data. Neither `Revision` nor `Version`
expresses that: both re-run when their key changes, and both live in the
StageSet's own status, which a delete-and-recreate forgets. `scope: Lifetime`
records its completion in a separate **`StageLedger`** that is *not* tied to the
StageSet's lifetime, so the bootstrap is remembered across a delete and recreate.

```yaml
stages:
  - name: app
    sourceRef: { name: moodle-app }
    actions:
      post:
        - name: install-database
          scope: Lifetime
          job: { sourceRef: { name: moodle-job-install } }
```

The controller creates one `StageLedger` per StageSet, named after it, the first
time a `Lifetime` action completes. It carries no owner reference, so it survives
the StageSet's deletion. Inspect it directly:

```shell
kubectl get stageledger moodle -o yaml
```

Because the ledger outlives the StageSet, recreating a StageSet over a retained
ledger does *not* re-run the bootstrap — the controller emits a `LedgerAdopted`
event to say so. If that retained completion is wrong (the underlying state was
in fact wiped), forget it so the action runs again:

```shell
stagesetctl reset-ledger moodle --stage app --action install-database
```

If a `Lifetime` action keeps failing, the stage stops auto-retrying and reports
`Ready=False` with reason `ActionDirty` — a destructive bootstrap must not be
re-attempted against an uncertain state. Fix the cause, then clear the halt with
a manual reconcile (see the [ActionDirty runbook](/runbooks/actiondirty/)).

#### Tie a completion to a witness with `completionAnchor`

By default a `Lifetime` completion is retained unconditionally — correct when the
effect lives *outside* the cluster (an external database schema, an S3 bucket).
When the effect lives in an object the StageSet manages, name it as a
`completionAnchor` so the completion is valid only while that object exists with
the same identity:

```yaml
post:
  - name: install-database
    scope: Lifetime
    completionAnchor:
      apiVersion: v1
      kind: PersistentVolumeClaim
      name: moodle-db
    job: { sourceRef: { name: moodle-job-install } }
```

The controller records the anchor object's `UID` at completion. A witness that is
gone — deleted, or recreated under the same name (a fresh, empty object has a new
`UID`) — invalidates the completion, and the bootstrap runs again against the
empty state. So pruning the bundled database PVC re-runs `install-database` with
no extra wiring. A witness that cannot be *read* (missing RBAC) is retained,
never invalidated — an outage must not re-run a destructive bootstrap; grant the
stage's ServiceAccount read on the anchor kind to clear the
`LedgerAnchorUnreadable` warning.

The anchor must exist when the action completes, so its `UID` can be recorded.
An anchor the stage itself applies therefore belongs on a **`post`** action:
`pre` actions run before the apply, when a stage-managed anchor does not yet
exist.

#### Adopt a system whose bootstrap already ran

To migrate an already-running system into a StageSet without re-running its
bootstrap, assert the action as already complete:

```shell
stagesetctl baseline moodle --stage app --action install-database
```

This adds the action to the ledger's `spec.baseline`, which the controller
promotes to a recorded completion (marked `Baselined`, distinct from an action it
`Executed` itself). `spec.baseline` is a committable, GitOps-friendly assertion —
apply the ledger before or alongside the StageSet and adoption is race-free. It
is additive only: removing an entry never revokes a completion; `reset-ledger`
does that.

Completions the controller `Executed` live only in the cluster, not in Git, so a
cluster rebuilt from Git would re-run them. Export the current completions as a
committable baseline as part of a disaster-recovery routine (the same command
also serves to rename a ledger):

```shell
stagesetctl baseline moodle --export > moodle-ledger.yaml
```

## Post-rollback cleanup (`onRollback`)

A stage's `onFailure` actions run at the moment the stage fails — *before* the
controller rolls anything back. That is the wrong moment for cleanup that only
makes sense once the previous manifests are back: a failed upgrade that turned on
an application maintenance mode still needs that mode lifted *after* the old
version is restored, not while the broken one is still live.

The StageSet-level `spec.onRollback` list runs best-effort **after** a rollback
has restored the previous revision — both the whole-run
[`rollbackOnFailure`](/gating/rollback/) rollback and a promotion gate's
single-stage `onFailure: Rollback` revert. The actions run against the restored
state, under `spec.serviceAccountName`, and use the same six operation types as
stage actions.

Unlike stage actions, `onRollback` is **not** gated by the per-revision action
ledger — it fires on *every* rollback, so a cleanup step like lifting a
maintenance mode always runs even if the same revision is rolled back repeatedly.
A failure only emits a Warning event; it never blocks the rollback report.

```yaml
spec:
  rollbackOnFailure: true
  serviceAccountName: deployer
  onRollback:
    - name: disable-maintenance-mode
      timeout: 5m
      job:
        sourceRef:
          name: moodle-maintenance-off   # a Job that runs `php admin/cli/maintenance.php --disable`
  stages:
    - name: moodle
      sourceRef:
        name: moodle
      actions:
        pre:
          - name: enable-maintenance-mode
            job:
              sourceRef:
                name: moodle-maintenance-on
```

If the upgrade of the `moodle` stage fails after maintenance mode was switched on,
`rollbackOnFailure` restores the previous manifests and then `onRollback` runs the
`disable-maintenance-mode` job — so the site comes back on the old version instead
of being stranded in maintenance mode. Action `name`s must be unique within the
`onRollback` list.
