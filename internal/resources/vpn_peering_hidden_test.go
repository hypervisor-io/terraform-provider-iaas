package resources_test

import (
	"net/http"
	"regexp"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"github.com/hypervisor-io/terraform-provider-iaas/internal/acctest"
)

// TestUnitVpnPeering_remoteHidden proves the far end of a peering becoming
// invisible to the token (the API answers remote_hidden:true with the remote
// fields null or neutral) changes nothing in state or plan, destroys nothing,
// and that an import of such a peering is refused.
func TestUnitVpnPeering_remoteHidden(t *testing.T) {
	ensureTFBinary(t)
	srv := acctest.NewMockServer(t)

	const (
		localGwID  = "11111111-1111-1111-1111-111111111111"
		remoteGwID = "22222222-2222-2222-2222-222222222222"
		peeringID  = "88888888-8888-8888-8888-888888888888"
		pubKey     = "cmVtb3RlZ2F0ZXdheXB1YmxpY2tleTEyMzQ1Njc4OTA9"
		endpoint   = "203.0.113.5:51820"
	)
	gwPath := "/vpn-gateway/" + localGwID
	var mu sync.Mutex
	hidden := false

	row := func() map[string]any {
		mu.Lock()
		h := hidden
		mu.Unlock()
		m := map[string]any{
			"id": peeringID, "vpn_gateway_id": localGwID, "type": "vpc_peering",
			"name": "vpc-peering-remotevpc", "public_key": pubKey, "tunnel_ip": "10.100.0.2",
			"allowed_ips": []any{"10.20.0.0/16", "10.100.1.0/24"}, "endpoint": endpoint,
			"remote_gateway_id": remoteGwID, "dns": nil, "keepalive": float64(25), "enabled": float64(1),
		}
		if h {
			m["remote_hidden"] = true
			m["remote_vpc_cidr"] = "10.20.0.0/16"
			m["name"] = "VPC peering"
			m["public_key"] = nil
			m["endpoint"] = nil
			m["remote_gateway_id"] = nil
			m["remote_gateway"] = nil
		}
		return m
	}
	srv.Handle("GET", gwPath, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "gateway": map[string]any{
			"id": localGwID, "status": "active", "peers": []any{row()},
		}})
	})
	srv.Handle("POST", gwPath+"/peering", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "peers": []any{row()}})
	})
	srv.Handle("DELETE", gwPath+"/peer/"+peeringID, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"success": true})
	})

	cfg := acctest.ProviderConfig(srv.Endpoint()) + `
resource "iaas_vpn_peering" "test" {
  vpn_gateway_id    = "` + localGwID + `"
  remote_gateway_id = "` + remoteGwID + `"
}
`
	setHidden := func(v bool) func() {
		return func() { mu.Lock(); hidden = v; mu.Unlock() }
	}
	keep := resource.ComposeAggregateTestCheckFunc(
		resource.TestCheckResourceAttr("iaas_vpn_peering.test", "remote_gateway_id", remoteGwID),
		resource.TestCheckResourceAttr("iaas_vpn_peering.test", "name", "vpc-peering-remotevpc"),
		resource.TestCheckResourceAttr("iaas_vpn_peering.test", "public_key", pubKey),
		resource.TestCheckResourceAttr("iaas_vpn_peering.test", "endpoint", endpoint),
		resource.TestCheckResourceAttr("iaas_vpn_peering.test", "allowed_ips.#", "2"),
	)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: keep},
			// Access lost: refresh and plan see no change (the harness fails a
			// step whose post-apply plan is not empty), values are kept.
			{PreConfig: setHidden(true), Config: cfg, Check: keep},
			// Import with a hidden far end is refused.
			{
				ResourceName:  "iaas_vpn_peering.test",
				ImportState:   true,
				ImportStateId: localGwID + "/" + peeringID,
				ExpectError:   regexp.MustCompile(`(?s)far end is hidden`),
			},
			// Access back: owner behaviour, still unchanged.
			{PreConfig: setHidden(false), Config: cfg, Check: keep},
		},
	})

	if n := len(srv.Requests("POST", gwPath+"/peering")); n != 1 {
		t.Errorf("POST peering count = %d; want exactly 1 (no replace after access loss)", n)
	}
	// The only DELETE is the final teardown, after the last step.
	if n := len(srv.Requests("DELETE", gwPath+"/peer/"+peeringID)); n != 1 {
		t.Errorf("DELETE count = %d; want exactly 1 (teardown only)", n)
	}
}

// TestUnitVpnPeering_createIntoHiddenRemote proves a create toward a far end
// the token cannot see fails with a clear message, not a crash.
func TestUnitVpnPeering_createIntoHiddenRemote(t *testing.T) {
	ensureTFBinary(t)
	srv := acctest.NewMockServer(t)
	const localGwID = "11111111-1111-1111-1111-111111111111"
	srv.Handle("POST", "/vpn-gateway/"+localGwID+"/peering", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "reason": "not_found", "message": "VPN gateway not found."})
	})
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{{
			Config: acctest.ProviderConfig(srv.Endpoint()) + `
resource "iaas_vpn_peering" "test" {
  vpn_gateway_id    = "` + localGwID + `"
  remote_gateway_id = "22222222-2222-2222-2222-222222222222"
}
`,
			ExpectError: regexp.MustCompile(`(?s)was not found\s+for this token.*Nothing was created`),
		}},
	})
}
