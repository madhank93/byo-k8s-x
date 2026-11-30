---
title: Side by side with the real one
concepts: [parity, iptables mode, conformance]
---

## Core concept

The real kube-proxy has been running beside yours all along, on every node,
serving every Service without the `service-proxy-name` label. That makes a
direct comparison easy: create two Services that are the same in every way
but the label, and ask both the same questions.

The tester makes twins of:

- a NodePort Service whose target port is a name, over two pods that number it
  differently, reached through its cluster IP from a pod on your node, and
  through its node port on your node from a pod on another;
- a Service with no endpoints;
- a NodePort Service with `externalTrafficPolicy: Local` whose pods are all on
  other nodes, reached through its node port on your node from a pod on your
  node.

For each way in it compares, through both proxies: which pods answered, on
what port, and what client address they saw — or that the connection was
refused. The real kube-proxy's answer is the expected one.

In kind the real kube-proxy runs in iptables mode, so the two are built from
different kernel machinery — iptables chains on one side, nftables maps and
verdicts on the other — and must still agree on every packet's fate. That is
what kube-proxy's own nftables mode had to show before it could replace the
iptables one.

The last twin is the one the earlier stages never asked about. The Local
policy is for traffic from outside the cluster: it keeps the client's address
by refusing to forward to another node. A pod on your node is not outside, and
the real kube-proxy does not strand it: traffic to a node port or load balancer
address from a local pod goes to any endpoint, as if to the cluster IP, and
keeps its source. Yours drops it, because its node has no pod of the Service.

The real one decides "local pod" by the cluster's pod CIDR. Yours can use the
node's own `spec.podCIDR`, read once at start: a pod on this node is the only
one whose traffic reaches this node's node port with its own address.

If one of these differs, the message names the Service pair and both answers.

## Hints

<details><summary>Nudge</summary>

If the answers differ, which earlier stage covers that way in? For the Local
twin, which source addresses should skip the local-only choice?
</details>

<details><summary>Approach</summary>

Compare your rules with the real ones: `iptables-save -t nat` on the node
shows kube-proxy's chains for its twin, next to `nft list table ip byok8s`.
The real `KUBE-EXT-` chain for a Local Service starts with a rule sending
pod-sourced traffic to the cluster-wide `KUBE-SVC-` chain. One rule at the top
of your external chain, `ip saddr <node pod CIDR> goto <service chain>`, does
the same.
</details>

## Further reading

- [Kubernetes: Virtual IPs and Service proxies](https://kubernetes.io/docs/reference/networking/virtual-ips/)
- [kube-proxy nftables mode](https://kubernetes.io/blog/2025/02/28/nftables-kube-proxy/)
