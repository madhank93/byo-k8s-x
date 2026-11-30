---
title: Change only what changed
concepts: [incremental sync, nft transactions, rule handles]
---

## Core concept

So far every sync rewrites the whole table. With ten Services that costs
nothing. With ten thousand, every pod that starts anywhere in the cluster makes
every node rewrite every rule. kube-proxy's nftables mode avoids that: it
writes only the chains that changed since the last sync, and leaves the rest
of the kernel's state exactly as it is.

nft makes this safe because one `nft -f` file is one transaction. A partial
sync can say, in one file:

```
flush map ip byok8s service-ips             # refill the dispatch maps
flush chain ip byok8s svc-ns/busy/tcp/80    # a chain whose endpoints changed
flush chain ip byok8s ep-ns/busy/tcp/80/10.244.2.4   # a chain that is going
delete chain ip byok8s ep-ns/busy/tcp/80/10.244.2.4
table ip byok8s {
	chain svc-ns/busy/tcp/80 { … }          # the changed chain's new rules
	chain ep-ns/busy/tcp/80/10.244.3.9 { … } # a new chain
}
add element ip byok8s service-ips { … }
```

and the node moves from the old rules to the new ones in a single step. The
order matters: a chain cannot be deleted while a rule or a map element still
points at it, so everything that points is flushed first.

To know what changed, keep what you wrote: each set's and chain's name and
body from the last sync. Compare, and write only the difference. The first
sync is still the whole table — that is what clears whatever an earlier run
left behind. If an `nft` run fails, you no longer know what is in the kernel,
so the next sync should rebuild it all.

nft gives every rule a handle when it is written. The tester notes the
handles of the rules for one Service, then changes and deletes another, and
expects the first Service's rules to have kept theirs — and the table its own.

## Hints

<details><summary>Nudge</summary>

What would you need to remember from the last sync to describe this one as a
difference?
</details>

<details><summary>Approach</summary>

Split rendering into the fixed part and a list of named objects with bodies.
Keep the list you last applied. On later syncs, flush the maps, flush every
chain that changed or is going, delete the ones that are going, write the new
and changed ones, and refill the maps. Forget the list when `nft` fails.
</details>

## Further reading

- [nftables wiki: Atomic rule replacement](https://wiki.nftables.org/wiki-nftables/index.php/Atomic_rule_replacement)
- [KEP-3866: nftables kube-proxy backend](https://github.com/kubernetes/enhancements/tree/master/keps/sig-network/3866-nftables-proxy)
