// A kubelet: register a Node, keep it reported, and run the pods the
// scheduler assigns to it.
//
//	app --kubeconfig PATH --hostname-override NAME [--register-with-taints K=V:EFFECT,…]
//	    --root-dir DIR --containerd-namespace NS --pod-manifest-path DIR --port N
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/md5"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/opencontainers/runtime-spec/specs-go"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

type kubelet struct {
	cs     kubernetes.Interface
	name   string
	taints []corev1.Taint
	node   *corev1.Node
	ctr    *client.Client
	root   string
	ip     string
	port   int
	// capacity is what the node reports it has.
	capacity corev1.ResourceList
	pods     cache.Store

	mu      sync.Mutex
	workers map[types.UID]bool
	// static is the pods read from manifest files, by UID.
	static map[types.UID]*corev1.Pod
	// readySince is when Ready last changed: a heartbeat refreshes
	// lastHeartbeatTime, never lastTransitionTime.
	readySince metav1.Time
}

func run() error {
	kubeconfig := flag.String("kubeconfig", "", "path to the kubeconfig")
	name := flag.String("hostname-override", "", "the Node's name")
	taints := flag.String("register-with-taints", "", "taints to register the Node with, K=V:EFFECT,…")
	root := flag.String("root-dir", "/var/lib/kubelet", "where the kubelet keeps pod logs and volumes")
	ns := flag.String("containerd-namespace", "", "the containerd namespace pods run in, never k8s.io: the CRI owns that one")
	manifests := flag.String("pod-manifest-path", "", "a directory of static pod manifests")
	port := flag.Int("port", 10250, "the port the kubelet serves its API on")
	flag.Parse()
	if *name == "" {
		return fmt.Errorf("--hostname-override is required")
	}
	if *ns == "" || *ns == "k8s.io" {
		return fmt.Errorf("--containerd-namespace must name a namespace of the kubelet's own, not k8s.io")
	}

	cfg, err := clientcmd.BuildConfigFromFlags("", *kubeconfig)
	if err != nil {
		return err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	ctr, err := client.New("/run/containerd/containerd.sock", client.WithDefaultNamespace(*ns))
	if err != nil {
		return err
	}
	defer ctr.Close()
	k := &kubelet{cs: cs, name: *name, ctr: ctr, root: *root, port: *port, workers: map[types.UID]bool{}, static: map[types.UID]*corev1.Pod{}}
	if k.taints, err = parseTaints(*taints); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	node, err := k.register(ctx)
	if err != nil {
		return err
	}
	k.node = node
	k.readySince = metav1.Now()
	m, err := readMachine()
	if err != nil {
		return err
	}
	k.ip = m.ip
	k.capacity = corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewQuantity(int64(runtime.NumCPU()), resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(m.memBytes, resource.BinarySI),
		corev1.ResourcePods:   *resource.NewQuantity(110, resource.DecimalSI),
	}
	fmt.Println("registered", k.name)
	k.every(ctx, 10*time.Second, k.postStatus)
	k.every(ctx, 10*time.Second, k.renewLease)
	k.watchPods(ctx)
	if err := k.serve(ctx); err != nil {
		return err
	}
	if *manifests != "" {
		k.every(ctx, 2*time.Second, func(context.Context) error { return k.loadManifests(*manifests) })
	}
	k.every(ctx, time.Second, k.housekeeping)
	<-ctx.Done()
	return nil
}

// every runs f now and then once per interval until ctx ends, logging what
// fails: one missed heartbeat is not a reason to stop.
func (k *kubelet) every(ctx context.Context, interval time.Duration, f func(context.Context) error) {
	go func() {
		for {
			if err := f(ctx); err != nil && ctx.Err() == nil {
				fmt.Fprintln(os.Stderr, "error:", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval):
			}
		}
	}()
}

// postStatus reports the machine and a fresh Ready heartbeat through the
// Node's status subresource.
func (k *kubelet) postStatus(ctx context.Context) error {
	m, err := readMachine()
	if err != nil {
		return err
	}
	now := metav1.Now()
	resources := corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewQuantity(int64(runtime.NumCPU()), resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(m.memBytes, resource.BinarySI),
		corev1.ResourcePods:   *resource.NewQuantity(110, resource.DecimalSI),
	}
	status := corev1.NodeStatus{
		Capacity:    resources,
		Allocatable: resources,
		Conditions: []corev1.NodeCondition{{
			Type:               corev1.NodeReady,
			Status:             corev1.ConditionTrue,
			Reason:             "KubeletReady",
			Message:            "kubelet is posting ready status",
			LastHeartbeatTime:  now,
			LastTransitionTime: k.readySince,
		}},
		Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: m.ip},
			{Type: corev1.NodeHostName, Address: k.name},
		},
		DaemonEndpoints: corev1.NodeDaemonEndpoints{KubeletEndpoint: corev1.DaemonEndpoint{Port: int32(k.port)}},
		NodeInfo: corev1.NodeSystemInfo{
			MachineID:       m.machineID,
			KernelVersion:   m.kernel,
			OSImage:         m.osImage,
			OperatingSystem: runtime.GOOS,
			Architecture:    runtime.GOARCH,
			KubeletVersion:  "v0.0.0-byok8s",
		},
	}
	// A strategic merge patch merges conditions and addresses by type, so a
	// condition another component wrote survives.
	patch, err := json.Marshal(map[string]any{"status": status})
	if err != nil {
		return err
	}
	_, err = k.cs.CoreV1().Nodes().Patch(ctx, k.name, types.StrategicMergePatchType, patch, metav1.PatchOptions{}, "status")
	return err
}

type machine struct {
	memBytes                       int64
	ip, kernel, osImage, machineID string
}

// readMachine reads what the node is from the files Linux keeps about it.
func readMachine() (*machine, error) {
	m := &machine{}
	var memKi int64
	if err := scanFile("/proc/meminfo", func(l string) {
		fmt.Sscanf(l, "MemTotal: %d kB", &memKi)
	}); err != nil {
		return nil, err
	}
	m.memBytes = memKi * 1024
	if err := scanFile("/etc/os-release", func(l string) {
		if v, ok := strings.CutPrefix(l, "PRETTY_NAME="); ok {
			m.osImage = strings.Trim(v, `"`)
		}
	}); err != nil {
		return nil, err
	}
	kernel, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return nil, err
	}
	m.kernel = strings.TrimSpace(string(kernel))
	id, _ := os.ReadFile("/etc/machine-id")
	m.machineID = strings.TrimSpace(string(id))

	// The node's address is what its own hostname resolves to.
	host, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if ip.To4() != nil {
			m.ip = ip.String()
			break
		}
	}
	if m.ip == "" {
		return nil, fmt.Errorf("hostname %s has no IPv4 address", host)
	}
	return m, nil
}

func scanFile(path string, line func(string)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		line(s.Text())
	}
	return s.Err()
}

// parseTaints reads the --register-with-taints form: KEY[=VALUE]:EFFECT,…
func parseTaints(s string) ([]corev1.Taint, error) {
	var out []corev1.Taint
	for _, spec := range strings.Split(s, ",") {
		if spec == "" {
			continue
		}
		kv, effect, ok := strings.Cut(spec, ":")
		if !ok {
			return nil, fmt.Errorf("taint %q has no effect", spec)
		}
		key, value, _ := strings.Cut(kv, "=")
		out = append(out, corev1.Taint{Key: key, Value: value, Effect: corev1.TaintEffect(effect)})
	}
	return out, nil
}

// register creates the Node, and treats one that already exists as ours: a
// restarted kubelet picks up where it left off.
func (k *kubelet) register(ctx context.Context) (*corev1.Node, error) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: k.name,
			Labels: map[string]string{
				corev1.LabelHostname:   k.name,
				corev1.LabelArchStable: runtime.GOARCH,
			},
		},
		Spec: corev1.NodeSpec{Taints: k.taints},
	}
	created, err := k.cs.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return k.cs.CoreV1().Nodes().Get(ctx, k.name, metav1.GetOptions{})
	}
	return created, err
}

// leaseDuration is how long the node counts as alive after a renewal; the
// kubelet renews at a quarter of it.
const leaseDuration = 40

// renewLease creates or renews the Node's Lease in kube-node-lease. The Node
// owns it, so deleting the Node deletes the Lease.
func (k *kubelet) renewLease(ctx context.Context) error {
	leases := k.cs.CoordinationV1().Leases("kube-node-lease")
	now := metav1.NewMicroTime(time.Now())
	l, err := leases.Get(ctx, k.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = leases.Create(ctx, &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{
				Name:      k.name,
				Namespace: "kube-node-lease",
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "v1",
					Kind:       "Node",
					Name:       k.node.Name,
					UID:        k.node.UID,
				}},
			},
			Spec: coordinationv1.LeaseSpec{
				HolderIdentity:       &k.name,
				LeaseDurationSeconds: ptr(int32(leaseDuration)),
				RenewTime:            &now,
			},
		}, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	l.Spec.RenewTime = &now
	_, err = leases.Update(ctx, l, metav1.UpdateOptions{})
	return err
}

func ptr[T any](v T) *T { return &v }

// watchPods keeps k.pods filled with the pods bound to this Node, and
// returns once it holds them all.
func (k *kubelet) watchPods(ctx context.Context) {
	f := informers.NewSharedInformerFactoryWithOptions(k.cs, 0, informers.WithTweakListOptions(func(o *metav1.ListOptions) {
		o.FieldSelector = fields.OneTermEqualSelector("spec.nodeName", k.name).String()
	}))
	inf := f.Core().V1().Pods().Informer()
	k.pods = inf.GetStore()
	f.Start(ctx.Done())
	cache.WaitForCacheSync(ctx.Done(), inf.HasSynced)
}

// housekeeping starts a worker for every pod that has none, and keeps each
// static pod's mirror pod in place.
func (k *kubelet) housekeeping(ctx context.Context) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, obj := range k.pods.List() {
		p := obj.(*corev1.Pod)
		if uid, ok := p.Annotations[mirrorAnnotation]; ok {
			if _, live := k.static[types.UID(uid)]; !live || p.DeletionTimestamp != nil {
				k.deleteNow(ctx, p)
			}
			continue
		}
		k.startWorker(ctx, p.UID, cache.MetaObjectToName(p).String(), false)
	}
	for uid, sp := range k.static {
		key := cache.MetaObjectToName(sp).String()
		k.startWorker(ctx, uid, key, true)
		if k.mirror(key, uid) == nil {
			if _, exists, _ := k.pods.GetByKey(key); !exists {
				if err := k.createMirror(ctx, sp); err != nil {
					fmt.Fprintf(os.Stderr, "error: create mirror pod %s: %v\n", key, err)
				}
			}
		}
	}
	return k.removeOrphans(ctx)
}

// removeOrphans deletes containers whose pod has no worker: pods deleted
// while the kubelet was not running. Every live pod got a worker above.
func (k *kubelet) removeOrphans(ctx context.Context) error {
	cs, err := k.ctr.Containers(ctx)
	if err != nil {
		return err
	}
	for _, c := range cs {
		labels, err := c.Labels(ctx)
		if err != nil || k.workers[types.UID(labels[labelPodUID])] {
			continue
		}
		fmt.Fprintf(os.Stderr, "removing container %s of pod %s, which no longer exists\n", c.ID(), labels[labelPodUID])
		if task, err := c.Task(ctx, nil); err == nil {
			task.Delete(ctx, client.WithProcessKill)
		}
		if err := c.Delete(ctx, client.WithSnapshotCleanup); err != nil {
			fmt.Fprintf(os.Stderr, "error: remove container %s: %v\n", c.ID(), err)
		}
	}
	return nil
}

func (k *kubelet) startWorker(ctx context.Context, uid types.UID, key string, static bool) {
	if k.workers[uid] {
		return
	}
	k.workers[uid] = true
	w := &worker{uid: uid, key: key, static: static, waiting: map[string]*corev1.ContainerStateWaiting{}, tokens: map[string]token{}, probes: map[string]*probeState{}}
	go k.podWorker(ctx, w)
}

// deleteNow removes a pod from the API server with no grace period.
func (k *kubelet) deleteNow(ctx context.Context, p *corev1.Pod) {
	err := k.cs.CoreV1().Pods(p.Namespace).Delete(ctx, p.Name, metav1.DeleteOptions{
		GracePeriodSeconds: ptr(int64(0)),
		Preconditions:      metav1.NewUIDPreconditions(string(p.UID)),
	})
	if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		fmt.Fprintf(os.Stderr, "error: delete pod %s/%s: %v\n", p.Namespace, p.Name, err)
	}
}

// worker is one pod's goroutine and what it remembers between syncs.
type worker struct {
	uid types.UID
	key string
	// static is a pod from a manifest file; its status goes to its mirror.
	static bool
	last   *corev1.Pod
	// waiting says why a container that should be running is not.
	waiting map[string]*corev1.ContainerStateWaiting
	// paths is where this sync set up the pod's volumes, or volErr why not.
	paths  map[string]string
	volErr error
	// tokens are the service account tokens issued for the pod, by path.
	tokens map[string]token
	// probes are each running container's probe results, by container ID.
	probes map[string]*probeState
}

type token struct {
	value     string
	refreshAt time.Time
}

// podWorker syncs one pod every second for as long as it exists.
func (k *kubelet) podWorker(ctx context.Context, w *worker) {
	for ctx.Err() == nil {
		p, ok := k.getPod(w)
		if !ok {
			if w.static && w.last != nil {
				k.stopStatic(ctx, w.last)
			}
			k.removePod(ctx, w)
			return
		}
		w.last = p
		if err := k.syncPod(ctx, w, p); err != nil && ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "error: sync pod %s: %v\n", w.key, err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

// syncPod starts every container of p that has not been started, then
// writes back the status containerd reports.
func (k *kubelet) syncPod(ctx context.Context, w *worker, p *corev1.Pod) error {
	if p.DeletionTimestamp != nil {
		return k.terminate(ctx, p)
	}
	if terminal(p.Status.Phase) {
		return nil
	}
	if p.Status.StartTime == nil {
		if reason, msg := k.admit(p); reason != "" {
			s := *p.Status.DeepCopy()
			s.Phase, s.Reason, s.Message = corev1.PodFailed, reason, msg
			return k.writeStatus(ctx, p, s)
		}
	}
	if msg := k.overLimit(p); msg != "" {
		return k.evict(ctx, w, p, msg)
	}
	states, err := k.podContainers(ctx, p.UID)
	if err != nil {
		return err
	}
	// Volumes are set up on every sync, so ConfigMap and Secret files
	// follow their objects.
	w.paths, w.volErr = k.volumes(ctx, w, p)
	initialized, failed := initDone(p, states)
	if !initialized && !failed {
		// Init containers run one at a time: the first not yet done.
		for i := range p.Spec.InitContainers {
			c := &p.Spec.InitContainers[i]
			if st := states[c.Name]; st != nil && !st.running && st.exitCode == 0 {
				continue
			}
			k.ensure(ctx, w, p, c, states[c.Name], initPolicy(p.Spec.RestartPolicy))
			break
		}
	}
	if initialized {
		for i := range p.Spec.Containers {
			c := &p.Spec.Containers[i]
			if st := states[c.Name]; st != nil && st.running {
				k.probe(ctx, w, p, c, st)
			}
			k.ensure(ctx, w, p, c, states[c.Name], p.Spec.RestartPolicy)
		}
	}
	if states, err = k.podContainers(ctx, p.UID); err != nil {
		return err
	}
	return k.writeStatus(ctx, p, k.podStatus(p, states, w))
}

// ensure starts container c, whose latest run is st, if it has not run or
// should run again and its back-off is over.
func (k *kubelet) ensure(ctx context.Context, w *worker, p *corev1.Pod, c *corev1.Container, st *ctrState, policy corev1.RestartPolicy) {
	restart := 0
	if st != nil {
		if st.running || !restarts(policy, st.exitCode) {
			return
		}
		restart = st.restart + 1
		if wait := time.Until(st.finished.Add(backoff(st.restart))); wait > 0 {
			w.waiting[c.Name] = &corev1.ContainerStateWaiting{
				Reason:  "CrashLoopBackOff",
				Message: fmt.Sprintf("back-off %s restarting failed container=%s pod=%s", backoff(st.restart), c.Name, p.Name),
			}
			return
		}
	}
	if w.volErr != nil {
		w.waiting[c.Name] = waitingFor(w.volErr)
		return
	}
	if err := k.startContainer(ctx, p, c, restart, w.paths); err != nil {
		w.waiting[c.Name] = waitingFor(err)
		fmt.Fprintf(os.Stderr, "error: start container %s of %s: %v\n", c.Name, w.key, err)
		return
	}
	delete(w.waiting, c.Name)
}

// initDone reports whether every init container has exited 0, and whether
// one has failed for good.
func initDone(p *corev1.Pod, states map[string]*ctrState) (done, failed bool) {
	for _, c := range p.Spec.InitContainers {
		st := states[c.Name]
		if st == nil || st.running {
			return false, false
		}
		if st.exitCode != 0 {
			return false, !restarts(initPolicy(p.Spec.RestartPolicy), st.exitCode)
		}
	}
	return true, false
}

// initPolicy is how init containers restart: a failed one runs again unless
// the pod never restarts anything, and one that succeeded never does.
func initPolicy(policy corev1.RestartPolicy) corev1.RestartPolicy {
	if policy == corev1.RestartPolicyNever {
		return policy
	}
	return corev1.RestartPolicyOnFailure
}

// terminate stops a deleted pod's containers within its grace period, then
// deletes the pod for good: the API server waits for the kubelet to say its
// containers are gone.
func (k *kubelet) terminate(ctx context.Context, p *corev1.Pod) error {
	grace := int64(30)
	if p.DeletionGracePeriodSeconds != nil {
		grace = *p.DeletionGracePeriodSeconds
	}
	if err := k.stopContainers(ctx, p, time.Duration(grace)*time.Second); err != nil {
		return err
	}
	err := k.cs.CoreV1().Pods(p.Namespace).Delete(ctx, p.Name, metav1.DeleteOptions{
		GracePeriodSeconds: ptr(int64(0)),
		Preconditions:      metav1.NewUIDPreconditions(string(p.UID)),
	})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	return err
}

// stopContainers runs each running container's preStop hook, then sends
// it SIGTERM, and SIGKILL to any still running when grace is up.
func (k *kubelet) stopContainers(ctx context.Context, p *corev1.Pod, grace time.Duration) error {
	cs, err := k.ctr.Containers(ctx, fmt.Sprintf("labels.%q==%s", labelPodUID, p.UID))
	if err != nil {
		return err
	}
	deadline := time.Now().Add(grace)
	var wg sync.WaitGroup
	errs := make([]error, len(cs))
	for i, c := range cs {
		task, err := c.Task(ctx, nil)
		if errdefs.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		hook := preStop(ctx, p, c)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if st, err := task.Status(ctx); err == nil && st.Status == client.Running && hook != nil {
				if _, err := k.execIn(ctx, c.ID(), hook.Command, time.Until(deadline)); err != nil {
					fmt.Fprintf(os.Stderr, "error: preStop hook of container %s: %v\n", c.ID(), err)
				}
			}
			errs[i] = stopTask(ctx, task, deadline)
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

func stopTask(ctx context.Context, task client.Task, deadline time.Time) error {
	exited, err := task.Wait(ctx)
	if err != nil {
		return err
	}
	if err := task.Kill(ctx, syscall.SIGTERM); err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	select {
	case <-exited:
		return nil
	case <-time.After(time.Until(deadline)):
	}
	if err := task.Kill(ctx, syscall.SIGKILL); err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	select {
	case <-exited:
	case <-ctx.Done():
	}
	return nil
}

// removePod kills and deletes every container of a pod that is gone from
// the API server, and forgets it.
func (k *kubelet) removePod(ctx context.Context, w *worker) {
	cs, err := k.ctr.Containers(ctx, fmt.Sprintf("labels.%q==%s", labelPodUID, w.uid))
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: remove pod %s: %v\n", w.key, err)
	}
	for _, c := range cs {
		if task, err := c.Task(ctx, nil); err == nil {
			task.Delete(ctx, client.WithProcessKill)
		}
		if err := c.Delete(ctx, client.WithSnapshotCleanup); err != nil {
			fmt.Fprintf(os.Stderr, "error: remove container %s: %v\n", c.ID(), err)
		}
	}
	ns, name, _ := strings.Cut(w.key, "/")
	os.RemoveAll(filepath.Join(k.root, "logs", fmt.Sprintf("%s_%s_%s", ns, name, w.uid)))
	if err := k.removeVolumes(w.uid); err != nil {
		fmt.Fprintf(os.Stderr, "error: remove volumes of %s: %v\n", w.key, err)
	}
	k.mu.Lock()
	delete(k.workers, w.uid)
	k.mu.Unlock()
}

// restarts reports whether a container that exited with code runs again.
func restarts(policy corev1.RestartPolicy, code int32) bool {
	return policy == corev1.RestartPolicyAlways || policy == corev1.RestartPolicyOnFailure && code != 0
}

// backoff is how long a container waits after its restart-th run exits
// before it runs again: 10s, doubling, at most five minutes.
func backoff(restart int) time.Duration {
	return min(10*time.Second<<min(restart, 5), 5*time.Minute)
}

func terminal(phase corev1.PodPhase) bool {
	return phase == corev1.PodSucceeded || phase == corev1.PodFailed
}

// pullError is an image that could not be had.
type pullError struct{ error }

func waitingFor(err error) *corev1.ContainerStateWaiting {
	if _, ok := err.(pullError); ok {
		return &corev1.ContainerStateWaiting{Reason: "ErrImagePull", Message: err.Error()}
	}
	if _, ok := err.(volumeError); ok {
		return &corev1.ContainerStateWaiting{Reason: "ContainerCreating", Message: err.Error()}
	}
	if _, ok := err.(configError); ok {
		return &corev1.ContainerStateWaiting{Reason: "CreateContainerConfigError", Message: err.Error()}
	}
	return &corev1.ContainerStateWaiting{Reason: "CreateContainerError", Message: err.Error()}
}

// Labels tie a containerd container back to its pod, the way the CRI
// labels its containers, and keep what the kubelet learned about it.
const (
	labelPodUID       = "io.kubernetes.pod.uid"
	labelPodName      = "io.kubernetes.pod.name"
	labelPodNamespace = "io.kubernetes.pod.namespace"
	labelContainer    = "io.kubernetes.container.name"
	labelRestartCount = "io.kubernetes.container.restartCount"
	labelImageID      = "byok8s.dev/image-id"
	labelStartedAt    = "byok8s.dev/started-at"
	labelFinishedAt   = "byok8s.dev/finished-at"
	labelExitCode     = "byok8s.dev/exit-code"
	labelOOMKilled    = "byok8s.dev/oom-killed"
)

// ctrState is what one containerd container says about a run of a pod's
// container.
type ctrState struct {
	restart int
	// prev is the run before this one, which a status reports as lastState.
	prev              *ctrState
	id                string
	imageID           string
	running           bool
	exitCode          int32
	oomKilled         bool
	started, finished time.Time
}

// podContainers is the state of pod uid's containers in containerd, by
// container name.
func (k *kubelet) podContainers(ctx context.Context, uid types.UID) (map[string]*ctrState, error) {
	cs, err := k.ctr.Containers(ctx, fmt.Sprintf("labels.%q==%s", labelPodUID, uid))
	if err != nil {
		return nil, err
	}
	runs := map[string][]*ctrState{}
	ctrs := map[string]client.Container{}
	for _, c := range cs {
		labels, err := c.Labels(ctx)
		if err != nil {
			return nil, err
		}
		st, err := k.inspect(ctx, c, labels)
		if err != nil {
			return nil, err
		}
		st.restart, _ = strconv.Atoi(labels[labelRestartCount])
		runs[labels[labelContainer]] = append(runs[labels[labelContainer]], st)
		ctrs[st.id] = c
	}
	out := map[string]*ctrState{}
	for name, rs := range runs {
		slices.SortFunc(rs, func(a, b *ctrState) int { return a.restart - b.restart })
		// Only the last two runs are ever reported; older ones go.
		for _, old := range rs[:max(len(rs)-2, 0)] {
			if err := ctrs[old.id].Delete(ctx, client.WithSnapshotCleanup); err != nil {
				return nil, err
			}
		}
		latest := rs[len(rs)-1]
		if len(rs) > 1 {
			latest.prev = rs[len(rs)-2]
		}
		out[name] = latest
	}
	return out, nil
}

// inspect reads a container's state. An exited task's status lives only as
// long as the task, so its exit code and time move into the container's
// labels and the task is deleted.
func (k *kubelet) inspect(ctx context.Context, c client.Container, labels map[string]string) (*ctrState, error) {
	st := &ctrState{id: c.ID(), imageID: labels[labelImageID]}
	st.started, _ = time.Parse(time.RFC3339Nano, labels[labelStartedAt])
	if code, ok := labels[labelExitCode]; ok {
		n, _ := strconv.Atoi(code)
		st.exitCode = int32(n)
		st.finished, _ = time.Parse(time.RFC3339Nano, labels[labelFinishedAt])
		st.oomKilled = labels[labelOOMKilled] == "true"
		return st, nil
	}
	task, err := c.Task(ctx, nil)
	if errdefs.IsNotFound(err) {
		// Created but never started: count it as a run that failed.
		st.exitCode, st.finished = 128, st.started
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	status, err := task.Status(ctx)
	if err != nil {
		return nil, err
	}
	if status.Status != client.Stopped {
		st.running = true
		return st, nil
	}
	st.exitCode, st.finished = int32(status.ExitStatus), status.ExitTime
	// The cgroup goes with the task, so read its OOM count first.
	st.oomKilled = oomKilled(ctx, c)
	if _, err := c.SetLabels(ctx, map[string]string{
		labelExitCode:   strconv.Itoa(int(status.ExitStatus)),
		labelFinishedAt: status.ExitTime.Format(time.RFC3339Nano),
		labelOOMKilled:  strconv.FormatBool(st.oomKilled),
	}); err != nil {
		return nil, err
	}
	_, err = task.Delete(ctx)
	return st, err
}

// startContainer creates container c of pod p in containerd and starts it.
func (k *kubelet) startContainer(ctx context.Context, p *corev1.Pod, c *corev1.Container, restart int, paths map[string]string) error {
	env, vars, err := k.containerEnv(ctx, p, c)
	if err != nil {
		return err
	}
	ms, err := mounts(c, paths)
	if err != nil {
		return err
	}
	img, err := k.image(ctx, c.Image)
	if err != nil {
		return err
	}
	cfg, err := img.Spec(ctx)
	if err != nil {
		return err
	}
	logPath := filepath.Join(k.root, "logs", fmt.Sprintf("%s_%s_%s", p.Namespace, p.Name, p.UID), c.Name, strconv.Itoa(restart)+".log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return err
	}
	id := randomID()
	opts := []oci.SpecOpts{
		oci.WithImageConfig(img),
		oci.WithProcessArgs(argv(cfg.Config.Entrypoint, cfg.Config.Cmd, expandAll(c.Command, vars), expandAll(c.Args, vars))...),
		oci.WithEnv(env),
		oci.WithMounts(ms),
		withResources(c.Resources),
		oci.WithHostNamespace(specs.NetworkNamespace),
		oci.WithHostHostsFile,
		oci.WithHostResolvconf,
	}
	if c.WorkingDir != "" {
		opts = append(opts, oci.WithProcessCwd(c.WorkingDir))
	}
	named, _ := reference.ParseNormalizedNamed(img.Name())
	ctr, err := k.ctr.NewContainer(ctx, id,
		client.WithImage(img),
		client.WithNewSnapshot(id, img),
		client.WithContainerLabels(map[string]string{
			labelPodUID:       string(p.UID),
			labelPodName:      p.Name,
			labelPodNamespace: p.Namespace,
			labelContainer:    c.Name,
			labelRestartCount: strconv.Itoa(restart),
			labelImageID:      named.Name() + "@" + img.Target().Digest.String(),
		}),
		client.WithNewSpec(opts...),
	)
	if err != nil {
		return err
	}
	task, err := ctr.NewTask(ctx, cio.LogFile(logPath))
	if err != nil {
		return err
	}
	if _, err := ctr.SetLabels(ctx, map[string]string{labelStartedAt: time.Now().Format(time.RFC3339Nano)}); err != nil {
		return err
	}
	if err := task.Start(ctx); err != nil {
		return err
	}
	// postStart runs once the process has started; until it returns, the
	// container is not counted as running. A failed hook kills it.
	if h := c.Lifecycle; h != nil && h.PostStart != nil && h.PostStart.Exec != nil {
		code, err := k.execIn(ctx, id, h.PostStart.Exec.Command, 30*time.Second)
		if err != nil || code != 0 {
			fmt.Fprintf(os.Stderr, "postStart hook of container %s failed (code %d, %v); killing it\n", id, code, err)
			grace := int64(30)
			if p.Spec.TerminationGracePeriodSeconds != nil {
				grace = *p.Spec.TerminationGracePeriodSeconds
			}
			return stopTask(ctx, task, time.Now().Add(time.Duration(grace)*time.Second))
		}
	}
	return nil
}

// preStop is the exec preStop hook of the spec container c runs, if any.
// ponytail: exec hooks only; httpGet hooks need the probe's HTTP client.
func preStop(ctx context.Context, p *corev1.Pod, c client.Container) *corev1.ExecAction {
	labels, err := c.Labels(ctx)
	if err != nil {
		return nil
	}
	for _, sc := range p.Spec.Containers {
		if sc.Name == labels[labelContainer] && sc.Lifecycle != nil && sc.Lifecycle.PreStop != nil {
			return sc.Lifecycle.PreStop.Exec
		}
	}
	return nil
}

// podStatus is p's status as its containers' states make it.
func (k *kubelet) podStatus(p *corev1.Pod, states map[string]*ctrState, w *worker) corev1.PodStatus {
	s := *p.Status.DeepCopy()
	s.HostIP, s.HostIPs = k.ip, []corev1.HostIP{{IP: k.ip}}
	s.PodIP, s.PodIPs = k.ip, []corev1.PodIP{{IP: k.ip}}
	if s.StartTime == nil {
		s.StartTime = ptr(stamp(time.Now()))
	}
	initialized, failed := initDone(p, states)
	s.InitContainerStatuses = nil
	for _, c := range p.Spec.InitContainers {
		s.InitContainerStatuses = append(s.InitContainerStatuses, containerStatus(c, states[c.Name], w.waiting[c.Name]))
	}
	s.ContainerStatuses = nil
	for _, c := range p.Spec.Containers {
		waiting := w.waiting[c.Name]
		if !initialized {
			waiting = &corev1.ContainerStateWaiting{Reason: "PodInitializing"}
		}
		cs := containerStatus(c, states[c.Name], waiting)
		if st := states[c.Name]; st != nil && st.running {
			ps := w.probes[st.id]
			if c.StartupProbe != nil && (ps == nil || !ps.started) {
				cs.Started, cs.Ready = ptr(false), false
			}
			if c.ReadinessProbe != nil && (ps == nil || !ps.ready) {
				cs.Ready = false
			}
		}
		s.ContainerStatuses = append(s.ContainerStatuses, cs)
	}
	switch {
	case failed:
		s.Phase = corev1.PodFailed
	case !initialized:
		s.Phase = corev1.PodPending
	default:
		s.Phase = phase(p.Spec.RestartPolicy, s.ContainerStatuses)
	}
	ready := s.Phase == corev1.PodRunning
	for _, cs := range s.ContainerStatuses {
		ready = ready && cs.Ready
	}
	s.Conditions = setConditions(s.Conditions, map[corev1.PodConditionType]bool{
		corev1.PodScheduled:    true,
		corev1.PodInitialized:  initialized,
		corev1.ContainersReady: ready,
		corev1.PodReady:        ready,
	})
	return s
}

func containerStatus(c corev1.Container, st *ctrState, waiting *corev1.ContainerStateWaiting) corev1.ContainerStatus {
	cs := corev1.ContainerStatus{Name: c.Name, Image: c.Image, Started: ptr(false)}
	switch {
	case st == nil:
		if waiting == nil {
			waiting = &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}
		}
		cs.State.Waiting = waiting
		return cs
	case st.running:
		cs.State.Running = &corev1.ContainerStateRunning{StartedAt: stamp(st.started)}
		cs.Ready, cs.Started = true, ptr(true)
	case waiting != nil:
		// Exited and waiting to run again: the run that ended is lastState.
		cs.State.Waiting = waiting
		cs.LastTerminationState.Terminated = terminated(st)
	default:
		cs.State.Terminated = terminated(st)
	}
	if st.prev != nil && cs.LastTerminationState.Terminated == nil {
		cs.LastTerminationState.Terminated = terminated(st.prev)
	}
	cs.RestartCount = int32(st.restart)
	cs.ContainerID, cs.ImageID = "containerd://"+st.id, st.imageID
	return cs
}

func terminated(st *ctrState) *corev1.ContainerStateTerminated {
	reason := "Completed"
	switch {
	case st.oomKilled:
		reason = "OOMKilled"
	case st.exitCode != 0:
		reason = "Error"
	}
	return &corev1.ContainerStateTerminated{
		ExitCode:    st.exitCode,
		Reason:      reason,
		StartedAt:   stamp(st.started),
		FinishedAt:  stamp(st.finished),
		ContainerID: "containerd://" + st.id,
	}
}

// phase follows the kubelet's rule: Pending while any container waits to
// start, Running while any runs or will run again, and otherwise Succeeded
// only if every container exited 0.
func phase(policy corev1.RestartPolicy, statuses []corev1.ContainerStatus) corev1.PodPhase {
	var waiting, running, stopped, succeeded int
	for _, cs := range statuses {
		switch {
		case cs.State.Running != nil:
			running++
		case cs.State.Terminated != nil:
			stopped++
			if cs.State.Terminated.ExitCode == 0 {
				succeeded++
			}
		case cs.LastTerminationState.Terminated != nil:
			stopped++
		default:
			waiting++
		}
	}
	switch {
	case waiting > 0:
		return corev1.PodPending
	case running > 0, policy == corev1.RestartPolicyAlways:
		return corev1.PodRunning
	case policy == corev1.RestartPolicyOnFailure && succeeded < stopped:
		return corev1.PodRunning
	case succeeded == stopped:
		return corev1.PodSucceeded
	}
	return corev1.PodFailed
}

// setConditions sets each condition's status, keeping its transition time
// unless the status changed.
func setConditions(old []corev1.PodCondition, want map[corev1.PodConditionType]bool) []corev1.PodCondition {
	var out []corev1.PodCondition
	for _, t := range []corev1.PodConditionType{corev1.PodScheduled, corev1.PodInitialized, corev1.ContainersReady, corev1.PodReady} {
		c := corev1.PodCondition{Type: t, Status: corev1.ConditionFalse, LastTransitionTime: stamp(time.Now())}
		if want[t] {
			c.Status = corev1.ConditionTrue
		}
		for _, o := range old {
			if o.Type == t && o.Status == c.Status {
				c.LastTransitionTime = o.LastTransitionTime
			}
		}
		out = append(out, c)
	}
	return out
}

// stamp is t as the API stores it, to the second, so a status that has not
// changed compares equal to the one already written.
func stamp(t time.Time) metav1.Time { return metav1.NewTime(t.Truncate(time.Second)) }

// writeStatus writes s as p's status, unless it already is.
func (k *kubelet) writeStatus(ctx context.Context, p *corev1.Pod, s corev1.PodStatus) error {
	if uid, ok := p.Annotations[mirrorAnnotation]; ok {
		// A static pod's status lives on its mirror pod, once there is one.
		if p = k.mirror(cache.MetaObjectToName(p).String(), types.UID(uid)); p == nil {
			return nil
		}
	}
	if equality.Semantic.DeepEqual(p.Status, s) {
		return nil
	}
	q := p.DeepCopy()
	q.Status = s
	_, err := k.cs.CoreV1().Pods(p.Namespace).UpdateStatus(ctx, q, metav1.UpdateOptions{})
	return err
}

// argv is what a container runs: command replaces the image's entrypoint and
// args its cmd, and setting command alone drops the image's cmd too.
func argv(entrypoint, cmd, command, args []string) []string {
	if len(command) > 0 {
		return slices.Concat(command, args)
	}
	if len(args) > 0 {
		return slices.Concat(entrypoint, args)
	}
	return slices.Concat(entrypoint, cmd)
}

// image returns the image ref names, pulling it when containerd lacks it.
func (k *kubelet) image(ctx context.Context, ref string) (client.Image, error) {
	named, err := reference.ParseDockerRef(ref)
	if err != nil {
		return nil, pullError{err}
	}
	img, err := k.ctr.GetImage(ctx, named.String())
	if errdefs.IsNotFound(err) {
		img, err = k.ctr.Pull(ctx, named.String(), client.WithPullUnpack)
		if err != nil {
			return nil, pullError{err}
		}
	}
	return img, err
}

func randomID() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// configError is a container whose spec names config that cannot be had.
type configError struct{ error }

// containerEnv is c's environment, in order: envFrom, then env, each value
// with the $(VAR) references to variables before it expanded.
func (k *kubelet) containerEnv(ctx context.Context, p *corev1.Pod, c *corev1.Container) ([]string, map[string]string, error) {
	vars := map[string]string{}
	var order []string
	set := func(name, value string) {
		if _, ok := vars[name]; !ok {
			order = append(order, name)
		}
		vars[name] = value
	}
	for _, from := range c.EnvFrom {
		data, err := k.envFromSource(ctx, p.Namespace, from)
		if err != nil {
			return nil, nil, err
		}
		for _, key := range slices.Sorted(maps.Keys(data)) {
			set(from.Prefix+key, data[key])
		}
	}
	for _, e := range c.Env {
		if e.ValueFrom == nil {
			set(e.Name, expand(e.Value, vars))
			continue
		}
		v, ok, err := k.envValue(ctx, p, c, e.ValueFrom)
		if err != nil {
			return nil, nil, configError{fmt.Errorf("env %s: %w", e.Name, err)}
		}
		if ok {
			set(e.Name, v)
		}
	}
	env := make([]string, 0, len(order))
	for _, name := range order {
		env = append(env, name+"="+vars[name])
	}
	return env, vars, nil
}

func (k *kubelet) envFromSource(ctx context.Context, ns string, from corev1.EnvFromSource) (map[string]string, error) {
	switch {
	case from.ConfigMapRef != nil:
		cm, err := k.cs.CoreV1().ConfigMaps(ns).Get(ctx, from.ConfigMapRef.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) && ptrTrue(from.ConfigMapRef.Optional) {
			return nil, nil
		}
		if err != nil {
			return nil, configError{err}
		}
		return cm.Data, nil
	case from.SecretRef != nil:
		s, err := k.cs.CoreV1().Secrets(ns).Get(ctx, from.SecretRef.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) && ptrTrue(from.SecretRef.Optional) {
			return nil, nil
		}
		if err != nil {
			return nil, configError{err}
		}
		data := map[string]string{}
		for key, v := range s.Data {
			data[key] = string(v)
		}
		return data, nil
	}
	return nil, nil
}

// envValue resolves a valueFrom; ok is false for an optional source that
// is missing, which sets nothing.
func (k *kubelet) envValue(ctx context.Context, p *corev1.Pod, c *corev1.Container, src *corev1.EnvVarSource) (v string, ok bool, err error) {
	switch {
	case src.FieldRef != nil:
		v, err = k.podField(p, src.FieldRef.FieldPath)
		return v, err == nil, err
	case src.ResourceFieldRef != nil:
		v, err = k.resourceField(c, src.ResourceFieldRef)
		return v, err == nil, err
	case src.ConfigMapKeyRef != nil:
		r := src.ConfigMapKeyRef
		cm, err := k.cs.CoreV1().ConfigMaps(p.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) && ptrTrue(r.Optional) {
				return "", false, nil
			}
			return "", false, err
		}
		v, ok = cm.Data[r.Key]
		if !ok && !ptrTrue(r.Optional) {
			return "", false, fmt.Errorf("ConfigMap %s has no key %s", r.Name, r.Key)
		}
		return v, ok, nil
	case src.SecretKeyRef != nil:
		r := src.SecretKeyRef
		s, err := k.cs.CoreV1().Secrets(p.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) && ptrTrue(r.Optional) {
				return "", false, nil
			}
			return "", false, err
		}
		b, ok := s.Data[r.Key]
		if !ok && !ptrTrue(r.Optional) {
			return "", false, fmt.Errorf("Secret %s has no key %s", r.Name, r.Key)
		}
		return string(b), ok, nil
	}
	return "", false, nil
}

// podField is the downward API: a field of the pod, by its path.
func (k *kubelet) podField(p *corev1.Pod, path string) (string, error) {
	if key, ok := strings.CutPrefix(path, "metadata.labels['"); ok {
		return p.Labels[strings.TrimSuffix(key, "']")], nil
	}
	if key, ok := strings.CutPrefix(path, "metadata.annotations['"); ok {
		return p.Annotations[strings.TrimSuffix(key, "']")], nil
	}
	switch path {
	case "metadata.name":
		return p.Name, nil
	case "metadata.namespace":
		return p.Namespace, nil
	case "metadata.uid":
		return string(p.UID), nil
	case "spec.nodeName":
		return p.Spec.NodeName, nil
	case "spec.serviceAccountName":
		return p.Spec.ServiceAccountName, nil
	case "status.hostIP", "status.podIP":
		return k.ip, nil
	}
	return "", fmt.Errorf("unsupported fieldPath %s", path)
}

// resourceField is a container's request or limit, in units of the
// divisor, rounded up; a limit that is unset is the node's capacity.
func (k *kubelet) resourceField(c *corev1.Container, r *corev1.ResourceFieldSelector) (string, error) {
	kind, name, _ := strings.Cut(r.Resource, ".")
	list := c.Resources.Limits
	if kind == "requests" {
		list = c.Resources.Requests
	}
	q, ok := list[corev1.ResourceName(name)]
	if !ok {
		q = k.capacity[corev1.ResourceName(name)]
	}
	divisor := r.Divisor
	if divisor.IsZero() {
		divisor = resource.MustParse("1")
	}
	return strconv.FormatInt(int64(math.Ceil(float64(q.MilliValue())/float64(divisor.MilliValue()))), 10), nil
}

func ptrTrue(b *bool) bool { return b != nil && *b }

// expand replaces $(NAME) with the variable's value when it is defined and
// leaves it as written when not; $$ is a literal $.
func expand(s string, vars map[string]string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '$' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		switch s[i+1] {
		case '$':
			b.WriteByte('$')
			i++
		case '(':
			end := strings.IndexByte(s[i+2:], ')')
			if end < 0 {
				b.WriteByte('$')
				continue
			}
			name := s[i+2 : i+2+end]
			if v, ok := vars[name]; ok {
				b.WriteString(v)
			} else {
				b.WriteString(s[i : i+3+end])
			}
			i += 2 + end
		default:
			b.WriteByte('$')
		}
	}
	return b.String()
}

func expandAll(args []string, vars map[string]string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = expand(a, vars)
	}
	return out
}

// podDir is where the kubelet keeps a pod's volumes on the node.
func (k *kubelet) podDir(uid types.UID) string {
	return filepath.Join(k.root, "pods", string(uid))
}

// volumes makes p's volumes on the node and returns where each one is.
func (k *kubelet) volumes(ctx context.Context, w *worker, p *corev1.Pod) (map[string]string, error) {
	paths := map[string]string{}
	for _, v := range p.Spec.Volumes {
		switch {
		case v.EmptyDir != nil:
			dir := filepath.Join(k.podDir(p.UID), "volumes", "kubernetes.io~empty-dir", v.Name)
			if err := os.MkdirAll(dir, 0o777); err != nil {
				return nil, err
			}
			if v.EmptyDir.Medium == corev1.StorageMediumMemory && !mounted(dir) {
				if err := syscall.Mount("tmpfs", dir, "tmpfs", 0, ""); err != nil {
					return nil, fmt.Errorf("mount tmpfs for volume %s: %w", v.Name, err)
				}
			}
			paths[v.Name] = dir
		case v.ConfigMap != nil:
			dir := filepath.Join(k.podDir(p.UID), "volumes", "kubernetes.io~configmap", v.Name)
			files, err := k.configMapFiles(ctx, p.Namespace, v.ConfigMap)
			if err != nil {
				return nil, volumeError{fmt.Errorf("volume %s: %w", v.Name, err)}
			}
			if err := writeFiles(dir, files); err != nil {
				return nil, err
			}
			paths[v.Name] = dir
		case v.Secret != nil:
			dir := filepath.Join(k.podDir(p.UID), "volumes", "kubernetes.io~secret", v.Name)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
			if !mounted(dir) {
				if err := syscall.Mount("tmpfs", dir, "tmpfs", 0, ""); err != nil {
					return nil, fmt.Errorf("mount tmpfs for volume %s: %w", v.Name, err)
				}
			}
			files, err := k.secretFiles(ctx, p.Namespace, v.Secret)
			if err != nil {
				return nil, volumeError{fmt.Errorf("volume %s: %w", v.Name, err)}
			}
			if err := writeFiles(dir, files); err != nil {
				return nil, err
			}
			paths[v.Name] = dir
		case v.Projected != nil, v.DownwardAPI != nil:
			dir := filepath.Join(k.podDir(p.UID), "volumes", "kubernetes.io~projected", v.Name)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
			if !mounted(dir) {
				if err := syscall.Mount("tmpfs", dir, "tmpfs", 0, ""); err != nil {
					return nil, fmt.Errorf("mount tmpfs for volume %s: %w", v.Name, err)
				}
			}
			src := v.Projected
			if v.DownwardAPI != nil {
				src = &corev1.ProjectedVolumeSource{DefaultMode: v.DownwardAPI.DefaultMode, Sources: []corev1.VolumeProjection{{DownwardAPI: &corev1.DownwardAPIProjection{Items: v.DownwardAPI.Items}}}}
			}
			files, err := k.projectedFiles(ctx, w, p, v.Name, src)
			if err != nil {
				return nil, volumeError{fmt.Errorf("volume %s: %w", v.Name, err)}
			}
			if err := writeFiles(dir, files); err != nil {
				return nil, err
			}
			paths[v.Name] = dir
		case v.HostPath != nil:
			if t := v.HostPath.Type; t != nil && *t == corev1.HostPathDirectoryOrCreate {
				if err := os.MkdirAll(v.HostPath.Path, 0o755); err != nil {
					return nil, err
				}
			}
			paths[v.Name] = v.HostPath.Path
		default:
			return nil, configError{fmt.Errorf("volume %s is of a kind this kubelet does not support", v.Name)}
		}
	}
	return paths, nil
}

// mounted reports whether dir is a mount point: on another device than its
// parent.
func mounted(dir string) bool {
	var a, b syscall.Stat_t
	return syscall.Stat(dir, &a) == nil && syscall.Stat(filepath.Dir(dir), &b) == nil && a.Dev != b.Dev
}

// mounts are c's volume mounts as bind mounts of the volumes' paths.
func mounts(c *corev1.Container, paths map[string]string) ([]specs.Mount, error) {
	var out []specs.Mount
	for _, m := range c.VolumeMounts {
		src, ok := paths[m.Name]
		if !ok {
			return nil, configError{fmt.Errorf("volume mount %s names no volume", m.Name)}
		}
		mode := "rw"
		if m.ReadOnly {
			mode = "ro"
		}
		out = append(out, specs.Mount{
			Destination: m.MountPath,
			Type:        "bind",
			Source:      filepath.Join(src, m.SubPath),
			Options:     []string{"rbind", mode},
		})
	}
	return out, nil
}

// removeVolumes unmounts a pod's in-memory emptyDirs and removes its
// directory. A hostPath is the node's, so it is never under it.
func (k *kubelet) removeVolumes(uid types.UID) error {
	dirs, _ := filepath.Glob(filepath.Join(k.podDir(uid), "volumes", "*", "*"))
	for _, d := range dirs {
		if mounted(d) {
			if err := syscall.Unmount(d, syscall.MNT_DETACH); err != nil {
				return err
			}
		}
	}
	return os.RemoveAll(k.podDir(uid))
}

// volumeError is a volume that cannot be set up yet.
type volumeError struct{ error }

// file is one file of a ConfigMap or Secret volume.
type file struct {
	data []byte
	mode os.FileMode
}

func (k *kubelet) configMapFiles(ctx context.Context, ns string, src *corev1.ConfigMapVolumeSource) (map[string]file, error) {
	cm, err := k.cs.CoreV1().ConfigMaps(ns).Get(ctx, src.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) && ptrTrue(src.Optional) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	data := map[string][]byte{}
	for key, v := range cm.Data {
		data[key] = []byte(v)
	}
	maps.Copy(data, cm.BinaryData)
	return keyFiles(data, src.Items, src.DefaultMode)
}

func (k *kubelet) secretFiles(ctx context.Context, ns string, src *corev1.SecretVolumeSource) (map[string]file, error) {
	s, err := k.cs.CoreV1().Secrets(ns).Get(ctx, src.SecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) && ptrTrue(src.Optional) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return keyFiles(s.Data, src.Items, src.DefaultMode)
}

// keyFiles lays an object's keys out as files: every key under its own
// name, or only the items, each at its path.
func keyFiles(data map[string][]byte, items []corev1.KeyToPath, defaultMode *int32) (map[string]file, error) {
	mode := os.FileMode(0o644)
	if defaultMode != nil {
		mode = os.FileMode(*defaultMode)
	}
	out := map[string]file{}
	if len(items) == 0 {
		for key, v := range data {
			out[key] = file{v, mode}
		}
		return out, nil
	}
	for _, it := range items {
		v, ok := data[it.Key]
		if !ok {
			return nil, fmt.Errorf("no key %s", it.Key)
		}
		m := mode
		if it.Mode != nil {
			m = os.FileMode(*it.Mode)
		}
		out[it.Path] = file{v, m}
	}
	return out, nil
}

// writeFiles makes dir hold exactly files. Each is written to a temporary
// name and renamed into place, so a reader never sees half a file.
// ponytail: per-file swaps; the real kubelet swaps a ..data symlink so all
// files change at once.
func writeFiles(dir string, files map[string]file) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for name, f := range files {
		path := filepath.Join(dir, name)
		if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, f.data) {
			if st, err := os.Stat(path); err == nil && st.Mode().Perm() == f.mode {
				continue
			}
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, f.data, f.mode); err != nil {
			return err
		}
		if err := os.Chmod(tmp, f.mode); err != nil {
			return err
		}
		if err := os.Rename(tmp, path); err != nil {
			return err
		}
	}
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if _, ok := files[rel]; !ok {
			return os.Remove(path)
		}
		return nil
	})
}

// projectedFiles gathers a projected volume's sources into one set of files.
func (k *kubelet) projectedFiles(ctx context.Context, w *worker, p *corev1.Pod, volume string, src *corev1.ProjectedVolumeSource) (map[string]file, error) {
	mode := os.FileMode(0o644)
	if src.DefaultMode != nil {
		mode = os.FileMode(*src.DefaultMode)
	}
	out := map[string]file{}
	for _, s := range src.Sources {
		var files map[string]file
		var err error
		switch {
		case s.ServiceAccountToken != nil:
			var t string
			t, err = k.token(ctx, w, p, volume, s.ServiceAccountToken)
			files = map[string]file{s.ServiceAccountToken.Path: {[]byte(t), mode}}
		case s.ConfigMap != nil:
			files, err = k.configMapFiles(ctx, p.Namespace, &corev1.ConfigMapVolumeSource{LocalObjectReference: s.ConfigMap.LocalObjectReference, Items: s.ConfigMap.Items, Optional: s.ConfigMap.Optional, DefaultMode: ptr(int32(mode))})
		case s.Secret != nil:
			files, err = k.secretFiles(ctx, p.Namespace, &corev1.SecretVolumeSource{SecretName: s.Secret.Name, Items: s.Secret.Items, Optional: s.Secret.Optional, DefaultMode: ptr(int32(mode))})
		case s.DownwardAPI != nil:
			files = map[string]file{}
			for _, it := range s.DownwardAPI.Items {
				if it.FieldRef == nil {
					continue
				}
				v, ferr := k.podField(p, it.FieldRef.FieldPath)
				if ferr != nil {
					return nil, ferr
				}
				m := mode
				if it.Mode != nil {
					m = os.FileMode(*it.Mode)
				}
				files[it.Path] = file{[]byte(v), m}
			}
		}
		if err != nil {
			return nil, err
		}
		maps.Copy(out, files)
	}
	return out, nil
}

// token is a service account token for the pod, bound to it so it dies
// with the pod, requested again once 80% of its life is gone.
func (k *kubelet) token(ctx context.Context, w *worker, p *corev1.Pod, volume string, src *corev1.ServiceAccountTokenProjection) (string, error) {
	key := volume + "/" + src.Path
	if t, ok := w.tokens[key]; ok && time.Now().Before(t.refreshAt) {
		return t.value, nil
	}
	expiry := int64(3600)
	if src.ExpirationSeconds != nil {
		expiry = *src.ExpirationSeconds
	}
	req := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{
		ExpirationSeconds: &expiry,
		BoundObjectRef:    &authenticationv1.BoundObjectReference{Kind: "Pod", APIVersion: "v1", Name: p.Name, UID: p.UID},
	}}
	if src.Audience != "" {
		req.Spec.Audiences = []string{src.Audience}
	}
	sa := p.Spec.ServiceAccountName
	if sa == "" {
		sa = "default"
	}
	got, err := k.cs.CoreV1().ServiceAccounts(p.Namespace).CreateToken(ctx, sa, req, metav1.CreateOptions{})
	if err != nil {
		return "", err
	}
	life := got.Status.ExpirationTimestamp.Sub(time.Now())
	w.tokens[key] = token{got.Status.Token, time.Now().Add(life * 8 / 10)}
	return got.Status.Token, nil
}

// admit checks that p's requests fit in what the node has left after the
// pods it already runs, and names the resource that does not.
func (k *kubelet) admit(p *corev1.Pod) (reason, message string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	used := corev1.ResourceList{}
	for _, obj := range k.pods.List() {
		q := obj.(*corev1.Pod)
		if q.UID != p.UID && q.Status.StartTime != nil && !terminal(q.Status.Phase) {
			addRequests(used, q)
		}
	}
	want := corev1.ResourceList{}
	addRequests(want, p)
	for _, r := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		total := used[r].DeepCopy()
		total.Add(want[r])
		if capacity := k.capacity[r]; total.Cmp(capacity) > 0 {
			return "OutOf" + string(r), fmt.Sprintf("Pod was rejected: Node didn't have enough resource: %s, requested: %s, used: %s, capacity: %s",
				r, want.Name(r, resource.DecimalSI), used.Name(r, resource.DecimalSI), capacity.String())
		}
	}
	return "", ""
}

func addRequests(sum corev1.ResourceList, p *corev1.Pod) {
	for _, c := range p.Spec.Containers {
		for r, q := range c.Resources.Requests {
			total := sum[r].DeepCopy()
			total.Add(q)
			sum[r] = total
		}
	}
}

// withResources turns a container's resources into its cgroup: a memory
// limit, a CFS quota for the CPU limit, and shares for the CPU request.
func withResources(r corev1.ResourceRequirements) oci.SpecOpts {
	return func(ctx context.Context, cl oci.Client, c *containers.Container, s *oci.Spec) error {
		if q, ok := r.Limits[corev1.ResourceMemory]; ok {
			// Memory plus swap equal to the limit: no swap, as the kubelet runs pods.
			if err := oci.WithMemoryLimit(uint64(q.Value()))(ctx, cl, c, s); err != nil {
				return err
			}
			if err := oci.WithMemorySwap(q.Value())(ctx, cl, c, s); err != nil {
				return err
			}
		}
		if q, ok := r.Limits[corev1.ResourceCPU]; ok {
			const period = 100000
			if err := oci.WithCPUCFS(q.MilliValue()*period/1000, period)(ctx, cl, c, s); err != nil {
				return err
			}
		}
		if q, ok := r.Requests[corev1.ResourceCPU]; ok {
			return oci.WithCPUShares(uint64(max(q.MilliValue()*1024/1000, 2)))(ctx, cl, c, s)
		}
		return nil
	}
}

// oomKilled reports whether the kernel's OOM killer struck in c's cgroup.
func oomKilled(ctx context.Context, c client.Container) bool {
	spec, err := c.Spec(ctx)
	if err != nil || spec.Linux == nil {
		return false
	}
	data, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", spec.Linux.CgroupsPath, "memory.events"))
	if err != nil {
		return false
	}
	var n int
	for _, l := range strings.Split(string(data), "\n") {
		if _, err := fmt.Sscanf(l, "oom_kill %d", &n); err == nil && n > 0 {
			return true
		}
	}
	return false
}

// probeState is one run of a container as its probes have found it.
type probeState struct {
	started, ready bool
	// fails and successes count consecutive results, by probe kind.
	fails, successes map[string]int32
	last             map[string]time.Time
}

// probe runs whichever of c's probes are due. Liveness and readiness wait
// for the startup probe to pass; a startup or liveness probe that fails
// its threshold kills the container, and its restart policy takes it from
// there.
func (k *kubelet) probe(ctx context.Context, w *worker, p *corev1.Pod, c *corev1.Container, st *ctrState) {
	ps := w.probes[st.id]
	if ps == nil {
		ps = &probeState{fails: map[string]int32{}, successes: map[string]int32{}, last: map[string]time.Time{}}
		w.probes[st.id] = ps
	}
	if c.StartupProbe != nil && !ps.started {
		if ok, due := k.tick(ctx, ps, "startup", c.StartupProbe, p, c, st); due && ok {
			ps.started = true
		} else if due && ps.fails["startup"] >= c.StartupProbe.FailureThreshold {
			k.killForProbe(ctx, w, p, st, "startup")
		}
		return
	}
	ps.started = true
	if pr := c.LivenessProbe; pr != nil {
		if ok, due := k.tick(ctx, ps, "liveness", pr, p, c, st); due && !ok && ps.fails["liveness"] >= pr.FailureThreshold {
			k.killForProbe(ctx, w, p, st, "liveness")
			return
		}
	}
	if pr := c.ReadinessProbe; pr != nil {
		if _, due := k.tick(ctx, ps, "readiness", pr, p, c, st); due {
			switch {
			case ps.successes["readiness"] >= pr.SuccessThreshold:
				ps.ready = true
			case ps.fails["readiness"] >= pr.FailureThreshold:
				ps.ready = false
			}
		}
	}
}

// tick runs probe kind if its initial delay and period have passed, and
// counts the result.
func (k *kubelet) tick(ctx context.Context, ps *probeState, kind string, pr *corev1.Probe, p *corev1.Pod, c *corev1.Container, st *ctrState) (ok, due bool) {
	now := time.Now()
	if now.Sub(st.started) < time.Duration(pr.InitialDelaySeconds)*time.Second ||
		now.Sub(ps.last[kind]) < time.Duration(pr.PeriodSeconds)*time.Second {
		return false, false
	}
	ps.last[kind] = now
	ok = k.runProbe(ctx, pr, c, st) == nil
	if ok {
		ps.successes[kind]++
		ps.fails[kind] = 0
	} else {
		ps.fails[kind]++
		ps.successes[kind] = 0
	}
	return ok, true
}

// runProbe runs one probe, failing on anything but success within its
// timeout.
func (k *kubelet) runProbe(ctx context.Context, pr *corev1.Probe, c *corev1.Container, st *ctrState) error {
	timeout := time.Duration(max(pr.TimeoutSeconds, 1)) * time.Second
	switch {
	case pr.Exec != nil:
		code, err := k.execIn(ctx, st.id, pr.Exec.Command, timeout)
		if err == nil && code != 0 {
			err = fmt.Errorf("exit code %d", code)
		}
		return err
	case pr.HTTPGet != nil:
		g := pr.HTTPGet
		port, err := probePort(g.Port, c)
		if err != nil {
			return err
		}
		host := cmp.Or(g.Host, k.ip)
		scheme := strings.ToLower(cmp.Or(string(g.Scheme), "http"))
		cl := &http.Client{Timeout: timeout, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
		resp, err := cl.Get(fmt.Sprintf("%s://%s%s", scheme, net.JoinHostPort(host, strconv.Itoa(port)), g.Path))
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 400 {
			return fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return nil
	case pr.TCPSocket != nil:
		port, err := probePort(pr.TCPSocket.Port, c)
		if err != nil {
			return err
		}
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(cmp.Or(pr.TCPSocket.Host, k.ip), strconv.Itoa(port)), timeout)
		if err != nil {
			return err
		}
		return conn.Close()
	}
	return fmt.Errorf("unsupported probe")
}

// probePort resolves a probe's port, a number or the name of one of the
// container's ports.
func probePort(port intstr.IntOrString, c *corev1.Container) (int, error) {
	if port.Type == intstr.Int {
		return port.IntValue(), nil
	}
	for _, p := range c.Ports {
		if p.Name == port.StrVal {
			return int(p.ContainerPort), nil
		}
	}
	return 0, fmt.Errorf("container has no port named %s", port.StrVal)
}

// execIn runs cmd in container id beside its process, with its
// environment, and returns its exit code.
func (k *kubelet) execIn(ctx context.Context, id string, cmd []string, timeout time.Duration) (int, error) {
	c, err := k.ctr.LoadContainer(ctx, id)
	if err != nil {
		return 0, err
	}
	task, err := c.Task(ctx, nil)
	if err != nil {
		return 0, err
	}
	spec, err := c.Spec(ctx)
	if err != nil {
		return 0, err
	}
	pspec := *spec.Process
	pspec.Args, pspec.Terminal = cmd, false
	proc, err := task.Exec(ctx, "exec-"+randomID()[:12], &pspec, cio.NullIO)
	if err != nil {
		return 0, err
	}
	defer proc.Delete(context.WithoutCancel(ctx), client.WithProcessKill)
	exited, err := proc.Wait(ctx)
	if err != nil {
		return 0, err
	}
	if err := proc.Start(ctx); err != nil {
		return 0, err
	}
	select {
	case e := <-exited:
		return int(e.ExitCode()), nil
	case <-time.After(timeout):
		return 0, fmt.Errorf("timed out after %s", timeout)
	}
}

// killForProbe stops a container that failed a probe, within the pod's
// grace period.
func (k *kubelet) killForProbe(ctx context.Context, w *worker, p *corev1.Pod, st *ctrState, kind string) {
	fmt.Fprintf(os.Stderr, "%s: container %s failed its %s probe; killing it\n", w.key, st.id, kind)
	delete(w.probes, st.id)
	c, err := k.ctr.LoadContainer(ctx, st.id)
	if err != nil {
		return
	}
	task, err := c.Task(ctx, nil)
	if err != nil {
		return
	}
	grace := int64(30)
	if p.Spec.TerminationGracePeriodSeconds != nil {
		grace = *p.Spec.TerminationGracePeriodSeconds
	}
	if err := stopTask(ctx, task, time.Now().Add(time.Duration(grace)*time.Second)); err != nil {
		fmt.Fprintf(os.Stderr, "error: kill container %s: %v\n", st.id, err)
	}
}

// mirrorAnnotation marks a mirror pod, and a static pod: its value is the
// static pod's UID.
const mirrorAnnotation = "kubernetes.io/config.mirror"

// getPod is the pod worker w syncs: from the API server, or for a static
// pod from its manifest, carrying its mirror pod's status.
func (k *kubelet) getPod(w *worker) (*corev1.Pod, bool) {
	if !w.static {
		obj, ok, _ := k.pods.GetByKey(w.key)
		if !ok || obj.(*corev1.Pod).UID != w.uid {
			return nil, false
		}
		return obj.(*corev1.Pod), true
	}
	k.mu.Lock()
	sp, ok := k.static[w.uid]
	k.mu.Unlock()
	if !ok {
		return nil, false
	}
	p := sp.DeepCopy()
	if m := k.mirror(w.key, w.uid); m != nil {
		p.Status = m.Status
	}
	return p, true
}

// mirror is the live mirror pod of static pod uid, if there is one.
func (k *kubelet) mirror(key string, uid types.UID) *corev1.Pod {
	obj, ok, _ := k.pods.GetByKey(key)
	if !ok {
		return nil
	}
	m := obj.(*corev1.Pod)
	if m.Annotations[mirrorAnnotation] != string(uid) || m.DeletionTimestamp != nil {
		return nil
	}
	return m
}

// createMirror publishes static pod sp to the API server, owned by the Node.
func (k *kubelet) createMirror(ctx context.Context, sp *corev1.Pod) error {
	m := sp.DeepCopy()
	m.UID, m.Status = "", corev1.PodStatus{}
	m.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: k.node.Name, UID: k.node.UID, Controller: ptr(true)}}
	_, err := k.cs.CoreV1().Pods(m.Namespace).Create(ctx, m, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

// stopStatic stops a static pod whose manifest is gone, within its grace
// period. Housekeeping removes its mirror pod.
func (k *kubelet) stopStatic(ctx context.Context, p *corev1.Pod) {
	grace := int64(30)
	if p.Spec.TerminationGracePeriodSeconds != nil {
		grace = *p.Spec.TerminationGracePeriodSeconds
	}
	if err := k.stopContainers(ctx, p, time.Duration(grace)*time.Second); err != nil {
		fmt.Fprintf(os.Stderr, "error: stop static pod %s: %v\n", p.Name, err)
	}
}

// loadManifests reads every pod manifest in dir. A static pod is named for
// its node, and its UID is a hash of the file and the node, so the same
// file always makes the same pod.
func (k *kubelet) loadManifests(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	pods := map[types.UID]*corev1.Pod{}
	for _, e := range entries {
		if ext := filepath.Ext(e.Name()); e.IsDir() || (ext != ".yaml" && ext != ".yml" && ext != ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return err
		}
		p := &corev1.Pod{}
		if err := yaml.Unmarshal(data, p); err != nil {
			fmt.Fprintf(os.Stderr, "error: manifest %s: %v\n", e.Name(), err)
			continue
		}
		sum := md5.Sum(append(data, k.name...))
		uid := types.UID(hex.EncodeToString(sum[:]))
		p.UID = uid
		p.Name += "-" + k.name
		p.Namespace = cmp.Or(p.Namespace, "default")
		p.Spec.NodeName = k.name
		p.Spec.RestartPolicy = cmp.Or(p.Spec.RestartPolicy, corev1.RestartPolicyAlways)
		if p.Annotations == nil {
			p.Annotations = map[string]string{}
		}
		p.Annotations[mirrorAnnotation] = string(uid)
		p.Annotations["kubernetes.io/config.hash"] = string(uid)
		p.Annotations["kubernetes.io/config.source"] = "file"
		pods[uid] = p
	}
	k.mu.Lock()
	k.static = pods
	k.mu.Unlock()
	return nil
}

// overLimit says which emptyDir, if any, has outgrown its sizeLimit.
func (k *kubelet) overLimit(p *corev1.Pod) string {
	for _, v := range p.Spec.Volumes {
		if v.EmptyDir == nil || v.EmptyDir.SizeLimit == nil {
			continue
		}
		dir := filepath.Join(k.podDir(p.UID), "volumes", "kubernetes.io~empty-dir", v.Name)
		if used := dirSize(dir); used > v.EmptyDir.SizeLimit.Value() {
			return fmt.Sprintf("Usage of EmptyDir volume %q exceeds the limit %q. ", v.Name, v.EmptyDir.SizeLimit.String())
		}
	}
	return ""
}

// dirSize is the bytes the files under dir hold.
func dirSize(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

// evict kills a pod's containers at once and leaves the pod Failed, with
// reason Evicted and a DisruptionTarget condition saying why.
func (k *kubelet) evict(ctx context.Context, w *worker, p *corev1.Pod, msg string) error {
	fmt.Fprintf(os.Stderr, "evicting %s: %s\n", w.key, msg)
	if err := k.stopContainers(ctx, p, 0); err != nil {
		return err
	}
	states, err := k.podContainers(ctx, p.UID)
	if err != nil {
		return err
	}
	s := k.podStatus(p, states, w)
	s.Phase, s.Reason, s.Message = corev1.PodFailed, "Evicted", msg
	s.Conditions = append(s.Conditions, corev1.PodCondition{
		Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue,
		Reason: "TerminationByKubelet", Message: msg, LastTransitionTime: stamp(time.Now()),
	})
	return k.writeStatus(ctx, p, s)
}

// serve answers the API server on --port over HTTPS: the API server proxies
// kubectl logs to /containerLogs/NAMESPACE/POD/CONTAINER here.
// ponytail: a self-signed certificate and no client authentication; a real
// kubelet checks the API server's client certificate against the cluster CA.
func (k *kubelet) serve(ctx context.Context) error {
	cert, err := selfSigned(k.name)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /containerLogs/{ns}/{pod}/{container}", k.containerLogs)
	srv := &http.Server{
		Addr:      fmt.Sprintf(":%d", k.port),
		Handler:   mux,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}},
	}
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return err
	}
	go srv.ServeTLS(ln, "", "")
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	return nil
}

// containerLogs serves one container's log file: the latest run's, or with
// previous=true the one before it, all of it or its last tailLines lines.
func (k *kubelet) containerLogs(rw http.ResponseWriter, r *http.Request) {
	obj, ok, _ := k.pods.GetByKey(r.PathValue("ns") + "/" + r.PathValue("pod"))
	if !ok {
		http.Error(rw, "no such pod", http.StatusNotFound)
		return
	}
	p := obj.(*corev1.Pod)
	uid := p.UID
	if m, ok := p.Annotations[mirrorAnnotation]; ok {
		uid = types.UID(m)
	}
	dir := filepath.Join(k.root, "logs", fmt.Sprintf("%s_%s_%s", p.Namespace, p.Name, uid), r.PathValue("container"))
	runs, _ := filepath.Glob(filepath.Join(dir, "*.log"))
	latest := -1
	for _, f := range runs {
		if n, err := strconv.Atoi(strings.TrimSuffix(filepath.Base(f), ".log")); err == nil {
			latest = max(latest, n)
		}
	}
	if r.URL.Query().Get("previous") == "true" {
		latest--
	}
	if latest < 0 {
		http.Error(rw, "no logs for that container", http.StatusNotFound)
		return
	}
	data, err := os.ReadFile(filepath.Join(dir, strconv.Itoa(latest)+".log"))
	if err != nil {
		http.Error(rw, err.Error(), http.StatusNotFound)
		return
	}
	if n, err := strconv.Atoi(r.URL.Query().Get("tailLines")); err == nil {
		lines := strings.SplitAfter(string(data), "\n")
		if lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		data = []byte(strings.Join(lines[max(len(lines)-n, 0):], ""))
	}
	rw.Header().Set("Content-Type", "text/plain")
	rw.Write(data)
}

// selfSigned makes a TLS certificate for the kubelet's server.
func selfSigned(name string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{name},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}
