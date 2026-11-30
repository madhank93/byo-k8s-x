---
title: Keep the client's address
concepts: [externalTrafficPolicy, source IP preservation, masquerade]
---

## Core concept

A node port with the default policy, `Cluster`, can send a request to a pod
on any node, so it has to masquerade: the pod's reply must come back through
the node that rewrote it. The cost is that the pod never learns who called —
it sees the node's address. For a web server writing access logs, or anything
that limits by client address, that is a real loss.

```yaml
externalTrafficPolicy: Local
```

trades the other way. Traffic arriving from outside — through a node port, or
a load balancer — goes only to pods on the node it arrived at, and is **not**
masqueraded. The pod's reply goes back through the same node without help,
because the pod is on it, and the client's address survives.

The policy covers external traffic only. The cluster IP of the same Service
is internal traffic and still reaches every pod.

So the node-port chain changes. Instead of marking for masquerade and going to
the cluster-wide pick:

```
chain ext-ns/web/tcp/80 {
	goto local-ns/web/tcp/80
}
```

where `local-…` picks among this node's endpoints, as in the last stage, and
drops when there are none. A load balancer in front of the cluster learns to
avoid such nodes from a health check, which is a later stage.

The tester reaches your node port from a pod on another node: only the pod on
your node may answer, and it must not see your node's address as the caller.
(kind itself masquerades a pod's traffic to a node address as the client's own
node, so the caller the backend sees is that node's address, not yours.)

## Hints

<details><summary>Nudge</summary>

Which chain does node-port traffic go to now, and what in it would hide the
client?
</details>

<details><summary>Approach</summary>

For a Service with `externalTrafficPolicy: Local`, make the external chain a
plain `goto` to the local pick chain, without the masquerade mark. Leave the
cluster IP alone.
</details>

## Further reading

- [Kubernetes: Source IP for Services with type NodePort](https://kubernetes.io/docs/tutorials/services/source-ip/#source-ip-for-services-with-type-nodeport)
- [Kubernetes: Traffic policies](https://kubernetes.io/docs/reference/networking/virtual-ips/#traffic-policies)
