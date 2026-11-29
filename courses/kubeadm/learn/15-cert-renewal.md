---
title: Renew the certificates
concepts: [certificate renewal, certificate expiry, kubeconfig rotation]
---

## Core concept

Every leaf certificate `init` issued expires in a year. A cluster that is
not renewed stops working on the anniversary, all at once. `kubeadm certs
renew` reissues them from the same CAs — which are good for ten years — and
does not touch the CAs, so nothing that trusts them notices.

A renewed certificate is the same identity with a new validity: the same
subject, the same SANs, the same extended key usages, a new serial number.
The simplest correct source for all of that is the old certificate itself,
which means renewal also preserves anything `init` was told only once, such
as `--apiserver-cert-extra-sans`.

The kubeconfigs embed client certificates too, and renew as well: same user,
same group, same server.

Components load their certificates at start, so the API server keeps
serving the old one until it restarts. kubeadm leaves that restart to the
operator; so may you.

This stage: `certs renew --dir DIR` reissues the seven leaves under `pki/`
and the four kubeconfigs.

## Hints

<details><summary>Nudge</summary>

Your leaf helper keeps a certificate it already signed. Renewal is that
helper, with the old certificate's fields as the template, after removing
the old file.
</details>

<details><summary>Approach</summary>

Keep a table of `{leaf, signing CA}` — three of the seven are signed by
etcd-ca or front-proxy-ca, not the cluster CA.
</details>

## Further reading

- [Certificate management with kubeadm](https://kubernetes.io/docs/tasks/administer-cluster/kubeadm/kubeadm-certs/)
