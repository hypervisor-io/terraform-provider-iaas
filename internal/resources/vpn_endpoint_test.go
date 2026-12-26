package resources

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestVPNGatewayEndpoint(t *testing.T) {
	obj := map[string]any{"instance": map[string]any{"primary_public_ip": map[string]any{"ip": "203.0.113.6"}}}
	prior := types.StringValue("203.0.113.4")
	if got := vpnGatewayPublicIP(obj, prior); got.ValueString() != "203.0.113.6" {
		t.Errorf("legacy address = %v", got)
	}
	obj["public_ip"] = "203.0.113.9"
	if got := vpnGatewayPublicIP(obj, prior); got.ValueString() != "203.0.113.9" {
		t.Errorf("current address = %v", got)
	}
	obj["public_ip"] = nil
	if got := vpnGatewayPublicIP(obj, prior); !got.IsNull() {
		t.Errorf("removed address stayed in state: %v", got)
	}
}
