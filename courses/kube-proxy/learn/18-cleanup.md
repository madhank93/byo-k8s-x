---
title: Leave the node as you found it
concepts: [SIGTERM, graceful shutdown, cleanup]
---

## Core concept

The rules outlive the program. If a proxy exits and leaves its table, the
kernel goes on rewriting traffic exactly as it was told — to pods that will
be deleted, for Services that will change — and nobody updates it.

A kubelet stops a pod by sending `SIGTERM` and waiting out the grace period
before `SIGKILL`. Your program already ends on `SIGTERM`; on the way out it
should now:

- delete its table: `nft delete table ip byok8s`,
- close its health check listeners,
- exit 0, well inside the grace period.

A crash gives no such chance, which is why the first sync replaces whatever
table is there: cleanup on exit and a clean start are two halves of the same
promise.

The real kube-proxy has a `--cleanup` flag for the same job, used when moving
a node from one mode to another.

The tester starts your program, checks it is proxying, sends `SIGTERM`, and
expects exit status 0 and no table left on the node.

## Hints

<details><summary>Nudge</summary>

What does your program do today when its context is cancelled?
</details>

<details><summary>Approach</summary>

When the signal context is done, close the health check servers, delete the
table (ignoring "no such table"), and return nil from `run`.
</details>

## Further reading

- [Kubernetes: Pod termination](https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#pod-termination)
