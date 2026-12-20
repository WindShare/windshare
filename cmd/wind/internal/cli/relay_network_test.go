package cli

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relaysetup"
)

func newRelayTestApp(t *testing.T, client *http.Client) (*App, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
	var stdout, stderr bytes.Buffer
	setup := relaysetup.Dependencies{Store: relaysetup.FileStore{Settings: store}}
	if client != nil {
		setup.Network = relayTestNetwork(client)
	}
	app := &App{Stdout: &stdout, Stderr: &stderr, engineConfig: engine.Config{RelaySetup: setup}}
	t.Cleanup(app.closeTerminalOutput)
	return app, &stdout, &stderr
}

func relayTestNetwork(client *http.Client) relaysetup.Network {
	return relaysetup.NewNetwork(client.Transport.(*http.Transport))
}

func failingRelayNetwork(err error) relaysetup.Network {
	return relaysetup.NewNetwork(&http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, err },
	})
}

// Tunnel only the expected test authority to the local fixture. Discovery
// stays direct, so using the wrong selector cannot accidentally pass.
func consoleTestProxy(t *testing.T, target string) (*url.URL, *atomic.Int32) {
	t.Helper()
	var connects atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodConnect || req.Host != "example.com:443" {
			t.Errorf("unexpected tunnel request: %s %s", req.Method, req.Host)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		connects.Add(1)
		upstream, err := net.Dial("tcp", target)
		if err != nil {
			t.Error(err)
			return
		}
		defer upstream.Close()
		client, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer client.Close()
		if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			t.Error(err)
			return
		}
		go io.Copy(upstream, client)
		_, _ = io.Copy(client, upstream)
	}))
	t.Cleanup(server.Close)
	proxy, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return proxy, &connects
}
