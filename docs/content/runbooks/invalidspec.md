---
title: InvalidSpec
description: The StageSet spec is invalid; the Message names the offending field or action.
tags: [runbooks, troubleshooting, api]
---

## Symptom

`READY=False`, `REASON=InvalidSpec`. The Message names the offending field or action. Terminal: the controller does not requeue until the spec changes.

## Cause

The spec failed validation that the CRD schema cannot express cheaply, normally one of:

- an **action sets zero or more than one verb** — each action must set exactly one of `patch`, `http`, `wait`, `job`, `delete`, `apply` (see [actions](/defining-a-release/actions/));
- a **`wait` action has nothing valid to wait for** — it sets neither `duration` nor `expr`, sets an `expr` without a `target`, its `expr` does not compile, or its `expr` has a known type other than boolean (see [wait](/defining-a-release/actions/#wait));
- a **`wait.expr` exceeds a limit** — 512 bytes or 16 levels of nesting, as the CEL parser counts them, per expression, or 16 KiB of `wait.expr` text across the `actions` and `down` of all migrations in `spec.migrations`;
- **`spec.migrations` without `spec.version`**, or a migration anchored to a stage name that does not exist (see [versioned migrations](/gating/versioned-migrations/));
- **`spec.version` does not name exactly one source** — set one of `value`, `fromObject`, or `fromArtifact`;
- **`spec.decryption.provider` is not `sops`**, or a `secretRef` is given without a `name` (see [encryption](/security/encryption/));
- an **invalid update window** — a malformed `schedule`, `duration`, or `timeZone` (see [update windows](/gating/update-windows/)).

The admission webhook normally rejects these at write time; seeing this on the object means the webhook was bypassed or disabled, or the object was stored before a release that checks more, and the reconciler caught it.

## Diagnosis

```shell
kubectl --namespace <namespace> describe stageset <name>
```

Read the Message — it names the stage, action, or field.

## Remediation

Fix the spec per the Message:

- give each action exactly one verb;
- give each `wait` a `duration`, an `expr` with a `target`, or both, and correct an `expr` that does not compile to a boolean;
- shorten or flatten a `wait.expr` that is too long or nested too deeply; conditions joined by `&&` can be split into several waits, which then check one after the other instead of at the same moment (see [wait](/defining-a-release/actions/#wait));
- shorten the expressions of a ladder that exceeds its limit;
- set `spec.version` (to one of `value`/`fromObject`/`fromArtifact`) whenever `spec.migrations` is present, and anchor each migration to a real stage;
- set exactly one `spec.version` source;
- use `provider: sops` for `spec.decryption`, with a named `secretRef` when one is given;
- correct any malformed update window (`schedule`, `duration`, `timeZone`).

If the webhook should have caught this, confirm the `ValidatingWebhookConfiguration` is installed and its service is reachable.
