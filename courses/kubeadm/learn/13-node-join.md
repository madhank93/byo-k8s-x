---
title: Join a node
concepts: [TLS bootstrapping, CA pinning, Node authorizer, NodeRestriction]
---

## Core concept

`join` is the other side of the last three stages, and the order matters:

1. **Fetch cluster-info without trusting the server.** There is no CA yet,
   so the TLS connection is unverified; anything it returns is untrusted.
2. **Check the signature** `jws-kubeconfig-<id>` with the token's secret. A
   server that does not know the secret cannot produce it.
3. **Check the pin.** `--discovery-token-ca-cert-hash sha256:<hex>` is the
   SHA-256 of the CA certificate's *SubjectPublicKeyInfo* — the public key,
   not the whole certificate, so it survives a CA re-issued with the same
   key. A CA that does not match is refused, whatever the signature says.
4. Only now **trust the CA**, and call the API server properly, the token as
   a bearer token.
5. **File a CSR** for `system:node:<name>` in `system:nodes`, signer
   `kubernetes.io/kube-apiserver-client-kubelet`, usages
   `digital signature` and `client auth`; poll until
   `status.certificate` is set.
6. **Write `DIR/kubelet.conf`** with that certificate and the key you
   generated, which never left the node.

A node is a powerful identity, so the API server narrows it: add `Node` to
`--authorization-mode` (`Node,RBAC`) and `NodeRestriction` to
`--enable-admission-plugins`. Together they let a kubelet modify its own Node
object and the pods bound to it, and nothing that belongs to another node.

This stage:

```
app join --dir DIR --node-name NAME --server HOST:PORT \
  --token TOKEN --discovery-token-ca-cert-hash sha256:HEX
```

exits 1 for a wrong pin or a signature that does not verify, writing nothing.

## Go APIs

- `tls.Config{InsecureSkipVerify: true}` for step 1 only.
- `crypto/hmac` and `hmac.Equal` — never `bytes.Equal` for a MAC.
- `sha256.Sum256(cert.RawSubjectPublicKeyInfo)`.
- `x509.CreateCertificateRequest`; a `[]byte` field marshals to base64 in
  JSON, which is what the API wants for `spec.request`.

## Hints

<details><summary>Nudge</summary>

The JWS header is the part before `..`. Sign exactly
`header + "." + base64url(kubeconfig)` — unpadded base64url, both halves.
</details>

<details><summary>Approach</summary>

A `http.RoundTripper` that sets `Authorization: Bearer TOKEN` and wraps a
transport with the pinned CA turns the `api` client from earlier stages into
the bootstrap client.
</details>

<details><summary>Implementation</summary>

Return the CA PEM and server from a `discover` function and do nothing else
until it succeeds; everything after it may assume the cluster is genuine.
</details>

## Further reading

- [kubeadm join: discovery](https://kubernetes.io/docs/reference/setup-tools/kubeadm/kubeadm-join/#join-workflow)
- [Node authorization](https://kubernetes.io/docs/reference/access-authn-authz/node/)
- [TLS bootstrapping](https://kubernetes.io/docs/reference/access-authn-authz/kubelet-tls-bootstrapping/)
