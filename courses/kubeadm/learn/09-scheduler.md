---
title: Run the scheduler
concepts: [kube-scheduler, binding, static pods]
---

## Core concept

The scheduler is the simplest of the four to start: it needs a kubeconfig,
and nothing else from the PKI. It watches for pods with no `spec.nodeName`,
picks a node, and posts a Binding.

```
kube-scheduler
  --kubeconfig=DIR/scheduler.conf
  --authentication-kubeconfig=DIR/scheduler.conf
  --authorization-kubeconfig=DIR/scheduler.conf
  --bind-address=127.0.0.1
  --leader-elect=true
```

`system:kube-scheduler` — the CN in `scheduler.conf` — is a user the API
server already has a ClusterRole for, so there is nothing to grant.

Once the scheduler is running, the control plane is complete. It has no
nodes yet: the tester registers a Node object with no kubelet behind it and
expects a pod bound to it. That pod never runs, and does not need to.

This stage: `MANIFEST_DIR/kube-scheduler.yaml`.

## Hints

<details><summary>Nudge</summary>

It is the controller manager's pod with a different image, a different
kubeconfig, and fewer flags.
</details>

## Further reading

- [kube-scheduler reference](https://kubernetes.io/docs/reference/command-line-tools-reference/kube-scheduler/)
- [Scheduling framework](https://kubernetes.io/docs/concepts/scheduling-eviction/scheduling-framework/)
