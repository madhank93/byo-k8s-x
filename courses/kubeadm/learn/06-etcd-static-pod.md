---
title: Run etcd as a static pod
concepts: [static pods, etcd, mutual TLS, hostPath]
---

## Core concept

The kubelet watches a directory — its `staticPodPath`, here
`/etc/kubernetes/manifests` — and runs every pod manifest it finds there, with
no API server involved. Write a file and a pod starts; rewrite it and the pod
is replaced; delete it and the pod stops. That is how a control plane starts
itself: the first thing it needs, etcd, comes from a file.

etcd holds every object in the cluster, Secrets included, so it gets a CA of
its own and speaks only mutual TLS:

| file | CN | usages | signed by |
|---|---|---|---|
| `pki/etcd/ca` | `etcd-ca` | CA | itself |
| `pki/etcd/server` | node name | server + client | etcd-ca |
| `pki/etcd/peer` | node name | server + client | etcd-ca |
| `pki/etcd/healthcheck-client` | `kube-etcd-healthcheck-client` | client | etcd-ca |
| `pki/apiserver-etcd-client` | `kube-apiserver-etcd-client` | client | etcd-ca |

The server and peer certificates name `localhost`, the node, `127.0.0.1`,
`::1` and the advertise address. The pod:

- `hostNetwork: true` — etcd listens on the node's own ports, 2379 for
  clients (on `127.0.0.1` and the advertise address) and 2380 for peers.
- `--client-cert-auth=true` and `--trusted-ca-file` set to etcd-ca, so only
  a certificate etcd-ca signed gets in. (Setting `--trusted-ca-file` alone
  already turns client authentication on.)
- `--data-dir` on a `hostPath` volume under `DIR` (kubeadm's default is
  `/var/lib/etcd`; here everything init writes stays under `--dir`). A
  container's own filesystem goes away with it; the kubelet restarting etcd
  must not mean an empty cluster.
- `imagePullPolicy: IfNotPresent` and `--etcd-image` as given: the image is on
  the node already.

This stage: those certificates, and `MANIFEST_DIR/etcd.yaml` such that the
tester can reach `https://127.0.0.1:2379/health` and
`https://ADVERTISE:2379/health` with the health-check client.

## Go APIs

- A pod is easiest built as `map[string]any` and written with
  `json.MarshalIndent`; the kubelet reads JSON manifests as readily as YAML.
- `os.Rename` from a dot-file in the same directory: the kubelet ignores
  hidden files, and a rename means it never reads half a manifest.

## Hints

<details><summary>Nudge</summary>

When nothing starts, ask the node: `docker exec byok8s-worker3 crictl ps -a`
lists what the kubelet tried, `crictl logs ID` says why it stopped, and
`journalctl -u kubelet` shows a manifest it could not parse.
</details>

<details><summary>Approach</summary>

Write a `writeStaticPod(name, image, command, paths)` helper that mounts each
path from the node at the same path in the container. Then every flag can
name a file by the path your program wrote it at, and the next three
components are one call each.
</details>

## Further reading

- [Create static pods](https://kubernetes.io/docs/tasks/configure-pod-container/static-pod/)
- [etcd transport security](https://etcd.io/docs/v3.6/op-guide/security/)
- [kubeadm: etcd static pod](https://kubernetes.io/docs/reference/setup-tools/kubeadm/implementation-details/#generate-static-pod-manifest-for-local-etcd)
