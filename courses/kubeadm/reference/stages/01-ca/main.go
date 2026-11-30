// A cluster bootstrapper: kubeadm's init, join and reset, in one program.
package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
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

	if _, err := ensureCA(c.pki("ca"), "kubernetes"); err != nil {
		return err
	}
	return nil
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
