package kubeadm

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"slices"
	"time"

	"github.com/madhank93/byo-k8s-x/internal/kube"
)

func init() {
	register(Stage{Slug: "ca", Run: stageCA})
	register(Stage{Slug: "serving-certs", Run: stageServingCerts})
	register(Stage{Slug: "client-certs", Run: stageClientCerts})
	register(Stage{Slug: "sa-keys", Run: stageSAKeys})
	register(Stage{Slug: "kubeconfigs", Run: stageKubeconfigs})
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
func stageCA(ctx context.Context, _ *kube.Env, bin string) error {
	w, err := newWork(ctx, "ca", bin, false)
	if err != nil {
		return err
	}
	defer w.close()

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
func stageServingCerts(ctx context.Context, _ *kube.Env, bin string) error {
	w, err := newWork(ctx, "serving-certs", bin, false)
	if err != nil {
		return err
	}
	defer w.close()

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
func stageClientCerts(ctx context.Context, _ *kube.Env, bin string) error {
	w, err := newWork(ctx, "client-certs", bin, false)
	if err != nil {
		return err
	}
	defer w.close()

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
func stageSAKeys(ctx context.Context, _ *kube.Env, bin string) error {
	w, err := newWork(ctx, "sa-keys", bin, false)
	if err != nil {
		return err
	}
	defer w.close()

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
func stageKubeconfigs(ctx context.Context, _ *kube.Env, bin string) error {
	w, err := newWork(ctx, "kubeconfigs", bin, false)
	if err != nil {
		return err
	}
	defer w.close()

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
