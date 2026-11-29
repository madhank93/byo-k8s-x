// Package kubeadm holds the assertions for the "Build your own cluster
// bootstrap" course — one function per stage, registered by slug.
//
// The learner's program is built for Linux and runs as root inside the third
// kind worker, through runner.Node. From etcd-static-pod on it writes static
// pod manifests into that worker's kubelet manifest directory, so the worker's
// own kubelet runs a second, independent control plane on the node's network:
// etcd on 2379, an API server on 6443. Nothing touches the kind cluster's own
// control plane, and every stage tears its control plane down again.
package kubeadm

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/madhank93/byo-k8s-x/internal/cluster"
	"github.com/madhank93/byo-k8s-x/internal/runner"
	"github.com/madhank93/byo-k8s-x/internal/stages"
	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"
)

// Stage is one gradable step, in the shape cmd/tester dispatches on.
type Stage = stages.Stage

var stageRegistry = map[string]Stage{}

func register(s Stage) { stageRegistry[s.Slug] = s }

// Lookup returns the stage with this slug.
func Lookup(slug string) (Stage, bool) {
	s, ok := stageRegistry[slug]
	return s, ok
}

// node is the worker the course runs in. Its kubelet is the one that runs the
// learner's static pods, and its network namespace is the one they bind in.
const node = runner.Node(cluster.Name + "-worker3")

const (
	// baseDir holds one directory per stage: what kubeadm keeps in
	// /etc/kubernetes, passed to the program as --dir.
	baseDir = "/var/lib/byok8s-kubeadm"
	// staticDir is the node kubelet's staticPodPath.
	staticDir = "/etc/kubernetes/manifests"
	// serviceCIDR is deliberately not kubeadm's default, so a program that
	// hardcodes 10.96.0.1 is caught.
	serviceCIDR = "10.112.0.0/12"
	serviceIP   = "10.112.0.1"
	extraSAN    = "byok8s-kubeadm.example"
	extraIP     = "203.0.113.7"
)

// manifestFiles are the only files the harness ever removes from staticDir:
// the control plane's manifests, under any name the kubelet reads.
var manifestFiles = func() []string {
	var out []string
	for _, pod := range []string{"etcd", "kube-apiserver", "kube-controller-manager", "kube-scheduler"} {
		for _, ext := range []string{".yaml", ".yml", ".json"} {
			out = append(out, pod+ext)
		}
	}
	return out
}()

// work is one stage's fixtures: its --dir, where its manifests go, and the
// facts about the node a bootstrap needs.
type work struct {
	ctx       context.Context
	dir       string
	manifests string
	ip        string
	version   string
	etcdImage string
}

// newWork installs the program and clears anything an earlier run left.
// Every stage writes manifests where the kubelet runs them: a program that
// has grown past a stage brings its control plane up in that stage's run too.
func newWork(ctx context.Context, slug, bin string) (*work, error) {
	if err := node.Install(ctx, bin); err != nil {
		return nil, err
	}
	w := &work{ctx: ctx, dir: baseDir + "/" + slug, manifests: staticDir}
	if err := w.clean(); err != nil {
		return nil, err
	}
	out, err := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}", string(node)).Output()
	if err != nil {
		return nil, fmt.Errorf("find node %s's address: %w", node, err)
	}
	if f := strings.Fields(string(out)); len(f) > 0 {
		w.ip = f[0]
	}
	if w.ip == "" {
		return nil, fmt.Errorf("node %s has no IPv4 address on the kind network", node)
	}
	if w.version, err = w.sh(`kubelet --version | awk '{print $2}'`); err != nil {
		return nil, err
	}
	w.version = strings.TrimSpace(w.version)
	if w.etcdImage, err = w.sh(`crictl images -o json | grep -o '"registry.k8s.io/etcd:[^"]*"' | head -1 | tr -d '"'`); err != nil {
		return nil, err
	}
	w.etcdImage = strings.TrimSpace(w.etcdImage)
	if w.etcdImage == "" {
		return nil, fmt.Errorf("node %s has no registry.k8s.io/etcd image preloaded", node)
	}
	return w, nil
}

// close tears the stage down on a context of its own, so a stage that ran
// out of time still cleans up, and a failed teardown fails a stage that
// otherwise passed.
func (w *work) close(err *error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	w.ctx = ctx
	if cerr := w.clean(); cerr != nil && *err == nil {
		*err = fmt.Errorf("tearing the stage's control plane down: %w", cerr)
	}
}

// clean removes the control plane's manifests, waits for the kubelet to stop
// its pods, and deletes the stage's directory.
func (w *work) clean() error {
	if err := node.Sweep(w.ctx); err != nil {
		return err
	}
	var rm []string
	for _, f := range manifestFiles {
		rm = append(rm, staticDir+"/"+f)
	}
	if _, err := w.sh("rm -f " + strings.Join(rm, " ")); err != nil {
		return err
	}
	if err := w.waitGone(90 * time.Second); err != nil {
		return err
	}
	_, err := w.sh(fmt.Sprintf("rm -rf %q", w.dir))
	return err
}

// podPattern matches the static pods a control plane on this node runs.
var podPattern = fmt.Sprintf("^(etcd|kube-apiserver|kube-controller-manager|kube-scheduler)-%s$", node)

// waitGone waits until the kubelet has no control-plane pod sandbox left and
// nothing listens on the control plane's ports.
func (w *work) waitGone(limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		out, err := w.sh(fmt.Sprintf(`crictl pods -q --name %q --state ready; ss -Hltn '( sport = :6443 or sport = :2379 or sport = :2380 or sport = :10257 or sport = :10259 )'`, podPattern))
		if err != nil {
			return err
		}
		if strings.TrimSpace(out) == "" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the control plane on node %s is still running %s after its manifests were removed:\n%s", node, limit, tail(out))
		}
		time.Sleep(time.Second)
	}
}

// initArgs is the init command line every stage runs.
func (w *work) initArgs() []string {
	return []string{"init",
		"--dir", w.dir,
		"--manifest-dir", w.manifests,
		"--node-name", string(node),
		"--advertise-address", w.ip,
		"--kubernetes-version", w.version,
		"--etcd-image", w.etcdImage,
		"--service-cidr", serviceCIDR,
		"--apiserver-cert-extra-sans", extraSAN + "," + extraIP,
	}
}

// app runs the learner's program in the node.
func (w *work) app(timeout time.Duration, args ...string) (*runner.Result, error) {
	return node.Invoke(w.ctx, nil, timeout, args...)
}

// init runs init and requires it to succeed.
func (w *work) init() (*runner.Result, error) {
	res, err := w.app(4*time.Minute, w.initArgs()...)
	if err != nil {
		return nil, err
	}
	if err := wantExit(res, 0); err != nil {
		return nil, fmt.Errorf("init %s: %w", strings.Join(w.initArgs()[1:], " "), err)
	}
	return res, nil
}

// sh runs a harness script in the node and returns its stdout, failing on a
// non-zero exit.
func (w *work) sh(script string) (string, error) {
	res, err := node.Exec(w.ctx, time.Minute, "sh", "-c", script)
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("in node %s, %q failed: %s", node, script, res.Stderr)
	}
	return res.Stdout, nil
}

func (w *work) read(rel string) (string, error) { return node.ReadFile(w.ctx, w.dir+"/"+rel) }

// mode is a file's permission bits in the node, as stat prints them.
func (w *work) mode(rel string) (string, error) {
	out, err := w.sh(fmt.Sprintf("stat -c %%a %q", w.dir+"/"+rel))
	return strings.TrimSpace(out), err
}

// cert reads one PEM certificate from the stage's directory.
func (w *work) cert(rel string) (*x509.Certificate, error) {
	data, err := w.read(rel)
	if err != nil {
		return nil, err
	}
	return parseCert(rel, []byte(data))
}

func parseCert(what string, data []byte) (*x509.Certificate, error) {
	b, _ := pem.Decode(data)
	if b == nil || b.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("%s is not a PEM CERTIFICATE block", what)
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return c, nil
}

// key reads one PEM private key, in any encoding the components accept.
func (w *work) key(rel string) (crypto.Signer, error) {
	data, err := w.read(rel)
	if err != nil {
		return nil, err
	}
	return parseKey(rel, []byte(data))
}

func parseKey(what string, data []byte) (crypto.Signer, error) {
	b, _ := pem.Decode(data)
	if b == nil {
		return nil, fmt.Errorf("%s holds no PEM block", what)
	}
	var k any
	var err error
	switch b.Type {
	case "RSA PRIVATE KEY":
		k, err = x509.ParsePKCS1PrivateKey(b.Bytes)
	case "EC PRIVATE KEY":
		k, err = x509.ParseECPrivateKey(b.Bytes)
	case "PRIVATE KEY":
		k, err = x509.ParsePKCS8PrivateKey(b.Bytes)
	default:
		return nil, fmt.Errorf("%s is a %q PEM block, not a private key", what, b.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	s, ok := k.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("%s is not a signing key", what)
	}
	return s, nil
}

// samePublic reports whether two public keys are the same key.
func samePublic(a, b crypto.PublicKey) bool {
	type equaler interface{ Equal(crypto.PublicKey) bool }
	switch k := a.(type) {
	case *rsa.PublicKey, *ecdsa.PublicKey, ed25519.PublicKey:
		return k.(equaler).Equal(b)
	}
	return false
}

// wantKeyFor checks that a private key file holds the key a certificate was
// issued for, and that only root can read it.
func (w *work) wantKeyFor(keyRel string, c *x509.Certificate) error {
	k, err := w.key(keyRel)
	if err != nil {
		return err
	}
	if !samePublic(k.Public(), c.PublicKey) {
		return fmt.Errorf("%s is not the private key of the certificate beside it", keyRel)
	}
	m, err := w.mode(keyRel)
	if err != nil {
		return err
	}
	if m != "600" {
		return fmt.Errorf("%s has mode %s; a private key must be 0600, readable by root alone", keyRel, m)
	}
	return nil
}

// wantSignedBy checks that c was issued by ca.
func wantSignedBy(what string, c, ca *x509.Certificate, caName string) error {
	if err := c.CheckSignatureFrom(ca); err != nil {
		return fmt.Errorf("%s is not signed by %s: %v", what, caName, err)
	}
	if c.Issuer.String() != ca.Subject.String() {
		return fmt.Errorf("%s names issuer %q, but %s's subject is %q", what, c.Issuer, caName, ca.Subject)
	}
	return nil
}

// wantValidNow checks a certificate is usable now and for about as long as
// want.
func wantValidNow(what string, c *x509.Certificate, want time.Duration) error {
	now := time.Now()
	if c.NotBefore.After(now) {
		return fmt.Errorf("%s is not valid until %s", what, c.NotBefore)
	}
	if left := c.NotAfter.Sub(now); left < want*9/10 || left > want*11/10+24*time.Hour {
		return fmt.Errorf("%s expires %s, %s from now; expected about %s", what, c.NotAfter.Format(time.RFC3339), left.Round(time.Hour), want)
	}
	return nil
}

const year = 365 * 24 * time.Hour

func tail(s string) string {
	ls := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(ls) > 40 {
		ls = append([]string{"…"}, ls[len(ls)-40:]...)
	}
	return "  " + strings.Join(ls, "\n  ")
}

func wantExit(res *runner.Result, code int) error {
	if res.ExitCode != code {
		return fmt.Errorf("expected exit %d, got %d\nstdout:\n%s\nstderr:\n%s", code, res.ExitCode, tail(res.Stdout), tail(res.Stderr))
	}
	return nil
}

// wantError is a refusal: exit 1 with a reason on stderr, which a crash
// (exit 2, a stack trace) is not.
func wantError(res *runner.Result, why string) error {
	if res.ExitCode != 1 || strings.TrimSpace(res.Stderr) == "" {
		return fmt.Errorf("%s, so expected exit 1 with an error message on stderr, got exit %d\nstdout:\n%s\nstderr:\n%s",
			why, res.ExitCode, tail(res.Stdout), tail(res.Stderr))
	}
	return nil
}

var tokenPattern = regexp.MustCompile(`^([a-z0-9]{6})\.([a-z0-9]{16})$`)

func pretty(v any) string {
	b, _ := json.MarshalIndent(v, "  ", "  ")
	return string(b)
}

// kubeconf is what one kubeconfig file says.
type kubeconf struct {
	raw    []byte
	server string
	ca     *x509.Certificate
	cert   *x509.Certificate
	key    crypto.Signer
	token  string
}

// kubeconfig reads and parses a kubeconfig from the stage's directory,
// following its current context.
func (w *work) kubeconfig(rel string) (*kubeconf, error) {
	data, err := w.read(rel)
	if err != nil {
		return nil, err
	}
	return parseKubeconfig(rel, []byte(data))
}

func parseKubeconfig(what string, data []byte) (*kubeconf, error) {
	cfg, err := clientcmd.Load(data)
	if err != nil {
		return nil, fmt.Errorf("%s is not a kubeconfig: %w", what, err)
	}
	ctx, ok := cfg.Contexts[cfg.CurrentContext]
	if !ok {
		return nil, fmt.Errorf("%s's current-context %q names no context", what, cfg.CurrentContext)
	}
	cl, ok := cfg.Clusters[ctx.Cluster]
	if !ok {
		return nil, fmt.Errorf("%s's context names cluster %q, which it does not define", what, ctx.Cluster)
	}
	u, ok := cfg.AuthInfos[ctx.AuthInfo]
	if !ok {
		return nil, fmt.Errorf("%s's context names user %q, which it does not define", what, ctx.AuthInfo)
	}
	kc := &kubeconf{raw: data, server: cl.Server, token: u.Token}
	if kc.ca, err = parseCert(what+" certificate-authority-data", cl.CertificateAuthorityData); err != nil {
		return nil, err
	}
	if u.Token != "" {
		return kc, nil
	}
	if kc.cert, err = parseCert(what+" client-certificate-data", u.ClientCertificateData); err != nil {
		return nil, err
	}
	if kc.key, err = parseKey(what+" client-key-data", u.ClientKeyData); err != nil {
		return nil, err
	}
	return kc, nil
}

// podFlag is a flag's value in a static pod's first container, given as
// --flag=value or --flag value.
func (w *work) podFlag(pod, flag string) (string, error) {
	data, err := node.ReadFile(w.ctx, w.manifests+"/"+pod+".yaml")
	if err != nil {
		return "", err
	}
	var p corev1.Pod
	if err := yaml.Unmarshal([]byte(data), &p); err != nil || len(p.Spec.Containers) == 0 {
		return "", fmt.Errorf("%s/%s.yaml is not a pod with a container: %v", w.manifests, pod, err)
	}
	argv := append(p.Spec.Containers[0].Command, p.Spec.Containers[0].Args...)
	for i, a := range argv {
		if v, ok := strings.CutPrefix(a, flag+"="); ok {
			return v, nil
		}
		if a == flag && i+1 < len(argv) {
			return argv[i+1], nil
		}
	}
	return "", fmt.Errorf("%s/%s.yaml's container passes no %s", w.manifests, pod, flag)
}

// poll retries check until it returns nil or limit passes, and returns its
// last error.
func poll(limit time.Duration, check func() error) error {
	deadline := time.Now().Add(limit)
	for {
		err := check()
		if err == nil || time.Now().After(deadline) {
			return err
		}
		time.Sleep(time.Second)
	}
}

// etcdCurl calls etcd's HTTP gateway from inside the node with a client
// certificate from pki, and returns the response body.
func (w *work) etcdCurl(host, clientCert, path, body string) (string, error) {
	p := w.dir + "/pki/"
	script := fmt.Sprintf(`curl -sS --max-time 5 --cacert %[1]setcd/ca.crt --cert %[1]s%[2]s.crt --key %[1]s%[2]s.key https://%[3]s:2379%[4]s`, p, clientCert, host, path)
	if body != "" {
		script += fmt.Sprintf(" -d %q", body)
	}
	res, err := node.Exec(w.ctx, 30*time.Second, "sh", "-c", script)
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("%s", strings.TrimSpace(res.Stderr))
	}
	return res.Stdout, nil
}

// waitEtcd waits for etcd to report itself healthy to its health-check
// client.
func (w *work) waitEtcd() error {
	err := poll(2*time.Minute, func() error {
		out, err := w.etcdCurl("127.0.0.1", "etcd/healthcheck-client", "/health", "")
		if err != nil {
			return err
		}
		if !strings.Contains(out, `"health":"true"`) {
			return fmt.Errorf("/health answered %s", out)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("etcd never became healthy at https://127.0.0.1:2379/health, asked with pki/etcd/healthcheck-client.crt: %v%s", err, w.podLogs("etcd"))
	}
	return nil
}

// podLogs is the kubelet's view of one static pod's container, for a
// failure message: its state and the end of its log.
func (w *work) podLogs(name string) string {
	script := fmt.Sprintf(`id=$(crictl ps -a -q --name '^%[1]s$' | head -1); if [ -z "$id" ]; then echo "no %[1]s container has been started — is %[2]s/%[1]s.yaml a valid pod?"; journalctl -u kubelet --since '-3min' --no-pager | grep -i '%[1]s' | tail -5; else crictl ps -a --name '^%[1]s$' | head -3; crictl logs --tail 25 "$id" 2>&1; fi`, name, w.manifests)
	res, err := node.Exec(w.ctx, 30*time.Second, "sh", "-c", script)
	if err != nil {
		return ""
	}
	return "\n" + name + " on node " + string(node) + ":\n" + tail(res.Stdout+res.Stderr)
}

// nodeDial connects to addr from inside the node, through a bash /dev/tcp
// socket in a docker exec. The new control plane binds on the node's
// network, which the host cannot always route to. Closing the connection
// closes the exec's stdin, which ends both halves of the copy, so no session
// outlives its connection.
func nodeDial(ctx context.Context, _, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command("docker", "exec", "-i", string(node), "bash", "-c",
		fmt.Sprintf("exec 3<>/dev/tcp/%s/%s || exit 1; cat <&3 & cat >&3; kill $!", host, port))
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &execConn{Reader: out, in: in, cmd: cmd}, nil
}

// execConn is a net.Conn over a process's stdin and stdout.
type execConn struct {
	io.Reader
	in  io.WriteCloser
	cmd *exec.Cmd
}

func (c *execConn) Write(p []byte) (int, error) { return c.in.Write(p) }
func (c *execConn) Close() error {
	c.in.Close()
	go func() {
		t := time.AfterFunc(5*time.Second, func() { c.cmd.Process.Kill() })
		c.cmd.Wait()
		t.Stop()
	}()
	return nil
}
func (c *execConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *execConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *execConn) SetDeadline(time.Time) error      { return nil }
func (c *execConn) SetReadDeadline(time.Time) error  { return nil }
func (c *execConn) SetWriteDeadline(time.Time) error { return nil }

// restConfig is a client config for the new cluster as kc's user, dialling
// through the node.
func restConfig(kc *kubeconf) *rest.Config {
	cfg := &rest.Config{
		Host:        kc.server,
		BearerToken: kc.token,
		Dial:        nodeDial,
		Timeout:     20 * time.Second,
		TLSClientConfig: rest.TLSClientConfig{
			CAData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: kc.ca.Raw}),
		},
	}
	if kc.cert != nil {
		cfg.CertData = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: kc.cert.Raw})
		der, _ := x509.MarshalPKCS8PrivateKey(kc.key)
		cfg.KeyData = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	}
	return cfg
}

// clientFor is a clientset for the new cluster as one of init's kubeconfigs.
func (w *work) clientFor(file string) (*kubernetes.Clientset, error) {
	kc, err := w.kubeconfig(file)
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(restConfig(kc))
}

// whoami asks the API server who a client is.
func whoami(ctx context.Context, cs kubernetes.Interface) (authnv1.UserInfo, error) {
	r, err := cs.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authnv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return authnv1.UserInfo{}, err
	}
	return r.Status.UserInfo, nil
}

// waitAPI waits for the new API server to answer /readyz as admin. On a
// small CI runner etcd and the API server can crash-loop for minutes first.
func (w *work) waitAPI() (*kubernetes.Clientset, error) {
	cs, err := w.clientFor("admin.conf")
	if err != nil {
		return nil, err
	}
	err = poll(5*time.Minute, func() error {
		_, err := cs.Discovery().RESTClient().Get().AbsPath("/readyz").DoRaw(w.ctx)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("the API server never answered /readyz at https://%s:6443 as admin.conf: %v%s", w.ip, err, w.podLogs("kube-apiserver"))
	}
	return cs, nil
}
