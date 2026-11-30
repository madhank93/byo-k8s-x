// A cluster bootstrapper: kubeadm's init, join and reset, in one program.
package main

import (
	"bytes"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: app init|token|join|certs|reset [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "init":
		err = runInit(os.Args[2:])
	case "token":
		err = runToken(os.Args[2:])
	case "join":
		err = runJoin(os.Args[2:])
	case "certs":
		err = runRenew(os.Args[2:])
	case "reset":
		err = runReset(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// config is everything init is told about the cluster it makes.
type config struct {
	dir         string
	manifestDir string
	nodeName    string
	advertise   string
	version     string
	etcdImage   string
	serviceCIDR string
	extraSANs   string
}

func (c *config) pki(name string) string { return filepath.Join(c.dir, "pki", name) }

func runInit(args []string) error {
	var c config
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.StringVar(&c.dir, "dir", "/etc/kubernetes", "where certificates and kubeconfigs go")
	fs.StringVar(&c.manifestDir, "manifest-dir", "/etc/kubernetes/manifests", "the kubelet's static pod directory")
	fs.StringVar(&c.nodeName, "node-name", "", "this node's name")
	fs.StringVar(&c.advertise, "advertise-address", "", "the address the API server is reached at")
	fs.StringVar(&c.version, "kubernetes-version", "", "the control plane's version, v1.x.y")
	fs.StringVar(&c.etcdImage, "etcd-image", "", "the etcd image to run")
	fs.StringVar(&c.serviceCIDR, "service-cidr", "10.96.0.0/12", "the Service IP range")
	fs.StringVar(&c.extraSANs, "apiserver-cert-extra-sans", "", "extra names and addresses for the API server certificate")
	if err := fs.Parse(args); err != nil {
		return err
	}

	ca, err := ensureCA(c.pki("ca"), "kubernetes")
	if err != nil {
		return err
	}
	if err := servingCert(&c, ca); err != nil {
		return err
	}
	if err := clientCerts(&c, ca); err != nil {
		return err
	}
	if err := saKeys(&c); err != nil {
		return err
	}
	if err := kubeconfigs(&c, ca); err != nil {
		return err
	}
	if err := etcd(&c); err != nil {
		return err
	}
	if err := apiserver(&c); err != nil {
		return err
	}
	if err := controllerManager(&c); err != nil {
		return err
	}
	if err := scheduler(&c); err != nil {
		return err
	}
	if err := bootstrapRBAC(&c); err != nil {
		return err
	}
	return printJoin(&c, ca)
}

// printJoin makes a fresh token and prints the command a node joins with.
func printJoin(c *config, ca *authority) error {
	a, err := newAPI(c, "admin.conf")
	if err != nil {
		return err
	}
	token := randomString(6) + "." + randomString(16)
	if err := createToken(a, token, 24*time.Hour); err != nil {
		return err
	}
	fmt.Printf("kubeadm join %s --token %s --discovery-token-ca-cert-hash %s\n",
		net.JoinHostPort(c.advertise, "6443"), token, caHash(ca.cert))
	return nil
}

// scheduler writes the scheduler's static pod. Its user, system:kube-scheduler,
// is one the API server ships a ClusterRole for, so it needs no grant.
func scheduler(c *config) error {
	kc := filepath.Join(c.dir, "scheduler.conf")
	return writeStaticPod(c, "kube-scheduler", "registry.k8s.io/kube-scheduler:"+c.version, []string{
		"kube-scheduler",
		"--kubeconfig=" + kc,
		"--authentication-kubeconfig=" + kc,
		"--authorization-kubeconfig=" + kc,
		"--bind-address=127.0.0.1",
		"--leader-elect=true",
	}, []string{kc})
}

// controllerManager writes the controller manager's static pod. It
// authenticates as itself through its kubeconfig, and with
// --use-service-account-credentials runs each controller as a service
// account of its own, so RBAC can tell them apart.
func controllerManager(c *config) error {
	kc := filepath.Join(c.dir, "controller-manager.conf")
	return writeStaticPod(c, "kube-controller-manager", "registry.k8s.io/kube-controller-manager:"+c.version, []string{
		"kube-controller-manager",
		"--kubeconfig=" + kc,
		"--authentication-kubeconfig=" + kc,
		"--authorization-kubeconfig=" + kc,
		"--bind-address=127.0.0.1",
		"--leader-elect=true",
		"--client-ca-file=" + c.pki("ca.crt"),
		"--requestheader-client-ca-file=" + c.pki("front-proxy-ca.crt"),
		"--root-ca-file=" + c.pki("ca.crt"),
		"--service-account-private-key-file=" + c.pki("sa.key"),
		"--use-service-account-credentials=true",
		// bootstrapsigner signs cluster-info with each token; tokencleaner
		// deletes expired tokens. Neither is on by default.
		"--controllers=*,bootstrapsigner,tokencleaner",
		// The CSR signer issues node client certificates from the cluster CA.
		"--cluster-signing-cert-file=" + c.pki("ca.crt"),
		"--cluster-signing-key-file=" + c.pki("ca.key"),
	}, []string{filepath.Join(c.dir, "pki"), kc})
}

// apiserver writes the API server's static pod: serving TLS with the
// cluster CA's certificate, storing in etcd as etcd's client, signing
// service account tokens, and trusting the front proxy.
func apiserver(c *config) error {
	p := c.pki
	return writeStaticPod(c, "kube-apiserver", "registry.k8s.io/kube-apiserver:"+c.version, []string{
		"kube-apiserver",
		"--advertise-address=" + c.advertise,
		"--secure-port=6443",
		"--allow-privileged=true",
		// Node authorization and NodeRestriction let a kubelet touch only its
		// own Node and the pods bound to it.
		"--authorization-mode=Node,RBAC",
		"--enable-admission-plugins=NodeRestriction",
		"--enable-bootstrap-token-auth=true",
		"--client-ca-file=" + p("ca.crt"),
		"--tls-cert-file=" + p("apiserver.crt"),
		"--tls-private-key-file=" + p("apiserver.key"),
		"--etcd-servers=https://127.0.0.1:2379",
		"--etcd-cafile=" + p("etcd/ca.crt"),
		"--etcd-certfile=" + p("apiserver-etcd-client.crt"),
		"--etcd-keyfile=" + p("apiserver-etcd-client.key"),
		"--kubelet-client-certificate=" + p("apiserver-kubelet-client.crt"),
		"--kubelet-client-key=" + p("apiserver-kubelet-client.key"),
		"--kubelet-preferred-address-types=InternalIP,ExternalIP,Hostname",
		"--proxy-client-cert-file=" + p("front-proxy-client.crt"),
		"--proxy-client-key-file=" + p("front-proxy-client.key"),
		"--requestheader-client-ca-file=" + p("front-proxy-ca.crt"),
		"--requestheader-allowed-names=front-proxy-client",
		"--requestheader-username-headers=X-Remote-User",
		"--requestheader-group-headers=X-Remote-Group",
		"--requestheader-extra-headers-prefix=X-Remote-Extra-",
		"--service-account-issuer=https://kubernetes.default.svc.cluster.local",
		"--service-account-key-file=" + p("sa.pub"),
		"--service-account-signing-key-file=" + p("sa.key"),
		"--service-cluster-ip-range=" + c.serviceCIDR,
	}, []string{filepath.Join(c.dir, "pki")})
}

// bootstrapRBAC waits for the API server, then makes the bindings a cluster
// starts with: admin.conf's group to cluster-admin, and what bootstrap tokens
// and nodes may do with CSRs. It goes through super-admin.conf, whose
// system:masters group is the only identity authorized before any binding
// exists.
func bootstrapRBAC(c *config) error {
	api, err := newAPI(c, "super-admin.conf")
	if err != nil {
		return err
	}
	if err := api.waitReady(3 * time.Minute); err != nil {
		return err
	}
	for _, b := range []struct{ name, role, group string }{
		{"kubeadm:cluster-admins", "cluster-admin", "kubeadm:cluster-admins"},
		// A bootstrap token may file a CSR, and a node client CSR it files is
		// approved without a human.
		{"kubeadm:kubelet-bootstrap", "system:node-bootstrapper", bootstrapGroup},
		{"kubeadm:node-autoapprove-bootstrap", "system:certificates.k8s.io:certificatesigningrequests:nodeclient", bootstrapGroup},
		// A node may renew its own client certificate the same way.
		{"kubeadm:node-autoapprove-certificate-rotation", "system:certificates.k8s.io:certificatesigningrequests:selfnodeclient", "system:nodes"},
	} {
		err := api.create("/apis/rbac.authorization.k8s.io/v1/clusterrolebindings", map[string]any{
			"apiVersion": "rbac.authorization.k8s.io/v1",
			"kind":       "ClusterRoleBinding",
			"metadata":   map[string]any{"name": b.name},
			"roleRef":    map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": b.role},
			"subjects":   []map[string]any{{"apiGroup": "rbac.authorization.k8s.io", "kind": "Group", "name": b.group}},
		})
		if err != nil {
			return err
		}
	}
	return clusterInfo(c, api)
}

// clusterInfo publishes the cluster's address and CA in kube-public, where
// a joining node may read it with no credentials at all. The controller
// manager signs it with every bootstrap token, so the node can tell it is
// genuine.
func clusterInfo(c *config, api *api) error {
	caPEM, err := os.ReadFile(c.pki("ca.crt"))
	if err != nil {
		return err
	}
	kc := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: ""
  cluster:
    server: %s
    certificate-authority-data: %s
contexts: []
users: []
`, c.server(), base64.StdEncoding.EncodeToString(caPEM))
	cm := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "cluster-info", "namespace": "kube-public"},
		"data":       map[string]string{"kubeconfig": kc},
	}
	if _, err := api.do("PUT", "/api/v1/namespaces/kube-public/configmaps/cluster-info", cm, nil); err != nil {
		if err := api.create("/api/v1/namespaces/kube-public/configmaps", cm); err != nil {
			return err
		}
	}
	err = api.create("/apis/rbac.authorization.k8s.io/v1/namespaces/kube-public/roles", map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1",
		"kind":       "Role",
		"metadata":   map[string]any{"name": "kubeadm:bootstrap-signer-clusterinfo", "namespace": "kube-public"},
		"rules": []map[string]any{{
			"apiGroups": []string{""}, "resources": []string{"configmaps"},
			"resourceNames": []string{"cluster-info"}, "verbs": []string{"get"},
		}},
	})
	if err != nil {
		return err
	}
	return api.create("/apis/rbac.authorization.k8s.io/v1/namespaces/kube-public/rolebindings", map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1",
		"kind":       "RoleBinding",
		"metadata":   map[string]any{"name": "kubeadm:bootstrap-signer-clusterinfo", "namespace": "kube-public"},
		"roleRef":    map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "kubeadm:bootstrap-signer-clusterinfo"},
		"subjects":   []map[string]any{{"apiGroup": "rbac.authorization.k8s.io", "kind": "User", "name": "system:anonymous"}},
	})
}

// bootstrapGroup is the group every token init and token create make is in.
const bootstrapGroup = "system:bootstrappers:kubeadm:default-node-token"

func runToken(args []string) error {
	if len(args) == 0 || args[0] != "create" {
		return fmt.Errorf("usage: token create --dir DIR [--ttl DURATION] [--token TOKEN]")
	}
	var c config
	var ttl time.Duration
	var token string
	fs := flag.NewFlagSet("token create", flag.ContinueOnError)
	fs.StringVar(&c.dir, "dir", "/etc/kubernetes", "where init wrote its kubeconfigs")
	fs.DurationVar(&ttl, "ttl", 24*time.Hour, "how long the token authenticates for")
	fs.StringVar(&token, "token", "", "the token to create, instead of a random one")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if token == "" {
		token = randomString(6) + "." + randomString(16)
	}
	if !tokenRE.MatchString(token) {
		return fmt.Errorf("token %q is not of the form [a-z0-9]{6}.[a-z0-9]{16}", token)
	}
	a, err := newAPI(&c, "admin.conf")
	if err != nil {
		return err
	}
	if err := createToken(a, token, ttl); err != nil {
		return err
	}
	fmt.Println(token)
	return nil
}

var tokenRE = regexp.MustCompile(`^([a-z0-9]{6})\.([a-z0-9]{16})$`)

// createToken stores a bootstrap token as the Secret the API server's token
// authenticator looks it up by: kube-system/bootstrap-token-<id>.
func createToken(a *api, token string, ttl time.Duration) error {
	id, secret, _ := strings.Cut(token, ".")
	return a.create("/api/v1/namespaces/kube-system/secrets", map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"name": "bootstrap-token-" + id, "namespace": "kube-system"},
		"type":       "bootstrap.kubernetes.io/token",
		"stringData": map[string]string{
			"token-id":                       id,
			"token-secret":                   secret,
			"expiration":                     time.Now().Add(ttl).UTC().Format(time.RFC3339),
			"usage-bootstrap-authentication": "true",
			"usage-bootstrap-signing":        "true",
			"auth-extra-groups":              bootstrapGroup,
		},
	})
}

func randomString(n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	for i := range b {
		k, _ := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		b[i] = alphabet[k.Int64()]
	}
	return string(b)
}

// runJoin is a node's half of TLS bootstrapping: find and verify the
// cluster with nothing but a token and a CA hash, then trade the token for a
// client certificate of the node's own.
func runJoin(args []string) error {
	var c config
	var server, token, hash string
	fs := flag.NewFlagSet("join", flag.ContinueOnError)
	fs.StringVar(&c.dir, "dir", "/etc/kubernetes", "where the node's kubelet.conf goes")
	fs.StringVar(&c.nodeName, "node-name", "", "this node's name")
	fs.StringVar(&server, "server", "", "the API server, host:port")
	fs.StringVar(&token, "token", "", "a bootstrap token")
	fs.StringVar(&hash, "discovery-token-ca-cert-hash", "", "sha256:<hex> of the CA's public key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// Flags may also follow the server, as kubeadm prints them.
	if server == "" && fs.NArg() > 0 {
		server = fs.Arg(0)
		if err := fs.Parse(fs.Args()[1:]); err != nil {
			return err
		}
	}
	m := tokenRE.FindStringSubmatch(token)
	if m == nil {
		return fmt.Errorf("--token %q is not of the form [a-z0-9]{6}.[a-z0-9]{16}", token)
	}
	if c.nodeName == "" {
		return fmt.Errorf("--node-name is required")
	}

	caPEM, apiServer, err := discover("https://"+server, m[1], m[2], hash)
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	a := &api{server: apiServer, http: &http.Client{
		Timeout:   15 * time.Second,
		Transport: &bearer{token, &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}},
	}}
	certPEM, keyPEM, err := requestNodeCert(a, c.nodeName)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.dir, 0o755); err != nil {
		return err
	}
	user := "system:node:" + c.nodeName
	return os.WriteFile(filepath.Join(c.dir, "kubelet.conf"), kubeconfig(apiServer, caPEM, user, certPEM, keyPEM), 0o600)
}

// discover reads cluster-info without trusting the server, and accepts it
// only if a token's signature over it checks out and its CA's public key
// hashes to the pin.
func discover(server, id, secret, pin string) (caPEM []byte, apiServer string, err error) {
	insecure := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}}
	// The controller manager signs cluster-info for a new token shortly
	// after the token is made, so an unsigned one is worth waiting for, as
	// is a request a busy API server timed out.
	var kc, sig string
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		var cm struct {
			Data map[string]string `json:"data"`
		}
		resp, err := insecure.Get(server + "/api/v1/namespaces/kube-public/configmaps/cluster-info")
		if err != nil {
			if time.Now().After(deadline) {
				return nil, "", err
			}
			continue
		}
		if resp.StatusCode == http.StatusOK {
			err = json.NewDecoder(resp.Body).Decode(&cm)
		} else {
			err = fmt.Errorf("read cluster-info: %s", resp.Status)
		}
		resp.Body.Close()
		if err != nil {
			return nil, "", err
		}
		var ok bool
		kc = cm.Data["kubeconfig"]
		if sig, ok = cm.Data["jws-kubeconfig-"+id]; ok {
			break
		}
		if time.Now().After(deadline) {
			return nil, "", fmt.Errorf("cluster-info is not signed with token %s", id)
		}
	}
	// A detached JWS: header..signature, the payload being the kubeconfig.
	header, mac, ok := strings.Cut(sig, "..")
	want := hmac.New(sha256.New, []byte(secret))
	want.Write([]byte(header + "." + base64.RawURLEncoding.EncodeToString([]byte(kc))))
	got, _ := base64.RawURLEncoding.DecodeString(mac)
	if !ok || !hmac.Equal(got, want.Sum(nil)) {
		return nil, "", fmt.Errorf("cluster-info's signature for token %s does not verify: wrong token, or not the cluster it claims to be", id)
	}
	field := map[string]string{}
	for _, line := range strings.Split(kc, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), ": "); ok {
			field[k] = v
		}
	}
	caPEM, err = base64.StdEncoding.DecodeString(field["certificate-authority-data"])
	if err != nil {
		return nil, "", fmt.Errorf("cluster-info's CA: %w", err)
	}
	b, _ := pem.Decode(caPEM)
	if b == nil {
		return nil, "", fmt.Errorf("cluster-info's CA is not PEM")
	}
	ca, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return nil, "", err
	}
	if got := caHash(ca); got != pin {
		return nil, "", fmt.Errorf("the cluster's CA hashes to %s, not %s: refusing to trust it", got, pin)
	}
	return caPEM, field["server"], nil
}

// caHash is the pin kubeadm prints: the SHA-256 of the CA's public key.
func caHash(ca *x509.Certificate) string {
	sum := sha256.Sum256(ca.RawSubjectPublicKeyInfo)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// requestNodeCert files a CSR for the node's client certificate as the
// bootstrap token, and waits for it to be approved and signed.
func requestNodeCert(a *api, nodeName string) (certPEM, keyPEM []byte, err error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "system:node:" + nodeName, Organization: []string{"system:nodes"}},
	}, key)
	if err != nil {
		return nil, nil, err
	}
	name := "node-csr-" + nodeName + "-" + randomString(5)
	err = a.create("/apis/certificates.k8s.io/v1/certificatesigningrequests", map[string]any{
		"apiVersion": "certificates.k8s.io/v1",
		"kind":       "CertificateSigningRequest",
		"metadata":   map[string]any{"name": name},
		"spec": map[string]any{
			"request":    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csr}),
			"signerName": "kubernetes.io/kube-apiserver-client-kubelet",
			"usages":     []string{"digital signature", "client auth"},
		},
	})
	if err != nil {
		return nil, nil, err
	}
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		var got struct {
			Status struct {
				Certificate []byte `json:"certificate"`
			} `json:"status"`
		}
		if _, err := a.do("GET", "/apis/certificates.k8s.io/v1/certificatesigningrequests/"+name, nil, &got); err != nil {
			return nil, nil, err
		}
		if len(got.Status.Certificate) > 0 {
			return got.Status.Certificate, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), nil
		}
		time.Sleep(time.Second)
	}
	return nil, nil, fmt.Errorf("CSR %s was not approved and signed within 2m", name)
}

// bearer adds a bearer token to every request.
type bearer struct {
	token string
	rt    http.RoundTripper
}

func (b *bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.rt.RoundTrip(r)
}

// leaves are every certificate init issues, with the CA that signs each.
var leaves = []struct{ name, ca string }{
	{"apiserver", "ca"},
	{"apiserver-kubelet-client", "ca"},
	{"front-proxy-client", "front-proxy-ca"},
	{"etcd/server", "etcd/ca"},
	{"etcd/peer", "etcd/ca"},
	{"etcd/healthcheck-client", "etcd/ca"},
	{"apiserver-etcd-client", "etcd/ca"},
}

// runRenew reissues every leaf certificate and kubeconfig for another year
// from the same CAs, keeping each one's subject, names and usages. The
// components read their certificates at start, so they need restarting
// afterwards.
func runRenew(args []string) error {
	if len(args) == 0 || args[0] != "renew" {
		return fmt.Errorf("usage: certs renew --dir DIR")
	}
	var c config
	fs := flag.NewFlagSet("certs renew", flag.ContinueOnError)
	fs.StringVar(&c.dir, "dir", "/etc/kubernetes", "where init wrote its certificates")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	for _, l := range leaves {
		ca, err := loadPair(c.pki(l.ca))
		if err != nil {
			return err
		}
		old, err := loadPair(c.pki(l.name))
		if err != nil {
			return err
		}
		tmpl := &x509.Certificate{
			Subject:     old.cert.Subject,
			ExtKeyUsage: old.cert.ExtKeyUsage,
			DNSNames:    old.cert.DNSNames,
			IPAddresses: old.cert.IPAddresses,
		}
		if err := os.Remove(c.pki(l.name) + ".crt"); err != nil {
			return err
		}
		if err := ensureLeaf(c.pki(l.name), ca, tmpl); err != nil {
			return err
		}
	}
	ca, err := loadPair(c.pki("ca"))
	if err != nil {
		return err
	}
	for _, k := range kubeconfigFiles {
		a, err := newAPI(&c, k.file)
		if err != nil {
			return err
		}
		u, err := url.Parse(a.server)
		if err != nil {
			return err
		}
		c.advertise = u.Hostname()
		if err := os.Remove(filepath.Join(c.dir, k.file)); err != nil {
			return err
		}
		if err := writeKubeconfig(&c, ca, k.file, k.cn, k.org); err != nil {
			return err
		}
	}
	return nil
}

// controlPlane are the static pods init writes, by manifest name.
var controlPlane = []string{"etcd", "kube-apiserver", "kube-controller-manager", "kube-scheduler"}

// runReset undoes init: it removes the control plane's manifests, waits for
// the kubelet to stop them, and deletes everything init wrote. Anything else
// in the manifest directory is not its to remove.
func runReset(args []string) error {
	var c config
	fs := flag.NewFlagSet("reset", flag.ContinueOnError)
	fs.StringVar(&c.dir, "dir", "/etc/kubernetes", "what init wrote to")
	fs.StringVar(&c.manifestDir, "manifest-dir", "/etc/kubernetes/manifests", "the kubelet's static pod directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	for _, name := range controlPlane {
		if err := os.Remove(filepath.Join(c.manifestDir, name+".yaml")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	// The kubelet stops a pod whose file is gone; until it has, its ports
	// are taken and its data directory is in use.
	deadline := time.Now().Add(2 * time.Minute)
	for _, port := range []string{"6443", "2379", "10257", "10259"} {
		for {
			conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), time.Second)
			if err != nil {
				break
			}
			conn.Close()
			if time.Now().After(deadline) {
				return fmt.Errorf("port %s is still served 2m after its manifest was removed", port)
			}
			time.Sleep(time.Second)
		}
	}
	return os.RemoveAll(c.dir)
}

// api is an HTTP client for the new cluster, as one kubeconfig's user.
type api struct {
	server string
	http   *http.Client
}

// newAPI builds a client from one of the kubeconfigs init wrote. It reads
// back only the fields kubeconfig renders.
func newAPI(c *config, file string) (*api, error) {
	data, err := os.ReadFile(filepath.Join(c.dir, file))
	if err != nil {
		return nil, err
	}
	field := map[string][]byte{}
	for _, line := range strings.Split(string(data), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), ": ")
		if !ok {
			continue
		}
		if b, err := base64.StdEncoding.DecodeString(v); err == nil && strings.HasSuffix(k, "-data") {
			field[k] = b
		} else {
			field[k] = []byte(v)
		}
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(field["certificate-authority-data"])
	tc := &tls.Config{RootCAs: pool}
	if cert, ok := field["client-certificate-data"]; ok {
		pair, err := tls.X509KeyPair(cert, field["client-key-data"])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		tc.Certificates = []tls.Certificate{pair}
	}
	return &api{
		server: string(field["server"]),
		http:   &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{TLSClientConfig: tc}},
	}, nil
}

// waitReady polls /readyz until the API server says it is ready.
func (a *api) waitReady(limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		resp, err := a.http.Get(a.server + "/readyz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			err = fmt.Errorf("/readyz answered %s", resp.Status)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the API server at %s was not ready after %s: %w", a.server, limit, err)
		}
		time.Sleep(time.Second)
	}
}

// do sends one request with a JSON body and decodes a JSON answer into out.
func (a *api) do(method, path string, body, out any) (int, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, a.server+path, r)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, bytes.TrimSpace(data))
	}
	if out != nil {
		return resp.StatusCode, json.Unmarshal(data, out)
	}
	return resp.StatusCode, nil
}

// create POSTs an object, and treats one already there as done.
func (a *api) create(path string, obj any) error {
	code, err := a.do("POST", path, obj, nil)
	if code == http.StatusConflict {
		return nil
	}
	return err
}

// etcd issues etcd's PKI, under a CA of its own, and writes its static pod.
func etcd(c *config) error {
	eca, err := ensureCA(c.pki("etcd/ca"), "etcd-ca")
	if err != nil {
		return err
	}
	// Clients dial etcd over loopback; its peers and the outside world use
	// the node's address.
	dns := []string{"localhost", c.nodeName}
	ips := []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback, net.ParseIP(c.advertise)}
	both := []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
	for _, l := range []struct {
		name, cn string
		usage    []x509.ExtKeyUsage
		dns      []string
		ips      []net.IP
	}{
		{"etcd/server", c.nodeName, both, dns, ips},
		{"etcd/peer", c.nodeName, both, dns, ips},
		{"etcd/healthcheck-client", "kube-etcd-healthcheck-client", []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, nil, nil},
		{"apiserver-etcd-client", "kube-apiserver-etcd-client", []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, nil, nil},
	} {
		err := ensureLeaf(c.pki(l.name), eca, &x509.Certificate{
			Subject: pkix.Name{CommonName: l.cn}, ExtKeyUsage: l.usage, DNSNames: l.dns, IPAddresses: l.ips,
		})
		if err != nil {
			return err
		}
	}

	ip := c.advertise
	pki := c.pki("etcd")
	data := filepath.Join(c.dir, "etcd")
	return writeStaticPod(c, "etcd", c.etcdImage, []string{
		"etcd",
		"--name=" + c.nodeName,
		"--data-dir=" + data,
		"--listen-client-urls=https://127.0.0.1:2379,https://" + ip + ":2379",
		"--advertise-client-urls=https://" + ip + ":2379",
		"--listen-peer-urls=https://" + ip + ":2380",
		"--initial-advertise-peer-urls=https://" + ip + ":2380",
		"--initial-cluster=" + c.nodeName + "=https://" + ip + ":2380",
		"--listen-metrics-urls=http://127.0.0.1:2381",
		"--cert-file=" + pki + "/server.crt",
		"--key-file=" + pki + "/server.key",
		"--trusted-ca-file=" + pki + "/ca.crt",
		"--client-cert-auth=true",
		"--peer-cert-file=" + pki + "/peer.crt",
		"--peer-key-file=" + pki + "/peer.key",
		"--peer-trusted-ca-file=" + pki + "/ca.crt",
		"--peer-client-cert-auth=true",
	}, []string{pki, data})
}

// writeStaticPod writes a host-network pod for the kubelet to run, mounting
// each of paths from the node at the same path. The file is renamed into
// place, so the kubelet never reads half of it.
func writeStaticPod(c *config, name, image string, command, paths []string) error {
	var mounts, volumes []map[string]any
	for i, p := range paths {
		v := fmt.Sprintf("v%d", i)
		mounts = append(mounts, map[string]any{"name": v, "mountPath": p})
		volumes = append(volumes, map[string]any{"name": v, "hostPath": map[string]any{"path": p}})
	}
	pod := map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      name,
			"namespace": "kube-system",
			"labels":    map[string]string{"component": name, "tier": "control-plane"},
		},
		"spec": map[string]any{
			"hostNetwork": true,
			"containers": []map[string]any{{
				"name":            name,
				"image":           image,
				"imagePullPolicy": "IfNotPresent",
				"command":         command,
				"volumeMounts":    mounts,
			}},
			"volumes": volumes,
		},
	}
	data, err := json.MarshalIndent(pod, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.manifestDir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(c.manifestDir, "."+name+".tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(c.manifestDir, name+".yaml"))
}

// kubeconfigs writes one kubeconfig per identity that talks to the API
// server, each carrying its own client certificate.
func kubeconfigs(c *config, ca *authority) error {
	for _, k := range kubeconfigFiles {
		if err := writeKubeconfig(c, ca, k.file, k.cn, k.org); err != nil {
			return err
		}
	}
	return nil
}

// kubeconfigFiles are the kubeconfigs init writes, and who each one is.
var kubeconfigFiles = []struct{ file, cn, org string }{
	{"admin.conf", "kubernetes-admin", "kubeadm:cluster-admins"},
	// system:masters bypasses authorization entirely and cannot be revoked
	// by RBAC, so this one is for break-glass use only.
	{"super-admin.conf", "kubernetes-super-admin", "system:masters"},
	{"controller-manager.conf", "system:kube-controller-manager", ""},
	{"scheduler.conf", "system:kube-scheduler", ""},
}

// writeKubeconfig writes dir/file for user cn in group org, unless one for
// the same CA is already there.
func writeKubeconfig(c *config, ca *authority, file, cn, org string) error {
	path := filepath.Join(c.dir, file)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw})
	if old, err := os.ReadFile(path); err == nil && strings.Contains(string(old), base64.StdEncoding.EncodeToString(caPEM)) {
		return nil
	}
	certPEM, keyPEM, err := clientCert(ca, cn, org)
	if err != nil {
		return err
	}
	return os.WriteFile(path, kubeconfig(c.server(), caPEM, cn, certPEM, keyPEM), 0o600)
}

func (c *config) server() string { return "https://" + net.JoinHostPort(c.advertise, "6443") }

// clientCert issues a one-year client certificate for cn in group org, and
// returns it and its key as PEM.
func clientCert(ca *authority, cn, org string) (certPEM, keyPEM []byte, err error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, err
	}
	subject := pkix.Name{CommonName: cn}
	if org != "" {
		subject.Organization = []string{org}
	}
	now := time.Now()
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: serial(),
		Subject:      subject,
		NotBefore:    now.Add(-5 * time.Minute),
		NotAfter:     now.Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, ca.cert, key.Public(), ca.key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), nil
}

// kubeconfig renders a one-cluster, one-user kubeconfig.
func kubeconfig(server string, caPEM []byte, user string, certPEM, keyPEM []byte) []byte {
	b64 := base64.StdEncoding.EncodeToString
	return []byte(fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: kubernetes
  cluster:
    server: %s
    certificate-authority-data: %s
users:
- name: %s
  user:
    client-certificate-data: %s
    client-key-data: %s
contexts:
- name: %s@kubernetes
  context:
    cluster: kubernetes
    user: %s
current-context: %s@kubernetes
`, server, b64(caPEM), user, b64(certPEM), b64(keyPEM), user, user, user))
}

// saKeys is the key pair service account tokens are signed and verified
// with. It is a bare key, not a certificate: nothing chains to it.
func saKeys(c *config) error {
	if _, err := os.Stat(c.pki("sa.key")); err == nil {
		return nil
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	pub, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		return err
	}
	if err := os.WriteFile(c.pki("sa.key"), pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
		return err
	}
	return os.WriteFile(c.pki("sa.pub"), pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub}), 0o644)
}

// clientCerts are the identities the API server presents when it is the
// client: to kubelets, and to aggregated API servers behind the front proxy.
func clientCerts(c *config, ca *authority) error {
	err := ensureLeaf(c.pki("apiserver-kubelet-client"), ca, &x509.Certificate{
		Subject:     pkix.Name{CommonName: "kube-apiserver-kubelet-client", Organization: []string{"kubeadm:cluster-admins"}},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	if err != nil {
		return err
	}
	// A CA of its own: anything it signs may assert any user to an
	// aggregated server, so the cluster CA must not be able to.
	fp, err := ensureCA(c.pki("front-proxy-ca"), "front-proxy-ca")
	if err != nil {
		return err
	}
	return ensureLeaf(c.pki("front-proxy-client"), fp, &x509.Certificate{
		Subject:     pkix.Name{CommonName: "front-proxy-client"},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
}

// servingCert is the API server's certificate: every name a client inside or
// outside the cluster might dial it by.
func servingCert(c *config, ca *authority) error {
	_, cidr, err := net.ParseCIDR(c.serviceCIDR)
	if err != nil {
		return fmt.Errorf("--service-cidr: %w", err)
	}
	// The kubernetes Service always takes the range's first address.
	svc := slices.Clone(cidr.IP.To4())
	svc[3]++
	tmpl := &x509.Certificate{
		Subject:     pkix.Name{CommonName: "kube-apiserver"},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{"kubernetes", "kubernetes.default", "kubernetes.default.svc",
			"kubernetes.default.svc.cluster.local", c.nodeName},
		IPAddresses: []net.IP{svc, net.ParseIP(c.advertise)},
	}
	for _, san := range strings.Split(c.extraSANs, ",") {
		if ip := net.ParseIP(san); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else if san != "" {
			tmpl.DNSNames = append(tmpl.DNSNames, san)
		}
	}
	return ensureLeaf(c.pki("apiserver"), ca, tmpl)
}

// ensureLeaf issues a one-year certificate from ca, unless path.crt already
// holds one that ca signed.
func ensureLeaf(path string, ca *authority, tmpl *x509.Certificate) error {
	if old, err := loadPair(path); err == nil && old.cert.CheckSignatureFrom(ca.cert) == nil {
		return nil
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	now := time.Now()
	tmpl.SerialNumber = serial()
	tmpl.NotBefore = now.Add(-5 * time.Minute)
	tmpl.NotAfter = now.Add(365 * 24 * time.Hour)
	tmpl.KeyUsage = x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, key.Public(), ca.key)
	if err != nil {
		return err
	}
	return writePair(path, der, key)
}

// authority is a CA that can sign: its certificate and private key.
type authority struct {
	cert *x509.Certificate
	key  crypto.Signer
}

// ensureCA loads the CA at path.crt and path.key, creating it only when
// neither exists. Replacing a CA would orphan everything it ever signed.
func ensureCA(path, cn string) (*authority, error) {
	if ca, err := loadPair(path); err == nil {
		return ca, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial(),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(10 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		return nil, err
	}
	cert, _ := x509.ParseCertificate(der)
	return &authority{cert, key}, writePair(path, der, key)
}

// loadPair reads path.crt and path.key.
func loadPair(path string) (*authority, error) {
	certPEM, err := os.ReadFile(path + ".crt")
	if err != nil {
		return nil, err
	}
	keyPEM, err := os.ReadFile(path + ".key")
	if err != nil {
		return nil, err
	}
	cb, _ := pem.Decode(certPEM)
	kb, _ := pem.Decode(keyPEM)
	if cb == nil || kb == nil {
		return nil, fmt.Errorf("%s.crt or %s.key is not PEM", path, path)
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return nil, err
	}
	key, err := x509.ParsePKCS1PrivateKey(kb.Bytes)
	if err != nil {
		return nil, err
	}
	return &authority{cert, key}, nil
}

// writePair writes a certificate and its key, the key readable by root only.
func writePair(path string, der []byte, key *rsa.PrivateKey) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path+".crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return err
	}
	return os.WriteFile(path+".key", pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600)
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	return n
}
