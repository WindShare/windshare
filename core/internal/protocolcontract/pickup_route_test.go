package protocolcontract

import (
	"encoding/json"
	"testing"

	"github.com/windshare/windshare/core/networkendpoint"
)

func pickupRoutes(t *testing.T) any {
	t.Helper()
	network := networkendpoint.PickupNetwork{
		Primary: "https://primary.example", Backup: "https://backup.example",
		Service: "https://api.example/v1/pairing",
	}
	type example struct {
		Frontend  string `json:"frontend"`
		Document  string `json:"document"`
		Service   string `json:"service"`
		Page      string `json:"page"`
		Discovery string `json:"discovery"`
	}
	const tenants = `{"version":1,"pairing":{"/":"/v2/pairing","/Team":"/edge/v2/pairing","/team":"/other/v2/pairing"}}`
	var cases []example
	add := func(frontend, document, service string) {
		route, err := network.Route(frontend)
		if err != nil {
			t.Fatal(frontend, err)
		}
		target, err := route.Resolve([]byte(document))
		if (service == "") != (err != nil) || target.BaseURL != service {
			t.Fatalf("route %q: got %q, %v, want %q", frontend, target.BaseURL, err, service)
		}
		cases = append(cases, example{frontend, document, service, route.PageURL, route.DiscoveryURL})
	}
	add("HTTPS://PRIMARY.example:443/", tenants, network.Service)
	add(network.Backup, "", network.Service)
	add(network.Primary+"/Team", tenants, network.Primary+"/edge/v2/pairing")
	add(network.Primary+":8443", tenants, network.Primary+":8443/v2/pairing")
	add("http://127.0.0.1:8383", tenants, "http://127.0.0.1:8383/v2/pairing")
	add("https://site.example/team/", tenants, "https://site.example/other/v2/pairing")
	add("https://site.example/other", tenants, "")
	add("https://site.example/取件%3bA", `{"pairing":{"/%E5%8F%96%E4%BB%B6%3BA":"/team%3BA/v2/pairing"}}`, "https://site.example/team%3BA/v2/pairing")
	for _, raw := range []string{`{}`, `{"Pairing":{"/":"/pair"}}`, `{"pairing":{"/":1}}`, `{"pairing":"/v2/pairing"}`} {
		add("https://site.example", raw, "")
	}
	for _, path := range []string{"https://foreign.example/pair", "//foreign.example/pair", "pair", "/mount/../pair", "/%2fabc", "/pair?route=one", "/pair#x", "/%70air"} {
		body, err := json.Marshal(map[string]any{"pairing": map[string]string{"/": path}})
		if err != nil {
			t.Fatal(err)
		}
		add("https://site.example", string(body), "")
	}
	rejected := []string{"http://site.example", "wss://site.example", "https://user@site.example", "https://site.example/%2E%2E", "https://site.example/a%2fb"}
	for _, frontend := range rejected {
		if _, err := network.Route(frontend); err == nil {
			t.Fatalf("invalid pickup frontend accepted: %q", frontend)
		}
	}
	return map[string]any{
		"name": "pickup-routes", "examples": cases, "rejected": rejected,
		"network": map[string]string{"link_host": network.Primary, "backup_entry": network.Backup, "pairing_url": network.Service},
	}
}
