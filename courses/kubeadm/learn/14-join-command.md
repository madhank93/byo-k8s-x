---
title: Print the join command
concepts: [discovery hash, bootstrap token, init output]
---

## Core concept

Everything a new node needs fits on one line, and `kubeadm init` ends by
printing it:

```
kubeadm join 192.168.97.3:6443 --token abcdef.0123456789abcdef --discovery-token-ca-cert-hash sha256:…
```

It is one line, with no `\` continuation: the tester reads only the last line.

`init` makes a fresh 24-hour token for it, and computes the pin from
`pki/ca.crt` the same way `join` checks it.

This stage: `init`'s last line of output is that command. The tester takes
everything after `join`, adds `--dir` and `--node-name`, and runs it. So
`join` must accept the server as a positional argument before the flags, as
printed.

## Go APIs

- Go's `flag` package stops at the first non-flag argument; parse again from
  `fs.Args()[1:]` after taking the server.

## Hints

<details><summary>Nudge</summary>

Reuse `createToken` from the bootstrap-token stage and `caHash` from join.
</details>

## Further reading

- [kubeadm init: output](https://kubernetes.io/docs/reference/setup-tools/kubeadm/kubeadm-init/#token-based-discovery-with-ca-pinning)
- [kubeadm token create --print-join-command](https://kubernetes.io/docs/reference/setup-tools/kubeadm/kubeadm-token/#cmd-token-create)
