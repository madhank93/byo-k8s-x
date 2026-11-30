---
title: Isolate namespaces
concepts: [network policy, CNI_ARGS, nftables bridge family, sets, verdict maps]
---

## Core concept

Kubernetes NetworkPolicy is enforced by the CNI plugin, not by Kubernetes.
This stage builds the simplest useful policy: a container accepts traffic
only from containers in **its own Kubernetes namespace**, plus the node.

The runtime tells the plugin who the pod is through `CNI_ARGS`:

```
CNI_ARGS=IgnoreUnknown=1;K8S_POD_NAMESPACE=blue;K8S_POD_NAME=a
```

Containers on one bridge talk at L2, so filter where frames are switched:
the **bridge** family's `forward` hook sees every frame between two ports of
a bridge. Traffic from the node is routed out of the bridge, not forwarded
through it, so it never meets that hook and stays allowed.

One workable layout:

```
table bridge byok8s-cni-netpol {
  map owners { type ipv4_addr : verdict; } container → jump its namespace
  set ns-blue { type ipv4_addr; }           members of blue
  chain isolate { type filter hook forward priority 0;
                  ct state established,related accept
                  ip daddr vmap @owners }
  chain ns-blue { ip saddr != @ns-blue drop }
}
```

Replies pass, as NetworkPolicy allows them: accept `established` before the
policy. ADD adds the container's address to its namespace's set and to
`owners`. DEL must take it out again: the next container to lease that
address may be in another namespace, and must not inherit the old one's
peers.

## Go APIs

- `strings.Split(os.Getenv("CNI_ARGS"), ";")`, `strings.Cut(kv, "=")`.
- `nft -f -`: `add` of a table, chain, set or map is idempotent; `flush chain`
  then `add rule` keeps a chain's rules from piling up.

## Hints

<details><summary>Nudge</summary>

Without `ct state established,related accept` first, a reply from another
namespace is dropped and every connection out of a policed container hangs.
</details>

<details><summary>Approach</summary>

On ADD, in one script: add the table, `owners` map and `isolate` chain,
flush and refill `isolate`, add the namespace's set and chain, then add the
address to the set and `address : jump ns-<namespace>` to `owners`. Delete
any old `owners` entry for the address first: a map holds one per key. DEL
removes both elements and ignores errors, since it may run twice.
</details>

## Further reading

- [Network policies](https://kubernetes.io/docs/concepts/services-networking/network-policies/)
- [nftables: bridge filtering](https://wiki.nftables.org/wiki-nftables/index.php/Bridge_filtering)
- [nftables: verdict maps](https://wiki.nftables.org/wiki-nftables/index.php/Verdict_Maps_(vmaps))
