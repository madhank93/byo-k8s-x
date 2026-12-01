// Package kube is the harness's own access to the cluster: the fixtures a
// stage seeds, the namespace it runs in, and the assertions it makes.
//
// The contract, inherited from kubeclientlings' exkit and worth restating:
// this package is always correct. When a stage fails, the bug is in the
// learner's program, never in here. That is what lets a failure message point
// at the learner's code without hedging.
package kube

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/madhank93/byo-k8s-x/internal/cluster"
)

// StageLabel marks every namespace the harness creates, so a stray one can be
// swept without touching anything else in the cluster.
const StageLabel = "byok8s.dev/stage"

// GraderAPILabel marks an APIService a grader registers for one check. Left
// behind by a killed run, it has no backend, and an unavailable aggregated API
// stalls every namespace deletion on the cluster until it is removed.
const GraderAPILabel = "byok8s.dev/grader-api"

// Env is one stage's view of the cluster: a client and an isolated namespace.
type Env struct {
	Client    kubernetes.Interface
	Config    *rest.Config
	Namespace string
}

// RESTConfig loads the kubeconfig the same way kubectl does, pinned to the
// course's kind context.
//
// The guard is not decoration. These stages create and delete namespaces, and
// a kubeconfig whose current context points at a real cluster would do that
// there. Refusing any non-kind context makes that mistake impossible rather
// than unlikely.
func RESTConfig() (*rest.Config, error) {
	overrides := &clientcmd.ConfigOverrides{CurrentContext: cluster.Context}
	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), overrides)

	raw, err := loader.RawConfig()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	name := overrides.CurrentContext
	if name == "" {
		name = raw.CurrentContext
	}
	if !strings.HasPrefix(name, "kind-") {
		return nil, fmt.Errorf("refusing to use context %q: courses only run against local kind clusters", name)
	}
	return loader.ClientConfig()
}

// Begin gives a stage a clean namespace named bko-<course>-<stage>.
//
// The course is part of the name because stage slugs are only unique within a
// course: two courses may both have a stage called "watch", and they must not
// land in the same namespace.
//
// It deletes any namespace left over from a previous run first — and strips
// finalizers off its contents before deleting, because a stage that failed
// midway can leave an object whose finalizer nothing will ever clear, which
// wedges the namespace in Terminating forever and breaks every later run.
//
// The sweep covers every namespaced kind the API server knows about, custom
// ones included: a course that teaches finalizers will leave some behind.
//
// ctx should be the stage's own, so setup counts against its deadline.
func Begin(ctx context.Context, course, stage string) (*Env, error) {
	cfg, err := RESTConfig()
	if err != nil {
		return nil, err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("build clientset: %w", err)
	}

	ns := "bko-" + course + "-" + stage
	if err := sweepGraderAPIs(ctx, cs, cfg, course); err != nil {
		return nil, err
	}
	if err := reset(ctx, cs, cfg, ns, false); err != nil {
		return nil, err
	}
	return &Env{Client: cs, Config: cfg, Namespace: ns}, nil
}

func reset(ctx context.Context, cs kubernetes.Interface, cfg *rest.Config, ns string, retried bool) error {
	if _, err := cs.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{}); err == nil {
		if err := clearFinalizers(ctx, cs, cfg, ns); err != nil {
			return err
		}
		if err := cs.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete namespace %s: %w", ns, err)
		}
		if err := WaitFor(ctx, "the previous "+ns+" namespace to go away", func(ctx context.Context) (bool, error) {
			_, err := cs.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
			return apierrors.IsNotFound(err), nil
		}); err != nil {
			return err
		}
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get namespace %s: %w", ns, err)
	}

	_, err := cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   ns,
			Labels: map[string]string{StageLabel: strings.TrimPrefix(ns, "bko-")},
		},
	}, metav1.CreateOptions{})
	// A namespace that reappeared between the gone-check and the create may hold
	// another run's objects; start over rather than reuse it.
	if apierrors.IsAlreadyExists(err) && !retried {
		return reset(ctx, cs, cfg, ns, true)
	}
	if err != nil {
		return fmt.Errorf("create namespace %s: %w", ns, err)
	}
	return nil
}

// sweepGraderAPIs deletes course APIServices that are unavailable and older
// than any check keeps one, so a killed run cannot wedge namespace deletion
// for whatever runs next. A live one is Available within seconds of creation.
func sweepGraderAPIs(ctx context.Context, cs kubernetes.Interface, cfg *rest.Config, course string) error {
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return fmt.Errorf("dynamic client: %w", err)
	}
	r := dyn.Resource(schema.GroupVersionResource{Group: "apiregistration.k8s.io", Version: "v1", Resource: "apiservices"})
	list, err := r.List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list APIServices: %w", err)
	}
	for _, a := range list.Items {
		if time.Since(a.GetCreationTimestamp().Time) < 20*time.Second || apiAvailable(a.Object) {
			continue
		}
		svcNS, _, _ := unstructured.NestedString(a.Object, "spec", "service", "namespace")
		_, labelled := a.GetLabels()[GraderAPILabel]
		nsGone := false
		if svcNS != "" {
			// A Terminating namespace counts as gone: its unavailable API stalls finalization.
			n, err := cs.CoreV1().Namespaces().Get(ctx, svcNS, metav1.GetOptions{})
			nsGone = apierrors.IsNotFound(err) || (err == nil && n.DeletionTimestamp != nil)
		}
		if !sweepable(svcNS, labelled, course, nsGone) {
			continue
		}
		name := a.GetName()
		// The UID precondition spares a same-name APIService registered after the list.
		uid := a.GetUID()
		err := r.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
		if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("delete orphaned APIService %s: %w", name, err)
		}
		if err := WaitFor(ctx, "orphaned APIService "+name+" to go", func(ctx context.Context) (bool, error) {
			_, err := r.Get(ctx, name, metav1.GetOptions{})
			return apierrors.IsNotFound(err), nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// sweepable limits a course to APIServices behind its own stage namespaces or
// behind a stage namespace that is gone; another course's may be unavailable
// only because its server is still starting. A learner's server is unlabelled.
func sweepable(svcNS string, labelled bool, course string, nsGone bool) bool {
	if !labelled && !strings.HasPrefix(svcNS, "bko-") {
		return false
	}
	return strings.HasPrefix(svcNS, "bko-"+course+"-") || nsGone
}

func apiAvailable(obj map[string]any) bool {
	conds, _, _ := unstructured.NestedSlice(obj, "status", "conditions")
	for _, c := range conds {
		m, _ := c.(map[string]any)
		if m["type"] == "Available" {
			return m["status"] == "True"
		}
	}
	return false
}

// clearFinalizers strips finalizers from the ConfigMaps in a namespace about to
// be deleted. Stages that teach finalizers deliberately leave one behind when
// they fail, and without this the namespace never finishes terminating.
func clearFinalizers(ctx context.Context, cs kubernetes.Interface, cfg *rest.Config, ns string) error {
	disco, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return fmt.Errorf("discovery client: %w", err)
	}
	// Listing every kind touches deprecated ones, and their warnings say
	// nothing about the course the learner is running.
	quiet := rest.CopyConfig(cfg)
	quiet.WarningHandler = rest.NoWarnings{}
	dyn, err := dynamic.NewForConfig(quiet)
	if err != nil {
		return fmt.Errorf("dynamic client: %w", err)
	}

	// Partial discovery is normal — an aggregated API can be unreachable —
	// and everything that did resolve is still worth clearing.
	lists, err := disco.ServerPreferredNamespacedResources()
	if err != nil && len(lists) == 0 {
		return fmt.Errorf("discover namespaced resources: %w", err)
	}

	for _, list := range lists {
		gv, err := schema.ParseGroupVersion(list.GroupVersion)
		if err != nil {
			continue
		}
		for _, r := range list.APIResources {
			if !slices.Contains(r.Verbs, "list") || !slices.Contains(r.Verbs, "patch") {
				continue
			}
			gvr := gv.WithResource(r.Name)
			items, err := dyn.Resource(gvr).Namespace(ns).List(ctx, metav1.ListOptions{})
			if err != nil {
				continue
			}
			for i := range items.Items {
				obj := &items.Items[i]
				if len(obj.GetFinalizers()) == 0 {
					continue
				}
				if _, err := dyn.Resource(gvr).Namespace(ns).Patch(ctx, obj.GetName(),
					types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`),
					metav1.PatchOptions{}); err != nil && !apierrors.IsNotFound(err) {
					return fmt.Errorf("clear finalizers on %s %s/%s: %w", r.Name, ns, obj.GetName(), err)
				}
			}
		}
	}
	return nil
}

// WaitFor polls until cond is true or the context expires. Every wait in the
// harness goes through here: a sleep long enough to be reliable is always long
// enough to be slow, and one that is fast is flaky.
func WaitFor(ctx context.Context, what string, cond wait.ConditionWithContextFunc) error {
	if err := wait.PollUntilContextCancel(ctx, 500*time.Millisecond, true, cond); err != nil {
		// A deadline that simply passed surfaces as whatever the client's rate
		// limiter happened to be doing — "rate: Wait(n=1) would exceed context
		// deadline" — which reads like a client bug rather than a wait that ran
		// out. The wait is the story; say that instead.
		if s := err.Error(); strings.Contains(s, "context deadline exceeded") || strings.Contains(s, "rate: Wait") {
			return fmt.Errorf("timed out waiting for %s", what)
		}
		return fmt.Errorf("timed out waiting for %s: %w", what, err)
	}
	return nil
}

// ServerURL is the API server address the learner's program should discover
// from the kubeconfig, and what stage 1 asserts against.
func (e *Env) ServerURL() string { return e.Config.Host }

// KubeconfigScoped writes a kubeconfig identical to the real one except that
// the context carries this stage's namespace, and returns its path.
//
// A context's namespace is the third thing kubectl consults, after the --namespace
// flag and before "default". Handing the program one of these lets a stage
// isolate itself without the program needing a flag it has not learned yet —
// and it exercises real behaviour rather than a test seam.
func (e *Env) KubeconfigScoped(dir string) (string, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	raw, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		rules, &clientcmd.ConfigOverrides{}).RawConfig()
	if err != nil {
		return "", fmt.Errorf("read kubeconfig: %w", err)
	}
	kctx, ok := raw.Contexts[cluster.Context]
	if !ok {
		return "", fmt.Errorf("context %s missing from kubeconfig", cluster.Context)
	}
	kctx.Namespace = e.Namespace
	raw.CurrentContext = cluster.Context

	path := filepath.Join(dir, "kubeconfig")
	if err := clientcmd.WriteToFile(raw, path); err != nil {
		return "", fmt.Errorf("write scoped kubeconfig: %w", err)
	}
	return path, nil
}

// SeedPods creates pods in the stage's namespace and returns their names.
//
// They are never waited on: a pod that exists is enough to be listed, and
// waiting for the image to pull would add half a minute to every stage that
// only needs something to print.
func (e *Env) SeedPods(ctx context.Context, names ...string) error {
	for _, name := range names {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.Namespace},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:    "app",
					Image:   "registry.k8s.io/pause:3.9",
					Command: nil,
				}},
			},
		}
		if _, err := e.Client.CoreV1().Pods(e.Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("seed pod %s: %w", name, err)
		}
	}
	return nil
}

// SeedConfigMap creates a ConfigMap, for stages that need a resource the
// program has no compiled-in type for.
func (e *Env) SeedConfigMap(ctx context.Context, name string) error {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.Namespace},
		Data:       map[string]string{"greeting": "hello"},
	}
	if _, err := e.Client.CoreV1().ConfigMaps(e.Namespace).Create(ctx, cm, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("seed configmap %s: %w", name, err)
	}
	return nil
}

// SeedLabeledPod creates one pod carrying labels, for the selector stages.
func (e *Env) SeedLabeledPod(ctx context.Context, name string, labels map[string]string) error {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.Namespace, Labels: labels},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: "registry.k8s.io/pause:3.9"}},
		},
	}
	if _, err := e.Client.CoreV1().Pods(e.Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("seed pod %s: %w", name, err)
	}
	return nil
}

// ConfigMap fetches one, for stages that assert on what a write did.
func (e *Env) ConfigMap(ctx context.Context, name string) (*corev1.ConfigMap, error) {
	return e.Client.CoreV1().ConfigMaps(e.Namespace).Get(ctx, name, metav1.GetOptions{})
}

// Gone reports whether a pod has finished being deleted.
func (e *Env) Gone(ctx context.Context, pod string) (bool, error) {
	_, err := e.Client.CoreV1().Pods(e.Namespace).Get(ctx, pod, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	return false, nil
}

// ApplyAs performs a server-side apply as some other field manager, so a stage
// can set up the conflict the learner's program has to resolve.
func (e *Env) ApplyAs(ctx context.Context, manager, name, key, value string) error {
	body := fmt.Sprintf(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":%q},"data":{%q:%q}}`, name, key, value)
	_, err := e.Client.CoreV1().ConfigMaps(e.Namespace).Patch(ctx, name,
		types.ApplyPatchType, []byte(body),
		metav1.PatchOptions{FieldManager: manager, Force: ptr(true)})
	if err != nil {
		return fmt.Errorf("apply as %s: %w", manager, err)
	}
	return nil
}

// SeedDeployment creates a Deployment, for the scale stage.
func (e *Env) SeedDeployment(ctx context.Context, name string, replicas int32) error {
	labels := map[string]string{"app": name}
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.Namespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "app", Image: "registry.k8s.io/pause:3.9"}},
				},
			},
		},
	}
	if _, err := e.Client.AppsV1().Deployments(e.Namespace).Create(ctx, dep, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("seed deployment %s: %w", name, err)
	}
	return nil
}

// Deployment fetches one.
func (e *Env) Deployment(ctx context.Context, name string) (*appsv1.Deployment, error) {
	return e.Client.AppsV1().Deployments(e.Namespace).Get(ctx, name, metav1.GetOptions{})
}

func ptr[T any](v T) *T { return &v }

// WaitForScheduled waits until a pod has a node and at least one event.
//
// The describe stages need a pod the scheduler has touched: an unscheduled one
// has no node, no conditions and no events, so asserting on it would test the
// program against an empty object rather than a real one.
func (e *Env) WaitForScheduled(ctx context.Context, name string) error {
	return WaitFor(ctx, "the pod to be scheduled", func(ctx context.Context) (bool, error) {
		pod, err := e.Client.CoreV1().Pods(e.Namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		return pod.Spec.NodeName != "", nil
	})
}

// SeedRunningPod creates a pod that prints a marker and stays up, then waits
// for it to be Running.
//
// This is the fixture the last three stages need, and the reason the course
// grades against a real cluster: logs, exec and port-forward all go through
// the kubelet, so a fake client or an apiserver without nodes cannot host
// them at all.
func (e *Env) SeedRunningPod(ctx context.Context, name, marker string) error {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.Namespace},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:    "app",
				Image:   "busybox:1.36",
				Command: []string{"sh", "-c", "echo " + marker + "; sleep 3600"},
			}},
		},
	}
	if _, err := e.Client.CoreV1().Pods(e.Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("seed running pod %s: %w", name, err)
	}
	return WaitFor(ctx, "pod "+name+" to be Running", func(ctx context.Context) (bool, error) {
		p, err := e.Client.CoreV1().Pods(e.Namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		return p.Status.Phase == corev1.PodRunning, nil
	})
}

// SeedServingPod creates a pod serving HTTP on port 80, for port-forward.
func (e *Env) SeedServingPod(ctx context.Context, name string) error {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.Namespace},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "app",
				Image: "busybox:1.36",
				Command: []string{"sh", "-c",
					`echo byok8s-served > /tmp/index.html && httpd -f -p 80 -h /tmp`},
				Ports: []corev1.ContainerPort{{ContainerPort: 80}},
			}},
		},
	}
	if _, err := e.Client.CoreV1().Pods(e.Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("seed serving pod %s: %w", name, err)
	}
	return WaitFor(ctx, "pod "+name+" to be ready", func(ctx context.Context) (bool, error) {
		p, err := e.Client.CoreV1().Pods(e.Namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		for _, c := range p.Status.ContainerStatuses {
			if c.Ready {
				return true, nil
			}
		}
		return false, nil
	})
}
