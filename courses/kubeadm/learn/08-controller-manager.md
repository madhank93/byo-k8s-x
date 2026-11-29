---
title: Run the controller manager
concepts: [kube-controller-manager, leader election, service account credentials]
---

## Core concept

The controller manager is every built-in control loop in one binary: the one
that turns Deployments into ReplicaSets and ReplicaSets into pods, the one
that gives each namespace a `default` ServiceAccount, the one that publishes
the CA into every namespace as ConfigMap `kube-root-ca.crt`, and thirty more.

Its flags are mostly about who it is and what it trusts:

- `--kubeconfig`, `--authentication-kubeconfig`, `--authorization-kubeconfig`
  — all `controller-manager.conf`. The second and third are for checking
  requests to its own `/metrics` and `/healthz`.
- `--client-ca-file` and `--requestheader-client-ca-file` — the cluster CA
  and the front-proxy CA, for those same requests.
- `--root-ca-file` — the CA that goes into `kube-root-ca.crt`, so pods can
  verify the API server.
- `--service-account-private-key-file` — `sa.key`.
- `--use-service-account-credentials` — run each controller as its own
  ServiceAccount in `kube-system` (`replicaset-controller`,
  `deployment-controller`, …) rather than all as
  `system:kube-controller-manager`. RBAC can then grant each only what it
  needs, and the audit log says which loop did what.
- `--leader-elect` and `--bind-address=127.0.0.1`.

Leader election is a Lease in `kube-system` named after the component; with
several control-plane nodes, only the holder runs the loops.

This stage: `MANIFEST_DIR/kube-controller-manager.yaml`. The tester waits for
the Lease, makes a namespace, and expects its ServiceAccount, its CA
ConfigMap, and a Deployment's pods.

## Go APIs

- The `writeStaticPod` helper from etcd; this stage is one more call.

## Hints

<details><summary>Nudge</summary>

A static pod sees only the paths you mount. The kubeconfig is a file, not a
directory: mount the file itself, at the path the flags name.
</details>

## Further reading

- [kube-controller-manager reference](https://kubernetes.io/docs/reference/command-line-tools-reference/kube-controller-manager/)
- [Leases](https://kubernetes.io/docs/concepts/architecture/leases/)
- [Controller roles](https://kubernetes.io/docs/reference/access-authn-authz/rbac/#controller-roles)
