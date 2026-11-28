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
- a Service with no endpoints.

For each way in it compares, through both proxies: which pods answered, on
what port, and what client address they saw — or that the connection was
refused. The real kube-proxy's answer is the expected one.

In kind the real kube-proxy runs in iptables mode, so the two are built from
different kernel machinery — iptables chains on one side, nftables maps and
verdicts on the other — and must still agree on every packet's fate. That is
what kube-proxy's own nftables mode had to show before it could replace the
iptables one.

Nothing new is needed if the earlier stages pass. If one of these differs, the
message names the Service pair and both answers.

## Hints

<details><summary>Nudge</summary>

If the answers differ, which earlier stage covers that way in?
</details>

<details><summary>Approach</summary>

Compare your rules with the real ones: `iptables-save -t nat` on the node
shows kube-proxy's chains for its twin, next to `nft list table ip byok8s`.
</details>

## Further reading

- [Kubernetes: Virtual IPs and Service proxies](https://kubernetes.io/docs/reference/networking/virtual-ips/)
- [kube-proxy nftables mode](https://kubernetes.io/blog/2025/02/28/nftables-kube-proxy/)
