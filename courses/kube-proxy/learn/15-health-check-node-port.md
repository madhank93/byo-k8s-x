---
title: Tell the load balancer where to send
concepts: [healthCheckNodePort, load balancer health checks, HTTP]
---

## Core concept

With `externalTrafficPolicy: Local`, a node with no pod of the Service drops
its traffic. A load balancer sending to every node would lose those requests,
so it needs to know which nodes to use. The API server allocates the Service a
second port for that, `spec.healthCheckNodePort`, and kube-proxy on every node
answers HTTP on it:

- **200** while this node has at least one pod of the Service,
- **503** when it has none,

with a small JSON body saying whose port it is and how many pods are here:

```json
{"service":{"namespace":"ns","name":"web"},"localEndpoints":2,"serviceProxyHealthy":true}
```

The load balancer polls each node and stops sending to the ones answering
503. It is the one place a kube-proxy holds a socket open instead of writing a
rule.

The listeners follow the Services like everything else: open one when a
Service gets a health check port, close it when the Service goes, and change
the answer as pods come and go — without closing and reopening the port each
sync.

The tester creates a `LoadBalancer` Service with the Local policy and two pods
on your node, asks the health check from another node and expects 200 with
`localEndpoints: 2`; then deletes both pods and expects 503.

## Hints

<details><summary>Nudge</summary>

The HTTP server is easy. What has to happen to it on each sync?
</details>

<details><summary>Approach</summary>

Keep a map from port to a running `http.Server` whose handler reads the
current count under a lock. On each sync, compute the wanted ports and counts,
start servers for new ports, close servers for ports no longer wanted, and
update the counts of the rest.
</details>

## Further reading

- [Kubernetes: Preserving the client source IP](https://kubernetes.io/docs/concepts/services-networking/service/#preserving-the-client-source-ip)
