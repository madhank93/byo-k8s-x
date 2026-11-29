---
title: The service account signing key
concepts: [service account tokens, JWT, key pair]
---

## Core concept

Service account tokens are JWTs the API server signs itself. It signs with a
private key and verifies with the public half, and there is no certificate
involved — nothing chains to this key, so it is a bare pair: `pki/sa.key`
and `pki/sa.pub`.

Two things make it different from the CA:

- The controller manager signs with it too (for legacy token Secrets), so
  both components mount it.
- Rotating it is disruptive: every token already handed to a pod stops
  verifying. A second `init` must keep it.

`sa.pub` is a PEM `PUBLIC KEY` block, PKIX-encoded, not a certificate.

## Go APIs

- `x509.MarshalPKIXPublicKey(key.Public())`.

## Hints

<details><summary>Nudge</summary>

Check for `sa.key` before generating; if it exists, there is nothing to do.
</details>

## Further reading

- [Service account tokens](https://kubernetes.io/docs/reference/access-authn-authz/service-accounts-admin/)
- [RFC 7519: JSON Web Token](https://datatracker.ietf.org/doc/html/rfc7519)
