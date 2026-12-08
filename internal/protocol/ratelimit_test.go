package protocol

import (
	"JerryCop/internal/request"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestIPRateLimiter_BurstAndRefill(t *testing.T) {
	limiter := NewIPRateLimiter(2, 3)
	defer limiter.Stop()

	now := time.Unix(1000, 0)
	limiter.now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		allowed, wait := limiter.Allow("10.0.0.1")
		if !allowed || wait != 0 {
			t.Fatalf("request %d within burst: expected allowed=true, wait=0; got allowed=%v, wait=%v", i, allowed, wait)
		}
	}

	allowed, wait := limiter.Allow("10.0.0.1")
	if allowed {
		t.Fatal("expected request exceeding burst to be denied")
	}
	if wait <= 0 {
		t.Fatalf("expected positive retry-after wait, got %v", wait)
	}

	// Advance 500ms at 2 RPS -> 1 token refilled.
	now = now.Add(500 * time.Millisecond)
	allowed, wait = limiter.Allow("10.0.0.1")
	if !allowed || wait != 0 {
		t.Fatalf("expected refill to allow request, got allowed=%v, wait=%v", allowed, wait)
	}

	// Advance well past burst refill time -> should cap at burst (3).
	now = now.Add(10 * time.Second)
	for i := 0; i < 3; i++ {
		if ok, _ := limiter.Allow("10.0.0.1"); !ok {
			t.Fatalf("expected capped burst request %d to succeed", i)
		}
	}
	if ok, _ := limiter.Allow("10.0.0.1"); ok {
		t.Fatal("expected 4th request after capped refill to fail")
	}
}

func TestIPRateLimiter_PerIPIsolation(t *testing.T) {
	limiter := NewIPRateLimiter(1, 1)
	defer limiter.Stop()

	now := time.Unix(1000, 0)
	limiter.now = func() time.Time { return now }

	if ok, _ := limiter.Allow("192.0.2.1"); !ok {
		t.Fatal("expected first request for IP A to succeed")
	}
	if ok, _ := limiter.Allow("192.0.2.1"); ok {
		t.Fatal("expected second request for IP A to be limited")
	}
	if ok, _ := limiter.Allow("192.0.2.2"); !ok {
		t.Fatal("expected IP B to have independent bucket")
	}
}

func TestIPRateLimiter_Eviction(t *testing.T) {
	limiter := NewIPRateLimiter(5, 5)
	defer limiter.Stop()
	limiter.idleTTL = 10 * time.Second

	now := time.Unix(1000, 0)
	limiter.now = func() time.Time { return now }

	limiter.Allow("10.0.0.1")
	now = now.Add(6 * time.Second)
	limiter.Allow("10.0.0.2")

	// Advance so 10.0.0.1 is >10s idle (12s), while 10.0.0.2 is only 6s idle.
	now = now.Add(6 * time.Second)
	limiter.evictExpired()

	s1 := &limiter.shards[shardIndex("10.0.0.1")]
	s1.mu.Lock()
	_, hasIP1 := s1.buckets["10.0.0.1"]
	s1.mu.Unlock()

	s2 := &limiter.shards[shardIndex("10.0.0.2")]
	s2.mu.Lock()
	_, hasIP2 := s2.buckets["10.0.0.2"]
	s2.mu.Unlock()

	if hasIP1 {
		t.Fatal("expected expired entry 10.0.0.1 to be evicted")
	}
	if !hasIP2 {
		t.Fatal("expected active entry 10.0.0.2 to remain")
	}
}

func TestIPRateLimiter_Concurrent(t *testing.T) {
	limiter := NewIPRateLimiter(100, 20)
	defer limiter.Stop()

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		ip := "198.51.100." + strconv.Itoa(g%4)
		go func(addr string) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				limiter.Allow(addr)
			}
		}(ip)
	}
	wg.Wait()

	limiter.evictExpired()
	limiter.Stop()
	limiter.Stop()
}

func TestRateLimitMiddleware_HTTP429(t *testing.T) {
	ch := make(chan request.RequestsJob, 8)
	defer close(ch)
	startTestDrainWorker(ch)

	listener := NewHTTPListenerWithConfig(ListenerConfig{
		Addr:           "127.0.0.1:0",
		MaxConcReq:     10,
		RateLimitRPS:   1,
		RateLimitBurst: 2,
	}, []chan request.RequestsJob{ch})
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = listener.Shutdown(ctx)
	}()

	for i := 0; i < 2; i++ {
		req := httptest.NewRequest("GET", "/ok", nil)
		req.RemoteAddr = "203.0.113.10:12345"
		rec := httptest.NewRecorder()
		listener.Server.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("burst request %d: expected 200, got %d", i, rec.Code)
		}
	}

	reqLimited := httptest.NewRequest("GET", "/limited", nil)
	reqLimited.RemoteAddr = "203.0.113.10:54321"
	recLimited := httptest.NewRecorder()
	listener.Server.Handler.ServeHTTP(recLimited, reqLimited)
	if recLimited.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", recLimited.Code)
	}
	retryHeader := recLimited.Header().Get("Retry-After")
	secs, err := strconv.Atoi(retryHeader)
	if err != nil || secs < 1 {
		t.Fatalf("expected integer Retry-After >= 1, got %q (err=%v)", retryHeader, err)
	}

	reqOther := httptest.NewRequest("GET", "/ok", nil)
	reqOther.RemoteAddr = "203.0.113.20:1111"
	recOther := httptest.NewRecorder()
	listener.Server.Handler.ServeHTTP(recOther, reqOther)
	if recOther.Code != http.StatusOK {
		t.Fatalf("expected different IP to receive 200, got %d", recOther.Code)
	}
}
