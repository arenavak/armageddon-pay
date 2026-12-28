package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeCert(t *testing.T, crt, key string, serial int64) {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	c := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "pay.test"}, DNSNames: []string{"pay.test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, c, c, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(k)
	_ = os.WriteFile(crt, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	_ = os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600)
	at := time.Now().Add(time.Duration(serial) * time.Second)
	_ = os.Chtimes(crt, at, at)
	_ = os.Chtimes(key, at, at)
}

func TestOwnHTTPS(t *testing.T) {
	w := newWorld(t)
	d := t.TempDir()
	crt, key := filepath.Join(d, "c.pem"), filepath.Join(d, "k.pem")
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	if serve(&http.Server{}, l, crt, key) == nil {
		t.Fatal("started without its certificate")
	}
	writeCert(t, crt, key, 1)
	srv := &http.Server{Handler: w.a.newWeb().routes()}
	go func() { _ = serve(srv, l, crt, key) }()
	defer srv.Close()
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	resp, err := hc.Get("https://" + l.Addr().String() + "/health")
	if err != nil || resp.StatusCode != 200 || resp.TLS.PeerCertificates[0].SerialNumber.Int64() != 1 {
		t.Fatal(resp, err)
	}
	resp.Body.Close()
	if resp, err = http.Get("http://" + l.Addr().String() + "/health"); err != nil || resp.StatusCode != 400 {
		t.Errorf("plain HTTP must be refused: %v %v", resp, err)
	}
}

func TestCertificateRenewal(t *testing.T) {
	d := t.TempDir()
	crt, key := filepath.Join(d, "c.pem"), filepath.Join(d, "k.pem")
	writeCert(t, crt, key, 1)
	c, err := newCertFile(crt, key)
	if err != nil {
		t.Fatal(err)
	}
	serial := func() int64 {
		c.looked = time.Time{}
		x, err := c.get(nil)
		if err != nil {
			t.Fatal(err)
		}
		p, _ := x509.ParseCertificate(x.Certificate[0])
		return p.SerialNumber.Int64()
	}
	writeCert(t, crt, key, 2)
	if n := serial(); n != 2 {
		t.Errorf("renewed certificate not picked up: %d", n)
	}
	_ = os.WriteFile(crt, []byte("half"), 0o600)
	if n := serial(); n != 2 {
		t.Errorf("a broken file replaced the good certificate: %d", n)
	}
	writeCert(t, crt, key, 3)
	if n := serial(); n != 3 {
		t.Errorf("did not recover: %d", n)
	}
}

// Without a proxy in front anybody can send X-Forwarded-For: it must not help
// against the allowed addresses or the login lock.
func TestForwardedHeaders(t *testing.T) {
	w := newWorld(t)
	web := w.a.newWeb()
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "172.18.0.1:5000"
	r.Header.Set("X-Forwarded-For", "1.1.1.1, 2.2.2.2")
	r.Header.Set("X-Forwarded-Proto", "https")
	if ip := web.clientIP(r); ip != "172.18.0.1" || web.secure(r) {
		t.Errorf("believed a forged header: %s", ip)
	}
	w.a.trustProxy = true
	if ip := web.clientIP(r); ip != "2.2.2.2" || !web.secure(r) {
		t.Errorf("behind a proxy: %s", ip)
	}
	r.RemoteAddr = "8.8.8.8:5000"
	if ip := web.clientIP(r); ip != "8.8.8.8" {
		t.Errorf("a stranger is not the proxy: %s", ip)
	}
}
