// A cluster bootstrapper: kubeadm's init, join and reset, in one program.
package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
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
	return etcd(&c)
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
		volumes = append(volumes, map[string]any{"name": v, "hostPath": map[string]any{"path": p, "type": "DirectoryOrCreate"}})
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
	for _, k := range []struct{ file, cn, org string }{
		{"admin.conf", "kubernetes-admin", "kubeadm:cluster-admins"},
		// system:masters bypasses authorization entirely and cannot be
		// revoked by RBAC, so this one is for break-glass use only.
		{"super-admin.conf", "kubernetes-super-admin", "system:masters"},
		{"controller-manager.conf", "system:kube-controller-manager", ""},
		{"scheduler.conf", "system:kube-scheduler", ""},
	} {
		if err := writeKubeconfig(c, ca, k.file, k.cn, k.org); err != nil {
			return err
		}
	}
	return nil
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
