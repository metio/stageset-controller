---
title: PruneFailed
description: Every stage applied and verified, but deleting the objects that fell out of the render, or tearing down a stage removed from the spec, failed.
tags: [runbooks, stages, pruning, troubleshooting]
---

## Symptom

`READY=False`, `REASON=PruneFailed`. The Message names the stage whose prune or
teardown failed and the apiserver error:

```text
Message: prune of stage "server" failed: configmaps "legacy-settings" is forbidden: ...
```

A Warning Event with the same reason and message is recorded on the StageSet.

## Cause

After every stage applies and verifies, the controller deletes the objects the
new render no longer contains and tears down stages removed from the spec, in
reverse recorded order. That delete was refused: most often the stage's
ServiceAccount (`stages[].serviceAccountName`, else `spec.serviceAccountName`)
lacks the `delete` verb for the object's kind, an admission webhook rejected the
delete, or the target cluster was unreachable.

The pass's migrations and actions had already run when the prune failed. Their
ledgers are written to status together with this condition, so the retry does
not run them a second time, and `status.version` and
`status.lastAppliedRevisions` keep their previous values until a pass completes.

The stage's `StageInventory` already records the new render, so the retry does
not attempt the failed delete again: it completes the run and reports
`Succeeded`. The objects that could not be deleted stay on the cluster, still
carrying the StageSet's owner labels.

## Diagnosis

```shell
kubectl --namespace <namespace> describe stageset <name>
kubectl --namespace <namespace> get events --field-selector reason=PruneFailed
kubectl --namespace stageset-system logs deploy/stageset-controller --tail=200

# Objects still labelled for the stage:
kubectl get <kind> --all-namespaces \
  --selector stages.metio.wtf/name=<name>,stages.metio.wtf/namespace=<namespace>,stages.metio.wtf/stage=<stage>
```

Compare the labelled objects with the stage's current `StageInventory`; an
object the inventory no longer lists is one the failed prune left behind.

## Remediation

- **Forbidden** — grant the stage's ServiceAccount `delete` on the kind the
  Message names. See [RBACDenied](/runbooks/rbacdenied/) for how the controller
  impersonates it.
- **Admission webhook** — fix or exempt the webhook that rejected the delete.
- **Unreachable target** — restore connectivity to the cluster named by
  `spec.kubeConfig`.

Then delete the objects the failed prune left behind, or annotate them with
`stages.metio.wtf/prune=disabled` and hand them to whoever owns them now.
