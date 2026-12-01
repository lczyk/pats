package cache

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lczyk/assert"
	"github.com/lczyk/assert/require"
)

func testCA(t *testing.T) (certPEM, keyPEM string, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test cache CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, BasicConstraintsValid: true, IsCA: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	kd, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	certPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	keyPEM = string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd}))
	pool = x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(certPEM))
	return
}

func TestTerminatesAUrlEntrysHost(t *testing.T) {
	var hits atomic.Int32
	o := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		io.WriteString(w, "secure:"+r.URL.Path)
	}))
	defer o.Close()
	host := strings.TrimPrefix(o.URL, "https://")
	originPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: o.Certificate().Raw}))
	caCert, caKey, pool := testCA(t)

	cfg := Config{Mark: "run1", CACert: caCert, CAKey: caKey, Roots: originPEM,
		Policies: map[string]Policy{"p": {Entries: []RawEntry{{Match: host + "/dl/**", Except: []string{"/dl/nightly/**"}}}, AllowPrivate: true}}}
	var lb logBuf
	s, err := New(cfg, t.TempDir(), nil, &lb)
	require.NoError(t, err)
	srv := httptest.NewServer(s)
	defer srv.Close()
	pu, _ := url.Parse(srv.URL)
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu), TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "127.0.0.1"}}}

	for range 2 {
		resp, err := c.Get(o.URL + "/dl/a.tar.gz")
		require.NoError(t, err)
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		assert.Equal(t, string(b), "secure:/dl/a.tar.gz")
	}
	// a path no entry covers, one its except takes back, and a browser's
	// cross-origin request: through the terminated connection, not kept.
	for _, p := range []string{"/other", "/dl/nightly/x"} {
		resp, err := c.Get(o.URL + p)
		require.NoError(t, err)
		resp.Body.Close()
	}
	r, _ := http.NewRequest("GET", o.URL+"/dl/a.tar.gz", nil)
	r.Header.Set("Origin", "https://evil.test")
	resp, err := c.Do(r)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, hits.Load(), int32(4))
	assert.EqualArrays(t, results(lb.lines(t)), []string{"miss", "hit", "bypass/origin"})
}

func TestAUrlEntryNeedsTheCA(t *testing.T) {
	_, err := New(Config{Policies: map[string]Policy{"p": {Entries: []RawEntry{{Match: "a.test/**"}}}}}, t.TempDir(), nil, nil)
	assert.Error(t, err, "needs the cache's CA")
}

func TestSplitHostPort(t *testing.T) {
	for in, want := range map[string]string{
		"a.test":       "a.test 443 true",
		"a.test:8443":  "a.test 8443 true",
		"[::1]:8443":   "::1 8443 true",
		"[::1]":        "::1 443 true",
		"a.test:bad":   " 0 false",
		"a.test:99999": " 0 false",
		"a.test:0":     " 0 false",
		"a.test:":      " 0 false",
		"::1":          " 0 false",
		"":             " 443 false",
	} {
		h, p, ok := splitHostPort(in)
		assert.Equal(t, fmt.Sprint(h, " ", p, " ", ok), want, in)
	}
}

// a server-first protocol on a terminated port: the client waits for the
// origin's greeting, and gets it through the pipe.
func TestServerFirstIsPiped(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		io.WriteString(c, "220 hello\r\n")
		c.Close()
	}()
	caCert, caKey, _ := testCA(t)
	cfg := Config{CACert: caCert, CAKey: caKey,
		Policies: map[string]Policy{"p": {Entries: []RawEntry{{Match: ln.Addr().String() + "/**"}}, AllowPrivate: true}}}
	s, err := New(cfg, t.TempDir(), nil, nil)
	require.NoError(t, err)
	s.hello = 200 * time.Millisecond
	srv := httptest.NewServer(s)
	defer srv.Close()
	c, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	require.NoError(t, err)
	defer c.Close()
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", ln.Addr(), ln.Addr())
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	b, _ := io.ReadAll(c)
	assert.That(t, strings.HasSuffix(string(b), "220 hello\r\n"), "got %q", b)
}

func TestHalfClosedShortClientIsPiped(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		b, _ := io.ReadAll(c)
		fmt.Fprintf(c, "got %s", b)
		c.Close()
	}()
	caCert, caKey, _ := testCA(t)
	cfg := Config{CACert: caCert, CAKey: caKey,
		Policies: map[string]Policy{"p": {Entries: []RawEntry{{Match: ln.Addr().String() + "/**"}}, AllowPrivate: true}}}
	s, err := New(cfg, t.TempDir(), nil, nil)
	require.NoError(t, err)
	srv := httptest.NewServer(s)
	defer srv.Close()
	c, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	require.NoError(t, err)
	defer c.Close()
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\nx", ln.Addr(), ln.Addr())
	require.NoError(t, c.(*net.TCPConn).CloseWrite())
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	b, _ := io.ReadAll(c)
	assert.That(t, strings.HasSuffix(string(b), "got x"), "got %q", b)
}

// a terminated connection was hijacked from the outer server: Shutdown waits
// out its request in flight, which ends whole and logged.
func TestShutdownDrainsTerminated(t *testing.T) {
	started := make(chan struct{})
	o := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "first,")
		w.(http.Flusher).Flush()
		close(started)
		time.Sleep(300 * time.Millisecond)
		io.WriteString(w, "second")
	}))
	defer o.Close()
	host := strings.TrimPrefix(o.URL, "https://")
	originPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: o.Certificate().Raw}))
	caCert, caKey, pool := testCA(t)
	cfg := Config{Mark: "run1", CACert: caCert, CAKey: caKey, Roots: originPEM,
		Policies: map[string]Policy{"p": {Entries: []RawEntry{{Match: host + "/**"}}, AllowPrivate: true}}}
	var lb logBuf
	s, err := New(cfg, t.TempDir(), nil, &lb)
	require.NoError(t, err)
	srv := httptest.NewServer(s)
	defer srv.Close()
	pu, _ := url.Parse(srv.URL)
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu), TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "127.0.0.1"}}}

	body := make(chan string, 1)
	go func() {
		resp, err := c.Get(o.URL + "/f")
		if err != nil {
			body <- err.Error()
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		body <- string(b)
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, s.Shutdown(ctx))
	assert.EqualArrays(t, results(lb.lines(t)), []string{"miss"})
	assert.Equal(t, <-body, "first,second")
}
