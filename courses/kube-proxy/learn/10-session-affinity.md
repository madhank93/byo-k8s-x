---
title: The same client, the same pod
concepts: [session affinity, nftables sets, dynamic sets, timeouts]
---

## Core concept

Some applications keep state in memory per client, and want every connection
from one client to reach the same pod. A Service asks for that with

```yaml
sessionAffinity: ClientIP
sessionAffinityConfig:
  clientIP:
    timeoutSeconds: 10800   # the default: three hours
```

conntrack already keeps one *connection* on one pod. Affinity is about the
next connection, which conntrack knows nothing about: the proxy has to
remember, per endpoint, which clients it served recently.

nftables has exactly the structure for that: a set that rules can add to as
packets pass, whose elements expire on their own.

```
set aff-ns/web/tcp/80/10.244.1.5 {
	type ipv4_addr
	flags dynamic,timeout
	timeout 3s
}
```

The endpoint chain records the client on the way through, and `update`
refreshes an element that is already there, so a busy client never expires:

```
chain ep-ns/web/tcp/80/10.244.1.5 {
	ip saddr 10.244.1.5 jump mark-for-masquerade
	update @aff-ns/web/tcp/80/10.244.1.5 { ip saddr }
	meta l4proto tcp dnat to 10.244.1.5:8080
}
```

And the service chain checks every endpoint's set before picking at random:

```
chain svc-ns/web/tcp/80 {
	ip saddr @aff-ns/web/tcp/80/10.244.1.5 goto ep-ns/web/tcp/80/10.244.1.5
	ip saddr @aff-ns/web/tcp/80/10.244.2.9 goto ep-ns/web/tcp/80/10.244.2.9
	numgen random mod 2 vmap { 0 : goto ep-…, 1 : goto ep-… }
}
```

The tester sends twenty new connections from one pod and expects one backend
to answer them all, then sends single requests spaced past the timeout and
expects more than one backend between them: affinity that never lapses is a
bug too.

## Hints

<details><summary>Nudge</summary>

Where does the proxy learn which pod a client was sent to, and where does it
need that answer next time?
</details>

<details><summary>Approach</summary>

For a ClientIP Service, declare one timeout set per endpoint, add an
`update @set { ip saddr }` rule to each endpoint chain, and put an
`ip saddr @set goto <endpoint chain>` rule per endpoint ahead of the `numgen`
pick. Take the timeout from `sessionAffinityConfig`, defaulting to 10800.
</details>

## Further reading

- [Kubernetes: Session stickiness](https://kubernetes.io/docs/reference/networking/virtual-ips/#session-affinity)
- [nftables wiki: Updating sets from the packet path](https://wiki.nftables.org/wiki-nftables/index.php/Updating_sets_from_the_packet_path)
