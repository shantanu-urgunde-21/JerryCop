package router

import (
	configparser "JerryCop/internal/configParser"
	"JerryCop/internal/request"
	"errors"
	"math"
	"math/rand/v2"
)

// note to self: will add ip-hash based and weighted round robin in future

func pickRandom(routing *configparser.Routing) string {
	return routing.ProxyPass[rand.IntN(len(routing.ProxyPass))]
}

func pickRoundRobin(routing *configparser.Routing, state *State) string {
	upstreams := routing.ProxyPass
	if state != nil && state.RoundRobinIndex != nil && state.RoundRobinIndex[routing.Prefix] != nil {
		idx := state.RoundRobinIndex[routing.Prefix].Add(1) - 1
		return upstreams[idx%uint64(len(upstreams))]
	}
	return upstreams[0]
}

func pickLeastConn(routing *configparser.Routing, state *State) (string, func()) {
	upstreams := routing.ProxyPass
	chosenUpstream := upstreams[0]

	if state != nil && state.NumOfConns != nil && len(upstreams) > 1 {
		var minConns int64 = math.MaxInt64
		for _, u := range upstreams {
			if counter := state.NumOfConns[u]; counter != nil {
				if c := counter.Load(); c < minConns {
					minConns = c
					chosenUpstream = u
				}
			}
		}
	}

	var release func()
	if state != nil && state.NumOfConns != nil {
		if counter := state.NumOfConns[chosenUpstream]; counter != nil {
			counter.Add(1)
			release = func() { counter.Add(-1) }
		}
	}

	return chosenUpstream, release
}

func Resolve(job *request.RequestsJob, proxySettings *configparser.Proxy, state ...*State) (string, configparser.ProxyHeader, func(), error) {
	var s *State
	if len(state) > 0 {
		s = state[0]
	}

	routing, found := FindMatchingServer(job.Req.URL.Path, proxySettings.ServerConfig)
	if !found || len(routing.ProxyPass) == 0 {
		return "", configparser.ProxyHeader{}, nil, errors.New("no matching upstream server found for path")
	}

	var chosenUpstream string
	var release func()
	switch proxySettings.DistAlgo {
	case "RANDOM":
		chosenUpstream = pickRandom(routing)
	case "ROUND_ROBIN":
		chosenUpstream = pickRoundRobin(routing, s)
	case "LEAST_CONNECTION", "LEAST_CONN":
		chosenUpstream, release = pickLeastConn(routing, s)
	default:
		return "", configparser.ProxyHeader{}, nil, errors.New("could not get path.")
	}

	targetURL, err := BuildTargetURL(chosenUpstream, job.Req.URL.Path, job.Req.URL.RawQuery)
	if err != nil {
		if release != nil {
			release()
		}
		return "", configparser.ProxyHeader{}, nil, err
	}
	return targetURL, routing.ProxyHeaders, release, nil
}

func GetPath(job *request.RequestsJob, proxySettings *configparser.Proxy, state ...*State) (string, error) {
	targetURL, _, _, err := Resolve(job, proxySettings, state...)
	return targetURL, err
}
