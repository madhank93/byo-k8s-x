// A kube-proxy: Services and EndpointSlices in, nftables rules out.
//
// It runs as root on a node, watches the Services labelled
// service.kubernetes.io/service-proxy-name=byok8s and their EndpointSlices,
// and reports each Service with a cluster IP and the ready addresses behind it.
// Its rules live in one nftables table, ip byok8s, and nowhere else.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	listersv1 "k8s.io/client-go/listers/core/v1"
	discoverylisters "k8s.io/client-go/listers/discovery/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	proxyLabel = "service.kubernetes.io/service-proxy-name"
	proxyName  = "byok8s"
	table      = "byok8s"

	// masqMark is the packet mark bit meaning "rewrite this source on the
	// way out". kube-proxy uses 0x4000; a bit of our own keeps the two
	// proxies' decisions apart.
	masqMark = 0x10000
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := clientcmd.BuildConfigFromFlags("", os.Getenv("KUBECONFIG"))
	if err != nil {
		return err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	// Only this proxy's objects: the EndpointSlice controller copies a
	// Service's labels onto its slices, so one selector serves both.
	factory := informers.NewSharedInformerFactoryWithOptions(cs, 0,
		informers.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.LabelSelector = proxyLabel + "=" + proxyName
		}))
	node, err := os.Hostname()
	if err != nil {
		return err
	}
	p := &proxier{
		node:      node,
		services:  factory.Core().V1().Services().Lister(),
		slices:    factory.Discovery().V1().EndpointSlices().Lister(),
		changed:   make(chan struct{}, 1),
		reported:  map[string]string{},
		reportedE: map[string]string{},
		health:    map[int32]*healthServer{},
	}
	poke := cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { p.poke() },
		UpdateFunc: func(any, any) { p.poke() },
		DeleteFunc: func(any) { p.poke() },
	}
	if _, err := factory.Core().V1().Services().Informer().AddEventHandler(poke); err != nil {
		return err
	}
	if _, err := factory.Discovery().V1().EndpointSlices().Informer().AddEventHandler(poke); err != nil {
		return err
	}
	factory.Start(ctx.Done())
	factory.WaitForCacheSync(ctx.Done())

	p.poke()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-p.changed:
			if err := p.sync(); err != nil {
				fmt.Fprintln(os.Stderr, "sync:", err)
			}
		}
	}
}

// proxier turns the cluster's state into this node's rules. Events only mark
// it dirty; one sync then reads everything from the listers, so a burst of
// changes costs one pass.
type proxier struct {
	node     string // the node this runs on: its hostname
	services listersv1.ServiceLister
	slices   discoverylisters.EndpointSliceLister
	changed  chan struct{}

	reported  map[string]string // service key -> cluster IP last printed
	reportedE map[string]string // service key -> endpoints last printed

	health map[int32]*healthServer // health check node port -> its server
	udp    map[string][]string     // UDP service port chain -> endpoint IPs last written
}

func (p *proxier) poke() {
	select {
	case p.changed <- struct{}{}:
	default:
	}
}

func (p *proxier) sync() error {
	svcs, err := p.services.List(labels.Everything())
	if err != nil {
		return err
	}
	sort.Slice(svcs, func(i, j int) bool { return key(svcs[i]) < key(svcs[j]) })
	var ports []servicePort
	checks := map[int32]healthCheck{}
	for _, s := range svcs {
		if !proxied(s) {
			continue
		}
		if p.reported[key(s)] != s.Spec.ClusterIP {
			p.reported[key(s)] = s.Spec.ClusterIP
			fmt.Printf("service %s %s\n", key(s), s.Spec.ClusterIP)
		}
		eps, err := p.endpoints(s)
		if err != nil {
			return err
		}
		var ips []string
		for _, list := range eps {
			for _, e := range list {
				if !slices.Contains(ips, e.ip) {
					ips = append(ips, e.ip)
				}
			}
		}
		sort.Strings(ips)
		if joined := strings.Join(ips, ","); p.reportedE[key(s)] != joined {
			p.reportedE[key(s)] = joined
			fmt.Printf("endpoints %s %s\n", key(s), joined)
		}
		if s.Spec.HealthCheckNodePort != 0 {
			local := map[string]bool{}
			for _, list := range eps {
				for _, e := range list {
					if e.node == p.node {
						local[e.ip] = true
					}
				}
			}
			checks[s.Spec.HealthCheckNodePort] = healthCheck{namespace: s.Namespace, name: s.Name, local: len(local)}
		}
		for _, sp := range s.Spec.Ports {
			ports = append(ports, servicePort{node: p.node, svc: s, port: sp, endpoints: eps[sp.Name]})
		}
	}
	p.serveHealth(checks)
	if err := p.apply(render(ports)); err != nil {
		return err
	}
	p.forgetStaleUDP(ports)
	return nil
}

// forgetStaleUDP deletes the conntrack entries the new rules make wrong. UDP
// has no connection to close, so a client that keeps sending from one port
// keeps its entry alive, and conntrack keeps rewriting it to the pod it chose
// first, long after that pod is gone.
func (p *proxier) forgetStaleUDP(ports []servicePort) {
	next := map[string][]string{}
	for _, sp := range ports {
		if sp.port.Protocol != corev1.ProtocolUDP {
			continue
		}
		var ips []string
		for _, ep := range sp.endpoints {
			ips = append(ips, ep.ip)
		}
		next[sp.chain()] = ips
		prev := p.udp[sp.chain()]
		for _, ip := range prev {
			if !slices.Contains(ips, ip) {
				conntrackDelete("--dst-nat", ip)
			}
		}
	}
	for k, prev := range p.udp {
		if _, ok := next[k]; !ok {
			for _, ip := range prev {
				conntrackDelete("--dst-nat", ip)
			}
		}
	}
	p.udp = next
}

// conntrackDelete deletes the UDP entries matching filter. conntrack exits 1
// when there was nothing to delete, which is no failure.
func conntrackDelete(filter ...string) {
	out, err := exec.Command("conntrack", append([]string{"-D", "-p", "udp"}, filter...)...).CombinedOutput()
	if err != nil && !strings.Contains(string(out), "0 flow entries") {
		fmt.Fprintf(os.Stderr, "conntrack %v: %v\n%s", filter, err, out)
	}
}

// healthCheck is what a health check node port reports: whose it is, and how
// many of its pods are on this node.
type healthCheck struct {
	namespace, name string
	local           int
}

type healthServer struct {
	srv   *http.Server
	mu    sync.Mutex
	state healthCheck
}

// ServeHTTP answers a load balancer's probe: 200 while this node has pods of
// the Service, 503 when it has none, so the load balancer sends elsewhere.
func (h *healthServer) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	h.mu.Lock()
	st := h.state
	h.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if st.local == 0 {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"service":             map[string]string{"namespace": st.namespace, "name": st.name},
		"localEndpoints":      st.local,
		"serviceProxyHealthy": true,
	})
}

// serveHealth opens a listener for every wanted health check node port,
// closes the ones no longer wanted, and updates what the rest report. A port
// that cannot be opened is tried again on the next sync.
func (p *proxier) serveHealth(want map[int32]healthCheck) {
	for port, h := range p.health {
		if _, ok := want[port]; !ok {
			_ = h.srv.Close()
			delete(p.health, port)
		}
	}
	for port, st := range want {
		h, ok := p.health[port]
		if !ok {
			ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
			if err != nil {
				fmt.Fprintln(os.Stderr, "health check:", err)
				continue
			}
			h = &healthServer{}
			h.srv = &http.Server{Handler: h}
			go func() { _ = h.srv.Serve(ln) }()
			p.health[port] = h
		}
		h.mu.Lock()
		h.state = st
		h.mu.Unlock()
	}
}

// servicePort is one port of one Service: the unit a rule is written for.
type servicePort struct {
	node      string // this node's name, for the traffic policies
	svc       *corev1.Service
	port      corev1.ServicePort
	endpoints []endpoint
}

// chain names the chain holding one service port's rules. Namespace and name
// are DNS labels, and nft accepts '/' and '.' in a chain name.
func (sp servicePort) chain() string {
	return fmt.Sprintf("svc-%s/%s/%d", key(sp.svc), proto(sp.port.Protocol), sp.port.Port)
}

// externalChain names the chain for traffic that reached a service port from
// outside the cluster's own addressing: through a node port.
func (sp servicePort) externalChain() string {
	return fmt.Sprintf("ext-%s/%s/%d", key(sp.svc), proto(sp.port.Protocol), sp.port.Port)
}

// endpointChain names the chain that sends a service port's traffic to one
// endpoint.
func (sp servicePort) endpointChain(ep endpoint) string {
	return fmt.Sprintf("ep-%s/%s/%d/%s", key(sp.svc), proto(sp.port.Protocol), sp.port.Port, ep.ip)
}

// affinitySet names the set of clients that last reached one endpoint, for
// a Service with ClientIP session affinity.
func (sp servicePort) affinitySet(ep endpoint) string {
	return fmt.Sprintf("aff-%s/%s/%d/%s", key(sp.svc), proto(sp.port.Protocol), sp.port.Port, ep.ip)
}

// affinity is how long a client sticks to the endpoint it last reached, or
// zero when the Service does not ask for that.
func (sp servicePort) affinity() int32 {
	if sp.svc.Spec.SessionAffinity != corev1.ServiceAffinityClientIP {
		return 0
	}
	if c := sp.svc.Spec.SessionAffinityConfig; c != nil && c.ClientIP != nil && c.ClientIP.TimeoutSeconds != nil {
		return *c.ClientIP.TimeoutSeconds
	}
	return corev1.DefaultClientIPServiceAffinitySeconds
}

// localChain names the chain that picks among this node's endpoints only.
func (sp servicePort) localChain() string {
	return fmt.Sprintf("local-%s/%s/%d", key(sp.svc), proto(sp.port.Protocol), sp.port.Port)
}

func (sp servicePort) internalLocal() bool {
	p := sp.svc.Spec.InternalTrafficPolicy
	return p != nil && *p == corev1.ServiceInternalTrafficPolicyLocal
}

// externalLocal applies only to traffic from outside: through a node port,
// or a load balancer.
func (sp servicePort) externalLocal() bool {
	return sp.svc.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyLocal &&
		(sp.svc.Spec.Type == corev1.ServiceTypeNodePort || sp.svc.Spec.Type == corev1.ServiceTypeLoadBalancer)
}

// internalChain is where traffic to the cluster IP goes.
func (sp servicePort) internalChain() string {
	if sp.internalLocal() {
		return sp.localChain()
	}
	return sp.chain()
}

// local is the endpoints on this node.
func (sp servicePort) local() []endpoint {
	var out []endpoint
	for _, ep := range sp.endpoints {
		if ep.node == sp.node {
			out = append(out, ep)
		}
	}
	return out
}

// loadBalancerIPs is the addresses a cloud load balancer reported for the
// Service, which send their traffic to this node as they found it.
func (sp servicePort) loadBalancerIPs() []string {
	if sp.svc.Spec.Type != corev1.ServiceTypeLoadBalancer {
		return nil
	}
	var out []string
	for _, in := range sp.svc.Status.LoadBalancer.Ingress {
		if in.IP != "" && !strings.Contains(in.IP, ":") {
			out = append(out, in.IP)
		}
	}
	return out
}

func proto(p corev1.Protocol) string { return strings.ToLower(string(p)) }

// render writes the whole table. Adding the table first makes the delete
// valid whether or not one exists, and nft applies the file as one
// transaction, so the node never sees a moment with no rules.
//
// Traffic is dispatched by one lookup: a verdict map keyed on destination
// address, protocol and port sends each packet to its service port's chain.
func render(ports []servicePort) string {
	var b strings.Builder
	fmt.Fprintf(&b, "add table ip %s\ndelete table ip %s\n", table, table)
	fmt.Fprintf(&b, "table ip %s {\n", table)
	fmt.Fprintf(&b, `	chain nat-prerouting {
		type nat hook prerouting priority dstnat; policy accept;
		jump services
	}
	chain nat-output {
		type nat hook output priority -100; policy accept;
		jump services
	}
	map service-ips {
		type ipv4_addr . inet_proto . inet_service : verdict
	}
	chain nat-postrouting {
		type nat hook postrouting priority srcnat; policy accept;
		meta mark & %#x != 0 masquerade
	}
	chain mark-for-masquerade {
		meta mark set meta mark | %#x
	}
	map service-nodeports {
		type inet_proto . inet_service : verdict
	}
	chain services {
		ip daddr . meta l4proto . th dport vmap @service-ips
		fib daddr type local meta l4proto . th dport vmap @service-nodeports
	}
	map no-endpoint-services {
		type ipv4_addr . inet_proto . inet_service : verdict
	}
	chain filter-forward {
		type filter hook forward priority filter; policy accept;
		jump no-endpoints
	}
	chain filter-output {
		type filter hook output priority filter; policy accept;
		jump no-endpoints
	}
	chain no-endpoints {
		ip daddr . meta l4proto . th dport vmap @no-endpoint-services
	}
	chain reject-chain {
		reject
	}
`, masqMark, masqMark)
	for _, sp := range ports {
		if len(sp.endpoints) == 0 {
			continue
		}
		aff := sp.affinity()
		if aff > 0 {
			// Each endpoint remembers its clients for the timeout; a client
			// found in one of the sets goes back to that endpoint.
			for _, ep := range sp.endpoints {
				fmt.Fprintf(&b, "\tset %s {\n\t\ttype ipv4_addr\n\t\tflags dynamic,timeout\n\t\ttimeout %ds\n\t}\n", sp.affinitySet(ep), aff)
			}
		}
		writePick(&b, sp, sp.chain(), sp.endpoints)
		if sp.internalLocal() || sp.externalLocal() {
			writePick(&b, sp, sp.localChain(), sp.local())
		}
		if sp.externalLocal() {
			// The client's address is kept, and the pod's reply still passes
			// back through here because the pod is on this node.
			fmt.Fprintf(&b, "\tchain %s {\n\t\tgoto %s\n\t}\n", sp.externalChain(), sp.localChain())
		} else {
			// Traffic from outside may come from anywhere, and its reply would
			// go straight back from the pod's node, around this one. Marking
			// it for masquerade makes the reply return here to be un-rewritten.
			fmt.Fprintf(&b, "\tchain %s {\n\t\tjump mark-for-masquerade\n\t\tgoto %s\n\t}\n", sp.externalChain(), sp.chain())
		}
		for _, ep := range sp.endpoints {
			fmt.Fprintf(&b, "\tchain %s {\n", sp.endpointChain(ep))
			// A pod sent to itself would answer itself directly, around the
			// rewrite; masquerading makes the reply come back through the node.
			fmt.Fprintf(&b, "\t\tip saddr %s jump mark-for-masquerade\n", ep.ip)
			if aff > 0 {
				fmt.Fprintf(&b, "\t\tupdate @%s { ip saddr }\n", sp.affinitySet(ep))
			}
			fmt.Fprintf(&b, "\t\tmeta l4proto %s dnat to %s:%d\n", proto(sp.port.Protocol), ep.ip, ep.port)
			b.WriteString("\t}\n")
		}
	}
	b.WriteString("}\n")
	for _, sp := range ports {
		// A cluster IP with nothing behind it is not DNATed, so its packets
		// reach the filter hooks with the address unchanged and are refused
		// there, instead of being routed out of the node to time out.
		if len(sp.endpoints) == 0 {
			for _, ip := range append([]string{sp.svc.Spec.ClusterIP}, sp.loadBalancerIPs()...) {
				fmt.Fprintf(&b, "add element ip %s no-endpoint-services { %s . %s . %d : goto reject-chain }\n",
					table, ip, proto(sp.port.Protocol), sp.port.Port)
			}
			continue
		}
		fmt.Fprintf(&b, "add element ip %s service-ips { %s . %s . %d : goto %s }\n",
			table, sp.svc.Spec.ClusterIP, proto(sp.port.Protocol), sp.port.Port, sp.internalChain())
		// A load balancer's address is reached from outside, like a node port.
		for _, ip := range sp.loadBalancerIPs() {
			fmt.Fprintf(&b, "add element ip %s service-ips { %s . %s . %d : goto %s }\n",
				table, ip, proto(sp.port.Protocol), sp.port.Port, sp.externalChain())
		}
		// A node port is open on every address the node owns, which is
		// what fib daddr type local matches.
		if sp.port.NodePort != 0 {
			fmt.Fprintf(&b, "add element ip %s service-nodeports { %s . %d : goto %s }\n",
				table, proto(sp.port.Protocol), sp.port.NodePort, sp.externalChain())
		}
	}
	return b.String()
}

// writePick writes a chain that sends each new connection to one of eps, or
// drops it when eps is empty: a traffic policy of Local with no pod on this
// node means the traffic has nowhere to go, even if pods elsewhere could
// answer.
func writePick(b *strings.Builder, sp servicePort, chain string, eps []endpoint) {
	fmt.Fprintf(b, "\tchain %s {\n", chain)
	if len(eps) == 0 {
		b.WriteString("\t\tdrop\n\t}\n")
		return
	}
	if sp.affinity() > 0 {
		for _, ep := range eps {
			fmt.Fprintf(b, "\t\tip saddr @%s goto %s\n", sp.affinitySet(ep), sp.endpointChain(ep))
		}
	}
	// numgen picks an endpoint per new connection; conntrack keeps the rest
	// of the connection on it.
	var picks []string
	for i, ep := range eps {
		picks = append(picks, fmt.Sprintf("%d : goto %s", i, sp.endpointChain(ep)))
	}
	fmt.Fprintf(b, "\t\tnumgen random mod %d vmap { %s }\n", len(eps), strings.Join(picks, ", "))
	b.WriteString("\t}\n")
}

func (p *proxier) apply(ruleset string) error {
	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(ruleset)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("nft: %v\n%s", err, out)
	}
	return nil
}

// endpoint is one ready address behind a service port, and the port number
// that pod gives it. A targetPort can be a name, and each pod may give the
// name a different number; the slice records each pod's.
type endpoint struct {
	ip   string
	port int32
	node string
}

// endpoints joins every EndpointSlice of a Service into one sorted list per
// service port, keyed by port name. A Service with many pods has many
// slices, pods that number a named port differently land in different ones,
// and an address can briefly appear in two while the controller moves it.
func (p *proxier) endpoints(s *corev1.Service) (map[string][]endpoint, error) {
	sel := labels.SelectorFromSet(labels.Set{discoveryv1.LabelServiceName: s.Name})
	list, err := p.slices.EndpointSlices(s.Namespace).List(sel)
	if err != nil {
		return nil, err
	}
	ready, fallback := map[string][]endpoint{}, map[string][]endpoint{}
	for _, sl := range list {
		if sl.AddressType != discoveryv1.AddressTypeIPv4 {
			continue
		}
		for _, port := range sl.Ports {
			if port.Port == nil {
				continue
			}
			name := ""
			if port.Name != nil {
				name = *port.Name
			}
			for _, e := range sl.Endpoints {
				// A nil condition means true for ready, and the same as ready
				// for serving: both fields are newer than the API.
				isReady := e.Conditions.Ready == nil || *e.Conditions.Ready
				serving := isReady
				if e.Conditions.Serving != nil {
					serving = *e.Conditions.Serving
				}
				into := ready
				if !isReady {
					if !serving || e.Conditions.Terminating == nil || !*e.Conditions.Terminating {
						continue
					}
					into = fallback
				}
				ep := endpoint{ip: e.Addresses[0], port: *port.Port}
				if e.NodeName != nil {
					ep.node = *e.NodeName
				}
				if !slices.Contains(into[name], ep) {
					into[name] = append(into[name], ep)
				}
			}
		}
	}
	// Pods that are terminating but still serving take the traffic only when
	// no pod is ready: better a pod on its way out than none at all.
	out := ready
	for name, eps := range fallback {
		if len(out[name]) == 0 {
			out[name] = eps
		}
	}
	for _, eps := range out {
		sort.Slice(eps, func(i, j int) bool { return eps[i].ip < eps[j].ip })
	}
	return out, nil
}

// proxied reports whether a Service has a virtual IP for a proxy to serve:
// headless and ExternalName Services do not.
func proxied(s *corev1.Service) bool {
	return s.Spec.ClusterIP != "" && s.Spec.ClusterIP != corev1.ClusterIPNone &&
		s.Spec.Type != corev1.ServiceTypeExternalName
}

func key(s *corev1.Service) string { return s.Namespace + "/" + s.Name }
