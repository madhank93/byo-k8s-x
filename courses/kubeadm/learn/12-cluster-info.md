---
title: Publish signed cluster-info
concepts: [cluster-info, kube-public, anonymous access, detached JWS]
---

## Core concept

A joining node knows the API server's address and a token. It does not know
the CA, so it cannot check it is talking to the real API server — and if it
is not, it is about to hand its token to an attacker. kubeadm solves this
with a public, signed document.

`init` writes ConfigMap `cluster-info` in `kube-public` holding one key,
`kubeconfig`: a kubeconfig with a single cluster entry, the server and
`certificate-authority-data`, and no users. A Role
`kubeadm:bootstrap-signer-clusterinfo` allowing `get` on that one ConfigMap,
bound to user `system:anonymous`, lets anyone read it.

Then the controller manager's `bootstrapsigner` controller adds a key
`jws-kubeconfig-<token-id>` for every token with
`usage-bootstrap-signing: "true"`: a detached JWS,

```
base64url(header) . . base64url(HMAC-SHA256(secret, base64url(header) "." base64url(kubeconfig)))
```

where `secret` is the token's sixteen-character secret. A node holding the
token can check the signature, which only someone who knows the secret could
have produced. `bootstrapsigner` and `tokencleaner` (which deletes expired
token Secrets) are off by default; turn them on with
`--controllers=*,bootstrapsigner,tokencleaner`.

This stage: the ConfigMap, the Role and RoleBinding, and the controller
flag. `init` runs more than once, so writing the ConfigMap must replace one
that is already there.

## Go APIs

- `PUT /api/v1/namespaces/kube-public/configmaps/cluster-info`, falling back
  to a `POST` when it answers 404.

## Hints

<details><summary>Nudge</summary>

`resourceNames: [cluster-info]` in the Role's rule is what stops anonymous
users reading every other ConfigMap in `kube-public`.
</details>

<details><summary>Approach</summary>

Render the cluster-info kubeconfig the same way as the others, minus the
user and context. The node in the next stage parses exactly this text, and
the signature is over these exact bytes.
</details>

## Further reading

- [Bootstrap tokens: ConfigMap signing](https://kubernetes.io/docs/reference/access-authn-authz/bootstrap-tokens/#configmap-signing)
- [RFC 7515 appendix F: detached content](https://datatracker.ietf.org/doc/html/rfc7515#appendix-F)
