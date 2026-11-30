package kubeadm

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	_ "crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/madhank93/byo-k8s-x/internal/kube"
	"github.com/madhank93/byo-k8s-x/internal/runner"
	appsv1 "k8s.io/api/apps/v1"
	authnv1 "k8s.io/api/authentication/v1"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

func init() {
	register(Stage{Slug: "ca", Run: stageCA})
	register(Stage{Slug: "serving-certs", Run: stageServingCerts})
	register(Stage{Slug: "client-certs", Run: stageClientCerts})
	register(Stage{Slug: "sa-keys", Run: stageSAKeys})
	register(Stage{Slug: "kubeconfigs", Run: stageKubeconfigs})
	register(Stage{Slug: "etcd-static-pod", Run: stageEtcd})
	register(Stage{Slug: "apiserver-static-pod", Run: stageAPIServer})
	register(Stage{Slug: "controller-manager", Run: stageControllerManager})
	register(Stage{Slug: "scheduler", Run: stageScheduler})
	register(Stage{Slug: "bootstrap-token", Run: stageBootstrapToken})
	register(Stage{Slug: "csr-approval", Run: stageCSRApproval})
	register(Stage{Slug: "cluster-info", Run: stageClusterInfo})
	register(Stage{Slug: "node-join", Run: stageNodeJoin})
	register(Stage{Slug: "join-command", Run: stageJoinCommand})
	register(Stage{Slug: "cert-renewal", Run: stageCertRenewal})
	register(Stage{Slug: "reset", Run: stageReset})
}

// wantCA checks a self-signed certificate authority with the given common
// name, and its key.
func (w *work) wantCA(rel, cn string) (*x509.Certificate, error) {
	ca, err := w.cert(rel + ".crt")
	if err != nil {
		return nil, err
	}
	if err := ca.CheckSignatureFrom(ca); err != nil {
		return nil, fmt.Errorf("%s.crt is not self-signed: %v", rel, err)
	}
	if !ca.BasicConstraintsValid || !ca.IsCA {
		return nil, fmt.Errorf("%s.crt does not say it is a CA: basic constraints must be present with CA:TRUE", rel)
	}
	if ca.KeyUsage&x509.KeyUsageCertSign == 0 {
		return nil, fmt.Errorf("%s.crt's key usage lacks certificate signing, so nothing may trust what it signs", rel)
	}
	if ca.Subject.CommonName != cn {
		return nil, fmt.Errorf("%s.crt has common name %q; expected %q", rel, ca.Subject.CommonName, cn)
	}
	if err := wantValidNow(rel+".crt", ca, 10*year); err != nil {
		return nil, err
	}
	return ca, w.wantKeyFor(rel+".key", ca)
}

// stageCA — init creates pki/ca.crt and pki/ca.key, a ten-year self-signed
// CA, and a second init keeps the one already there.
func stageCA(ctx context.Context, _ *kube.Env, bin string) (err error) {
	w, err := newWork(ctx, "ca", bin)
	if err != nil {
		return err
	}
	defer w.close(&err)

	if _, err := w.init(); err != nil {
		return err
	}
	if _, err := w.wantCA("pki/ca", "kubernetes"); err != nil {
		return err
	}
	before, err := w.read("pki/ca.crt")
	if err != nil {
		return err
	}
	beforeKey, err := w.read("pki/ca.key")
	if err != nil {
		return err
	}
	// A CA made a second time is a new root, and every certificate the
	// first one signed stops being trusted.
	time.Sleep(1100 * time.Millisecond)
	if _, err := w.init(); err != nil {
		return fmt.Errorf("a second init over an existing directory: %w", err)
	}
	after, err := w.read("pki/ca.crt")
	if err != nil {
		return err
	}
	afterKey, err := w.read("pki/ca.key")
	if err != nil {
		return err
	}
	if before != after || beforeKey != afterKey {
		return fmt.Errorf("a second init replaced pki/ca.crt or pki/ca.key; an existing CA must be kept, or everything it signed stops being trusted")
	}
	return nil
}

// wantLeaf checks a certificate ca issued for one purpose, and its key.
func (w *work) wantLeaf(rel string, ca *x509.Certificate, caName, cn string, usage x509.ExtKeyUsage) (*x509.Certificate, error) {
	c, err := w.cert(rel + ".crt")
	if err != nil {
		return nil, err
	}
	if err := wantSignedBy(rel+".crt", c, ca, caName); err != nil {
		return nil, err
	}
	if c.IsCA {
		return nil, fmt.Errorf("%s.crt says CA:TRUE; a leaf certificate must not be able to sign others", rel)
	}
	if c.Subject.CommonName != cn {
		return nil, fmt.Errorf("%s.crt has common name %q; expected %q", rel, c.Subject.CommonName, cn)
	}
	if !slices.Contains(c.ExtKeyUsage, usage) {
		return nil, fmt.Errorf("%s.crt's extended key usage %v lacks %s", rel, c.ExtKeyUsage, usageName[usage])
	}
	if err := wantValidNow(rel+".crt", c, year); err != nil {
		return nil, err
	}
	return c, w.wantKeyFor(rel+".key", c)
}

var usageName = map[x509.ExtKeyUsage]string{
	x509.ExtKeyUsageServerAuth: "server auth",
	x509.ExtKeyUsageClientAuth: "client auth",
}

func ipStrings(ips []net.IP) []string {
	var out []string
	for _, ip := range ips {
		out = append(out, ip.String())
	}
	return out
}

// stageServingCerts — pki/apiserver.crt, signed by the CA for server auth,
// carries every name the API server is dialled by: the kubernetes Service's
// DNS names and first address, the node's name and address, and the extras
// asked for. A second init keeps it.
func stageServingCerts(ctx context.Context, _ *kube.Env, bin string) (err error) {
	w, err := newWork(ctx, "serving-certs", bin)
	if err != nil {
		return err
	}
	defer w.close(&err)

	if _, err := w.init(); err != nil {
		return err
	}
	ca, err := w.cert("pki/ca.crt")
	if err != nil {
		return err
	}
	c, err := w.wantLeaf("pki/apiserver", ca, "pki/ca.crt", "kube-apiserver", x509.ExtKeyUsageServerAuth)
	if err != nil {
		return err
	}
	for _, dns := range []string{"kubernetes", "kubernetes.default", "kubernetes.default.svc", "kubernetes.default.svc.cluster.local", string(node), extraSAN} {
		if !slices.Contains(c.DNSNames, dns) {
			return fmt.Errorf("pki/apiserver.crt has DNS names %v; it lacks %q", c.DNSNames, dns)
		}
	}
	ips := ipStrings(c.IPAddresses)
	for _, ip := range []string{serviceIP, w.ip, extraIP} {
		if !slices.Contains(ips, ip) {
			why := ""
			switch ip {
			case serviceIP:
				why = fmt.Sprintf(" — the first address of --service-cidr %s, which the kubernetes Service gets", serviceCIDR)
			case extraIP:
				why = " — an address in --apiserver-cert-extra-sans is an IP SAN, not a DNS name"
			}
			return fmt.Errorf("pki/apiserver.crt has IP addresses %v; it lacks %s%s", ips, ip, why)
		}
	}
	before, err := w.read("pki/apiserver.crt")
	if err != nil {
		return err
	}
	if _, err := w.init(); err != nil {
		return fmt.Errorf("a second init over an existing directory: %w", err)
	}
	after, err := w.read("pki/apiserver.crt")
	if err != nil {
		return err
	}
	if before != after {
		return fmt.Errorf("a second init replaced pki/apiserver.crt; a valid certificate already signed by the CA must be kept")
	}
	return nil
}

// stageClientCerts — the API server's client certificates: one for talking
// to kubelets, in the cluster-admins group, and one for the front proxy,
// signed by a CA of its own that the cluster CA has no part in.
func stageClientCerts(ctx context.Context, _ *kube.Env, bin string) (err error) {
	w, err := newWork(ctx, "client-certs", bin)
	if err != nil {
		return err
	}
	defer w.close(&err)

	if _, err := w.init(); err != nil {
		return err
	}
	ca, err := w.cert("pki/ca.crt")
	if err != nil {
		return err
	}
	kc, err := w.wantLeaf("pki/apiserver-kubelet-client", ca, "pki/ca.crt", "kube-apiserver-kubelet-client", x509.ExtKeyUsageClientAuth)
	if err != nil {
		return err
	}
	if !slices.Contains(kc.Subject.Organization, "kubeadm:cluster-admins") {
		return fmt.Errorf("pki/apiserver-kubelet-client.crt has organizations %v; kubelets authorize the API server by its group, kubeadm:cluster-admins", kc.Subject.Organization)
	}
	fp, err := w.wantCA("pki/front-proxy-ca", "front-proxy-ca")
	if err != nil {
		return err
	}
	if samePublic(fp.PublicKey, ca.PublicKey) {
		return fmt.Errorf("pki/front-proxy-ca.crt uses the cluster CA's key; it must be a CA of its own")
	}
	fc, err := w.wantLeaf("pki/front-proxy-client", fp, "pki/front-proxy-ca.crt", "front-proxy-client", x509.ExtKeyUsageClientAuth)
	if err != nil {
		return err
	}
	if fc.CheckSignatureFrom(ca) == nil {
		return fmt.Errorf("pki/front-proxy-client.crt verifies against the cluster CA; it must be signed by front-proxy-ca only")
	}
	return nil
}

// stageSAKeys — pki/sa.key and pki/sa.pub, the pair service account tokens
// are signed and checked with, kept across a second init.
func stageSAKeys(ctx context.Context, _ *kube.Env, bin string) (err error) {
	w, err := newWork(ctx, "sa-keys", bin)
	if err != nil {
		return err
	}
	defer w.close(&err)

	if _, err := w.init(); err != nil {
		return err
	}
	priv, err := w.key("pki/sa.key")
	if err != nil {
		return err
	}
	pubPEM, err := w.read("pki/sa.pub")
	if err != nil {
		return err
	}
	b, _ := pem.Decode([]byte(pubPEM))
	if b == nil || b.Type != "PUBLIC KEY" {
		return fmt.Errorf("pki/sa.pub is not a PEM PUBLIC KEY block")
	}
	pub, err := x509.ParsePKIXPublicKey(b.Bytes)
	if err != nil {
		return fmt.Errorf("pki/sa.pub: %w", err)
	}
	if !samePublic(priv.Public(), pub) {
		return fmt.Errorf("pki/sa.pub is not the public half of pki/sa.key, so the API server could not verify the tokens it signs")
	}
	if m, err := w.mode("pki/sa.key"); err != nil {
		return err
	} else if m != "600" {
		return fmt.Errorf("pki/sa.key has mode %s; whoever reads it can mint a token for any service account, so it must be 0600", m)
	}
	before, err := w.read("pki/sa.key")
	if err != nil {
		return err
	}
	if _, err := w.init(); err != nil {
		return fmt.Errorf("a second init over an existing directory: %w", err)
	}
	if after, err := w.read("pki/sa.key"); err != nil {
		return err
	} else if after != before {
		return fmt.Errorf("a second init replaced pki/sa.key, which invalidates every service account token already issued")
	}
	return nil
}

// identities are the kubeconfigs init writes and who each one is.
var identities = []struct{ file, cn, org string }{
	{"admin.conf", "kubernetes-admin", "kubeadm:cluster-admins"},
	{"super-admin.conf", "kubernetes-super-admin", "system:masters"},
	{"controller-manager.conf", "system:kube-controller-manager", ""},
	{"scheduler.conf", "system:kube-scheduler", ""},
}

// stageKubeconfigs — a kubeconfig per identity, each pointing at the
// advertised address, trusting the cluster CA, and carrying a client
// certificate the CA signed for that user and group.
func stageKubeconfigs(ctx context.Context, _ *kube.Env, bin string) (err error) {
	w, err := newWork(ctx, "kubeconfigs", bin)
	if err != nil {
		return err
	}
	defer w.close(&err)

	if _, err := w.init(); err != nil {
		return err
	}
	ca, err := w.cert("pki/ca.crt")
	if err != nil {
		return err
	}
	server := "https://" + net.JoinHostPort(w.ip, "6443")
	for _, id := range identities {
		kc, err := w.kubeconfig(id.file)
		if err != nil {
			return err
		}
		if kc.server != server {
			return fmt.Errorf("%s points at %q; the API server will be at --advertise-address on port 6443, %s", id.file, kc.server, server)
		}
		if !kc.ca.Equal(ca) {
			return fmt.Errorf("%s's certificate-authority-data is not pki/ca.crt", id.file)
		}
		what := id.file + "'s client certificate"
		if kc.cert == nil {
			return fmt.Errorf("%s authenticates with a token; each of init's kubeconfigs carries a client certificate the CA signed", id.file)
		}
		if err := wantSignedBy(what, kc.cert, ca, "pki/ca.crt"); err != nil {
			return err
		}
		if kc.cert.Subject.CommonName != id.cn {
			return fmt.Errorf("%s is for user %q; expected %q", what, kc.cert.Subject.CommonName, id.cn)
		}
		var org []string
		if id.org != "" {
			org = []string{id.org}
		}
		if !slices.Equal(kc.cert.Subject.Organization, org) {
			return fmt.Errorf("%s has groups (organizations) %v; expected %v", what, kc.cert.Subject.Organization, org)
		}
		if !slices.Contains(kc.cert.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
			return fmt.Errorf("%s lacks the client auth extended key usage", what)
		}
		if err := wantValidNow(what, kc.cert, year); err != nil {
			return err
		}
		if !samePublic(kc.key.Public(), kc.cert.PublicKey) {
			return fmt.Errorf("%s's client-key-data is not the key of its client certificate", id.file)
		}
		if m, err := w.mode(id.file); err != nil {
			return err
		} else if m != "600" {
			return fmt.Errorf("%s has mode %s; it holds a private key, so it must be 0600", id.file, m)
		}
	}
	return nil
}

// stageEtcd — etcd's PKI under a CA of its own, and a static pod the node's
// kubelet runs: TLS on 2379 for loopback and the node's address, client
// certificates required and only etcd-ca's accepted, data on the node so it
// survives the container.
func stageEtcd(ctx context.Context, _ *kube.Env, bin string) (err error) {
	w, err := newWork(ctx, "etcd-static-pod", bin)
	if err != nil {
		return err
	}
	defer w.close(&err)

	if _, err := w.init(); err != nil {
		return err
	}
	ca, err := w.cert("pki/ca.crt")
	if err != nil {
		return err
	}
	eca, err := w.wantCA("pki/etcd/ca", "etcd-ca")
	if err != nil {
		return err
	}
	if samePublic(eca.PublicKey, ca.PublicKey) {
		return fmt.Errorf("pki/etcd/ca.crt uses the cluster CA's key; etcd needs a CA of its own")
	}
	for _, l := range []struct {
		rel, cn string
		usages  []x509.ExtKeyUsage
	}{
		{"pki/etcd/server", string(node), []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}},
		{"pki/etcd/peer", string(node), []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}},
		{"pki/etcd/healthcheck-client", "kube-etcd-healthcheck-client", []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}},
		{"pki/apiserver-etcd-client", "kube-apiserver-etcd-client", []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}},
	} {
		for _, u := range l.usages {
			if _, err := w.wantLeaf(l.rel, eca, "pki/etcd/ca.crt", l.cn, u); err != nil {
				return err
			}
		}
	}
	for _, rel := range []string{"pki/etcd/server.crt", "pki/etcd/peer.crt"} {
		c, err := w.cert(rel)
		if err != nil {
			return err
		}
		ips := ipStrings(c.IPAddresses)
		for _, dns := range []string{"localhost", string(node)} {
			if !slices.Contains(c.DNSNames, dns) {
				return fmt.Errorf("%s has DNS names %v; it lacks %q", rel, c.DNSNames, dns)
			}
		}
		for _, ip := range []string{"127.0.0.1", "::1", w.ip} {
			if !slices.Contains(ips, ip) {
				return fmt.Errorf("%s has IP addresses %v; it lacks %s", rel, ips, ip)
			}
		}
	}
	if m, err := w.sh(fmt.Sprintf("test -f %s/etcd.yaml && echo yes || true", w.manifests)); err != nil {
		return err
	} else if strings.TrimSpace(m) != "yes" {
		return fmt.Errorf("no etcd.yaml in --manifest-dir %s, so the kubelet has nothing to run", w.manifests)
	}
	if err := w.waitEtcd(); err != nil {
		return err
	}
	if _, err := w.etcdCurl(w.ip, "etcd/healthcheck-client", "/health", ""); err != nil {
		return fmt.Errorf("etcd does not answer at https://%s:2379, the node's address, with a certificate valid for it: %v", w.ip, err)
	}

	// Only a certificate etcd-ca signed gets in.
	res, err := node.Exec(ctx, 30*time.Second, "sh", "-c", fmt.Sprintf(
		`curl -sS --max-time 5 --cacert %[1]s/pki/etcd/ca.crt https://127.0.0.1:2379/health`, w.dir))
	if err != nil {
		return err
	}
	if res.ExitCode == 0 {
		return fmt.Errorf("etcd answered a client with no certificate: %s\nanyone who can reach 2379 could read every Secret; etcd must require client certificates", res.Stdout)
	}
	res, err = node.Exec(ctx, 30*time.Second, "sh", "-c", fmt.Sprintf(
		`curl -sS --max-time 5 --cacert %[1]s/pki/etcd/ca.crt --cert %[1]s/pki/apiserver-kubelet-client.crt --key %[1]s/pki/apiserver-kubelet-client.key https://127.0.0.1:2379/health`, w.dir))
	if err != nil {
		return err
	}
	if res.ExitCode == 0 {
		return fmt.Errorf("etcd accepted a client certificate signed by the cluster CA (pki/apiserver-kubelet-client.crt); it must trust etcd-ca alone")
	}

	// What is written survives the container: the data directory is on the
	// node, not in the container's own filesystem.
	key := base64.StdEncoding.EncodeToString([]byte("/byok8s/probe"))
	val := base64.StdEncoding.EncodeToString([]byte(w.dir))
	if _, err := w.etcdCurl("127.0.0.1", "apiserver-etcd-client", "/v3/kv/put", fmt.Sprintf(`{"key":%q,"value":%q}`, key, val)); err != nil {
		return fmt.Errorf("write a key with pki/apiserver-etcd-client.crt: %v", err)
	}
	if _, err := w.sh(`crictl rm -f $(crictl ps -q --name '^etcd$')`); err != nil {
		return err
	}
	if err := w.waitEtcd(); err != nil {
		return fmt.Errorf("after its container was removed: %w", err)
	}
	out, err := w.etcdCurl("127.0.0.1", "apiserver-etcd-client", "/v3/kv/range", fmt.Sprintf(`{"key":%q}`, key))
	if err != nil {
		return err
	}
	if !strings.Contains(out, val) {
		return fmt.Errorf("a key written before etcd's container was replaced is gone (%s); --data-dir must be a hostPath on the node", strings.TrimSpace(out))
	}
	// Under --dir, so teardown and reset remove it and no stage reads an
	// earlier one's data.
	if out, err := w.sh(fmt.Sprintf("find %q -type d -path '*/member/wal' | head -1", w.dir)); err != nil {
		return err
	} else if strings.TrimSpace(out) == "" {
		return fmt.Errorf("etcd's data (member/wal) is not under --dir %s; everything init writes goes there", w.dir)
	}
	return nil
}

// stageAPIServer — the API server as a static pod: serving with
// pki/apiserver.crt, storing in this node's etcd, admin.conf's group bound
// to cluster-admin, service account tokens signed with sa.key, and
// identities asserted by the front proxy believed.
func stageAPIServer(ctx context.Context, _ *kube.Env, bin string) (err error) {
	w, err := newWork(ctx, "apiserver-static-pod", bin)
	if err != nil {
		return err
	}
	defer w.close(&err)

	if _, err := w.init(); err != nil {
		return err
	}
	cs, err := w.waitAPI()
	if err != nil {
		return err
	}
	me, err := whoami(ctx, cs)
	if err != nil {
		return fmt.Errorf("admin.conf asking who it is: %w", err)
	}
	if me.Username != "kubernetes-admin" || !slices.Contains(me.Groups, "kubeadm:cluster-admins") {
		return fmt.Errorf("the API server sees admin.conf as %q in %v; expected kubernetes-admin in kubeadm:cluster-admins — is --client-ca-file pki/ca.crt?", me.Username, me.Groups)
	}
	if _, err := cs.CoreV1().Namespaces().List(ctx, metav1.ListOptions{}); err != nil {
		return fmt.Errorf("admin.conf cannot list namespaces: %v\ninit must bind group kubeadm:cluster-admins to cluster-admin, through super-admin.conf", err)
	}
	if crb, err := cs.RbacV1().ClusterRoleBindings().Get(ctx, "kubeadm:cluster-admins", metav1.GetOptions{}); err != nil {
		return fmt.Errorf("no ClusterRoleBinding kubeadm:cluster-admins: %v", err)
	} else if crb.RoleRef.Name != "cluster-admin" {
		return fmt.Errorf("ClusterRoleBinding kubeadm:cluster-admins binds %q; expected cluster-admin", crb.RoleRef.Name)
	}

	if svc, err := cs.CoreV1().Services("default").Get(ctx, "kubernetes", metav1.GetOptions{}); err != nil {
		return fmt.Errorf("no Service default/kubernetes: %v", err)
	} else if svc.Spec.ClusterIP != serviceIP {
		return fmt.Errorf("Service default/kubernetes has address %s; with --service-cidr %s it is %s, the address pki/apiserver.crt names — --service-cluster-ip-range must be the service CIDR", svc.Spec.ClusterIP, serviceCIDR, serviceIP)
	}

	// The API server stores in this etcd, not one of its own.
	out, err := w.etcdCurl("127.0.0.1", "apiserver-etcd-client", "/v3/kv/range",
		fmt.Sprintf(`{"key":%q}`, base64.StdEncoding.EncodeToString([]byte("/registry/clusterrolebindings/kubeadm:cluster-admins"))))
	if err != nil {
		return err
	}
	if !strings.Contains(out, `"kvs"`) {
		return fmt.Errorf("etcd on 2379 holds no /registry/clusterrolebindings/kubeadm:cluster-admins; the API server is not storing in it")
	}

	// Service account tokens are signed with sa.key and checked with sa.pub.
	sa, err := cs.CoreV1().ServiceAccounts("default").Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "byok8s-probe"}}, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	tr, err := cs.CoreV1().ServiceAccounts("default").CreateToken(ctx, sa.Name, &authnv1.TokenRequest{}, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("request a service account token: %v — the API server needs --service-account-signing-key-file and --service-account-issuer", err)
	}
	if err := wantJWTSignedBy(tr.Status.Token, w); err != nil {
		return err
	}
	kc, err := w.kubeconfig("admin.conf")
	if err != nil {
		return err
	}
	saClient, err := kubernetes.NewForConfig(restConfig(&kubeconf{server: kc.server, ca: kc.ca, token: tr.Status.Token}))
	if err != nil {
		return err
	}
	if me, err := whoami(ctx, saClient); err != nil {
		return fmt.Errorf("authenticate with a service account token: %v", err)
	} else if me.Username != "system:serviceaccount:default:byok8s-probe" {
		return fmt.Errorf("a token for default/byok8s-probe authenticates as %q", me.Username)
	}
	if _, err := saClient.CoreV1().Secrets("kube-system").List(ctx, metav1.ListOptions{}); !apierrors.IsForbidden(err) {
		return fmt.Errorf("a service account bound to nothing listing Secrets in kube-system got %v, not Forbidden; the API server must authorize with RBAC", err)
	}

	// The front proxy's certificate lets it say who the user is.
	fc, err := w.cert("pki/front-proxy-client.crt")
	if err != nil {
		return err
	}
	fk, err := w.key("pki/front-proxy-client.key")
	if err != nil {
		return err
	}
	proxied := restConfig(&kubeconf{server: kc.server, ca: kc.ca, cert: fc, key: fk})
	proxied.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		return roundTripper(func(r *http.Request) (*http.Response, error) {
			r = r.Clone(r.Context())
			r.Header.Set("X-Remote-User", "byok8s-proxied")
			r.Header.Set("X-Remote-Group", "byok8s-proxied-group")
			return rt.RoundTrip(r)
		})
	}
	pc, err := kubernetes.NewForConfig(proxied)
	if err != nil {
		return err
	}
	if me, err := whoami(ctx, pc); err != nil {
		return fmt.Errorf("a request through the front proxy's certificate: %v", err)
	} else if me.Username != "byok8s-proxied" || !slices.Contains(me.Groups, "byok8s-proxied-group") {
		return fmt.Errorf("a request with pki/front-proxy-client.crt and X-Remote-User: byok8s-proxied authenticates as %q in %v; the API server must trust front-proxy-ca for request headers (--requestheader-*)", me.Username, me.Groups)
	}
	return nil
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// wantJWTSignedBy checks a service account token verifies against pki/sa.pub.
func wantJWTSignedBy(token string, w *work) error {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return fmt.Errorf("the service account token is not a JWT")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return err
	}
	pubPEM, err := w.read("pki/sa.pub")
	if err != nil {
		return err
	}
	b, _ := pem.Decode([]byte(pubPEM))
	if b == nil {
		return fmt.Errorf("pki/sa.pub is not PEM")
	}
	pub, err := x509.ParsePKIXPublicKey(b.Bytes)
	if err != nil {
		return err
	}
	signed := []byte(parts[0] + "." + parts[1])
	var ok bool
	switch k := pub.(type) {
	case *rsa.PublicKey:
		sum := sha256.Sum256(signed)
		ok = rsa.VerifyPKCS1v15(k, crypto.SHA256, sum[:], sig) == nil
	case *ecdsa.PublicKey:
		// ES256/384/512: r and s side by side, each the curve's size.
		n := (k.Curve.Params().BitSize + 7) / 8
		h := map[int]crypto.Hash{32: crypto.SHA256, 48: crypto.SHA384, 66: crypto.SHA512}[n]
		if len(sig) == 2*n && h != 0 {
			d := h.New()
			d.Write(signed)
			ok = ecdsa.Verify(k, d.Sum(nil), new(big.Int).SetBytes(sig[:n]), new(big.Int).SetBytes(sig[n:]))
		}
	default:
		return fmt.Errorf("pki/sa.pub is a %T key; the API server signs service account tokens with RSA or ECDSA", pub)
	}
	if !ok {
		return fmt.Errorf("the API server's service account tokens do not verify against pki/sa.pub; --service-account-signing-key-file must be pki/sa.key")
	}
	return nil
}

// up runs init on a live manifest directory and waits for the API server.
func up(ctx context.Context, slug, bin string) (*work, *kubernetes.Clientset, error) {
	w, err := newWork(ctx, slug, bin)
	if err != nil {
		return nil, nil, err
	}
	if _, err := w.init(); err != nil {
		w.close(&err)
		return nil, nil, err
	}
	cs, err := w.waitAPI()
	if err != nil {
		w.close(&err)
		return nil, nil, err
	}
	return w, cs, nil
}

// waitLeader waits for a component to take its leader-election Lease in
// kube-system, which it does only once it is running against this API
// server with its own kubeconfig.
func (w *work) waitLeader(cs kubernetes.Interface, name string) error {
	err := poll(2*time.Minute, func() error {
		l, err := cs.CoordinationV1().Leases("kube-system").Get(w.ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if l.Spec.HolderIdentity == nil || !strings.HasPrefix(*l.Spec.HolderIdentity, string(node)) {
			return fmt.Errorf("Lease kube-system/%s is held by %v", name, l.Spec.HolderIdentity)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("%s never took its leader Lease: %v%s", name, err, w.podLogs(name))
	}
	return nil
}

// stageControllerManager — the controller manager as a static pod, leading,
// running each controller as its own service account, publishing the CA
// into every namespace, and turning a Deployment into pods.
func stageControllerManager(ctx context.Context, _ *kube.Env, bin string) (err error) {
	w, cs, err := up(ctx, "controller-manager", bin)
	if err != nil {
		return err
	}
	defer w.close(&err)

	if err := w.waitLeader(cs, "kube-controller-manager"); err != nil {
		return err
	}
	ns := "byok8s-cm"
	if _, err := cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{}); err != nil {
		return err
	}
	if err := poll(time.Minute, func() error {
		_, err := cs.CoreV1().ServiceAccounts(ns).Get(ctx, "default", metav1.GetOptions{})
		return err
	}); err != nil {
		return fmt.Errorf("a new namespace never got its default ServiceAccount: %v", err)
	}
	ca, err := w.read("pki/ca.crt")
	if err != nil {
		return err
	}
	if err := poll(time.Minute, func() error {
		cm, err := cs.CoreV1().ConfigMaps(ns).Get(ctx, "kube-root-ca.crt", metav1.GetOptions{})
		if err != nil {
			return err
		}
		if strings.TrimSpace(cm.Data["ca.crt"]) != strings.TrimSpace(ca) {
			return fmt.Errorf("its ca.crt is not pki/ca.crt — --root-ca-file is the CA pods are told to trust")
		}
		return nil
	}); err != nil {
		return fmt.Errorf("ConfigMap kube-root-ca.crt in a new namespace: %v", err)
	}
	if _, err := cs.CoreV1().ServiceAccounts("kube-system").Get(ctx, "replicaset-controller", metav1.GetOptions{}); err != nil {
		return fmt.Errorf("no ServiceAccount kube-system/replicaset-controller (%v); with --use-service-account-credentials each controller runs as its own account, which RBAC can then scope", err)
	}

	labels := map[string]string{"app": "byok8s-cm"}
	_, err = cs.AppsV1().Deployments(ns).Create(ctx, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web"},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr(int32(2)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "registry.k8s.io/pause:3.10"}}},
			},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	if err := poll(time.Minute, func() error {
		pods, err := cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "app=byok8s-cm"})
		if err != nil {
			return err
		}
		if len(pods.Items) != 2 {
			return fmt.Errorf("%d pods", len(pods.Items))
		}
		return nil
	}); err != nil {
		return fmt.Errorf("a Deployment of 2 replicas never became 2 pods: %v", err)
	}
	return nil
}

func ptr[T any](v T) *T { return &v }

// fakeNode registers a Ready Node with room to spare in the new cluster. No
// kubelet backs it, so pods bound to it never run; binding is what a stage
// asserts.
func fakeNode(ctx context.Context, cs kubernetes.Interface, name string) error {
	n, err := cs.CoreV1().Nodes().Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	room := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("8"),
		corev1.ResourceMemory: resource.MustParse("16Gi"),
		corev1.ResourcePods:   resource.MustParse("110"),
	}
	n.Status = corev1.NodeStatus{
		Capacity:    room,
		Allocatable: room,
		Conditions: []corev1.NodeCondition{{
			Type: corev1.NodeReady, Status: corev1.ConditionTrue, Reason: "KubeletReady",
			LastHeartbeatTime: metav1.Now(), LastTransitionTime: metav1.Now(),
		}},
	}
	_, err = cs.CoreV1().Nodes().UpdateStatus(ctx, n, metav1.UpdateOptions{})
	return err
}

// stageScheduler — the scheduler as a static pod, leading, and binding a
// pod to the only node there is.
func stageScheduler(ctx context.Context, _ *kube.Env, bin string) (err error) {
	w, cs, err := up(ctx, "scheduler", bin)
	if err != nil {
		return err
	}
	defer w.close(&err)

	if err := w.waitLeader(cs, "kube-scheduler"); err != nil {
		return err
	}
	if err := fakeNode(ctx, cs, "byok8s-fake-node"); err != nil {
		return err
	}
	if err := poll(time.Minute, func() error {
		_, err := cs.CoreV1().ServiceAccounts("default").Get(ctx, "default", metav1.GetOptions{})
		return err
	}); err != nil {
		return err
	}
	if err := wantBound(ctx, w, cs, "byok8s-sched"); err != nil {
		return err
	}

	// The scheduler is system:kube-scheduler, not an admin: taking the
	// admins' binding away must not stop it. super-admin.conf would survive
	// that, so the manifest must name scheduler.conf too.
	if kc, err := w.podFlag("kube-scheduler", "--kubeconfig"); err != nil {
		return err
	} else if path.Base(kc) != "scheduler.conf" {
		return fmt.Errorf("kube-scheduler runs with --kubeconfig=%s; it must be scheduler.conf, system:kube-scheduler's own", kc)
	}
	sa, err := w.clientFor("super-admin.conf")
	if err != nil {
		return err
	}
	if err := sa.RbacV1().ClusterRoleBindings().Delete(ctx, "kubeadm:cluster-admins", metav1.DeleteOptions{}); err != nil {
		return err
	}
	if err := wantBound(ctx, w, sa, "byok8s-sched-2"); err != nil {
		return fmt.Errorf("with ClusterRoleBinding kubeadm:cluster-admins deleted: %w — the scheduler must run as scheduler.conf's user, not an admin", err)
	}
	return nil
}

// wantBound creates a pod and waits for the scheduler to bind it to the fake
// node. The node lifecycle controller taints a node no kubelet renews, so the
// pod tolerates everything and only the scheduler decides.
func wantBound(ctx context.Context, w *work, cs kubernetes.Interface, name string) error {
	_, err := cs.CoreV1().Pods("default").Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PodSpec{
			Containers:                   []corev1.Container{{Name: "c", Image: "registry.k8s.io/pause:3.10"}},
			Tolerations:                  []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			AutomountServiceAccountToken: ptr(false),
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	if err := poll(time.Minute, func() error {
		p, err := cs.CoreV1().Pods("default").Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if p.Spec.NodeName != "byok8s-fake-node" {
			return fmt.Errorf("spec.nodeName is %q", p.Spec.NodeName)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("pod %s, with one Ready node to go to, was never bound to it: %v%s", name, err, w.podLogs("kube-scheduler"))
	}
	return nil
}

// tokenCreate runs `token create` with extra flags and returns the token it
// printed.
func (w *work) tokenCreate(extra ...string) (string, error) {
	args := append([]string{"token", "create", "--dir", w.dir}, extra...)
	res, err := w.app(time.Minute, args...)
	if err != nil {
		return "", err
	}
	if err := wantExit(res, 0); err != nil {
		return "", fmt.Errorf("%s: %w", strings.Join(args, " "), err)
	}
	out := strings.Fields(res.Stdout)
	if len(out) == 0 || !tokenPattern.MatchString(out[len(out)-1]) {
		return "", fmt.Errorf("%s printed %q; its last word must be the token, [a-z0-9]{6}.[a-z0-9]{16}", strings.Join(args, " "), strings.TrimSpace(res.Stdout))
	}
	return out[len(out)-1], nil
}

// tokenClient is a clientset for the new cluster that authenticates with a
// bearer token.
func (w *work) tokenClient(token string) (*kubernetes.Clientset, error) {
	kc, err := w.kubeconfig("admin.conf")
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(restConfig(&kubeconf{server: kc.server, ca: kc.ca, token: token}))
}

// stageBootstrapToken — `token create` stores a bootstrap token Secret the
// API server authenticates, in the groups a joining node needs, and which
// stops working when it expires.
func stageBootstrapToken(ctx context.Context, _ *kube.Env, bin string) (err error) {
	w, cs, err := up(ctx, "bootstrap-token", bin)
	if err != nil {
		return err
	}
	defer w.close(&err)

	tok, err := w.tokenCreate()
	if err != nil {
		return err
	}
	id := tokenPattern.FindStringSubmatch(tok)[1]
	sec, err := cs.CoreV1().Secrets("kube-system").Get(ctx, "bootstrap-token-"+id, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("no Secret kube-system/bootstrap-token-%s for token %s: %v", id, tok, err)
	}
	if sec.Type != "bootstrap.kubernetes.io/token" {
		return fmt.Errorf("Secret bootstrap-token-%s has type %q; the authenticator only reads bootstrap.kubernetes.io/token", id, sec.Type)
	}
	exp, err := time.Parse(time.RFC3339, string(sec.Data["expiration"]))
	if err != nil {
		return fmt.Errorf("Secret bootstrap-token-%s's expiration %q is not RFC 3339: a token without one never expires", id, sec.Data["expiration"])
	}
	if d := time.Until(exp); d < 23*time.Hour || d > 25*time.Hour {
		return fmt.Errorf("a token made without --ttl expires in %s; the default is 24h", d.Round(time.Minute))
	}

	tc, err := w.tokenClient(tok)
	if err != nil {
		return err
	}
	me, err := whoami(ctx, tc)
	if err != nil {
		return fmt.Errorf("authenticate with token %s: %v — the API server needs --enable-bootstrap-token-auth", tok, err)
	}
	if me.Username != "system:bootstrap:"+id {
		return fmt.Errorf("token %s authenticates as %q; expected system:bootstrap:%s", tok, me.Username, id)
	}
	for _, g := range []string{"system:bootstrappers", "system:bootstrappers:kubeadm:default-node-token"} {
		if !slices.Contains(me.Groups, g) {
			return fmt.Errorf("token %s is in groups %v; it lacks %s (auth-extra-groups)", tok, me.Groups, g)
		}
	}

	given := "byok8s." + randToken(16)
	if got, err := w.tokenCreate("--token", given); err != nil {
		return err
	} else if got != given {
		return fmt.Errorf("token create --token %s printed %s", given, got)
	}
	res, err := w.app(time.Minute, "token", "create", "--dir", w.dir, "--token", "not-a-token")
	if err != nil {
		return err
	}
	if err := wantError(res, "--token not-a-token is not [a-z0-9]{6}.[a-z0-9]{16}"); err != nil {
		return err
	}

	short, err := w.tokenCreate("--ttl", "20s")
	if err != nil {
		return err
	}
	sc, err := w.tokenClient(short)
	if err != nil {
		return err
	}
	if _, err := whoami(ctx, sc); err != nil {
		return fmt.Errorf("a token made with --ttl 20s fails at once: %v", err)
	}
	// The API server caches a successful token authentication for 10s, so
	// expiry shows within 20s+10s, not at 20s.
	if err := poll(time.Minute, func() error {
		if _, err := whoami(ctx, sc); !apierrors.IsUnauthorized(err) {
			return fmt.Errorf("a token made with --ttl 20s still authenticates (%v); its Secret's expiration must be now+ttl", err)
		}
		return nil
	}); err != nil {
		return err
	}
	return nil
}

func randToken(n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

// nodeCSR files a kubelet client CSR for nodeName as cs, and returns its
// name.
func nodeCSR(ctx context.Context, cs kubernetes.Interface, nodeName string) (string, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "system:node:" + nodeName, Organization: []string{"system:nodes"}},
	}, key)
	if err != nil {
		return "", err
	}
	csr, err := cs.CertificatesV1().CertificateSigningRequests().Create(ctx, &certv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "byok8s-node-csr-"},
		Spec: certv1.CertificateSigningRequestSpec{
			Request:    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}),
			SignerName: certv1.KubeAPIServerClientKubeletSignerName,
			Usages:     []certv1.KeyUsage{certv1.UsageDigitalSignature, certv1.UsageClientAuth},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return "", err
	}
	return csr.Name, nil
}

// stageCSRApproval — a bootstrap token may file a node client CSR, the
// controller manager approves it without anyone asking, and signs it with
// the cluster CA. The token may do nothing else.
func stageCSRApproval(ctx context.Context, _ *kube.Env, bin string) (err error) {
	w, cs, err := up(ctx, "csr-approval", bin)
	if err != nil {
		return err
	}
	defer w.close(&err)

	tok, err := w.tokenCreate()
	if err != nil {
		return err
	}
	tc, err := w.tokenClient(tok)
	if err != nil {
		return err
	}
	name, err := nodeCSR(ctx, tc, "byok8s-joiner")
	if err != nil {
		return fmt.Errorf("a bootstrap token filing a node client CSR: %v\ninit must bind group system:bootstrappers:kubeadm:default-node-token to ClusterRole system:node-bootstrapper", err)
	}
	var csr *certv1.CertificateSigningRequest
	if err := poll(time.Minute, func() error {
		csr, err = cs.CertificatesV1().CertificateSigningRequests().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		approved, reason := false, ""
		for _, c := range csr.Status.Conditions {
			if c.Type == certv1.CertificateApproved && c.Status == corev1.ConditionTrue {
				approved, reason = true, c.Reason
			}
		}
		// AutoApproved is the reason kube-controller-manager's csrapproving
		// controller gives; any other approval came from somewhere else.
		if approved && reason != "AutoApproved" {
			return fmt.Errorf("CSR %s was approved with reason %q, not by the controller manager (AutoApproved)", name, reason)
		}
		if !approved {
			return fmt.Errorf("CSR %s from the bootstrap token was never approved; the controller manager auto-approves only for groups bound to ClusterRole system:certificates.k8s.io:certificatesigningrequests:nodeclient", name)
		}
		if len(csr.Status.Certificate) == 0 {
			return fmt.Errorf("CSR %s was approved but never signed; the controller manager signs with --cluster-signing-cert-file and --cluster-signing-key-file", name)
		}
		return nil
	}); err != nil {
		return err
	}
	issued, err := parseCert("the issued certificate", csr.Status.Certificate)
	if err != nil {
		return err
	}
	ca, err := w.cert("pki/ca.crt")
	if err != nil {
		return err
	}
	if err := wantSignedBy("the certificate issued for "+name, issued, ca, "pki/ca.crt"); err != nil {
		return err
	}
	if _, err := tc.CoreV1().Secrets("kube-system").List(ctx, metav1.ListOptions{}); !apierrors.IsForbidden(err) {
		return fmt.Errorf("a bootstrap token listing Secrets in kube-system got %v, not Forbidden; it may file CSRs and nothing more", err)
	}
	return nil
}

// anonymous is a clientset for the new cluster with no credentials at all,
// trusting nothing about the server, as a node that has not joined is.
func (w *work) anonymous() (*kubernetes.Clientset, error) {
	return kubernetes.NewForConfig(&rest.Config{
		Host:            "https://" + net.JoinHostPort(w.ip, "6443"),
		Dial:            nodeDial,
		Timeout:         20 * time.Second,
		TLSClientConfig: rest.TLSClientConfig{Insecure: true},
	})
}

// verifyJWS checks a detached HS256 JWS, header..signature, over content
// with a bootstrap token's secret.
func verifyJWS(sig, content, secret string) bool {
	header, mac, ok := strings.Cut(sig, "..")
	if !ok {
		return false
	}
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(header + "." + base64.RawURLEncoding.EncodeToString([]byte(content))))
	got, err := base64.RawURLEncoding.DecodeString(mac)
	return err == nil && hmac.Equal(got, h.Sum(nil))
}

// stageClusterInfo — kube-public/cluster-info holds a kubeconfig with the
// cluster's address and CA, readable with no credentials, signed by the
// controller manager with every bootstrap token, and nothing else in
// kube-public is readable that way.
func stageClusterInfo(ctx context.Context, _ *kube.Env, bin string) (err error) {
	w, cs, err := up(ctx, "cluster-info", bin)
	if err != nil {
		return err
	}
	defer w.close(&err)

	tok, err := w.tokenCreate()
	if err != nil {
		return err
	}
	m := tokenPattern.FindStringSubmatch(tok)
	anon, err := w.anonymous()
	if err != nil {
		return err
	}
	var cm *corev1.ConfigMap
	if err := poll(time.Minute, func() error {
		cm, err = anon.CoreV1().ConfigMaps("kube-public").Get(ctx, "cluster-info", metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("an anonymous client reading kube-public/cluster-info: %v", err)
		}
		if _, ok := cm.Data["jws-kubeconfig-"+m[1]]; !ok {
			return fmt.Errorf("cluster-info has no jws-kubeconfig-%s; the controller manager's bootstrapsigner controller signs it with each token, and it is not on unless --controllers names it%s", m[1], w.podLogs("kube-controller-manager"))
		}
		return nil
	}); err != nil {
		return err
	}
	kc, err := parseKubeconfigCluster(cm.Data["kubeconfig"])
	if err != nil {
		return err
	}
	ca, err := w.cert("pki/ca.crt")
	if err != nil {
		return err
	}
	if !kc.ca.Equal(ca) {
		return fmt.Errorf("cluster-info's kubeconfig carries a CA that is not pki/ca.crt")
	}
	if want := "https://" + net.JoinHostPort(w.ip, "6443"); kc.server != want {
		return fmt.Errorf("cluster-info's kubeconfig names server %q; expected %s", kc.server, want)
	}
	if !verifyJWS(cm.Data["jws-kubeconfig-"+m[1]], cm.Data["kubeconfig"], m[2]) {
		return fmt.Errorf("jws-kubeconfig-%s does not verify against the kubeconfig with token %s", m[1], tok)
	}
	if _, err := cs.CoreV1().ConfigMaps("kube-public").Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "byok8s-private"}}, metav1.CreateOptions{}); err != nil {
		return err
	}
	if _, err := anon.CoreV1().ConfigMaps("kube-public").Get(ctx, "byok8s-private", metav1.GetOptions{}); !apierrors.IsForbidden(err) {
		return fmt.Errorf("an anonymous client reading another ConfigMap in kube-public got %v, not Forbidden; the grant must name cluster-info alone", err)
	}
	return nil
}

// parseKubeconfigCluster reads the cluster entry of a kubeconfig that has
// no users or contexts, as cluster-info's has.
func parseKubeconfigCluster(data string) (*kubeconf, error) {
	cfg, err := clientcmd.Load([]byte(data))
	if err != nil {
		return nil, fmt.Errorf("cluster-info's kubeconfig: %w", err)
	}
	if len(cfg.Clusters) != 1 {
		return nil, fmt.Errorf("cluster-info's kubeconfig has %d clusters; expected one", len(cfg.Clusters))
	}
	for _, cl := range cfg.Clusters {
		ca, err := parseCert("cluster-info's certificate-authority-data", cl.CertificateAuthorityData)
		if err != nil {
			return nil, err
		}
		return &kubeconf{server: cl.Server, ca: ca}, nil
	}
	return nil, nil
}

// caPin is the discovery hash of pki/ca.crt: SHA-256 of its public key info.
func (w *work) caPin() (string, error) {
	ca, err := w.cert("pki/ca.crt")
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(ca.RawSubjectPublicKeyInfo)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// join runs join for nodeName into its own directory under the stage's.
func (w *work) join(nodeName string, args ...string) (*runner.Result, string, error) {
	dir := w.dir + "/joined-" + nodeName
	full := append([]string{"join", "--dir", dir, "--node-name", nodeName}, args...)
	res, err := w.app(3*time.Minute, full...)
	return res, strings.TrimPrefix(dir, w.dir+"/"), err
}

// wantJoined checks the kubelet.conf a join wrote: it trusts the cluster
// CA, and it is the node's own identity, which may register its own Node
// and no other.
func (w *work) wantJoined(dir, nodeName string) error {
	kc, err := w.kubeconfig(dir + "/kubelet.conf")
	if err != nil {
		return err
	}
	ca, err := w.cert("pki/ca.crt")
	if err != nil {
		return err
	}
	if !kc.ca.Equal(ca) {
		return fmt.Errorf("%s/kubelet.conf trusts a CA that is not the cluster's", dir)
	}
	nc, err := kubernetes.NewForConfig(restConfig(kc))
	if err != nil {
		return err
	}
	me, err := whoami(w.ctx, nc)
	if err != nil {
		return fmt.Errorf("%s/kubelet.conf does not authenticate: %v", dir, err)
	}
	if me.Username != "system:node:"+nodeName || !slices.Contains(me.Groups, "system:nodes") {
		return fmt.Errorf("%s/kubelet.conf authenticates as %q in %v; expected system:node:%s in system:nodes", dir, me.Username, me.Groups, nodeName)
	}
	if _, err := nc.CoreV1().Nodes().Create(w.ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("the joined node registering its own Node %s: %v\nthe API server authorizes kubelets with --authorization-mode=Node,RBAC", nodeName, err)
	}
	if _, err := nc.CoreV1().Nodes().Create(w.ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "byok8s-someone-else"}}, metav1.CreateOptions{}); !apierrors.IsForbidden(err) {
		return fmt.Errorf("node %s registering a Node named byok8s-someone-else got %v, not Forbidden; --enable-admission-plugins=NodeRestriction keeps a kubelet to its own Node", nodeName, err)
	}
	return nil
}

// wantNoKubeletConf checks a refused join wrote no credentials.
func (w *work) wantNoKubeletConf(dir string) error {
	out, err := w.sh(fmt.Sprintf("test -e %s/%s/kubelet.conf && echo yes || true", w.dir, dir))
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) == "yes" {
		return fmt.Errorf("a join that refused the cluster still wrote %s/kubelet.conf", dir)
	}
	return nil
}

// stageNodeJoin — join finds the cluster with a token and a CA pin alone,
// refuses a cluster whose CA or signature does not match, and comes away
// with a kubelet.conf of the node's own.
func stageNodeJoin(ctx context.Context, _ *kube.Env, bin string) (err error) {
	w, _, err := up(ctx, "node-join", bin)
	if err != nil {
		return err
	}
	defer w.close(&err)

	tok, err := w.tokenCreate()
	if err != nil {
		return err
	}
	// Wait for the signature, so a join refused below is refused for the
	// reason the stage means and not because the signer had not run yet.
	if err := w.waitSigned(tok); err != nil {
		return err
	}
	pin, err := w.caPin()
	if err != nil {
		return err
	}
	server := net.JoinHostPort(w.ip, "6443")

	bad := "sha256:" + strings.Repeat("0", 64)
	res, dir, err := w.join("byok8s-badpin", "--server", server, "--token", tok, "--discovery-token-ca-cert-hash", bad)
	if err != nil {
		return err
	}
	if err := wantError(res, "the cluster's CA does not hash to --discovery-token-ca-cert-hash "+bad); err != nil {
		return err
	}
	if err := w.wantNoKubeletConf(dir); err != nil {
		return err
	}

	admin, err := w.clientFor("admin.conf")
	if err != nil {
		return err
	}
	failedBefore, err := authFailures(w.ctx, admin)
	if err != nil {
		return err
	}
	forged := tokenPattern.FindStringSubmatch(tok)[1] + "." + randToken(16)
	res, dir, err = w.join("byok8s-forged", "--server", server, "--token", forged, "--discovery-token-ca-cert-hash", pin)
	if err != nil {
		return err
	}
	if err := wantError(res, "with the right token id but the wrong secret, cluster-info's signature does not verify"); err != nil {
		return err
	}
	if err := w.wantNoKubeletConf(dir); err != nil {
		return err
	}
	// A join that skips the signature check still fails here, but only once
	// the API server has refused the forged token.
	failedAfter, err := authFailures(w.ctx, admin)
	if err != nil {
		return err
	}
	if failedAfter > failedBefore {
		return fmt.Errorf("join presented the forged token to the API server (%d failed authentication(s)); it must refuse once cluster-info's jws-kubeconfig-<token-id> signature does not verify with the token's secret, before sending the token anywhere", failedAfter-failedBefore)
	}

	res, dir, err = w.join("byok8s-joiner", "--server", server, "--token", tok, "--discovery-token-ca-cert-hash", pin)
	if err != nil {
		return err
	}
	if err := wantExit(res, 0); err != nil {
		return fmt.Errorf("join with a valid token and pin: %w", err)
	}
	return w.wantJoined(dir, "byok8s-joiner")
}

// stageJoinCommand — init's last line is a join command that works as
// printed.
func stageJoinCommand(ctx context.Context, _ *kube.Env, bin string) (err error) {
	w, err := newWork(ctx, "join-command", bin)
	if err != nil {
		return err
	}
	defer w.close(&err)

	res, err := w.init()
	if err != nil {
		return err
	}
	if _, err := w.waitAPI(); err != nil {
		return err
	}
	lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	last := strings.Fields(lines[len(lines)-1])
	i := slices.Index(last, "join")
	if i < 0 {
		return fmt.Errorf("init's last line is %q; expected a join command: kubeadm join HOST:PORT --token … --discovery-token-ca-cert-hash sha256:…", lines[len(lines)-1])
	}
	args := last[i+1:]
	pin, err := w.caPin()
	if err != nil {
		return err
	}
	if j := slices.Index(args, "--discovery-token-ca-cert-hash"); j < 0 || j+1 >= len(args) || args[j+1] != pin {
		return fmt.Errorf("the join command %q does not pin the CA: --discovery-token-ca-cert-hash %s", strings.Join(last, " "), pin)
	}
	res, dir, err := w.join("byok8s-printed", args...)
	if err != nil {
		return err
	}
	if err := wantExit(res, 0); err != nil {
		return fmt.Errorf("join %s, as init printed it: %w", strings.Join(args, " "), err)
	}
	return w.wantJoined(dir, "byok8s-printed")
}

// renewable are the certificates certs renew reissues: each leaf, and the
// client certificate in each kubeconfig.
var renewable = []string{
	"pki/apiserver.crt", "pki/apiserver-kubelet-client.crt", "pki/front-proxy-client.crt",
	"pki/etcd/server.crt", "pki/etcd/peer.crt", "pki/etcd/healthcheck-client.crt", "pki/apiserver-etcd-client.crt",
	"admin.conf", "super-admin.conf", "controller-manager.conf", "scheduler.conf",
}

func (w *work) certOrKubeconfig(rel string) (*x509.Certificate, error) {
	if strings.HasSuffix(rel, ".conf") {
		kc, err := w.kubeconfig(rel)
		if err != nil {
			return nil, err
		}
		if kc.cert == nil {
			return nil, fmt.Errorf("%s authenticates with a token, not a client certificate", rel)
		}
		return kc.cert, nil
	}
	return w.cert(rel)
}

// stageCertRenewal — certs renew reissues every leaf and kubeconfig from the
// same CAs, a new serial and a new year from now each, same subject, names
// and usages, and admin.conf keeps working.
func stageCertRenewal(ctx context.Context, _ *kube.Env, bin string) (err error) {
	w, _, err := up(ctx, "cert-renewal", bin)
	if err != nil {
		return err
	}
	defer w.close(&err)

	before := map[string]*x509.Certificate{}
	for _, rel := range renewable {
		if before[rel], err = w.certOrKubeconfig(rel); err != nil {
			return err
		}
	}
	cas := map[string]string{}
	for _, rel := range []string{"pki/ca.crt", "pki/ca.key", "pki/etcd/ca.crt", "pki/front-proxy-ca.crt"} {
		if cas[rel], err = w.read(rel); err != nil {
			return err
		}
	}
	time.Sleep(1100 * time.Millisecond)
	res, err := w.app(time.Minute, "certs", "renew", "--dir", w.dir)
	if err != nil {
		return err
	}
	if err := wantExit(res, 0); err != nil {
		return fmt.Errorf("certs renew --dir %s: %w", w.dir, err)
	}
	for rel, was := range cas {
		if now, err := w.read(rel); err != nil {
			return err
		} else if now != was {
			return fmt.Errorf("certs renew changed %s; renewal reissues leaves from the CAs, it never replaces a CA", rel)
		}
	}
	for _, rel := range renewable {
		old := before[rel]
		now, err := w.certOrKubeconfig(rel)
		if err != nil {
			return err
		}
		if now.SerialNumber.Cmp(old.SerialNumber) == 0 {
			return fmt.Errorf("%s has the same serial number after certs renew; it was not reissued", rel)
		}
		if !now.NotBefore.After(old.NotBefore) {
			return fmt.Errorf("%s is valid from %s after renewal, no later than before", rel, now.NotBefore)
		}
		if !now.NotAfter.After(old.NotAfter) {
			return fmt.Errorf("%s expires %s after renewal, no later than before; renewal is a new year from now", rel, now.NotAfter.Format(time.RFC3339))
		}
		if err := wantValidNow(rel+" after renewal", now, year); err != nil {
			return err
		}
		if now.Subject.String() != old.Subject.String() ||
			!slices.Equal(now.DNSNames, old.DNSNames) ||
			!slices.Equal(ipStrings(now.IPAddresses), ipStrings(old.IPAddresses)) ||
			!slices.Equal(now.ExtKeyUsage, old.ExtKeyUsage) {
			return fmt.Errorf("%s changed identity in renewal:\n  before %s %v %v\n  after  %s %v %v", rel,
				old.Subject, old.DNSNames, ipStrings(old.IPAddresses), now.Subject, now.DNSNames, ipStrings(now.IPAddresses))
		}
		if err := now.CheckSignatureFrom(mustIssuer(w, rel)); err != nil {
			return fmt.Errorf("%s after renewal is not signed by the CA that signed it before: %v", rel, err)
		}
	}
	cs, err := w.clientFor("admin.conf")
	if err != nil {
		return err
	}
	if _, err := whoami(ctx, cs); err != nil {
		return fmt.Errorf("the renewed admin.conf does not authenticate: %v", err)
	}
	return nil
}

// mustIssuer is the CA that signs rel, or one that signs nothing on error.
func mustIssuer(w *work, rel string) *x509.Certificate {
	ca := "pki/ca.crt"
	switch {
	case strings.HasPrefix(rel, "pki/etcd/"), rel == "pki/apiserver-etcd-client.crt":
		ca = "pki/etcd/ca.crt"
	case rel == "pki/front-proxy-client.crt":
		ca = "pki/front-proxy-ca.crt"
	}
	c, err := w.cert(ca)
	if err != nil {
		return &x509.Certificate{}
	}
	return c
}

// stageReset — reset stops the control plane and removes everything init
// made, and nothing else: not the node's own kubelet credentials, not other
// files in the manifest directory. Twice is the same as once.
func stageReset(ctx context.Context, _ *kube.Env, bin string) (err error) {
	w, _, err := up(ctx, "reset", bin)
	if err != nil {
		return err
	}
	defer w.close(&err)

	decoy := w.manifests + "/.byok8s-decoy"
	if err := node.WriteFile(ctx, decoy, []byte("not reset's\n"), 0o644); err != nil {
		return err
	}
	defer w.sh("rm -f " + decoy)
	own := "sha256sum /etc/kubernetes/kubelet.conf /etc/kubernetes/pki/ca.crt"
	sums, err := w.sh(own)
	if err != nil {
		return err
	}

	args := []string{"reset", "--dir", w.dir, "--manifest-dir", w.manifests}
	for run := 1; run <= 2; run++ {
		res, err := w.app(3*time.Minute, args...)
		if err != nil {
			return err
		}
		if err := wantExit(res, 0); err != nil {
			return fmt.Errorf("reset, run %d: %w", run, err)
		}
		left, err := w.sh(fmt.Sprintf(`ls %s; test -e %q && echo "%s still exists"; ss -Hltn '( sport = :6443 or sport = :2379 )'; true`,
			w.manifests, w.dir, w.dir))
		if err != nil {
			return err
		}
		for _, l := range lines(left) {
			if slices.Contains(manifestFiles, strings.TrimSpace(l)) || strings.Contains(l, "still exists") || strings.Contains(l, "LISTEN") || strings.Contains(l, ":") {
				return fmt.Errorf("after reset returned (run %d), something init made is still there:\n%s", run, tail(left))
			}
		}
		if out, err := w.sh("test -e " + decoy + " && echo yes || true"); err != nil {
			return err
		} else if strings.TrimSpace(out) != "yes" {
			return fmt.Errorf("reset removed %s, which init did not write; remove the control plane's own manifests, not the directory", decoy)
		}
		if now, err := w.sh(own); err != nil {
			return err
		} else if now != sums {
			return fmt.Errorf("reset changed the node's own /etc/kubernetes; everything init wrote is under --dir")
		}
	}
	return nil
}

func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

// waitSigned waits for cluster-info to carry the controller manager's
// signature for a token.
func (w *work) waitSigned(tok string) error {
	id := tokenPattern.FindStringSubmatch(tok)[1]
	anon, err := w.anonymous()
	if err != nil {
		return err
	}
	return poll(time.Minute, func() error {
		cm, err := anon.CoreV1().ConfigMaps("kube-public").Get(w.ctx, "cluster-info", metav1.GetOptions{})
		if err != nil {
			return err
		}
		if _, ok := cm.Data["jws-kubeconfig-"+id]; !ok {
			return fmt.Errorf("cluster-info was never signed with token %s", id)
		}
		return nil
	})
}

// authFailures is the API server's count of requests whose credentials it
// refused: every authentication_attempts result but "success". A bad bearer
// token is counted as "error", not "failure".
func authFailures(ctx context.Context, cs *kubernetes.Clientset) (int, error) {
	raw, err := cs.Discovery().RESTClient().Get().AbsPath("/metrics").DoRaw(ctx)
	if err != nil {
		return 0, fmt.Errorf("read the API server's /metrics as admin.conf: %w", err)
	}
	total := 0
	for _, line := range strings.Split(string(raw), "\n") {
		rest, ok := strings.CutPrefix(line, "authentication_attempts{")
		if !ok || strings.Contains(rest, `result="success"`) {
			continue
		}
		_, v, _ := strings.Cut(rest, "} ")
		n, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return 0, fmt.Errorf("parse %q: %w", line, err)
		}
		total += int(n)
	}
	return total, nil
}
