---
title: Mint a bootstrap token
concepts: [bootstrap tokens, Secrets, token authentication, expiry]
---

## Core concept

A node joining the cluster has nothing — no certificate, no kubeconfig. It
gets a short, typable credential instead: a **bootstrap token**,
`abcdef.0123456789abcdef`. The six characters before the dot are the token's
id, which is public; the sixteen after are its secret.

The API server authenticates bearer tokens of that shape by looking up a
Secret in `kube-system` named `bootstrap-token-<id>`, of type
`bootstrap.kubernetes.io/token`:

```yaml
stringData:
  token-id: abcdef
  token-secret: 0123456789abcdef
  expiration: "2026-11-30T12:00:00Z"
  usage-bootstrap-authentication: "true"
  usage-bootstrap-signing: "true"
  auth-extra-groups: system:bootstrappers:kubeadm:default-node-token
```

A matching request is user `system:bootstrap:<id>`, in `system:bootstrappers`
plus the extra groups. Only if `--enable-bootstrap-token-auth=true` is on the
API server — add it to its manifest. An expiration in the past means the
token no longer authenticates.

This stage: `token create --dir DIR [--ttl DURATION] [--token TOKEN]` creates
the Secret as `admin.conf` and prints the token. `--ttl` defaults to `24h`;
`--token` uses the given token instead of a random one, and a token not of
the form `[a-z0-9]{6}.[a-z0-9]{16}` is an error.

## Go APIs

- `crypto/rand` and an alphabet of `a-z0-9`.
- `time.Now().Add(ttl).UTC().Format(time.RFC3339)`.
- The `api` client from the API server stage, as `admin.conf`.

## Hints

<details><summary>Nudge</summary>

Post the Secret's fields under `stringData` and the API server base64-encodes
them into `data` for you. Nothing reads `stringData` back; it is write-only.
</details>

## Further reading

- [Authenticating with bootstrap tokens](https://kubernetes.io/docs/reference/access-authn-authz/bootstrap-tokens/)
- [kubeadm token](https://kubernetes.io/docs/reference/setup-tools/kubeadm/kubeadm-token/)
