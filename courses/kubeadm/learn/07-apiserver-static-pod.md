---
title: Run the API server
concepts: [kube-apiserver flags, RBAC bootstrap, request header authentication]
---

## Core concept

The API server is one more static pod, and nearly every certificate so far
is one of its flags:

| flag | file |
|---|---|
| `--tls-cert-file`, `--tls-private-key-file` | `apiserver.crt/.key` |
| `--client-ca-file` | `ca.crt` — which client certificates are users |
| `--etcd-servers`, `--etcd-cafile`, `--etcd-certfile`, `--etcd-keyfile` | `https://127.0.0.1:2379`, etcd's CA, `apiserver-etcd-client` |
| `--kubelet-client-certificate`, `--kubelet-client-key` | `apiserver-kubelet-client` |
| `--service-account-key-file`, `--service-account-signing-key-file` | `sa.pub`, `sa.key` |
| `--proxy-client-cert-file`, `--proxy-client-key-file` | `front-proxy-client` |
| `--requestheader-client-ca-file` | `front-proxy-ca.crt` |

plus `--advertise-address`, `--secure-port=6443`, `--service-cluster-ip-range`,
`--service-account-issuer`, `--authorization-mode=RBAC`, and the request
header names: `--requestheader-allowed-names=front-proxy-client`,
`--requestheader-username-headers=X-Remote-User`,
`--requestheader-group-headers=X-Remote-Group`,
`--requestheader-extra-headers-prefix=X-Remote-Extra-`.

Then one thing only a running API server can do. `admin.conf` is in group
`kubeadm:cluster-admins`, which means nothing until a ClusterRoleBinding
binds it to `cluster-admin`. Creating that binding needs an identity that is
already authorized — `super-admin.conf`, whose `system:masters` group
bypasses RBAC. So `init` waits for `/readyz`, then posts the binding as
super-admin. A binding that already exists (409) is not an error.

This stage: `MANIFEST_DIR/kube-apiserver.yaml`, and `init` returning only once
the API server is ready and the binding is in place.

## Go APIs

- `tls.X509KeyPair(certPEM, keyPEM)` and an `x509.CertPool` for an
  `http.Client` that speaks as a kubeconfig's user.
- `POST /apis/rbac.authorization.k8s.io/v1/clusterrolebindings` with a JSON
  body is all the API you need; no client library.

## Hints

<details><summary>Nudge</summary>

The API server crash-loops until etcd answers, and the kubelet backs off
between restarts, so a first start can take a minute. Poll `/readyz` for a
few minutes rather than a few seconds.
</details>

<details><summary>Approach</summary>

Read the kubeconfig you wrote back with a line scan for `server:`,
`certificate-authority-data:`, `client-certificate-data:` and
`client-key-data:` — you chose its format, so you do not need a YAML parser.
</details>

## Further reading

- [kube-apiserver reference](https://kubernetes.io/docs/reference/command-line-tools-reference/kube-apiserver/)
- [kubeadm: the kubeadm:cluster-admins group](https://kubernetes.io/docs/reference/setup-tools/kubeadm/implementation-details/#generate-kubeconfig-files-for-control-plane-components)
- [Authenticating proxy](https://kubernetes.io/docs/reference/access-authn-authz/authentication/#authenticating-proxy)
