package main

import (
	configparser "JerryCop/internal/configParser"
	"JerryCop/internal/protocol"
	request "JerryCop/internal/request"
	"JerryCop/internal/router"
	workers "JerryCop/internal/workers"
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
)

func main() {
	configPath := flag.String("config", "config/config.yaml", "path to config file")
	flag.Parse()

	// Step1: Load Config
	ProxySettings, err := configparser.LoadConfigFromPath(*configPath)

	if err != nil {
		fmt.Println("Error loading config:", err)
		os.Exit(1)
	}
	if err := ProxySettings.Validate(); err != nil {
		fmt.Println("Invalid config:", err)
		os.Exit(1)
	}

	// Step2: Create Dedicated Channels
	numShards := runtime.NumCPU()
	chanBuf := max(1, ProxySettings.MaxConcReq/numShards)
	shardedChans := make([]chan request.RequestsJob, numShards)
	for i := 0; i < numShards; i++ {
		shardedChans[i] = make(chan request.RequestsJob, chanBuf)
	}

	// Step3: Spawn Workers
	var workersWg sync.WaitGroup
	routerState := router.State{}.NewState(&ProxySettings)

	workersPerShard := max(1, ProxySettings.NumWorkers/numShards)
	for shardIdx := 0; shardIdx < numShards; shardIdx++ {
		for w := 0; w < workersPerShard; w++ {
			worker := &workers.Worker{Id: uuid.NewString(), State: &routerState}
			workersWg.Add(1)
			go worker.Start(&ProxySettings, shardedChans[shardIdx], &workersWg)
		}
	}

	// Step4: spawns Listener and listens to the incoming requests.
	Listener := protocol.NewHTTPListenerWithConfig(protocol.ListenerConfig{
		Addr:           ProxySettings.ProxyPort,
		MaxConcReq:     ProxySettings.MaxConcReq,
		TLSCert:        ProxySettings.TLSCert,
		TLSKey:         ProxySettings.TLSKey,
		RateLimitRPS:   ProxySettings.RateLimitRPS,
		RateLimitBurst: ProxySettings.RateLimitBurst,
	}, shardedChans)
	if Listener == nil {
		fmt.Printf("Error creating Listener for port %s\n", ProxySettings.ProxyPort)
		os.Exit(1)
	}

	done := make(chan os.Signal, 1)
	signal.Notify(done, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		if err := Listener.Listen(); err != nil && err != http.ErrServerClosed {
			fmt.Println("Listener error:", err)
		}
	}()

	fmt.Println("Blocking, press ctrl+c to continue...")
	<-done
	fmt.Println("Interrupted! Shutting down...")

	// Drain active HTTP handlers before closing shard channels so sends never panic.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = Listener.Shutdown(ctx)

	// Tell the workers threads to stop taking the requests.
	for _, ch := range shardedChans {
		close(ch)
	}
	// Wait till the worker threads are done with their workload.
	workersWg.Wait()

	fmt.Println("All workers finished. Exiting.")
}
