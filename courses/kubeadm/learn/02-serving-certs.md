---
title: Sign the API server's serving certificate
concepts: [subject alternative names, serving certificate, service IP]
---

## Core concept

A TLS client checks that the name it dialled is in the server's certificate,
in the *subject alternative names* — the common name has not counted for
years. The API server is dialled by many names, and every one has to be
there:

| Who dials | By |
|---|---|
| pods, through the `kubernetes` Service | `kubernetes`, `kubernetes.default`, `kubernetes.default.svc`, `kubernetes.default.svc.cluster.local`, and the Service's ClusterIP |
| nodes and kubeconfigs | `--advertise-address` |
| anyone on the node | the node's name |
| load balancers, VIPs | `--apiserver-cert-extra-sans` |

The `kubernetes` Service always gets the **first address** of
`--service-cidr`: `10.96.0.1` for kubeadm's default, but the tester passes a
different range. An extra SAN that parses as an IP address is an IP SAN; one
that does not is a DNS name.

This stage: `DIR/pki/apiserver.crt` and `.key`, signed by the CA, common name
`kube-apiserver`, extended key usage *server auth*, one year, carrying all of
the above. A second `init` keeps it, as long as the CA in `pki/` is the one
that signed it.

## Go APIs

- `net.ParseCIDR`, then add one to the network address for the Service IP.
- `x509.Certificate.DNSNames` and `.IPAddresses`.
- `cert.CheckSignatureFrom(ca)` to decide whether a certificate on disk is
  still one of yours.

## Hints

<details><summary>Nudge</summary>

`cidr.IP` from `net.ParseCIDR` shares its backing array with the result. Copy
it before incrementing, or you will change the network address too.
</details>

<details><summary>Approach</summary>

Write one helper that issues a leaf from a CA and a template — subject,
usages, names — and fills in serial, validity and key. Every certificate for
the rest of the course goes through it.
</details>

## Further reading

- [RFC 6125: representing service identity](https://datatracker.ietf.org/doc/html/rfc6125)
- [kubeadm: API server certificate SANs](https://kubernetes.io/docs/reference/config-api/kubeadm-config.v1beta4/#kubeadm-k8s-io-v1beta4-APIServer)
- [Service IP address ranges](https://kubernetes.io/docs/concepts/services-networking/cluster-ip-allocation/)
