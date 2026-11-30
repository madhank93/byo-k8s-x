---
title: Tear it all down
concepts: [kubeadm reset, static pod lifecycle, idempotency]
---

## Core concept

Because the kubelet runs static pods from files, stopping the control plane
is deleting its four manifests. The kubelet notices and stops each pod, but
not instantly; until it has, etcd still holds its data directory open and
the ports are still bound. `reset` waits for that before deleting `--dir`.

Removing too much is the dangerous failure. The manifest directory belongs
to the kubelet, not to you: delete your four files, not the directory. And
`/etc/kubernetes` on a real node also holds the kubelet's own credentials —
here, those of the node you are running on, which `--dir` keeps you out of.

This stage: `reset --dir DIR --manifest-dir DIR` returns once the control
plane has stopped and `DIR` is gone, leaves every other file alone, and
succeeds just as well when there is nothing left to reset.

## Go APIs

- `net.DialTimeout("tcp", "127.0.0.1:6443", time.Second)` failing is the
  simplest proof a port is free.
- `errors.Is(err, os.ErrNotExist)` so a second reset is not an error.

## Hints

<details><summary>Nudge</summary>

`os.RemoveAll` on a directory that does not exist returns nil already.
</details>

## Further reading

- [kubeadm reset](https://kubernetes.io/docs/reference/setup-tools/kubeadm/kubeadm-reset/)
