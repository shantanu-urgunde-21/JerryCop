package protocol

import (
	"math"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	numLimiterShards       = 64
	defaultIdleTTL         = 3 * time.Minute
	defaultCleanupInterval = time.Minute
)

type ipBucket struct {
	tokens float64
	last   time.Time
}

type limiterShard struct {
	mu      sync.Mutex
	buckets map[string]*ipBucket
}

// IPRateLimiter enforces a per-IP token bucket rate limit across sharded maps.
type IPRateLimiter struct {
	rps      float64
	burst    float64
	idleTTL  time.Duration
	shards   [numLimiterShards]limiterShard
	now      func() time.Time
	stopCh   chan struct{}
	stopOnce sync.Once
}

func NewIPRateLimiter(rps float64, burst int) *IPRateLimiter {
	if burst <= 0 {
		burst = max(1, int(math.Ceil(rps)))
	}

	l := &IPRateLimiter{
		rps:     rps,
		burst:   float64(burst),
		idleTTL: defaultIdleTTL,
		now:     time.Now,
		stopCh:  make(chan struct{}),
	}
	for i := range l.shards {
		l.shards[i].buckets = make(map[string]*ipBucket)
	}

	go l.cleanupLoop(defaultCleanupInterval)
	return l
}

func shardIndex(ip string) uint32 {
	const (
		offset32 = 2166136261
		prime32  = 16777619
	)
	var h uint32 = offset32
	for i := 0; i < len(ip); i++ {
		h ^= uint32(ip[i])
		h *= prime32
	}
	return h % numLimiterShards
}

// Allow consumes one token for ip if available, or returns the wait time until
// one token becomes available.
func (l *IPRateLimiter) Allow(ip string) (bool, time.Duration) {
	now := l.now()
	shard := &l.shards[shardIndex(ip)]

	shard.mu.Lock()
	defer shard.mu.Unlock()

	b, ok := shard.buckets[ip]
	if !ok {
		b = &ipBucket{
			tokens: l.burst,
			last:   now,
		}
		shard.buckets[ip] = b
	} else {
		elapsed := now.Sub(b.last)
		if elapsed < 0 {
			elapsed = 0
		}
		b.tokens = min(l.burst, b.tokens+elapsed.Seconds()*l.rps)
		b.last = now
	}

	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		return true, 0
	}

	wait := time.Duration(math.Ceil(((1.0 - b.tokens) / l.rps) * float64(time.Second)))
	return false, wait
}

func (l *IPRateLimiter) cleanupLoop(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			l.evictExpired()
		case <-l.stopCh:
			return
		}
	}
}

func (l *IPRateLimiter) evictExpired() {
	now := l.now()
	for i := range l.shards {
		shard := &l.shards[i]
		shard.mu.Lock()
		for ip, b := range shard.buckets {
			if now.Sub(b.last) > l.idleTTL {
				delete(shard.buckets, ip)
			}
		}
		shard.mu.Unlock()
	}
}

// Stop terminates the background eviction goroutine. It is safe to call multiple times.
func (l *IPRateLimiter) Stop() {
	l.stopOnce.Do(func() {
		close(l.stopCh)
	})
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

func rateLimitMiddleware(limiter *IPRateLimiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowed, retryAfter := limiter.Allow(clientIP(r))
		if !allowed {
			secs := max(1, int(math.Ceil(retryAfter.Seconds())))
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			http.Error(w, http.StatusText(http.StatusTooManyRequests), http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}
