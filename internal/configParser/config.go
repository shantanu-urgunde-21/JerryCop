package configparser

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"net/url"
	"os"
	"slices"

	"gopkg.in/yaml.v3"
)

// Although the config and stateTracker both deal with the servers,
// config only loads the data about the servers in memory
// While the stateTracker deals with the information
// tracking about the Connections and Servers at the runtime.

// Note: Based on the layout of config.yaml

// Proxy holds the proxy's runtime configuration and the configuration
// of all registered backend server groups.
type Proxy struct {
	ProxyPort      string                  `yaml:"ProxyPort"`
	NumWorkers     int                     `yaml:"NumWorkers"`
	MaxConcReq     int                     `yaml:"MaxConcReq"`
	DistAlgo       string                  `yaml:"DistAlgo"`
	TLSCert        string                  `yaml:"TLSCert"`
	TLSKey         string                  `yaml:"TLSKey"`
	RateLimitRPS   float64                 `yaml:"RateLimitRPS"`
	RateLimitBurst int                     `yaml:"RateLimitBurst"`
	Servers        map[string]ServerConfig `yaml:"Servers"`
	ServerConfig   []ServerConfig          `yaml:"ServerConfig"`
}

// ServerConfig defines a backend server group and its routing configuration.
type ServerConfig struct {
	ServerPorts   []string `yaml:"ServerPorts"`
	Names         []string `yaml:"Names"`
	ServerRouting Routings `yaml:"Routing"`
}

// Routings supports either a single Routing or a slice of Routings in YAML.
type Routings []Routing

func (r *Routings) UnmarshalYAML(value *yaml.Node) error {
	node := value
	if node.Kind == yaml.AliasNode && node.Alias != nil {
		node = node.Alias
	}
	switch node.Kind {
	case yaml.MappingNode:
		var single Routing
		if err := node.Decode(&single); err != nil {
			return err
		}
		*r = []Routing{single}
		return nil
	case yaml.SequenceNode:
		var multi []Routing
		if err := node.Decode(&multi); err != nil {
			return err
		}
		*r = multi
		return nil
	default:
		return fmt.Errorf("unexpected YAML node kind %d for Routing", node.Kind)
	}
}

// Routing defines the rules for matching incoming requests and forwarding
// them to backend servers.
type Routing struct {
	Prefix       string      `yaml:"Prefix"`
	ProxyPass    []string    `yaml:"ProxyPass"`
	ProxyHeaders ProxyHeader `yaml:"ProxyHeaders"`
}

type ProxyHeader struct {
	Host          string `yaml:"Host"`
	XRealIP       string `yaml:"XRealIP"`
	XForwardedFor string `yaml:"XForwardedFor"`
}

type configFile struct {
	Proxy struct {
		ProxyPort      string  `yaml:"ProxyPort"`
		NumWorkers     int     `yaml:"NumWorkers"`
		MaxConcReq     int     `yaml:"MaxConcReq"`
		DistAlgo       string  `yaml:"DistAlgo"`
		TLSCert        string  `yaml:"TLSCert"`
		TLSKey         string  `yaml:"TLSKey"`
		RateLimitRPS   float64 `yaml:"RateLimitRPS"`
		RateLimitBurst int     `yaml:"RateLimitBurst"`
	} `yaml:"Proxy"`
	Servers map[string]ServerConfig `yaml:"Servers"`
}

func LoadConfig() (Proxy, error) {
	return LoadConfigFromPath("config/config.yaml")
}

func LoadConfigFromPath(path string) (Proxy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return defaultProxy(), err
	}

	var rawConfig configFile
	if err := yaml.Unmarshal(data, &rawConfig); err != nil {
		return defaultProxy(), err
	}

	proxy := Proxy{
		ProxyPort:      rawConfig.Proxy.ProxyPort,
		NumWorkers:     rawConfig.Proxy.NumWorkers,
		MaxConcReq:     rawConfig.Proxy.MaxConcReq,
		DistAlgo:       rawConfig.Proxy.DistAlgo,
		TLSCert:        rawConfig.Proxy.TLSCert,
		TLSKey:         rawConfig.Proxy.TLSKey,
		RateLimitRPS:   rawConfig.Proxy.RateLimitRPS,
		RateLimitBurst: rawConfig.Proxy.RateLimitBurst,

		Servers: rawConfig.Servers,
	}

	for _, name := range slices.Sorted(maps.Keys(rawConfig.Servers)) {
		proxy.ServerConfig = append(proxy.ServerConfig, rawConfig.Servers[name])
	}

	return proxy, nil
}

// Validate checks that required fields and upstream URLs are valid before startup.
func (p *Proxy) Validate() error {
	if p == nil {
		return errors.New("proxy config is nil")
	}
	if p.ProxyPort == "" {
		return errors.New("ProxyPort must be non-empty")
	}
	if p.MaxConcReq <= 0 {
		return fmt.Errorf("MaxConcReq must be > 0, got %d", p.MaxConcReq)
	}
	if (p.TLSCert == "") != (p.TLSKey == "") {
		return errors.New("both TLSCert and TLSKey must be set together")
	}
	if math.IsNaN(p.RateLimitRPS) || math.IsInf(p.RateLimitRPS, 0) || p.RateLimitRPS < 0 {
		return fmt.Errorf("RateLimitRPS must be a finite number >= 0, got %v", p.RateLimitRPS)
	}
	if p.RateLimitBurst < 0 {
		return fmt.Errorf("RateLimitBurst must be >= 0, got %d", p.RateLimitBurst)
	}
	if p.RateLimitBurst > 0 && p.RateLimitRPS == 0 {
		return errors.New("RateLimitBurst requires RateLimitRPS > 0")
	}
	switch p.DistAlgo {
	case "ROUND_ROBIN", "RANDOM", "LEAST_CONNECTION", "LEAST_CONN":
	default:
		return fmt.Errorf("unsupported DistAlgo %q", p.DistAlgo)
	}

	routeCount := 0
	for i, srv := range p.ServerConfig {
		for j, route := range srv.ServerRouting {
			routeCount++
			if len(route.ProxyPass) == 0 {
				return fmt.Errorf("server[%d].routing[%d] (%q) has no ProxyPass upstreams", i, j, route.Prefix)
			}
			for _, rawURL := range route.ProxyPass {
				u, err := url.Parse(rawURL)
				if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
					return fmt.Errorf("invalid ProxyPass URL %q", rawURL)
				}
			}
		}
	}
	if routeCount == 0 {
		return errors.New("at least one routing rule is required")
	}
	return nil
}

func defaultProxy() Proxy {
	return Proxy{
		ProxyPort:  ":8080",
		NumWorkers: 10,
		MaxConcReq: 1000,
		DistAlgo:   "RANDOM",

		Servers:      make(map[string]ServerConfig),
		ServerConfig: []ServerConfig{},
	}
}
