---
title: Image verification
description: Gate a rollout on container image signatures — cluster ImageVerificationPolicies verify each image with cosign keyless identity and pin it to its digest before a stage applies it.
tags: [security, supply-chain, images, cosign, sigstore]
---

Require every container image a rollout deploys to be signed before it reaches the
cluster. You write a cluster-scoped `ImageVerificationPolicy` that names the images it
governs and the identities allowed to sign them; the controller verifies each image a
stage or a `job`/`apply` [action](/defining-a-release/actions/) renders and holds the
stage if any image fails — nothing unverified is applied.

Verification is owned by the platform, not the tenant: a `StageSet` author deploys
without declaring any signing configuration, and the policies that gate their images
live in one cluster-scoped resource an administrator controls.

## Write a policy

```yaml
apiVersion: stages.metio.wtf/v1
kind: ImageVerificationPolicy
metadata:
  name: acme-images
spec:
  images:
    - "ghcr.io/acme/**"
  authorities:
    - keyless:
        issuer: https://token.actions.githubusercontent.com
        subjectRegExp: ^https://github\.com/acme/.+/\.github/workflows/release\.yml@refs/heads/main$
```

Every image whose repository matches an `images` glob is governed by the policy. A
governed image must carry a Sigstore signature from **at least one** listed authority.
The globs match the ref without its tag or digest: `*` spans one path segment, `**`
spans any number, so `ghcr.io/acme/**` covers `ghcr.io/acme/api` and
`ghcr.io/acme/team/worker` alike.

An authority is one accepted signer — set exactly one of `keyless` or `key`:

- **keyless** — the Fulcio certificate a [cosign](https://docs.sigstore.dev/) keyless
  signature carries. Match the OIDC issuer with `issuer` (exact) or `issuerRegExp`, and
  the certificate subject with `subject` (exact) or `subjectRegExp`; set exactly one
  form of each.
- **key** — a cosign public key, carried inline. The key is public, so it lives in the
  policy itself — no Secret, and the controller needs no secret-read privilege:

  ```yaml
  spec:
    images:
      - "registry.internal/**"
    authorities:
      - key:
          publicKey: |
            -----BEGIN PUBLIC KEY-----
            MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE…
            -----END PUBLIC KEY-----
  ```

  Paste the contents of the `cosign.pub` produced by `cosign generate-key-pair`. A
  key signature is verified against the current time — the key does not expire, so
  trust rests on the signature over the digest, as with `cosign verify --key`.

## How a stage is gated

Between rendering a stage's objects and applying them, the controller:

1. Extracts every container image from the rendered pod specs (`Pod`, `Deployment`,
   `StatefulSet`, `DaemonSet`, `ReplicaSet`, `Job`, `CronJob`).
2. Selects the policies whose globs match each image.
3. Resolves the image to its digest, fetches the Sigstore bundle cosign attaches as an
   OCI referrer, and verifies the signature against the policy's authorities and the
   resolved digest.
4. Rewrites the image in the manifest to `repository@sha256:…` — the exact digest it
   verified — so a tag cannot be swapped between the check and the apply.

If any governed image fails, the stage is held with `Ready=False` and reason
`ImageUnverified`, and later stages never run. See the
[ImageUnverified runbook](/runbooks/imageunverified/) for the remediation steps.

`stagesetctl diff` and `stagesetctl apply` run the same gate on the machine they run on, with the same
`--require-image-verification`, `--image-verification-trusted-root` and
`--image-verification-insecure-registry` flags, so a preview shows the pinned image and a
break-glass apply never writes an unverified tag.

## How actions are gated

`job` and `apply` actions pass the same gate before any of their objects is created,
wherever they run: `pre`, `post` and `onFailure` actions, `up` and `down` migration
actions, and `spec.onRollback`. A verified image is pinned to its digest, and
`--require-image-verification` covers action images too.

An action whose image fails holds the stage under `ImageUnverified`, and the action's
`retries` do not apply. `onFailure` and `onRollback` actions are best-effort: a refused
one creates nothing and is reported in a `Warning` event.

`patch` actions are not inspected, so a patch that rewrites an image field is not
verified.

## Sign images so they verify

Images must carry a **new-format** Sigstore bundle, which cosign attaches to the image
as an OCI referrer:

```shell
cosign sign --new-bundle-format ghcr.io/acme/api@sha256:…
```

An image without a bundle cannot be verified. Mirror and re-sign a third-party image
into your own registry, or exempt it with a `skip` glob:

```yaml
spec:
  images:
    - "ghcr.io/acme/**"
  skip:
    - "ghcr.io/acme/vendored/**"   # audited: a base image that cannot carry a bundle
  authorities:
    - keyless:
        issuer: https://token.actions.githubusercontent.com
        subjectRegExp: ^https://github\.com/acme/.+$
```

A skipped image is recorded, never silently passed.

`skip` exempts an image from **this policy's** authorities only. Policies are
cluster-scoped and several may cover the same image; another policy that names it
under `images` without skipping it still verifies it, so a narrow exemption cannot
disarm someone else's enforcement. An image every matching policy skips is exempt,
and stays exempt under `--require-image-verification` — the exemption is a
deliberate statement, not the oversight that flag exists to catch.

## Deny images no policy governs

By default an image that matches no policy applies unchanged — verification covers
only what a policy names. Pass `--require-image-verification` to the controller to flip
that to deny-by-default: an image no policy governs holds its stage under
`ImageUnverified`, so a new registry cannot ship unverified because a policy for it was
forgotten.

## Break glass

A genuine emergency — a broken signing pipeline blocking a critical fix — can bypass
the gate for one reconcile by annotating the `StageSet`:

```shell
kubectl annotate stageset acme stages.metio.wtf/skip-image-verification="pipeline outage, INC-1234"
```

The bypass covers the stages and the actions of that reconcile, and records a
`Warning` event naming the reason for each of them. It is an operator action; a
tenant editing their own `StageSet` should not hold this power.

## Air-gapped clusters

The controller loads the public Sigstore trusted root over TUF on first use. In a
cluster without egress, point it at an offline trusted-root bundle:

```text
--image-verification-trusted-root=/etc/sigstore/trusted_root.json
```

An on-prem registry served over plain HTTP (no TLS) is fetched over HTTPS by default
and fails the handshake. List each such registry so its verification fetches use HTTP;
repeat the flag per registry:

```text
--image-verification-insecure-registry=registry.internal:5000
```

This governs only the verifier's bundle fetch, not the kubelet's image pulls.

## Constraints

A `requireAttestations` entry is rejected by the [admission webhook](/security/admission-webhook/):
signature verification is enforced, attestation-predicate verification is not, so a
policy never advertises a guarantee the controller does not keep.
