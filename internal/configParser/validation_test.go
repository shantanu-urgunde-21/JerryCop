package configparser

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadConfigFromPath_TLSAndRateLimit(t *testing.T) {
	yamlData := `Proxy:
  ProxyPort: ":8443"
  NumWorkers: 4
  MaxConcReq: 100
  DistAlgo: ROUND_ROBIN
  TLSCert: cert.pem
  TLSKey: key.pem
  RateLimitRPS: 25.5
  RateLimitBurst: 50
Servers:
  S1:
    ServerPorts: ["8001"]
    Names: ["s1"]
    Routing:
      Prefix: /
      ProxyPass:
        - http://127.0.0.1:8001
`
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(yamlData), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := LoadConfigFromPath(path)
	if err != nil {
		t.Fatalf("LoadConfigFromPath: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if cfg.TLSCert != "cert.pem" || cfg.TLSKey != "key.pem" {
		t.Fatalf("unexpected TLS fields: %q / %q", cfg.TLSCert, cfg.TLSKey)
	}
	if cfg.RateLimitRPS != 25.5 || cfg.RateLimitBurst != 50 {
		t.Fatalf("unexpected rate limit fields: %v / %d", cfg.RateLimitRPS, cfg.RateLimitBurst)
	}
}

func baseValidProxy() Proxy {
	return Proxy{
		ProxyPort:  ":8080",
		NumWorkers: 2,
		MaxConcReq: 10,
		DistAlgo:   "ROUND_ROBIN",
		ServerConfig: []ServerConfig{
			{
				ServerRouting: Routings{
					{
						Prefix:    "/",
						ProxyPass: []string{"http://127.0.0.1:8001"},
					},
				},
			},
		},
	}
}

func TestProxyValidate_TLSAndRateLimit(t *testing.T) {
	valid := baseValidProxy()
	if err := valid.Validate(); err != nil {
		t.Fatalf("expected valid baseline config, got %v", err)
	}

	withTLSAndRL := baseValidProxy()
	withTLSAndRL.TLSCert = "cert.pem"
	withTLSAndRL.TLSKey = "key.pem"
	withTLSAndRL.RateLimitRPS = 10
	withTLSAndRL.RateLimitBurst = 20
	if err := withTLSAndRL.Validate(); err != nil {
		t.Fatalf("expected valid TLS + rate limit config, got %v", err)
	}

	cases := []struct {
		name  string
		mut   func(*Proxy)
	}{
		{"cert without key", func(p *Proxy) { p.TLSCert = "cert.pem" }},
		{"key without cert", func(p *Proxy) { p.TLSKey = "key.pem" }},
		{"negative RPS", func(p *Proxy) { p.RateLimitRPS = -1 }},
		{"NaN RPS", func(p *Proxy) { p.RateLimitRPS = math.NaN() }},
		{"Inf RPS", func(p *Proxy) { p.RateLimitRPS = math.Inf(1) }},
		{"negative burst", func(p *Proxy) { p.RateLimitRPS = 5; p.RateLimitBurst = -1 }},
		{"burst without RPS", func(p *Proxy) { p.RateLimitBurst = 5 }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := baseValidProxy()
			tc.mut(&p)
			if err := p.Validate(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}
