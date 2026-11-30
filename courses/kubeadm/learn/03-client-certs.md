---
title: Client certificates and the front proxy
concepts: [client certificate, groups, front proxy, aggregation layer]
---

## Core concept

The API server is a client too. It calls kubelets for logs and exec, and it
proxies requests to aggregated API servers such as metrics-server. Each
needs its own identity.

**apiserver-kubelet-client** — the API server's identity to kubelets.
Signed by the cluster CA, common name `kube-apiserver-kubelet-client`,
organization `kubeadm:cluster-admins`. The organization is the group, and
the group is what a kubelet authorizes.

**front-proxy-client**, under a **front-proxy-ca** of its own. When the API
server forwards a request to an aggregated server, it does not forward the
user's credentials; it presents this certificate and *says* who the user is
in `X-Remote-User` and `X-Remote-Group` headers. Whoever holds a certificate
the front-proxy CA signed can claim to be anyone. That is why it is a
separate CA: if the cluster CA could sign front-proxy clients, every client
certificate in the cluster would be one.

This stage: `pki/apiserver-kubelet-client.{crt,key}` (client auth, signed by
`ca`), `pki/front-proxy-ca.{crt,key}` (a CA, common name `front-proxy-ca`,
its own key), and `pki/front-proxy-client.{crt,key}` (client auth, common name
`front-proxy-client`, signed by `front-proxy-ca` only).

## Go APIs

- `pkix.Name{CommonName: …, Organization: []string{…}}`.
- `x509.ExtKeyUsageClientAuth`.

## Hints

<details><summary>Nudge</summary>

The CA helper from stage 1 and the leaf helper from stage 2 do all of this;
it is three calls with different subjects and a different parent.
</details>

## Further reading

- [Configure the aggregation layer](https://kubernetes.io/docs/tasks/extend-kubernetes/configure-aggregation-layer/)
- [Authenticating with authenticating proxies](https://kubernetes.io/docs/reference/access-authn-authz/authentication/#authenticating-proxy)
- [Kubelet authentication and authorization](https://kubernetes.io/docs/reference/access-authn-authz/kubelet-authn-authz/)
