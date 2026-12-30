package relaysetup

import (
	"net/http"
	"net/url"

	"github.com/windshare/windshare/connectivity/proxyroute"
)

const (
	problemProxy            ConnectionProblem = ConnectionProblem(proxyroute.Connection)
	problemProxyAuth        ConnectionProblem = ConnectionProblem(proxyroute.Authentication)
	problemProxyCertificate ConnectionProblem = ConnectionProblem(proxyroute.Certificate)
	problemProxyConfig      ConnectionProblem = ConnectionProblem(proxyroute.Configuration)
)

func (problem ConnectionProblem) IsProxy() bool {
	return problem == problemProxy || problem == problemProxyAuth || problem == problemProxyCertificate || problem == problemProxyConfig
}

func (network Network) proxyFor(req *http.Request) (*url.URL, error) {
	return proxyroute.Select(network.proxy, req)
}
