package protocol

import (
	"JerryCop/internal/request"
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/gorilla/mux"
)

var reqCounter atomic.Uint64

// ListenerConfig configures an HTTPListener instance.
type ListenerConfig struct {
	Addr           string
	MaxConcReq     int
	TLSCert        string
	TLSKey         string
	RateLimitRPS   float64
	RateLimitBurst int
}

type HTTPListener struct {
	Server       *http.Server
	ShardedChans []chan request.RequestsJob
	TLSCert      string
	TLSKey       string
	rateLimiter  *IPRateLimiter
}

func NewHTTPListener(listenAddr string, MaxConcReq int, ShardedChans []chan request.RequestsJob) *HTTPListener {
	return NewHTTPListenerWithConfig(ListenerConfig{
		Addr:       listenAddr,
		MaxConcReq: MaxConcReq,
	}, ShardedChans)
}

func NewHTTPListenerWithConfig(cfg ListenerConfig, ShardedChans []chan request.RequestsJob) *HTTPListener {
	if len(ShardedChans) == 0 {
		return nil
	}

	mux := mux.NewRouter()

	listener := &HTTPListener{
		ShardedChans: ShardedChans,
		TLSCert:      cfg.TLSCert,
		TLSKey:       cfg.TLSKey,
	}

	mux.PathPrefix("/").HandlerFunc(listener.handleRequest)

	handler := limitMiddleware(cfg.MaxConcReq, mux)
	if cfg.RateLimitRPS > 0 {
		listener.rateLimiter = NewIPRateLimiter(cfg.RateLimitRPS, cfg.RateLimitBurst)
		handler = rateLimitMiddleware(listener.rateLimiter, handler)
	}

	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	protocols.SetUnencryptedHTTP2(true)

	listener.Server = &http.Server{
		Addr:         cfg.Addr,
		Handler:      handler,
		WriteTimeout: time.Second * 30,
		ReadTimeout:  time.Second * 10,
		IdleTimeout:  time.Minute,
		Protocols:    protocols,
		TLSConfig:    &tls.Config{MinVersion: tls.VersionTLS12},
	}

	return listener
}

func (s *HTTPListener) handleRequest(w http.ResponseWriter, r *http.Request) {
	done := make(chan struct{})

	id := reqCounter.Add(1)
	job := request.RequestsJob{
		ID:     strconv.FormatUint(id, 10),
		Req:    r,
		Writer: w,
		Done:   done,
	}

	shard := id % uint64(len(s.ShardedChans))
	s.ShardedChans[shard] <- job
	<-done
}

func limitMiddleware(maxConcurrent int, next http.Handler) http.Handler {
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}
	// A buffered channel acts as an semaphore
	semaphore := make(chan struct{}, maxConcurrent)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Acquire a slot. If full, wait unless the client disconnects first.
		select {
		case semaphore <- struct{}{}:
		case <-r.Context().Done():
			return
		}

		// Ensure the slot is released when the request finishes
		defer func() { <-semaphore }()

		next.ServeHTTP(w, r)
	})
}

func (s *HTTPListener) Listen() error {
	if (s.TLSCert == "") != (s.TLSKey == "") {
		return errors.New("both TLSCert and TLSKey must be set together")
	}
	if s.TLSCert != "" {
		return s.Server.ListenAndServeTLS(s.TLSCert, s.TLSKey)
	}
	return s.Server.ListenAndServe()
}

func (s *HTTPListener) Shutdown(ctx context.Context) error {
	if s.rateLimiter != nil {
		s.rateLimiter.Stop()
	}
	return s.Server.Shutdown(ctx)
}
