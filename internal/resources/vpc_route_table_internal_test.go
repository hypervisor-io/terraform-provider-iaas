package resources

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hypervisor-io/terraform-provider-iaas/client"
)

func routingSchema(t *testing.T, r resource.Resource) schema.Schema {
	t.Helper()
	var out resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &out)
	if out.Diagnostics.HasError() {
		t.Fatal(out.Diagnostics)
	}
	return out.Schema
}
func routingPlan(t *testing.T, s schema.Schema, m any) tfsdk.Plan {
	t.Helper()
	p := tfsdk.Plan{Schema: s}
	if d := p.Set(context.Background(), m); d.HasError() {
		t.Fatal(d)
	}
	return p
}
func routingState(t *testing.T, s schema.Schema, m any) tfsdk.State {
	t.Helper()
	p := routingPlan(t, s, m)
	return tfsdk.State{Schema: s, Raw: p.Raw}
}
func routingNullState(s schema.Schema) tfsdk.State {
	return tfsdk.State{Schema: s, Raw: tftypes.NewValue(s.Type().TerraformType(context.Background()), nil)}
}

func TestVPCRouteTableLifecycleAndImport(t *testing.T) {
	ctx := context.Background()
	name := "Application"
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		methods = append(methods, req.Method)
		switch req.Method {
		case "POST", "PATCH":
			var body map[string]any
			_ = json.NewDecoder(req.Body).Decode(&body)
			name, _ = body["name"].(string)
			if len(body) != 1 {
				t.Error(body)
			}
		case "DELETE":
			_, _ = w.Write([]byte(`{"success":true}`))
			return
		}
		if req.URL.Path != "/vpc/v/route-tables" && req.URL.Path != "/vpc/v/route-tables/t" {
			t.Error(req.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "route_table": map[string]any{"id": "t", "vpc_id": "v", "name": name, "is_main": false, "sync_state": "pending", "revision": 2, "routes": []any{}}})
	}))
	defer server.Close()
	r := &vpcRouteTableResource{client: client.New(server.URL, "test", time.Second, false)}
	s := routingSchema(t, r)
	plan := vpcRouteTableModel{ID: types.StringUnknown(), VPCID: types.StringValue("v"), Name: types.StringValue(name), IsMain: types.BoolUnknown(), SyncState: types.StringUnknown(), Revision: types.Int64Unknown()}
	created := resource.CreateResponse{State: routingNullState(s)}
	r.Create(ctx, resource.CreateRequest{Plan: routingPlan(t, s, plan)}, &created)
	if created.Diagnostics.HasError() {
		t.Fatal(created.Diagnostics)
	}
	var state vpcRouteTableModel
	if d := created.State.Get(ctx, &state); d.HasError() {
		t.Fatal(d)
	}
	if state.ID.ValueString() != "t" || state.Revision.ValueInt64() != 2 || state.SyncState.ValueString() != "pending" {
		t.Fatal(state)
	}
	state.Name = types.StringValue("Changed")
	updated := resource.UpdateResponse{State: created.State}
	r.Update(ctx, resource.UpdateRequest{Plan: routingPlan(t, s, state)}, &updated)
	if updated.Diagnostics.HasError() {
		t.Fatal(updated.Diagnostics)
	}
	read := resource.ReadResponse{State: updated.State}
	r.Read(ctx, resource.ReadRequest{State: updated.State}, &read)
	if read.Diagnostics.HasError() {
		t.Fatal(read.Diagnostics)
	}
	deleted := resource.DeleteResponse{}
	r.Delete(ctx, resource.DeleteRequest{State: read.State}, &deleted)
	if deleted.Diagnostics.HasError() {
		t.Fatal(deleted.Diagnostics)
	}
	if len(methods) != 4 {
		t.Fatal(methods)
	}
	imported := resource.ImportStateResponse{State: routingNullState(s)}
	r.ImportState(ctx, resource.ImportStateRequest{ID: "v/t"}, &imported)
	if imported.Diagnostics.HasError() {
		t.Fatal(imported.Diagnostics)
	}
}

func TestVPCRouteBlackholeRoundTripAndParentRead(t *testing.T) {
	ctx := context.Background()
	missing := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == "POST" {
			var body map[string]any
			_ = json.NewDecoder(req.Body).Decode(&body)
			if _, exists := body["target_id"]; exists {
				t.Fatal("blackhole target must be omitted")
			}
			_, _ = w.Write([]byte(`{"success":true,"route":{"id":"r","destination_cidr":"0.0.0.0/0","target_type":"blackhole","target_id":null}}`))
			return
		}
		if req.Method == "DELETE" {
			_, _ = w.Write([]byte(`{"success":true}`))
			return
		}
		routes := []any{}
		if !missing {
			routes = append(routes, map[string]any{"id": "r", "destination_cidr": "0.0.0.0/0", "target_type": "blackhole", "target_id": nil})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "route_table": map[string]any{"id": "t", "routes": routes}})
	}))
	defer server.Close()
	r := &vpcRouteResource{client: client.New(server.URL, "test", time.Second, false)}
	s := routingSchema(t, r)
	plan := vpcRouteModel{ID: types.StringUnknown(), VPCID: types.StringValue("v"), RouteTableID: types.StringValue("t"), DestinationCIDR: types.StringValue("0.0.0.0/0"), TargetType: types.StringValue("blackhole"), TargetID: types.StringNull()}
	created := resource.CreateResponse{State: routingNullState(s)}
	r.Create(ctx, resource.CreateRequest{Plan: routingPlan(t, s, plan)}, &created)
	if created.Diagnostics.HasError() {
		t.Fatal(created.Diagnostics)
	}
	var state vpcRouteModel
	_ = created.State.Get(ctx, &state)
	if !state.TargetID.IsNull() {
		t.Fatal("API null became empty string")
	}
	read := resource.ReadResponse{State: created.State}
	r.Read(ctx, resource.ReadRequest{State: created.State}, &read)
	if read.Diagnostics.HasError() {
		t.Fatal(read.Diagnostics)
	}
	deleted := resource.DeleteResponse{}
	r.Delete(ctx, resource.DeleteRequest{State: read.State}, &deleted)
	if deleted.Diagnostics.HasError() {
		t.Fatal(deleted.Diagnostics)
	}
	missing = true
	gone := resource.ReadResponse{State: read.State}
	r.Read(ctx, resource.ReadRequest{State: read.State}, &gone)
	if gone.Diagnostics.HasError() || !gone.State.Raw.IsNull() {
		t.Fatalf("state=%v diagnostics=%v", gone.State.Raw, gone.Diagnostics)
	}
}

func TestVPCRouteTableAssociationMainNullAndReassociation(t *testing.T) {
	ctx := context.Background()
	current := "main"
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		paths = append(paths, req.Method+" "+req.URL.Path)
		if req.Method == "GET" {
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "effective_routes": map[string]any{"subnet_id": "s", "route_table_id": current}})
			return
		}
		if req.Method == "PUT" && req.URL.Path == "/vpc/v/route-tables/custom/subnets/s" {
			current = "custom"
		}
		_, _ = w.Write([]byte(`{"success":true,"subnet":{"id":"s","route_table_id":null}}`))
	}))
	defer server.Close()
	r := &vpcRouteTableAssociationResource{client: client.New(server.URL, "test", time.Second, false)}
	s := routingSchema(t, r)
	plan := vpcRouteTableAssociationModel{ID: types.StringUnknown(), VPCID: types.StringValue("v"), SubnetID: types.StringValue("s"), RouteTableID: types.StringValue("main")}
	created := resource.CreateResponse{State: routingNullState(s)}
	r.Create(ctx, resource.CreateRequest{Plan: routingPlan(t, s, plan)}, &created)
	if created.Diagnostics.HasError() {
		t.Fatal(created.Diagnostics)
	}
	var state vpcRouteTableAssociationModel
	_ = created.State.Get(ctx, &state)
	if state.RouteTableID.ValueString() != "main" || state.ID.ValueString() != "v/s" {
		t.Fatal(state)
	}
	read := resource.ReadResponse{State: created.State}
	r.Read(ctx, resource.ReadRequest{State: created.State}, &read)
	if read.Diagnostics.HasError() {
		t.Fatal(read.Diagnostics)
	}
	state.RouteTableID = types.StringValue("custom")
	updated := resource.UpdateResponse{State: read.State}
	r.Update(ctx, resource.UpdateRequest{Plan: routingPlan(t, s, state)}, &updated)
	if updated.Diagnostics.HasError() {
		t.Fatal(updated.Diagnostics)
	}
	deleted := resource.DeleteResponse{}
	r.Delete(ctx, resource.DeleteRequest{State: updated.State}, &deleted)
	if deleted.Diagnostics.HasError() {
		t.Fatal(deleted.Diagnostics)
	}
	if paths[len(paths)-1] != "DELETE /vpc/v/subnet/s/route-table" {
		t.Fatal(paths)
	}
}

func TestVPCRoutingImportsAndComputedSyncFields(t *testing.T) {
	for _, tc := range []struct {
		r       resource.ResourceWithImportState
		valid   string
		invalid []string
	}{
		{&vpcRouteTableResource{}, "v/t", []string{"v", "v/t/x", "/t"}},
		{&vpcRouteResource{}, "v/t/r", []string{"v/t", "v//r", "v/t/r/x"}},
		{&vpcRouteTableAssociationResource{}, "v/s", []string{"v", "v/s/extra", "v/"}},
	} {
		s := routingSchema(t, tc.r)
		for _, id := range append(tc.invalid, tc.valid) {
			out := resource.ImportStateResponse{State: routingNullState(s)}
			tc.r.ImportState(context.Background(), resource.ImportStateRequest{ID: id}, &out)
			if out.Diagnostics.HasError() == (id == tc.valid) {
				t.Fatalf("id=%s diagnostics=%v", id, out.Diagnostics)
			}
		}
	}
	s := routingSchema(t, &vpcRouteTableResource{})
	for _, field := range []string{"sync_state", "revision"} {
		if !s.Attributes[field].IsComputed() {
			t.Fatal(field)
		}
	}
	if len(s.Attributes["sync_state"].(schema.StringAttribute).PlanModifiers) != 0 {
		t.Fatal("mutable sync state must not use prior state for unknown")
	}
}

func TestVPCRouteTargetValidation(t *testing.T) {
	r := &vpcRouteResource{}
	s := routingSchema(t, r)
	for _, tc := range []struct {
		kind   string
		target types.String
		bad    bool
	}{{"blackhole", types.StringNull(), false}, {"blackhole", types.StringValue("bad"), true}, {"natgw", types.StringNull(), true}, {"instance", types.StringValue("instance"), false}} {
		model := vpcRouteModel{ID: types.StringUnknown(), VPCID: types.StringValue("v"), RouteTableID: types.StringValue("t"), DestinationCIDR: types.StringValue("0.0.0.0/0"), TargetType: types.StringValue(tc.kind), TargetID: tc.target}
		p := routingPlan(t, s, model)
		out := resource.ValidateConfigResponse{}
		r.ValidateConfig(context.Background(), resource.ValidateConfigRequest{Config: tfsdk.Config{Schema: s, Raw: p.Raw}}, &out)
		if out.Diagnostics.HasError() != tc.bad {
			t.Fatalf("kind=%s target=%v diagnostics=%v", tc.kind, tc.target, out.Diagnostics)
		}
	}
}

func TestAccVPCRouteTable(t *testing.T) {
	t.Skip("Manual acceptance stub: requires an isolated capable VPC and an IP-locked token.")
}
func TestAccVPCRoute(t *testing.T) {
	t.Skip("Manual acceptance stub: requires a route table in an isolated capable VPC.")
}
func TestAccVPCRouteTableAssociation(t *testing.T) {
	t.Skip("Manual acceptance stub: requires an isolated subnet and route table.")
}
