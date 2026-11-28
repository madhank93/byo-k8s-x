---
title: An address from outside the cluster
concepts: [LoadBalancer Services, status.loadBalancer.ingress, cloud controllers]
---

## Core concept

A `LoadBalancer` Service is a NodePort Service that also asks for an address
outside the cluster. Something else provides it — a cloud controller, MetalLB,
a router — and writes it into the Service's **status**:

```yaml
status:
  loadBalancer:
    ingress:
    - ip: 203.0.113.10
```

Traffic to that address arrives at some node still addressed to it. The
proxy's job is the same as for a cluster IP: rewrite it to a pod. kind has no
cloud controller, so the tester plays one and writes the address itself.

Two things set the address apart from a cluster IP:

- It is **external** traffic. It goes through the same chain as a node port:
  masqueraded under `externalTrafficPolicy: Cluster`, node-local under
  `Local`.
- It comes from the Service's status, not its spec, and appears after the
  Service was created. Your program sees the status change as a Service
  update, so nothing new is needed to notice it.

One more element per address in the same map that dispatches cluster IPs:

```
add element ip byok8s service-ips { 203.0.113.10 . tcp . 80 : goto ext-ns/web/tcp/80 }
```

and, when the Service has no endpoints, the address is refused like its
cluster IP.

The tester sends requests to the address from a pod and from the node, and
expects the backend to see your node's address: external traffic under the
Cluster policy is masqueraded.

## Hints

<details><summary>Nudge</summary>

Where do the addresses come from, and which chain already handles traffic
from outside?
</details>

<details><summary>Approach</summary>

For a `LoadBalancer` Service, read the IPv4 `ip` of each entry in
`status.loadBalancer.ingress` and add a `service-ips` element for it that goes
to the external chain.
</details>

## Further reading

- [Kubernetes: Type LoadBalancer](https://kubernetes.io/docs/concepts/services-networking/service/#loadbalancer)
