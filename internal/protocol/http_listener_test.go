package protocol

import (
	"JerryCop/internal/request"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewHTTPListener(t *testing.T) {
	// Nil or empty channel slice should return nil
	if listener := NewHTTPListener(":8080", 100, nil); listener != nil {
		t.Fatal("expected nil listener for nil RequestsChan")
	}
	if listener := NewHTTPListener(":8080", 100, []chan request.RequestsJob{}); listener != nil {
		t.Fatal("expected nil listener for empty ShardedChans")
	}

	ch := make(chan request.RequestsJob, 10)
	listener := NewHTTPListener(":8080", 100, []chan request.RequestsJob{ch})
	if listener == nil {
		t.Fatal("expected non-nil listener")
	}
	if listener.Server == nil {
		t.Fatal("expected non-nil http.Server")
	}
}

func TestLimitMiddleware(t *testing.T) {
	const maxConcurrent = 3
	var activeCount atomic.Int32
	var maxObserved atomic.Int32

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		current := activeCount.Add(1)
		for {
			old := maxObserved.Load()
			if current <= old || maxObserved.CompareAndSwap(old, current) {
				break
			}
		}

		time.Sleep(20 * time.Millisecond)
		activeCount.Add(-1)
		w.WriteHeader(http.StatusOK)
	})

	limited := limitMiddleware(maxConcurrent, handler)

	var wg sync.WaitGroup
	const totalRequests = 15

	for i := 0; i < totalRequests; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("GET", "/test", nil)
			rec := httptest.NewRecorder()
			limited.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("unexpected status %d", rec.Code)
			}
		}()
	}

	wg.Wait()

	if maxObserved.Load() > maxConcurrent {
		t.Errorf("max concurrent observed was %d, expected <= %d", maxObserved.Load(), maxConcurrent)
	}
}

func TestHTTPListener_HandleRequest(t *testing.T) {
	ch := make(chan request.RequestsJob, 1)
	listener := &HTTPListener{ShardedChans: []chan request.RequestsJob{ch}}

	req := httptest.NewRequest("GET", "/api/items?cat=books", nil)
	rec := httptest.NewRecorder()

	go func() {
		job := <-ch
		if job.Req.URL.Path != "/api/items" {
			t.Errorf("expected path /api/items, got %s", job.Req.URL.Path)
		}
		if job.ID == "" {
			t.Error("expected non-empty job ID")
		}
		job.Writer.WriteHeader(http.StatusOK)
		close(job.Done)
	}()

	listener.handleRequest(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", rec.Code)
	}
}

func TestLimitMiddleware_CanceledContext(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	limited := limitMiddleware(1, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusOK)
	}))

	go func() {
		limited.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/hold", nil))
	}()
	<-started

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("GET", "/wait", nil).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		limited.ServeHTTP(httptest.NewRecorder(), req)
		close(done)
	}()

	time.Sleep(15 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("expected limitMiddleware to exit promptly when client context is canceled")
	}
	close(release)
}

func startTestDrainWorker(ch chan request.RequestsJob) {
	go func() {
		for job := range ch {
			job.Writer.WriteHeader(http.StatusOK)
			close(job.Done)
		}
	}()
}

func writeSelfSignedCert(t *testing.T) (string, string, *x509.CertPool) {
	t.Helper()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}

	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}

	keyBytes, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}

	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})

	if err := os.WriteFile(certPath, certPEM, 0600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0600); err != nil {
		t.Fatalf("write key: %v", err)
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(certPEM) {
		t.Fatal("failed to add self-signed cert to pool")
	}
	return certPath, keyPath, pool
}

func TestHTTPListener_H2C(t *testing.T) {
	ch := make(chan request.RequestsJob, 8)
	defer close(ch)
	startTestDrainWorker(ch)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	listener := NewHTTPListenerWithConfig(ListenerConfig{
		Addr:       ln.Addr().String(),
		MaxConcReq: 10,
	}, []chan request.RequestsJob{ch})

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- listener.Server.Serve(ln)
	}()

	h2cProto := new(http.Protocols)
	h2cProto.SetUnencryptedHTTP2(true)
	h2cClient := &http.Client{
		Transport: &http.Transport{Protocols: h2cProto},
		Timeout:   3 * time.Second,
	}

	resp, err := h2cClient.Get("http://" + ln.Addr().String() + "/test")
	if err != nil {
		t.Fatalf("h2c request failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected h2c 200, got %d", resp.StatusCode)
	}
	if resp.ProtoMajor != 2 {
		t.Fatalf("expected ProtoMajor 2 for h2c, got %d", resp.ProtoMajor)
	}

	h1Proto := new(http.Protocols)
	h1Proto.SetHTTP1(true)
	h1Client := &http.Client{
		Transport: &http.Transport{Protocols: h1Proto},
		Timeout:   3 * time.Second,
	}

	resp1, err := h1Client.Get("http://" + ln.Addr().String() + "/test")
	if err != nil {
		t.Fatalf("http1 request failed: %v", err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("expected http1 200, got %d", resp1.StatusCode)
	}
	if resp1.ProtoMajor != 1 {
		t.Fatalf("expected ProtoMajor 1 for http1, got %d", resp1.ProtoMajor)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := listener.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("expected ErrServerClosed, got %v", err)
	}
}

func TestHTTPListener_TLS_HTTP2(t *testing.T) {
	ch := make(chan request.RequestsJob, 8)
	defer close(ch)
	startTestDrainWorker(ch)

	certPath, keyPath, pool := writeSelfSignedCert(t)

	badListener := NewHTTPListenerWithConfig(ListenerConfig{
		Addr:       "127.0.0.1:0",
		MaxConcReq: 10,
		TLSCert:    certPath,
	}, []chan request.RequestsJob{ch})
	if err := badListener.Listen(); err == nil {
		t.Fatal("expected error when TLSCert is set without TLSKey")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	listener := NewHTTPListenerWithConfig(ListenerConfig{
		Addr:       ln.Addr().String(),
		MaxConcReq: 10,
		TLSCert:    certPath,
		TLSKey:     keyPath,
	}, []chan request.RequestsJob{ch})

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- listener.Server.ServeTLS(ln, certPath, keyPath)
	}()

	tlsClient := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{RootCAs: pool},
			ForceAttemptHTTP2: true,
		},
		Timeout: 3 * time.Second,
	}

	resp, err := tlsClient.Get("https://" + ln.Addr().String() + "/secure")
	if err != nil {
		t.Fatalf("https request failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected https 200, got %d", resp.StatusCode)
	}
	if resp.ProtoMajor != 2 {
		t.Fatalf("expected ProtoMajor 2 over TLS ALPN, got %d", resp.ProtoMajor)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := listener.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("expected ErrServerClosed, got %v", err)
	}
}
