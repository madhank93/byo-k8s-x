---
title: Let a new node get its certificate
concepts: [CertificateSigningRequest, CSR auto-approval, cluster signing, RBAC]
---

## Core concept

A bootstrap token is a weak credential — sixteen characters that might be
pasted into a chat — so it buys exactly one thing: the right to ask for a
real certificate. The node generates a key, sends a
CertificateSigningRequest for user `system:node:<name>` in group
`system:nodes`, and waits. Three pieces, all made by `init`, let that
happen without a human:

| ClusterRoleBinding | ClusterRole | to group |
|---|---|---|
| `kubeadm:kubelet-bootstrap` | `system:node-bootstrapper` (create CSRs) | `system:bootstrappers:kubeadm:default-node-token` |
| `kubeadm:node-autoapprove-bootstrap` | `system:certificates.k8s.io:certificatesigningrequests:nodeclient` | same |
| `kubeadm:node-autoapprove-certificate-rotation` | `system:certificates.k8s.io:certificatesigningrequests:selfnodeclient` | `system:nodes` |

The controller manager's `csrapproving` controller approves a kubelet client
CSR only if the requester could `create` on that `nodeclient` (or
`selfnodeclient`, for renewing its own) subresource — the second and third
bindings are how you say yes in advance. Its `csrsigning` controller then
signs approved CSRs, but only with a CA it was given:
`--cluster-signing-cert-file` and `--cluster-signing-key-file`, the cluster
CA.

None of the bindings grant anything else. A bootstrap token that can read
Secrets is a cluster anyone with the token owns.

This stage: the three bindings in `init`, and the controller manager's
signing flags. The tester files a CSR as a fresh token and expects it
approved and signed by `pki/ca.crt`.

## Hints

<details><summary>Nudge</summary>

Turn the cluster-admins binding into a table of `{name, role, group}` and
loop, as with the kubeconfigs.
</details>

<details><summary>Approach</summary>

Approved but no certificate means the signer has no CA. Not approved means
the approver did not find the binding: check the group name character by
character — it is long, and it has to match the token's
`auth-extra-groups` exactly.
</details>

## Further reading

- [TLS bootstrapping](https://kubernetes.io/docs/reference/access-authn-authz/kubelet-tls-bootstrapping/)
- [Certificate signing requests](https://kubernetes.io/docs/reference/access-authn-authz/certificate-signing-requests/)
- [kubeadm: bootstrap token RBAC](https://kubernetes.io/docs/reference/setup-tools/kubeadm/implementation-details/#configure-tls-bootstrapping-for-node-joining)
