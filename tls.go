package main

import (
	"crypto/tls"
	"log"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

// certFile serves the certificate from disk and picks up a renewed one by itself,
// so a renewal needs no restart.
type certFile struct {
	crt, key string
	mu       sync.Mutex
	cert     *tls.Certificate
	stamp    time.Time
	looked   time.Time
}

func newCertFile(crt, key string) (*certFile, error) {
	c := &certFile{crt: crt, key: key}
	return c, c.load()
}

func (c *certFile) load() error {
	c.looked = time.Now()
	a, err := os.Stat(c.crt)
	if err != nil {
		return err
	}
	b, err := os.Stat(c.key)
	if err != nil {
		return err
	}
	at := a.ModTime()
	if b.ModTime().After(at) {
		at = b.ModTime()
	}
	if c.cert != nil && at.Equal(c.stamp) {
		return nil
	}
	p, err := tls.LoadX509KeyPair(c.crt, c.key)
	if err != nil {
		return err
	}
	c.cert, c.stamp = &p, at
	return nil
}

func (c *certFile) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.looked) > time.Minute {
		if err := c.load(); err != nil { // half-written or missing: keep the one that works
			log.Printf("certificate: %v", err)
		}
	}
	return c.cert, nil
}

// serve runs the server until it is shut down: HTTPS when a certificate is given.
func serve(srv *http.Server, l net.Listener, crt, key string) error {
	if crt == "" {
		return srv.Serve(l)
	}
	c, err := newCertFile(crt, key)
	if err != nil {
		return err
	}
	srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: c.get}
	return srv.ServeTLS(l, "", "")
}
