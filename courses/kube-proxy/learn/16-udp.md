---
title: Datagrams and stale connections
concepts: [UDP, conntrack, stale entries, conntrack -D]
---

## Core concept

The rules are the same for UDP: `meta l4proto udp dnat to …` instead of tcp.
What differs is conntrack.

conntrack tracks UDP "connections" too: the first datagram from a client
address and port to a service address and port is rewritten, and every
datagram after it with the same four values follows the same rewrite. A TCP
connection to a pod that is gone fails and the client opens a new one, which
the rules route afresh. A UDP client just keeps sending, each datagram
refreshes the entry's timer, and the entry never expires. So when a pod goes,
the client's entry still rewrites to the old pod's address, and the new rules
never see the traffic.

A UDP proxy has to delete those entries itself, after writing the new rules:

```
# every flow rewritten to an endpoint that is gone
conntrack -D -p udp --dst-nat 10.244.2.7
```

`conntrack` exits 1 when nothing matched, which is not a failure.

DNS is the case that made this matter: a resolver sends every query from
one port, and a CoreDNS pod being replaced would black-hole a node's lookups.

kube-proxy also clears the entries to a Service that just got its first
endpoint, from datagrams that went out unrewritten while it had none. Yours
refuses those in a filter chain, and a refused packet never gets an entry, so
there is nothing to clear.

The tester sends datagrams from one fixed port while it replaces the only
pod, and the client must reach the pod that is there now.

## Hints

<details><summary>Nudge</summary>

What do you know after a sync that you did not before it, and what in the
kernel does it make wrong?
</details>

<details><summary>Approach</summary>

Remember each UDP service port's endpoint addresses between syncs. After
applying the rules, delete the entries NATed to addresses that left.
</details>

## Further reading

- [conntrack(8)](https://manpages.debian.org/bookworm/conntrack/conntrack.8.en.html)
- [kubernetes/kubernetes#19029: UDP conntrack entries are not removed](https://github.com/kubernetes/kubernetes/issues/19029)
