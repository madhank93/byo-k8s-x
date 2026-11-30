---
title: Build your own cluster bootstrap — primer
concepts: [kubeadm, PKI, static pods, bootstrap tokens, TLS bootstrapping]
---

## What kubeadm actually does

A Kubernetes control plane is four programs — etcd, the API server, the
controller manager and the scheduler — and none of them can start until a
great deal of paperwork exists: a certificate authority, a dozen certificates
signed by it, a key pair for service account tokens, and a kubeconfig for
every component that talks to the API server. kubeadm writes that paperwork,
then hands the four programs to the kubelet as *static pods*: manifests in a
directory the kubelet watches and runs without asking any API server, which
is how the API server itself gets started before there is one.

After the control plane is up, kubeadm's remaining job is trust in the other
direction: letting a brand-new node, which holds nothing but a short token,
prove it is talking to the real cluster and come away with a certificate of
its own. That is bootstrap tokens, signed cluster-info, and the CSR flow.

## Where your program runs

Your program is built with `GOOS=linux` and runs as root inside the third
kind worker, `byok8s-worker3`. From `etcd-static-pod` on, it writes manifests
into that node's kubelet directory, `/etc/kubernetes/manifests`, and the
worker's own kubelet runs a second, independent control plane on the node's
network — etcd on 2379, an API server on 6443. The kind cluster's own control
plane is never touched. The node's own `/etc/kubernetes` holds that kubelet's
credentials, so everything else your program writes goes under `--dir`.

Every stage passes the same `init` command line:

```
app init --dir DIR --manifest-dir /etc/kubernetes/manifests \
  --node-name byok8s-worker3 --advertise-address NODE_IP \
  --kubernetes-version v1.35.0 --etcd-image registry.k8s.io/etcd:3.6.6-0 \
  --service-cidr 10.112.0.0/12 \
  --apiserver-cert-extra-sans byok8s-kubeadm.example,203.0.113.7
```

Declare all of those flags in the first stage, even the ones you do not use
yet. The versions are whatever the node's kind image carries, and its images
are already on the node, so nothing is pulled.

## The shape of the course

```
app init  [flags]                   certificates, kubeconfigs, static pods, RBAC
app token create --dir DIR          a bootstrap token
app join  --dir DIR --server … --token … --discovery-token-ca-cert-hash …
app certs renew --dir DIR           fresh leaf certificates, same CA
app reset --dir DIR --manifest-dir … everything init made, gone
```

`init` is run again and again, by every stage and twice by some, so it has to
be idempotent: anything already there and still right is kept. That is not a
nicety. A CA made twice is two CAs, and everything signed by the first stops
being trusted.

## Two things worth knowing before you start

Every identity in a cluster is a certificate, and the certificate's subject
*is* the identity: the common name is the user, the organizations are the
groups. There is no user database anywhere. Getting a CN wrong does not
produce an error; it produces a component that is somebody else.

Static pods are the bootstrap trick everything rests on. The kubelet runs
them from files, restarts them when they die, and reports them to the API
server as read-only "mirror" pods once there is one. Remove the file and the
kubelet stops the pod. Your program never starts a process itself.
