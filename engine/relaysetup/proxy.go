package relaysetup

import (
	"net/http"
	"net/url"

	"github.com/windshare/windshare/connectivity/proxyroute"
)

const (
	problemProxy       ConnectionProblem = ConnectionProblem(proxyroute.Connection)
	problemProxyAuth   ConnectionProblem = ConnectionProblem(proxyroute.Authentication)
	problemProxyConfig ConnectionProblem = ConnectionProblem(proxyroute.Configuration)
)

func (problem ConnectionProblem) IsProxy() bool {
	return problem == problemProxy || problem == problemProxyAuth || problem == problemProxyConfig
}

func (network Network) proxyFor(req *http.Request) (*url.URL, error) {
	return proxyroute.Select(network.proxy, req)
}
