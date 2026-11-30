---
title: Stay on this node
concepts: [internalTrafficPolicy, node-local endpoints, nodeName]
---

## Core concept

Some Services only make sense on the node they are called from: a node-local
DNS cache, a log shipper, a metrics agent run as a DaemonSet. Sending a pod's
request across the network to another node's copy wastes a hop and hides the
fault when the local copy is down. A Service asks for node-local routing with

```yaml
internalTrafficPolicy: Local
```

"Internal" is traffic to the cluster IP from inside the cluster. With
`Local`, the proxy on each node uses only the endpoints on **its own** node.
Each endpoint in an EndpointSlice carries the node it runs on:

```yaml
endpoints:
- addresses: ["10.244.4.7"]
  nodeName: byok8s-worker2
```

and the program knows its own node name: it is the node's hostname.

With no endpoint on this node the traffic goes nowhere, even if pods on other
nodes could answer — that is the point of the policy. kube-proxy drops it.

A clean way to write this is a second pick chain holding only the local
endpoints, and pointing the cluster IP's map element at it:

```
chain local-ns/dns/tcp/80 {
	numgen random mod 1 vmap { 0 : goto ep-ns/dns/tcp/80/10.244.4.7 }
}
```

and, when no local endpoint is left, a chain that just says `drop`.

The tester puts one pod on your node and one elsewhere, expects only the
local one to answer, then deletes it and expects nothing to answer at all.

## Hints

<details><summary>Nudge</summary>

Your endpoints already carry addresses and ports. What else in the slice
tells you whether the pod is next to you?
</details>

<details><summary>Approach</summary>

Keep each endpoint's `nodeName`, read `os.Hostname()` at start, and for a
Service with `internalTrafficPolicy: Local` send the cluster IP to a chain that
picks among the local endpoints only, or drops when there are none.
</details>

## Further reading

- [Kubernetes: Service Internal Traffic Policy](https://kubernetes.io/docs/concepts/services-networking/service-traffic-policy/)
