---
title: Still serving on the way out
concepts: [endpoint conditions, ready, serving, terminating, graceful shutdown]
---

## Core concept

An endpoint in an EndpointSlice carries three conditions, not one:

| condition     | meaning                                                    |
|---------------|------------------------------------------------------------|
| `ready`       | the pod passes its readiness probe and is not terminating  |
| `serving`     | the pod passes its readiness probe, terminating or not     |
| `terminating` | the pod has been deleted and is shutting down              |

A pod being deleted stops being `ready` at once, but may go on `serving` for
its grace period while it drains. Usually that does not matter: other pods are
ready and take the new connections. It matters when *every* pod is on its way
out — a rolling update of a one-replica Deployment, or a node drain. Sending
nothing anywhere would refuse connections that a pod is still perfectly able
to answer.

So kube-proxy picks endpoints in two steps:

1. If any endpoint is `ready`, use the ready ones.
2. Otherwise, use the ones that are `terminating` and still `serving`.

An endpoint that is not serving is never used. A missing `serving` condition
means the same as `ready`; the field is newer than the API.

The tester writes the slices itself over real pods, so each pod's conditions
are exactly what the stage says: a ready pod beside a serving terminating one
gets everything; once the ready one is gone the serving terminating pod takes
over; and when nothing is serving, the Service has no endpoints and refuses.

## Hints

<details><summary>Nudge</summary>

Where do you decide which addresses count, and what does it do with an
endpoint that is not ready?
</details>

<details><summary>Approach</summary>

While joining slices, keep two lists per service port: ready endpoints, and
endpoints that are `terminating` and `serving`. Use the second only when the
first is empty.
</details>

## Further reading

- [Kubernetes: EndpointSlice conditions](https://kubernetes.io/docs/concepts/services-networking/endpoint-slices/#conditions)
- [KEP-1669: Proxy terminating endpoints](https://github.com/kubernetes/enhancements/tree/master/keps/sig-network/1669-proxy-terminating-endpoints)
