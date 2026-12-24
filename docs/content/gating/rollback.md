---
title: Rollback
description: Restore the last good artifact revision when a run fails.
tags: [rollback, stages, versioning]
---

When a run fails, the controller can restore the last successfully-applied artifact
revisions instead of leaving you on a broken release. Rollback is opt-in and needs
somewhere to keep prior revisions.

## Enabling it

```yaml
spec:
  rollbackOnFailure: true
  stages:
    - name: app
      sourceRef:
        name: my-app
```

On a failed run the controller restores each stage's last-good artifact revision,
best-effort, and emits a `RolledBack` event. The coordinates it restores from are
recorded in `status.lastAppliedSnapshot`.

A rollback also deletes the objects the failed revision added that the last-good
revision does not contain. It keeps an object the failed revision moved between
stages, skips stages with `prune: false` and objects annotated
`stages.metio.wtf/prune=disabled`, and deletes under each stage's own
ServiceAccount. A rollback that stops part-way keeps those objects in the stage
inventory, so the next reconcile prunes them. Objects a stage applied before it
failed mid-apply are never recorded and stay in place.

## Cleaning up after a rollback

Restoring the manifests is not always enough. A failed upgrade may have left
external state behind — an application maintenance mode switched on by a pre-apply
job, a feature flag, an external load balancer drained. Restoring the old manifests
does not undo that, and a stage's `actions.onFailure` runs at the *moment* of
failure, before the rollback — too early to clean up against the restored version.

The StageSet-level `spec.onRollback` list runs best-effort **after** the rollback
has restored the previous manifests, against the restored state:

```yaml
spec:
  rollbackOnFailure: true
  serviceAccountName: deployer
  onRollback:
    - name: disable-maintenance-mode
      job:
        sourceRef:
          name: moodle-maintenance-off   # runs `php admin/cli/maintenance.php --disable`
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

If the `moodle` upgrade fails after maintenance mode was switched on, the previous
manifests are restored and then the `disable-maintenance-mode` job runs — so the
site comes back on the old version instead of being stranded in maintenance mode.
`onRollback` is **not** gated by the per-revision action ledger, so it fires on
every rollback (including a repeated rollback to the same revision), and it also
runs after a promotion gate's single-stage `onFailure: Rollback` revert. See
[post-rollback cleanup](/defining-a-release/actions/#post-rollback-cleanup-onrollback).

## The rollback store

Rollback needs the prior revision to still be fetchable, so the controller keeps a
copy in a **rollback store**. Configure one on the controller (cluster-wide), via
either a shared filesystem or S3:

```text
# filesystem (an RWX PersistentVolumeClaim)
--rollback-store-path=/var/lib/stageset/rollback

# or S3-compatible object storage
--rollback-store-s3-endpoint=s3.example.com
--rollback-store-s3-bucket=stageset-rollback
```

The two are mutually exclusive. With no store configured, rollback can only use a
prior revision the producer itself still retains; a dedicated store makes rollback
reliable across producer pruning.

The controller writes a run's rendered output to the store only once every stage of
the run has applied and verified. A rollback therefore restores the render of the last
successful run, even when the failed run used the same artifact revision with different
patches or substitution values.

### Bring your own Secret

The chart never bakes credentials into a rendered Secret. It references a Secret
you provide by name (`rollbackStore.s3.existingSecret`) and consumes it via
`envFrom`, so its keys are read as environment variables: `AWS_ACCESS_KEY_ID`,
`AWS_SECRET_ACCESS_KEY`, and the optional `AWS_SESSION_TOKEN`. The Secret's
provenance is yours to choose.

Any of these can produce that Secret, and the chart works with all of them
unchanged — point the tool at the same name the chart references:

- **External Secrets Operator** — an `ExternalSecret` that syncs from Vault, AWS
  Secrets Manager, GCP Secret Manager, or Azure Key Vault into a Secret of that
  name.
- **Sealed Secrets** — a `SealedSecret` that the controller decrypts in-cluster.
- **Vault Agent / CSI** — a Secret materialized from Vault.
- **SOPS** — a Secret decrypted by your GitOps tooling at apply time.
- **`kubectl create secret`** — a plain hand-managed Secret.

This is why the chart ships no native `ExternalSecret` resource: the reference seam
already integrates with every secret backend, without coupling the chart to one
operator's CRDs.

On the cloud, **IAM/IRSA** — leaving `existingSecret` unset so the credentials are
discovered from the pod's ServiceAccount — avoids a stored secret entirely and is
preferred where available.

A minimal External Secrets example whose `target.name` matches the referenced
Secret and whose keys are the ones the controller expects:

```yaml
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: stageset-rollback-s3
spec:
  refreshInterval: 1h
  secretStoreRef:
    name: vault
    kind: SecretStore
  target:
    name: stageset-rollback-credentials # = rollbackStore.s3.existingSecret
  data:
    - secretKey: AWS_ACCESS_KEY_ID
      remoteRef:
        key: stageset/rollback-s3
        property: access_key_id
    - secretKey: AWS_SECRET_ACCESS_KEY
      remoteRef:
        key: stageset/rollback-s3
        property: secret_access_key
```

For the full chart values, see the [Helm values](/reference/helm-values/)
reference.

### Encryption at rest

The store keeps each stage's rendered output, which includes any `Secret`'s data —
including [SOPS](https://github.com/getsops/sops)-decrypted values (see
[secrets encryption](/security/encryption/)). Treat it as sensitive and keep it
encrypted at rest:

- **S3** encrypts by default. `--rollback-store-s3-sse` (chart:
  `rollbackStore.s3.sse`) is `s3` (SSE-S3) out of the box; set `kms` with
  `rollbackStore.s3.sseKmsKeyId` for SSE-KMS, or `none` only for a backend that
  cannot honor an SSE header. A rejected SSE write is non-fatal — it warns via a
  `RollbackStoreFailed` event and skips the store write; the rollout still
  succeeds.
- **Filesystem** can't encrypt itself — back the PVC with an **encrypted volume**
  (an encrypted `StorageClass`, LUKS, or cloud-disk encryption). The controller
  logs a reminder at startup when the file store is enabled.

If a restore can't proceed because the previous revision is gone, the run fails
with the `PreviousRevisionUnavailable` reason (see its
[runbook](/runbooks/previousrevisionunavailable/)), and a store problem surfaces as
a `RollbackStoreFailed` event.
