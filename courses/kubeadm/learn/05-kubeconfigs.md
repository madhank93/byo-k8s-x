---
title: A kubeconfig for every component
concepts: [kubeconfig, system:masters, RBAC groups, embedded credentials]
---

## Core concept

Every component that talks to the API server — and every human — gets a
kubeconfig: the server's URL, the CA to check it with, and a client
certificate for one identity. kubeadm writes four:

| file | user (CN) | group (O) |
|---|---|---|
| `admin.conf` | `kubernetes-admin` | `kubeadm:cluster-admins` |
| `super-admin.conf` | `kubernetes-super-admin` | `system:masters` |
| `controller-manager.conf` | `system:kube-controller-manager` | — |
| `scheduler.conf` | `system:kube-scheduler` | — |

`system:masters` is wired into the API server: its members skip
authorization entirely, and no RBAC change can take that away. Until 1.29
`admin.conf` was in it, which meant a leaked admin.conf could only be revoked
by replacing the CA. Now `admin.conf` is in an ordinary group that RBAC binds
to `cluster-admin`, and `super-admin.conf` is the break-glass credential.

The controller manager and scheduler need no group: the API server ships
ClusterRoles bound to those exact user names.

This stage: the four files in `DIR`, each `0600`, each pointing at
`https://ADVERTISE:6443`, with `certificate-authority-data` the cluster CA
and the client certificate and key embedded as data.

## Go APIs

- `base64.StdEncoding` for the `*-data` fields.
- A kubeconfig is small enough to render with `fmt.Sprintf`; YAML is a
  superset of JSON, so `encoding/json` output is a valid one too.
- `net.JoinHostPort` so an IPv6 address gets its brackets.

## Hints

<details><summary>Nudge</summary>

Keep an existing kubeconfig only if it embeds the current CA. A kubeconfig
for a CA that has since been replaced is worse than none.
</details>

<details><summary>Approach</summary>

One function per file is four copies of the same code; a table of
`{file, cn, org}` and a loop is the whole stage.
</details>

## Further reading

- [Organizing cluster access using kubeconfig files](https://kubernetes.io/docs/concepts/configuration/organize-cluster-access-kubeconfig/)
- [kubeadm: admin.conf and super-admin.conf](https://kubernetes.io/docs/reference/setup-tools/kubeadm/implementation-details/#generate-kubeconfig-files-for-control-plane-components)
- [Default roles and role bindings](https://kubernetes.io/docs/reference/access-authn-authz/rbac/#default-roles-and-role-bindings)
