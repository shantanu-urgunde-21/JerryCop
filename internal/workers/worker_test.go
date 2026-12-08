package workers

import (
	"JerryCop/internal/configParser"
	"JerryCop/internal/request"
	"JerryCop/internal/router"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCopyHeaders(t *testing.T) {
	src := http.Header{
		"X-Custom-Header": []string{"val1", "val2"},
		"Authorization":   []string{"Bearer token123"},
	}
	dest := make(http.Header)

	copyHeaders(src, dest)

	if len(dest["X-Custom-Header"]) != 2 {
		t.Fatalf("expected 2 values, got %d", len(dest["X-Custom-Header"]))
	}
	if dest.Get("Authorization") != "Bearer token123" {
		t.Errorf("expected Bearer token123, got %s", dest.Get("Authorization"))
	}
}

func TestForwardRequest_Success(t *testing.T) {
	// Mock upstream backend server
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Upstream-Header", "served-by-backend")
		w.WriteHeader(http.StatusAccepted)
		body, _ := io.ReadAll(r.Body)
		w.Write([]byte("echo: " + string(body)))
	}))
	defer backend.Close()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/data", strings.NewReader("payload123"))
	req.Header.Set("Content-Type", "text/plain")

	job := &request.RequestsJob{
		ID:     "test-1",
		Req:    req,
		Writer: rec,
		Done:   make(chan struct{}),
	}

	forwardRequest(job, defaultClient, backend.URL+"/data", configparser.ProxyHeader{})

	resp := rec.Result()
	if resp.StatusCode != http.StatusAccepted {
		t.Errorf("expected status %d, got %d", http.StatusAccepted, resp.StatusCode)
	}
	if resp.Header.Get("X-Upstream-Header") != "served-by-backend" {
		t.Errorf("expected header X-Upstream-Header to be forwarded")
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "echo: payload123" {
		t.Errorf("unexpected body: %s", string(body))
	}
}

func TestForwardRequest_BackendDown(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/test", nil)

	job := &request.RequestsJob{
		ID:     "test-down",
		Req:    req,
		Writer: rec,
		Done:   make(chan struct{}),
	}

	// Port 1 is not running anything
	forwardRequest(job, defaultClient, "http://127.0.0.1:1/nonexistent", configparser.ProxyHeader{})

	resp := rec.Result()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("expected 502 Bad Gateway when upstream is down, got %d", resp.StatusCode)
	}
}

func TestWorker_Start(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	}))
	defer backend.Close()

	proxyCfg := &configparser.Proxy{
		DistAlgo: "RANDOM",
		ServerConfig: []configparser.ServerConfig{
			{
				ServerRouting: []configparser.Routing{
					{
						Prefix:    "/",
						ProxyPass: []string{backend.URL},
					},
				},
			},
		},
	}

	ch := make(chan request.RequestsJob, 5)
	var wg sync.WaitGroup
	w := &Worker{Id: "worker-1"}

	wg.Add(1)
	go w.Start(proxyCfg, ch, &wg)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/test", nil)
	done := make(chan struct{})

	job := request.RequestsJob{
		ID:     "1",
		Req:    req,
		Writer: rec,
		Done:   done,
	}

	ch <- job

	select {
	case <-done:
		// success
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for worker to process job")
	}

	if rec.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", rec.Code)
	}

	close(ch)
	wg.Wait()
}

func TestWorker_Start_RoundRobinState(t *testing.T) {
	backend1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("b1"))
	}))
	defer backend1.Close()

	backend2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("b2"))
	}))
	defer backend2.Close()

	proxyCfg := &configparser.Proxy{
		DistAlgo: "ROUND_ROBIN",
		ServerConfig: []configparser.ServerConfig{
			{
				ServerRouting: []configparser.Routing{
					{
						Prefix:    "/",
						ProxyPass: []string{backend1.URL, backend2.URL},
					},
				},
			},
		},
	}

	state := router.State{}.NewState(proxyCfg)
	ch := make(chan request.RequestsJob, 2)
	var wg sync.WaitGroup
	w := &Worker{Id: "worker-rr", State: &state}

	wg.Add(1)
	go w.Start(proxyCfg, ch, &wg)

	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		ch <- request.RequestsJob{
			ID:     "rr",
			Req:    httptest.NewRequest("GET", "/test", nil),
			Writer: rec,
			Done:   done,
		}
		<-done
		seen[rec.Body.String()] = true
	}

	close(ch)
	wg.Wait()

	if !seen["b1"] || !seen["b2"] {
		t.Fatalf("expected requests to hit both backends, got %v", seen)
	}
}

func TestForwardRequest_ProxyHeaders(t *testing.T) {
	var gotHost, gotRealIP, gotFwdFor string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotRealIP = r.Header.Get("X-Real-IP")
		gotFwdFor = r.Header.Get("X-Forwarded-For")
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/test", nil)
	job := &request.RequestsJob{ID: "hdr", Req: req, Writer: rec, Done: make(chan struct{})}

	forwardRequest(job, defaultClient, backend.URL+"/test", configparser.ProxyHeader{
		Host:          "internal.local",
		XRealIP:       "10.0.0.5",
		XForwardedFor: "10.0.0.5",
	})

	if gotHost != "internal.local" || gotRealIP != "10.0.0.5" || gotFwdFor != "10.0.0.5" {
		t.Fatalf("unexpected headers: Host=%q X-Real-IP=%q X-Forwarded-For=%q", gotHost, gotRealIP, gotFwdFor)
	}
}

func TestCopyHeaders_ConnectionNominated(t *testing.T) {
	src := http.Header{
		"Connection":   []string{"X-Hop-Secret, Keep-Alive"},
		"X-Hop-Secret": []string{"drop"},
		"X-Keep":       []string{"stay"},
	}
	dest := make(http.Header)

	copyHeaders(src, dest)

	if dest.Get("Connection") != "" || dest.Get("X-Hop-Secret") != "" {
		t.Fatalf("expected Connection and nominated header stripped, got %v", dest)
	}
	if dest.Get("X-Keep") != "stay" {
		t.Fatalf("expected X-Keep preserved, got %q", dest.Get("X-Keep"))
	}
}

func TestForwardRequest_RedirectNotFollowed(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://example.com/next")
		w.WriteHeader(http.StatusFound)
	}))
	defer backend.Close()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/redir", nil)
	job := &request.RequestsJob{ID: "redir", Req: req, Writer: rec, Done: make(chan struct{})}

	forwardRequest(job, defaultClient, backend.URL+"/redir", configparser.ProxyHeader{})

	resp := rec.Result()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 Found, got %d", resp.StatusCode)
	}
	if resp.Header.Get("Location") != "http://example.com/next" {
		t.Fatalf("expected Location preserved, got %q", resp.Header.Get("Location"))
	}
}
