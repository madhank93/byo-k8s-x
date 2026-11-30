// Package kubeproxy holds the assertions for the "Build your own kube-proxy"
// course — one function per stage, registered by slug.
//
// The learner's program is built for Linux and runs as root inside one kind
// worker through runner.Node, beside the real kube-proxy. It owns only the
// Services labelled service.kubernetes.io/service-proxy-name=byok8s, which
// the real one skips, and writes its rules into an nftables table of its own.
// The verdict is traffic: a stage sends requests from pods and judges which
// backend answered, from what address, or that nothing did.
package kubeproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/madhank93/byo-k8s-x/internal/kube"
	"github.com/madhank93/byo-k8s-x/internal/stages"
)

// Stage is one gradable step, in the shape cmd/tester dispatches on.
type Stage = stages.Stage

var registry = map[string]Stage{}

func register(s Stage) { registry[s.Slug] = s }

// Lookup returns the stage with this slug.
func Lookup(slug string) (Stage, bool) {
	s, ok := registry[slug]
	return s, ok
}

func init() {
	register(Stage{Slug: "watch-services", Run: stageWatchServices})
	register(Stage{Slug: "watch-endpointslices", Run: stageWatchEndpointSlices})
	register(Stage{Slug: "nft-table", Run: stageNftTable})
	register(Stage{Slug: "clusterip", Run: stageClusterIP})
	register(Stage{Slug: "load-balance", Run: func(ctx context.Context, env *kube.Env, bin string) error {
		if err := stageLoadBalance(ctx, env, bin); err != nil {
			return err
		}
		return stageEndpointChanges(ctx, env, bin)
	}})
	register(Stage{Slug: "named-ports", Run: stageNamedPorts})
	register(Stage{Slug: "no-endpoints", Run: stageNoEndpoints})
	register(Stage{Slug: "nodeport", Run: stageNodePort})
	register(Stage{Slug: "masquerade", Run: stageMasquerade})
	register(Stage{Slug: "session-affinity", Run: stageSessionAffinity})
	register(Stage{Slug: "terminating-endpoints", Run: stageTerminatingEndpoints})
	register(Stage{Slug: "internal-traffic-policy", Run: stageInternalTrafficPolicy})
	register(Stage{Slug: "external-traffic-policy", Run: stageExternalTrafficPolicy})
	register(Stage{Slug: "loadbalancer", Run: stageLoadBalancer})
	register(Stage{Slug: "health-check-node-port", Run: stageHealthCheckNodePort})
	register(Stage{Slug: "udp", Run: stageUDP})
	register(Stage{Slug: "partial-sync", Run: stagePartialSync})
	register(Stage{Slug: "cleanup", Run: stageCleanup})
	register(Stage{Slug: "kube-proxy-parity", Run: stageParity})
}

// stageWatchServices checks the program finds the Services that are its own:
// labelled for it, with a cluster IP to proxy. One exists before it starts and
// one is created while it runs; the real kube-proxy's, another proxy's and a
// headless one are not its business.
func stageWatchServices(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)

	before, err := f.service(ctx, "before", nil)
	if err != nil {
		return err
	}
	if _, err := f.service(ctx, "unlabelled", func(s *corev1.Service) { s.Labels = nil }); err != nil {
		return err
	}
	if _, err := f.service(ctx, "elsewhere", func(s *corev1.Service) { s.Labels[proxyLabel] = "someone-else" }); err != nil {
		return err
	}
	if _, err := f.service(ctx, "headless", func(s *corev1.Service) { s.Spec.ClusterIP = corev1.ClusterIPNone }); err != nil {
		return err
	}

	p, stop, err := launch(ctx, env, bin)
	if err != nil {
		return err
	}
	defer stop()

	want := fmt.Sprintf("service %s/before %s\n", env.Namespace, before.Spec.ClusterIP)
	if err := awaitLine(ctx, p, want, 60*time.Second); err != nil {
		return fmt.Errorf("Service before is labelled %s=%s and existed when the program started, and it was never reported: %w", proxyLabel, proxyName, err)
	}
	after, err := f.service(ctx, "after", nil)
	if err != nil {
		return err
	}
	want = fmt.Sprintf("service %s/after %s\n", env.Namespace, after.Spec.ClusterIP)
	if err := awaitLine(ctx, p, want, 30*time.Second); err != nil {
		return fmt.Errorf("Service after was created while the program ran, and it was never reported: %w", err)
	}

	// The others existed before "after", so a report of them would be out by now.
	out := p.Stdout()
	for name, why := range map[string]string{
		"unlabelled": "it has no " + proxyLabel + " label, so it is the real kube-proxy's",
		"elsewhere":  proxyLabel + " names another proxy",
		"headless":   "it is headless: clusterIP None leaves nothing to proxy",
	} {
		if strings.Contains(out, env.Namespace+"/"+name+" ") {
			return fmt.Errorf("Service %s was reported, and %s%s", name, why, said(p))
		}
	}
	return nil
}

// stageWatchEndpointSlices checks the program joins a Service's EndpointSlices
// into one list of ready addresses and follows it as the slices change. The
// slices are written by hand, so one Service has two of them, and an address
// that is not ready yet is held back until it is.
func stageWatchEndpointSlices(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)

	if _, err := f.service(ctx, "split", func(s *corev1.Service) { s.Spec.Selector = nil }); err != nil {
		return err
	}
	if err := f.slice(ctx, "split-a", "split", []discoveryv1.Endpoint{
		endpoint("10.250.0.1", true), endpoint("10.250.0.2", true),
	}); err != nil {
		return err
	}
	if err := f.slice(ctx, "split-b", "split", []discoveryv1.Endpoint{
		endpoint("10.250.0.3", true), endpoint("10.250.0.4", false),
	}); err != nil {
		return err
	}

	p, stop, err := launch(ctx, env, bin)
	if err != nil {
		return err
	}
	defer stop()

	line := func(ips string) string { return fmt.Sprintf("endpoints %s/split %s\n", env.Namespace, ips) }
	if err := awaitLine(ctx, p, line("10.250.0.1,10.250.0.2,10.250.0.3"), 60*time.Second); err != nil {
		return fmt.Errorf("Service split has two EndpointSlices holding three ready addresses between them, and 10.250.0.4 is not ready: %w", err)
	}
	if err := f.slice(ctx, "split-b", "split", []discoveryv1.Endpoint{
		endpoint("10.250.0.3", true), endpoint("10.250.0.4", true),
	}); err != nil {
		return err
	}
	if err := awaitLine(ctx, p, line("10.250.0.1,10.250.0.2,10.250.0.3,10.250.0.4"), 30*time.Second); err != nil {
		return fmt.Errorf("10.250.0.4 became ready and the program did not follow: %w", err)
	}
	if err := f.env.Client.DiscoveryV1().EndpointSlices(env.Namespace).Delete(ctx, "split-a", metav1.DeleteOptions{}); err != nil {
		return err
	}
	if err := awaitLine(ctx, p, line("10.250.0.3,10.250.0.4"), 30*time.Second); err != nil {
		return fmt.Errorf("EndpointSlice split-a was deleted, taking 10.250.0.1 and 10.250.0.2 with it, and the program did not follow: %w", err)
	}
	return nil
}

// canary is a table the grader plants beside the program's, standing for
// every table on the node that belongs to someone else.
const canary = "byok8s-grader-canary"

// stageNftTable checks the program claims its table: it replaces whatever a
// previous run left under that name, hooks a nat chain into prerouting (for
// pods' traffic) and output (for the node's own), and touches no other table.
func stageNftTable(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)
	defer nft(context.WithoutCancel(ctx), "delete", "table", "ip", canary)

	plant := func(ctx context.Context) error {
		return nftApply(ctx, fmt.Sprintf(`table ip %s {
	chain stale {
		ip daddr 10.250.9.9 tcp dport 80 counter
	}
}
table ip %s {
	chain kept {
		counter
	}
}
`, table, canary))
	}
	p, stop, err := launch(ctx, env, bin, plant)
	if err != nil {
		return err
	}
	defer stop()

	// A Service created now forces at least one sync after the first.
	svc, err := f.service(ctx, "poke", nil)
	if err != nil {
		return err
	}
	if err := awaitLine(ctx, p, fmt.Sprintf("service %s/poke %s\n", env.Namespace, svc.Spec.ClusterIP), 60*time.Second); err != nil {
		return err
	}

	var last error
	err = waitFor(ctx, "the program's table", 30*time.Second, func(ctx context.Context) (bool, error) {
		objs, err := tableObjects(ctx)
		if err != nil {
			return false, err
		}
		last = checkTable(objs)
		return last == nil, nil
	})
	if err != nil {
		return fmt.Errorf("%v%s", last, said(p))
	}
	if _, code, err := nft(ctx, "list", "table", "ip", canary); err != nil || code != 0 {
		return fmt.Errorf("table ip %s belongs to someone else, and it is gone: never flush the ruleset or delete a table you did not create%s", canary, said(p))
	}
	return alive(p)
}

func checkTable(objs []nftObject) error {
	if objs == nil {
		return fmt.Errorf("there is no table ip %s on %s", table, proxyNode)
	}
	hooked := map[string]bool{}
	for _, o := range objs {
		if o.Chain == nil {
			continue
		}
		if o.Chain.Name == "stale" {
			return fmt.Errorf("table ip %s still holds chain stale, left by an earlier run: start from a table of your own making, not from what you find", table)
		}
		if o.Chain.Type == "nat" {
			hooked[o.Chain.Hook] = true
		}
	}
	for _, h := range []string{"prerouting", "output"} {
		if !hooked[h] {
			return fmt.Errorf("table ip %s has no nat chain hooked into %s", table, h)
		}
	}
	return nil
}

// stageClusterIP checks a cluster IP reaches the one pod behind it, both from
// a pod on the proxy's node (prerouting) and from the node itself, by way of
// a host-network pod (output). The backend is on another node, so the
// rewritten packet really is routed somewhere.
func stageClusterIP(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)

	if err := f.create(ctx,
		backend("web", farNode, map[string]string{"app": "web"}),
		client("client", proxyNode, false),
		client("host", proxyNode, true),
	); err != nil {
		return err
	}
	svc, err := f.service(ctx, "web", nil)
	if err != nil {
		return err
	}
	p, stop, err := launch(ctx, env, bin)
	if err != nil {
		return err
	}
	defer stop()

	ip := svc.Spec.ClusterIP
	for _, from := range []string{"client", "host"} {
		a, err := await(ctx, 45*time.Second, func() (answers, error) { return f.get(ctx, from, ip, 80, 3) }, all("web"))
		if err != nil {
			where := "a pod on " + proxyNode + ", whose packets pass prerouting"
			if from == "host" {
				where = proxyNode + " itself, whose packets pass output"
			}
			return fmt.Errorf("requests to Service web at %s:80 from %s never reached pod web: %v\n%s%s", ip, where, err, a, said(p))
		}
	}
	return alive(p)
}

// stageLoadBalance checks new connections are spread over every endpoint.
// Sixty requests over three pods leave each an expected twenty; a fair pick
// gives one fewer than six about once in twenty thousand runs.
func stageLoadBalance(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)

	lb := map[string]string{"app": "lb"}
	if err := f.create(ctx,
		backend("lb-1", farNode, lb), backend("lb-2", remoteNode, lb), backend("lb-3", proxyNode, lb),
		client("client", proxyNode, false),
	); err != nil {
		return err
	}
	svc, err := f.service(ctx, "lb", nil)
	if err != nil {
		return err
	}
	p, stop, err := launch(ctx, env, bin)
	if err != nil {
		return err
	}
	defer stop()

	ip := svc.Spec.ClusterIP
	a, err := await(ctx, 60*time.Second, func() (answers, error) { return f.get(ctx, "client", ip, 80, 60) }, func(a answers) error {
		if err := all("lb-1", "lb-2", "lb-3")(a); err != nil {
			return err
		}
		for _, pod := range []string{"lb-1", "lb-2", "lb-3"} {
			if a.by[pod] < 6 {
				return fmt.Errorf("pod %s answered %d of 60, where a fair share is about 20", pod, a.by[pod])
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("Service lb has three ready pods, and new connections to %s:80 should be spread over all of them: %v\n%s%s", ip, err, a, said(p))
	}
	return alive(p)
}

// stageNamedPorts checks a target port given by name is resolved per pod.
// Two pods both name their ports web and admin, with the numbers swapped, so
// no single number is right for the whole Service: only the EndpointSlices,
// which carry each pod's resolved port, say where each request should go.
// The Service has two ports, so the program must keep them apart as well.
func stageNamedPorts(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)

	named := map[string]string{"app": "named"}
	declare := func(pod *corev1.Pod, web, admin int32) *corev1.Pod {
		pod.Spec.Containers[0].Ports = []corev1.ContainerPort{
			{Name: "web", ContainerPort: web}, {Name: "admin", ContainerPort: admin},
		}
		return pod
	}
	if err := f.create(ctx,
		declare(backend("named-a", farNode, named), 8080, 8081),
		declare(backend("named-b", remoteNode, named), 8081, 8080),
		client("client", proxyNode, false),
	); err != nil {
		return err
	}
	svc, err := f.service(ctx, "named", func(s *corev1.Service) {
		s.Spec.Ports = []corev1.ServicePort{
			{Name: "http", Port: 80, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromString("web")},
			{Name: "admin", Port: 81, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromString("admin")},
		}
	})
	if err != nil {
		return err
	}
	p, stop, err := launch(ctx, env, bin)
	if err != nil {
		return err
	}
	defer stop()

	ip := svc.Spec.ClusterIP
	for _, c := range []struct {
		port   int32
		target string
		want   map[string]string
	}{
		{80, "web", map[string]string{"named-a": "8080", "named-b": "8081"}},
		{81, "admin", map[string]string{"named-a": "8081", "named-b": "8080"}},
	} {
		a, err := await(ctx, 60*time.Second, func() (answers, error) { return f.get(ctx, "client", ip, c.port, 20) }, func(a answers) error {
			if err := all("named-a", "named-b")(a); err != nil {
				return err
			}
			for pod, port := range c.want {
				if a.port[pod] != port {
					return fmt.Errorf("pod %s was reached on port %s, and the port it calls %s is %s", pod, a.port[pod], c.target, port)
				}
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("port %d of Service named targets the port called %q, which is a different number on each pod: %v\n%s%s", c.port, c.target, err, a, said(p))
		}
	}
	return alive(p)
}

// stageEndpointChanges is the second half of load-balance. It checks the
// rules follow the endpoints: a pod serving
// but not yet ready gets nothing until it is, a deleted pod stops getting
// anything, and a new one starts.
func stageEndpointChanges(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)

	app := map[string]string{"app": "changes"}
	if err := f.create(ctx, backend("steady", farNode, app), client("client", proxyNode, false)); err != nil {
		return err
	}
	late, err := f.started(ctx, gated(backend("late", remoteNode, app)))
	if err != nil {
		return err
	}
	// Pod late must really be serving, or holding it back would prove nothing.
	if _, err := await(ctx, 30*time.Second, func() (answers, error) { return f.get(ctx, "client", late.Status.PodIP, 8080, 1) }, all("late")); err != nil {
		return fmt.Errorf("pod late is not serving on its own address: %w", err)
	}
	svc, err := f.service(ctx, "changes", nil)
	if err != nil {
		return err
	}
	p, stop, err := launch(ctx, env, bin)
	if err != nil {
		return err
	}
	defer stop()

	ip := svc.Spec.ClusterIP
	batch := func() (answers, error) { return f.get(ctx, "client", ip, 80, 20) }
	if a, err := await(ctx, 45*time.Second, batch, all("steady")); err != nil {
		return fmt.Errorf("Service changes should send everything to pod steady while pod late is not ready: %v\n%s%s", err, a, said(p))
	}
	if _, err := f.exec(ctx, "late", "sh", "-c", "touch /tmp/ready && echo ready"); err != nil {
		return err
	}
	if a, err := await(ctx, 45*time.Second, batch, all("steady", "late")); err != nil {
		return fmt.Errorf("pod late became ready, and Service changes should now use it too: %v\n%s%s", err, a, said(p))
	}
	if err := f.deletePod(ctx, "steady", nil); err != nil {
		return err
	}
	if a, err := await(ctx, 45*time.Second, batch, all("late")); err != nil {
		return fmt.Errorf("pod steady was deleted, and requests should stop going to it: %v\n%s%s", err, a, said(p))
	}
	if err := f.create(ctx, backend("fresh", farNode, app)); err != nil {
		return err
	}
	if a, err := await(ctx, 45*time.Second, batch, all("late", "fresh")); err != nil {
		return fmt.Errorf("pod fresh was created and became ready, and Service changes should use it: %v\n%s%s", err, a, said(p))
	}
	return alive(p)
}

// stageNoEndpoints checks a Service with nothing behind it refuses
// connections at once, from a pod and from the node, rather than letting the
// packet wander off the default route until the client gives up — and that
// it stops refusing the moment a pod arrives.
func stageNoEndpoints(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)

	if err := f.create(ctx, client("client", proxyNode, false), client("host", proxyNode, true)); err != nil {
		return err
	}
	svc, err := f.service(ctx, "empty", nil)
	if err != nil {
		return err
	}
	p, stop, err := launch(ctx, env, bin)
	if err != nil {
		return err
	}
	defer stop()

	ip := svc.Spec.ClusterIP
	for _, from := range []string{"client", "host"} {
		if a, err := await(ctx, 45*time.Second, func() (answers, error) { return f.get(ctx, from, ip, 80, 3) }, refused); err != nil {
			return fmt.Errorf("Service empty has no endpoints, and a connection to %s:80 from pod %s should be refused straight away: %v\n%s%s", ip, from, err, a, said(p))
		}
	}
	if err := f.create(ctx, backend("arrival", farNode, map[string]string{"app": "empty"})); err != nil {
		return err
	}
	if a, err := await(ctx, 45*time.Second, func() (answers, error) { return f.get(ctx, "client", ip, 80, 5) }, all("arrival")); err != nil {
		return fmt.Errorf("pod arrival is ready behind Service empty, and it should be reached: %v\n%s%s", err, a, said(p))
	}
	if err := f.deletePod(ctx, "arrival", nil); err != nil {
		return err
	}
	if a, err := await(ctx, 45*time.Second, func() (answers, error) { return f.get(ctx, "client", ip, 80, 3) }, refused); err != nil {
		return fmt.Errorf("pod arrival was deleted, leaving Service empty with nothing again: %v\n%s%s", err, a, said(p))
	}
	return alive(p)
}

// nodePort creates a NodePort Service of this program's and returns it with
// the port the API server allocated.
func (f fixture) nodePort(ctx context.Context, name string, mutate func(*corev1.Service)) (*corev1.Service, int32, error) {
	svc, err := f.service(ctx, name, func(s *corev1.Service) {
		s.Spec.Type = corev1.ServiceTypeNodePort
		if mutate != nil {
			mutate(s)
		}
	})
	if err != nil {
		return nil, 0, err
	}
	return svc, svc.Spec.Ports[0].NodePort, nil
}

// stageNodePort checks a node port on the proxy's node reaches the Service
// from a pod on another node. The backend is on the proxy's node, so the
// reply passes back through it without any help.
func stageNodePort(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)

	if err := f.create(ctx,
		backend("np", proxyNode, map[string]string{"app": "np"}),
		client("remote", remoteNode, false),
		client("client", proxyNode, false),
	); err != nil {
		return err
	}
	svc, port, err := f.nodePort(ctx, "np", nil)
	if err != nil {
		return err
	}
	nodeIP, err := f.nodeIP(ctx, proxyNode)
	if err != nil {
		return err
	}
	p, stop, err := launch(ctx, env, bin)
	if err != nil {
		return err
	}
	defer stop()

	if a, err := await(ctx, 45*time.Second, func() (answers, error) { return f.get(ctx, "remote", nodeIP, port, 3) }, all("np")); err != nil {
		return fmt.Errorf("Service np has node port %d, and a pod on %s connecting to %s:%d should reach pod np: %v\n%s%s", port, remoteNode, nodeIP, port, err, a, said(p))
	}
	if a, err := await(ctx, 30*time.Second, func() (answers, error) { return f.get(ctx, "client", svc.Spec.ClusterIP, 80, 3) }, all("np")); err != nil {
		return fmt.Errorf("a NodePort Service is still a ClusterIP Service: %s:80 should reach pod np: %v\n%s%s", svc.Spec.ClusterIP, err, a, said(p))
	}
	return alive(p)
}

// stageMasquerade checks the program rewrites the source of traffic that
// would otherwise reply around it, and of no other.
//
// A pod on remoteNode reaches a node port on proxyNode whose only pod is on
// farNode: unless the source is rewritten to proxyNode, the pod replies
// straight to the client, which never asked it anything. A pod reaching its
// own Service and being picked would reply to itself without passing the
// node. A pod on proxyNode reaching a cluster IP needs neither, and its
// address must survive so the backend knows who called.
func stageMasquerade(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)

	if err := f.create(ctx,
		backend("far", farNode, map[string]string{"app": "far"}),
		backend("loner", proxyNode, map[string]string{"app": "loner"}),
		client("remote", remoteNode, false),
		client("client", proxyNode, false),
	); err != nil {
		return err
	}
	_, port, err := f.nodePort(ctx, "far", nil)
	if err != nil {
		return err
	}
	far, err := f.service(ctx, "far-internal", func(s *corev1.Service) { s.Spec.Selector = map[string]string{"app": "far"} })
	if err != nil {
		return err
	}
	loner, err := f.service(ctx, "loner", nil)
	if err != nil {
		return err
	}
	nodeIP, err := f.nodeIP(ctx, proxyNode)
	if err != nil {
		return err
	}
	clientPod, err := f.pod(ctx, "client")
	if err != nil {
		return err
	}
	p, stop, err := launch(ctx, env, bin)
	if err != nil {
		return err
	}
	defer stop()

	a, err := await(ctx, 45*time.Second, func() (answers, error) { return f.get(ctx, "remote", nodeIP, port, 3) }, func(a answers) error {
		if err := all("far")(a); err != nil {
			return err
		}
		if a.from["far"] != nodeIP {
			return fmt.Errorf("pod far saw the request come from %s, not from %s", a.from["far"], nodeIP)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("node port %d on %s forwards to pod far on %s; the reply only finds its way back if the source is rewritten to %s (masquerade): %v\n%s%s", port, proxyNode, farNode, nodeIP, err, a, said(p))
	}
	if a, err := await(ctx, 30*time.Second, func() (answers, error) { return f.get(ctx, "loner", loner.Spec.ClusterIP, 80, 3) }, all("loner")); err != nil {
		return fmt.Errorf("pod loner connecting to its own Service at %s:80 is sent back to itself, and only reaches itself if the source is rewritten (hairpin): %v\n%s%s", loner.Spec.ClusterIP, err, a, said(p))
	}
	a, err = await(ctx, 30*time.Second, func() (answers, error) { return f.get(ctx, "client", far.Spec.ClusterIP, 80, 3) }, func(a answers) error {
		if err := all("far")(a); err != nil {
			return err
		}
		if a.from["far"] != clientPod.Status.PodIP {
			return fmt.Errorf("pod far saw the request come from %s, and the client is %s", a.from["far"], clientPod.Status.PodIP)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("a pod reaching a cluster IP needs no masquerade, and the backend should see the client's own address: %v\n%s%s", err, a, said(p))
	}
	return alive(p)
}

// stageSessionAffinity checks ClientIP affinity: one client's new connections
// all reach the pod it first reached, until it has been quiet for longer than
// the timeout. Twenty requests over three pods land on one by chance once in
// a billion runs; seven spaced-out requests do so once in two thousand.
func stageSessionAffinity(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)

	app := map[string]string{"app": "sticky"}
	if err := f.create(ctx,
		backend("sticky-1", farNode, app), backend("sticky-2", remoteNode, app), backend("sticky-3", proxyNode, app),
		client("client", proxyNode, false),
	); err != nil {
		return err
	}
	timeout := int32(3)
	svc, err := f.service(ctx, "sticky", func(s *corev1.Service) {
		s.Spec.SessionAffinity = corev1.ServiceAffinityClientIP
		s.Spec.SessionAffinityConfig = &corev1.SessionAffinityConfig{ClientIP: &corev1.ClientIPConfig{TimeoutSeconds: &timeout}}
	})
	if err != nil {
		return err
	}
	p, stop, err := launch(ctx, env, bin)
	if err != nil {
		return err
	}
	defer stop()

	ip := svc.Spec.ClusterIP
	a, err := await(ctx, 60*time.Second, func() (answers, error) { return f.get(ctx, "client", ip, 80, 20) }, func(a answers) error {
		if a.failed > 0 {
			return fmt.Errorf("%d of %d requests failed", a.failed, a.n)
		}
		if len(a.by) != 1 {
			return fmt.Errorf("%d pods answered one client", len(a.by))
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("Service sticky has sessionAffinity ClientIP, and every new connection from one client should reach the same pod: %v\n%s%s", err, a, said(p))
	}

	// Quiet for longer than the timeout, the client is forgotten each time
	// and picks afresh.
	seen := map[string]bool{}
	for i := 0; i < 8; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(timeout+2) * time.Second):
			}
		}
		a, err := await(ctx, 10*time.Second, func() (answers, error) { return f.get(ctx, "client", ip, 80, 1) }, only("sticky-1", "sticky-2", "sticky-3"))
		if err != nil {
			return fmt.Errorf("Service sticky: %v\n%s%s", err, a, said(p))
		}
		for pod := range a.by {
			seen[pod] = true
		}
	}
	if len(seen) < 2 {
		return fmt.Errorf("Service sticky has an affinity timeout of %ds, and eight requests %ds apart all reached the same pod: affinity should lapse once a client has been quiet that long%s", timeout, timeout+2, said(p))
	}
	return alive(p)
}

// stageTerminatingEndpoints checks the fallback for a Service whose every pod
// is on its way out: ready endpoints win while there are any, then endpoints
// that are terminating but still serving take the traffic, and one that has
// stopped serving never does. The slices are written by hand over real pods,
// so each endpoint's conditions are exactly what the stage says.
func stageTerminatingEndpoints(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)

	if err := f.create(ctx,
		backend("leaving", farNode, nil), backend("staying", remoteNode, nil), backend("stopped", proxyNode, nil),
		client("client", proxyNode, false),
	); err != nil {
		return err
	}
	ips := map[string]string{}
	for _, name := range []string{"leaving", "staying", "stopped"} {
		pod, err := f.pod(ctx, name)
		if err != nil {
			return err
		}
		ips[name] = pod.Status.PodIP
	}
	svc, err := f.service(ctx, "draining", func(s *corev1.Service) { s.Spec.Selector = nil })
	if err != nil {
		return err
	}
	write := func(eps ...discoveryv1.Endpoint) error { return f.slice(ctx, "draining-1", "draining", eps) }
	if err := write(terminating(ips["leaving"], true), endpoint(ips["staying"], true), terminating(ips["stopped"], false)); err != nil {
		return err
	}
	p, stop, err := launch(ctx, env, bin)
	if err != nil {
		return err
	}
	defer stop()

	ip := svc.Spec.ClusterIP
	batch := func() (answers, error) { return f.get(ctx, "client", ip, 80, 15) }
	if a, err := await(ctx, 45*time.Second, batch, all("staying")); err != nil {
		return fmt.Errorf("Service draining has one ready endpoint, staying, and only it should be used while it is there: %v\n%s%s", err, a, said(p))
	}
	if err := write(terminating(ips["leaving"], true), terminating(ips["stopped"], false)); err != nil {
		return err
	}
	if a, err := await(ctx, 45*time.Second, batch, all("leaving")); err != nil {
		return fmt.Errorf("Service draining has no ready endpoint left; pod leaving is terminating and still serving, so it should take the traffic, and pod stopped is not serving at all: %v\n%s%s", err, a, said(p))
	}
	if err := write(terminating(ips["leaving"], false), terminating(ips["stopped"], false)); err != nil {
		return err
	}
	if a, err := await(ctx, 45*time.Second, func() (answers, error) { return f.get(ctx, "client", ip, 80, 3) }, refused); err != nil {
		return fmt.Errorf("no endpoint of Service draining is serving any more, so it has nothing behind it: %v\n%s%s", err, a, said(p))
	}
	return alive(p)
}

// stageInternalTrafficPolicy checks internalTrafficPolicy Local: traffic to
// the cluster IP from this node goes only to pods on this node, and with none
// here it goes nowhere, even though a pod elsewhere could answer.
func stageInternalTrafficPolicy(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)

	app := map[string]string{"app": "nearby"}
	if err := f.create(ctx,
		backend("here", proxyNode, app), backend("there", farNode, app),
		client("client", proxyNode, false),
	); err != nil {
		return err
	}
	local := corev1.ServiceInternalTrafficPolicyLocal
	svc, err := f.service(ctx, "nearby", func(s *corev1.Service) { s.Spec.InternalTrafficPolicy = &local })
	if err != nil {
		return err
	}
	p, stop, err := launch(ctx, env, bin)
	if err != nil {
		return err
	}
	defer stop()

	ip := svc.Spec.ClusterIP
	if a, err := await(ctx, 45*time.Second, func() (answers, error) { return f.get(ctx, "client", ip, 80, 20) }, all("here")); err != nil {
		return fmt.Errorf("Service nearby has internalTrafficPolicy Local, so a client on %s should only reach pod here, on the same node, and never pod there on %s: %v\n%s%s", proxyNode, farNode, err, a, said(p))
	}
	if err := f.deletePod(ctx, "here", nil); err != nil {
		return err
	}
	if a, err := await(ctx, 45*time.Second, func() (answers, error) { return f.get(ctx, "client", ip, 80, 3) }, failing); err != nil {
		return fmt.Errorf("pod here was deleted, leaving Service nearby no pod on %s; with internalTrafficPolicy Local its traffic goes nowhere rather than to another node: %v\n%s%s", proxyNode, err, a, said(p))
	}
	return alive(p)
}

// stageExternalTrafficPolicy checks externalTrafficPolicy Local: a node port
// sends only to pods on its own node, and does not masquerade, so the pod
// sees who really called. The cluster IP is internal traffic and still
// reaches every pod.
func stageExternalTrafficPolicy(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)

	app := map[string]string{"app": "keep"}
	if err := f.create(ctx,
		backend("here", proxyNode, app), backend("there", farNode, app),
		client("remote", remoteNode, false), client("client", proxyNode, false),
	); err != nil {
		return err
	}
	svc, port, err := f.nodePort(ctx, "keep", func(s *corev1.Service) {
		s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal
	})
	if err != nil {
		return err
	}
	nodeIP, err := f.nodeIP(ctx, proxyNode)
	if err != nil {
		return err
	}
	remote, err := f.pod(ctx, "remote")
	if err != nil {
		return err
	}
	remoteIP, err := f.nodeIP(ctx, remoteNode)
	if err != nil {
		return err
	}
	p, stop, err := launch(ctx, env, bin)
	if err != nil {
		return err
	}
	defer stop()

	nodePort := func() (answers, error) { return f.get(ctx, "remote", nodeIP, port, 10) }
	a, err := await(ctx, 45*time.Second, nodePort, func(a answers) error {
		if err := all("here")(a); err != nil {
			return err
		}
		// kindnet masquerades a pod's traffic to a node address as that of
		// the pod's own node, so either is the client's; the proxy node's
		// address is not.
		if from := a.from["here"]; from != remote.Status.PodIP && from != remoteIP {
			return fmt.Errorf("pod here saw the request come from %s, and the client is %s on %s (%s)", from, remote.Status.PodIP, remoteNode, remoteIP)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("Service keep has externalTrafficPolicy Local, so node port %d on %s should reach only pod here, on that node, without masquerading the client's address: %v\n%s%s", port, proxyNode, err, a, said(p))
	}
	if a, err := await(ctx, 30*time.Second, func() (answers, error) { return f.get(ctx, "client", svc.Spec.ClusterIP, 80, 30) }, all("here", "there")); err != nil {
		return fmt.Errorf("externalTrafficPolicy says nothing about the cluster IP: %s:80 should still reach both pods: %v\n%s%s", svc.Spec.ClusterIP, err, a, said(p))
	}
	if err := f.deletePod(ctx, "here", nil); err != nil {
		return err
	}
	if a, err := await(ctx, 45*time.Second, func() (answers, error) { return f.get(ctx, "remote", nodeIP, port, 3) }, failing); err != nil {
		return fmt.Errorf("pod here was deleted, leaving %s no pod of Service keep; with externalTrafficPolicy Local its node port goes nowhere rather than to another node: %v\n%s%s", proxyNode, err, a, said(p))
	}
	return alive(p)
}

// lbAddress stands for the address a cloud load balancer would hold. It is in
// TEST-NET-3, so nothing on the kind network answers it but the proxy.
const lbAddress = "203.0.113.10"

// loadBalancer creates a LoadBalancer Service of this program's and, playing
// the cloud controller kind does not have, writes lbAddress into its status.
func (f fixture) loadBalancer(ctx context.Context, name string, mutate func(*corev1.Service)) (*corev1.Service, error) {
	svc, err := f.service(ctx, name, func(s *corev1.Service) {
		s.Spec.Type = corev1.ServiceTypeLoadBalancer
		if mutate != nil {
			mutate(s)
		}
	})
	if err != nil {
		return nil, err
	}
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: lbAddress}}
	out, err := f.env.Client.CoreV1().Services(f.env.Namespace).UpdateStatus(ctx, svc, metav1.UpdateOptions{})
	if err != nil {
		return nil, fmt.Errorf("set load balancer address of %s: %w", name, err)
	}
	return out, nil
}

// stageLoadBalancer checks a load balancer's address, from the Service's
// status, reaches the Service from a pod and from the node, and is treated
// as traffic from outside: masqueraded, like a node port.
func stageLoadBalancer(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)

	if err := f.create(ctx,
		backend("lb", farNode, map[string]string{"app": "lb"}),
		client("client", proxyNode, false), client("host", proxyNode, true),
	); err != nil {
		return err
	}
	if _, err := f.loadBalancer(ctx, "lb", nil); err != nil {
		return err
	}
	nodeIP, err := f.nodeIP(ctx, proxyNode)
	if err != nil {
		return err
	}
	p, stop, err := launch(ctx, env, bin)
	if err != nil {
		return err
	}
	defer stop()

	for _, from := range []string{"client", "host"} {
		a, err := await(ctx, 45*time.Second, func() (answers, error) { return f.get(ctx, from, lbAddress, 80, 3) }, func(a answers) error {
			if err := all("lb")(a); err != nil {
				return err
			}
			if a.from["lb"] != nodeIP {
				return fmt.Errorf("pod lb saw the request come from %s, not from %s", a.from["lb"], nodeIP)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("Service lb has load balancer address %s in its status, and a request to %s:80 from pod %s should reach pod lb, masqueraded as traffic from outside the cluster is: %v\n%s%s", lbAddress, lbAddress, from, err, a, said(p))
		}
	}
	return alive(p)
}

// health is what a health check node port answered.
type health struct {
	status int
	body   struct {
		Service struct {
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
		} `json:"service"`
		LocalEndpoints int `json:"localEndpoints"`
	}
	raw string
}

// healthCheck asks a health check node port from a pod, the way a cloud load
// balancer asks each node.
func (f fixture) healthCheck(ctx context.Context, from, host string, port int32) (health, error) {
	out, err := f.exec(ctx, from, "sh", "-c", fmt.Sprintf("wget -qO- -T 2 http://%s:%d/ 2>&1", host, port))
	h := health{raw: strings.TrimSpace(out)}
	if err != nil && !strings.Contains(out, "wget:") {
		return h, fmt.Errorf("run request in pod %s: %w\n%s", from, err, out)
	}
	switch {
	case strings.Contains(out, "503"):
		h.status = 503
	case strings.Contains(out, "wget:"):
	default:
		h.status = 200
		if err := json.Unmarshal([]byte(h.raw), &h.body); err != nil {
			return h, fmt.Errorf("the health check answered 200 with a body that is not JSON: %s", h.raw)
		}
	}
	return h, nil
}

// stageHealthCheckNodePort checks the program answers a LoadBalancer
// Service's health check node port, which externalTrafficPolicy Local
// allocates so the load balancer only sends to nodes with a pod: 200 and the
// count of pods here while there are any, 503 when there are none.
func stageHealthCheckNodePort(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)

	app := map[string]string{"app": "checked"}
	if err := f.create(ctx,
		backend("here-1", proxyNode, app), backend("here-2", proxyNode, app), backend("there", farNode, app),
		client("remote", remoteNode, false),
	); err != nil {
		return err
	}
	svc, err := f.loadBalancer(ctx, "checked", func(s *corev1.Service) {
		s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal
	})
	if err != nil {
		return err
	}
	port := svc.Spec.HealthCheckNodePort
	if port == 0 {
		return fmt.Errorf("the API server allocated Service checked no health check node port")
	}
	nodeIP, err := f.nodeIP(ctx, proxyNode)
	if err != nil {
		return err
	}
	p, stop, err := launch(ctx, env, bin)
	if err != nil {
		return err
	}
	defer stop()

	expect := func(status, local int) func(context.Context) (bool, error) {
		return func(ctx context.Context) (bool, error) {
			h, err := f.healthCheck(ctx, "remote", nodeIP, port)
			if err != nil {
				return false, err
			}
			if h.status != status {
				return false, fmt.Errorf("answered %q", h.raw)
			}
			if status == 200 && (h.body.LocalEndpoints != local || h.body.Service.Name != "checked" || h.body.Service.Namespace != env.Namespace) {
				return false, fmt.Errorf("answered %s", h.raw)
			}
			return true, nil
		}
	}
	if err := poll(ctx, 45*time.Second, expect(200, 2)); err != nil {
		return fmt.Errorf("Service checked has health check node port %d and two pods on %s; http://%s:%d/ should answer 200 with {\"service\":{\"namespace\":%q,\"name\":\"checked\"},\"localEndpoints\":2}: %v%s", port, proxyNode, nodeIP, port, env.Namespace, err, said(p))
	}
	if err := f.deletePod(ctx, "here-1", nil); err != nil {
		return err
	}
	if err := f.deletePod(ctx, "here-2", nil); err != nil {
		return err
	}
	if err := poll(ctx, 45*time.Second, expect(503, 0)); err != nil {
		return fmt.Errorf("both pods of Service checked on %s are gone, and its health check should answer 503 so the load balancer stops sending here: %v%s", proxyNode, err, said(p))
	}
	return alive(p)
}

// poll retries cond until it holds or the timeout passes, and returns its
// last complaint.
func poll(ctx context.Context, timeout time.Duration, cond func(context.Context) (bool, error)) error {
	var last error
	err := waitFor(ctx, "the health check", timeout, func(ctx context.Context) (bool, error) {
		ok, err := cond(ctx)
		last = err
		return ok, nil
	})
	if err != nil && last != nil {
		return last
	}
	return err
}

// answered accepts a batch in which pod answered at least once. Datagrams
// are not retried, and a backend between two listens drops one now and then.
func answered(pod string) func(answers) error {
	return func(a answers) error {
		if a.by[pod] == 0 {
			return fmt.Errorf("pod %s never answered", pod)
		}
		return nil
	}
}

// stageUDP checks a UDP Service, and the conntrack entries a UDP proxy must
// clear. A client sending from one fixed port keeps a single entry alive for
// as long as it sends, so when its pod goes the entry still points at the
// pod; the program has to delete it for the client to reach the pod that is
// there now.
func stageUDP(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)

	app := map[string]string{"app": "dgram"}
	if err := f.create(ctx, backend("first", farNode, app), client("client", proxyNode, false)); err != nil {
		return err
	}
	svc, err := f.service(ctx, "dgram", func(s *corev1.Service) {
		s.Spec.Ports = []corev1.ServicePort{{Name: "dgram", Port: 9000, Protocol: corev1.ProtocolUDP, TargetPort: intstr.FromInt32(9000)}}
	})
	if err != nil {
		return err
	}
	p, stop, err := launch(ctx, env, bin)
	if err != nil {
		return err
	}
	defer stop()

	ip := svc.Spec.ClusterIP
	send := func(sport int) func() (answers, error) {
		return func() (answers, error) { return f.udp(ctx, "client", ip, 9000, 5, sport) }
	}
	if a, err := await(ctx, 45*time.Second, send(0), answered("first")); err != nil {
		return fmt.Errorf("datagrams to UDP Service dgram at %s:9000 never reached pod first: %v\n%s%s", ip, err, a, said(p))
	}
	if a, err := await(ctx, 20*time.Second, send(40000), answered("first")); err != nil {
		return fmt.Errorf("datagrams to %s:9000 from port 40000 never reached pod first: %v\n%s%s", ip, err, a, said(p))
	}
	if err := f.create(ctx, backend("second", remoteNode, app)); err != nil {
		return err
	}
	if err := f.deletePod(ctx, "first", nil); err != nil {
		return err
	}
	if a, err := await(ctx, 30*time.Second, send(40000), answered("second")); err != nil {
		return fmt.Errorf("pod first is gone and pod second has replaced it, and a client still sending from port 40000 should reach second: its conntrack entry points at first's address until something deletes it: %v\n%s%s", err, a, said(p))
	}
	return alive(p)
}

// written is the identity of the kernel objects a sync wrote: the table's
// handle, and the handles of the rules that mention one address. nft gives
// a rule a new handle whenever it is written, so a handle that survives a
// sync is a rule that sync left alone.
type written struct {
	table int
	rules []int
}

func writtenFor(ctx context.Context, ip string) (written, error) {
	objs, err := tableObjects(ctx)
	if err != nil {
		return written{}, err
	}
	var w written
	for _, o := range objs {
		if o.Table != nil {
			w.table = o.Table.Handle
		}
		if o.Rule != nil && strings.Contains(string(o.Rule.Expr), `"`+ip+`"`) {
			w.rules = append(w.rules, o.Rule.Handle)
		}
	}
	return w, nil
}

// stagePartialSync checks a sync rewrites only what changed. Service steady
// stays as it is while Service busy gains a pod and then is deleted; the
// rules for steady's pod must be the same rules, by handle, all along, and
// busy must leave nothing behind.
func stagePartialSync(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)

	if err := f.create(ctx,
		backend("steady", farNode, map[string]string{"app": "steady"}),
		backend("busy-1", remoteNode, map[string]string{"app": "busy"}),
		client("client", proxyNode, false),
	); err != nil {
		return err
	}
	steady, err := f.service(ctx, "steady", nil)
	if err != nil {
		return err
	}
	busy, err := f.service(ctx, "busy", nil)
	if err != nil {
		return err
	}
	pod, err := f.pod(ctx, "steady")
	if err != nil {
		return err
	}
	p, stop, err := launch(ctx, env, bin)
	if err != nil {
		return err
	}
	defer stop()

	reach := func(svc *corev1.Service, pods ...string) error {
		a, err := await(ctx, 45*time.Second, func() (answers, error) { return f.get(ctx, "client", svc.Spec.ClusterIP, 80, 3*len(pods)) }, all(pods...))
		if err != nil {
			return fmt.Errorf("Service %s should reach %s: %v\n%s%s", svc.Name, strings.Join(pods, ", "), err, a, said(p))
		}
		return nil
	}
	if err := reach(steady, "steady"); err != nil {
		return err
	}
	if err := reach(busy, "busy-1"); err != nil {
		return err
	}
	before, err := writtenFor(ctx, pod.Status.PodIP)
	if err != nil {
		return err
	}
	if len(before.rules) == 0 {
		return fmt.Errorf("no rule in table ip %s mentions %s, the address of Service steady's pod%s", table, pod.Status.PodIP, said(p))
	}
	same := func(what string) error {
		now, err := writtenFor(ctx, pod.Status.PodIP)
		if err != nil {
			return err
		}
		if now.table != before.table {
			return fmt.Errorf("%s, and table ip %s was deleted and made again: change the rules that changed, not the whole table%s", what, table, said(p))
		}
		if !slices.Equal(now.rules, before.rules) {
			return fmt.Errorf("%s, and the rules for Service steady's pod were rewritten (handles %v, now %v) though nothing about steady changed%s", what, before.rules, now.rules, said(p))
		}
		return nil
	}

	if err := f.create(ctx, backend("busy-2", farNode, map[string]string{"app": "busy"})); err != nil {
		return err
	}
	if err := reach(busy, "busy-1", "busy-2"); err != nil {
		return err
	}
	if err := same("Service busy gained a pod"); err != nil {
		return err
	}
	b1, err := f.pod(ctx, "busy-1")
	if err != nil {
		return err
	}
	if err := f.env.Client.CoreV1().Services(env.Namespace).Delete(ctx, "busy", metav1.DeleteOptions{}); err != nil {
		return err
	}
	var last error
	err = waitFor(ctx, "Service busy's rules to go", 30*time.Second, func(ctx context.Context) (bool, error) {
		w, err := writtenFor(ctx, b1.Status.PodIP)
		if err != nil {
			return false, err
		}
		last = fmt.Errorf("rules %v still mention %s", w.rules, b1.Status.PodIP)
		return len(w.rules) == 0, nil
	})
	if err != nil {
		return fmt.Errorf("Service busy was deleted, and its rules should go with it: %v%s", last, said(p))
	}
	if err := same("Service busy was deleted"); err != nil {
		return err
	}
	if err := reach(steady, "steady"); err != nil {
		return err
	}
	return alive(p)
}

// stageCleanup checks the program leaves the node as it found it when told
// to stop: SIGTERM, the signal a kubelet sends, removes its table and ends
// the program cleanly, well inside the grace period.
func stageCleanup(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)

	if err := f.create(ctx, backend("web", farNode, map[string]string{"app": "web"}), client("client", proxyNode, false)); err != nil {
		return err
	}
	svc, err := f.service(ctx, "web", nil)
	if err != nil {
		return err
	}
	p, stop, err := launch(ctx, env, bin)
	if err != nil {
		return err
	}
	defer stop()

	if a, err := await(ctx, 45*time.Second, func() (answers, error) { return f.get(ctx, "client", svc.Spec.ClusterIP, 80, 3) }, all("web")); err != nil {
		return fmt.Errorf("Service web should reach pod web: %v\n%s%s", err, a, said(p))
	}
	res := p.Stop(10 * time.Second)
	if res.ExitCode != 0 {
		return fmt.Errorf("the program was sent SIGTERM and exited %d; it should tidy up and exit 0 within 10s\nstderr:\n%s", res.ExitCode, tail(res.Stderr))
	}
	objs, err := tableObjects(ctx)
	if err != nil {
		return err
	}
	if objs != nil {
		return fmt.Errorf("the program exited, and table ip %s is still on %s: the kernel goes on rewriting traffic by rules nobody keeps up to date, so delete it on the way out", table, proxyNode)
	}
	return nil
}

// verdict is what a batch says about a Service, in a form two proxies can be
// compared on: who answered, on what port, seeing what client address.
func verdict(a answers) string {
	if len(a.by) == 0 {
		if refused(a) == nil {
			return "refused"
		}
		return "no answer"
	}
	var parts []string
	for _, pod := range a.pods() {
		parts = append(parts, fmt.Sprintf("%s on port %s from %s", pod, a.port[pod], a.from[pod]))
	}
	return strings.Join(parts, "; ")
}

// stageParity runs the program beside the real kube-proxy: each Service has
// a twin the real one serves, the same in every way but the label, and every
// way of reaching a Service must give the same answer through both. One way
// in no earlier stage asks about: a pod on the proxy's node reaching a node
// port whose externalTrafficPolicy is Local, with no endpoint on that node.
func stageParity(ctx context.Context, env *kube.Env, bin string) error {
	f := fixture{env}
	defer f.done(ctx)

	app := map[string]string{"app": "twin"}
	web := func(pod *corev1.Pod, port int32) *corev1.Pod {
		pod.Spec.Containers[0].Ports = []corev1.ContainerPort{{Name: "web", ContainerPort: port}}
		return pod
	}
	if err := f.create(ctx,
		web(backend("twin-a", farNode, app), 8080), web(backend("twin-b", remoteNode, app), 8081),
		client("client", proxyNode, false), client("remote", remoteNode, false),
	); err != nil {
		return err
	}
	nodeIP, err := f.nodeIP(ctx, proxyNode)
	if err != nil {
		return err
	}
	type twin struct{ real, ours *corev1.Service }
	pair := func(name string, mutate func(*corev1.Service)) (twin, error) {
		var t twin
		var err error
		if t.ours, err = f.service(ctx, name+"-ours", mutate); err != nil {
			return t, err
		}
		t.real, err = f.service(ctx, name+"-real", func(s *corev1.Service) {
			if mutate != nil {
				mutate(s)
			}
			delete(s.Labels, proxyLabel)
		})
		return t, err
	}
	twins, err := pair("twin", func(s *corev1.Service) {
		s.Spec.Type = corev1.ServiceTypeNodePort
		s.Spec.Selector = app
		s.Spec.Ports[0].TargetPort = intstr.FromString("web")
	})
	if err != nil {
		return err
	}
	empty, err := pair("empty", nil)
	if err != nil {
		return err
	}
	local, err := pair("local", func(s *corev1.Service) {
		s.Spec.Type = corev1.ServiceTypeNodePort
		s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal
		s.Spec.Selector = app
		s.Spec.Ports[0].TargetPort = intstr.FromString("web")
	})
	if err != nil {
		return err
	}
	p, stop, err := launch(ctx, env, bin)
	if err != nil {
		return err
	}
	defer stop()

	type probe struct {
		what string
		from string
		addr func(*corev1.Service) (string, int32)
		want func(answers) error
	}
	clusterIP := func(s *corev1.Service) (string, int32) { return s.Spec.ClusterIP, 80 }
	nodePort := func(s *corev1.Service) (string, int32) { return nodeIP, s.Spec.Ports[0].NodePort }
	for _, c := range []struct {
		probe
		t twin
	}{
		{probe{"the cluster IP, from a pod on " + proxyNode, "client", clusterIP, all("twin-a", "twin-b")}, twins},
		{probe{"the node port on " + proxyNode + ", from a pod on " + remoteNode, "remote", nodePort, all("twin-a", "twin-b")}, twins},
		{probe{"the node port on " + proxyNode + " of a Service with externalTrafficPolicy Local and no pod there, from a pod on " + proxyNode, "client", nodePort, all("twin-a", "twin-b")}, local},
		{probe{"the cluster IP of a Service with no endpoints", "client", clusterIP, refused}, empty},
	} {
		got := map[string]string{}
		for _, svc := range []*corev1.Service{c.t.real, c.t.ours} {
			host, port := c.addr(svc)
			a, err := await(ctx, 45*time.Second, func() (answers, error) { return f.get(ctx, c.from, host, port, 12) }, c.want)
			if err != nil {
				who := "the real kube-proxy"
				if svc == c.t.ours {
					who = "your proxy"
				}
				return fmt.Errorf("Service %s, through %s, at %s:%d (%s): %v\n%s%s", svc.Name, who, host, port, c.what, err, a, said(p))
			}
			got[svc.Name] = verdict(a)
		}
		if got[c.t.real.Name] != got[c.t.ours.Name] {
			return fmt.Errorf("%s answers differently through the two proxies:\n  real kube-proxy (%s): %s\n  yours (%s): %s%s",
				c.what, c.t.real.Name, got[c.t.real.Name], c.t.ours.Name, got[c.t.ours.Name], said(p))
		}
	}
	return alive(p)
}
