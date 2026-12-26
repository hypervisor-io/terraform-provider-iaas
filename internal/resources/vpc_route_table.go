package resources

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hypervisor-io/terraform-provider-iaas/client"
)

var (
	_ resource.Resource                = &vpcRouteTableResource{}
	_ resource.ResourceWithConfigure   = &vpcRouteTableResource{}
	_ resource.ResourceWithImportState = &vpcRouteTableResource{}
)

type vpcRouteTableResource struct{ client *client.Client }
type vpcRouteTableModel struct {
	ID        types.String `tfsdk:"id"`
	VPCID     types.String `tfsdk:"vpc_id"`
	Name      types.String `tfsdk:"name"`
	IsMain    types.Bool   `tfsdk:"is_main"`
	Available types.Bool   `tfsdk:"available"`
	SyncState types.String `tfsdk:"sync_state"`
	Revision  types.Int64  `tfsdk:"revision"`
}

func NewVPCRouteTableResource() resource.Resource { return &vpcRouteTableResource{} }
func (r *vpcRouteTableResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_vpc_route_table"
}
func (r *vpcRouteTableResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{Description: "Manages an unbilled IPv4 route table inside a VPC. Changes commit immediately and apply asynchronously. Local and VPN routes retain priority. The VPC main table can be imported but cannot be deleted.", Attributes: map[string]schema.Attribute{
		"id":         schema.StringAttribute{Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
		"vpc_id":     vpcRoutingParentAttribute("UUID of the parent VPC."),
		"name":       schema.StringAttribute{Required: true, Validators: []validator.String{stringvalidator.LengthBetween(1, 100)}, Description: "Route table name."},
		"available":  schema.BoolAttribute{Computed: true, Description: "Whether routing writes are currently eligible. Reads remain available during capability loss."},
		"is_main":    schema.BoolAttribute{Computed: true, Description: "Whether this is the VPC main route table."},
		"sync_state": schema.StringAttribute{Computed: true, Description: "Application state for this revision: pending, applied or failed."},
		"revision":   schema.Int64Attribute{Computed: true, Description: "Desired table revision."},
	}}
}
func vpcRoutingParentAttribute(description string) schema.StringAttribute {
	return schema.StringAttribute{Required: true, Description: description, Validators: []validator.String{stringvalidator.LengthAtLeast(1)}, PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}}
}
func vpcRoutingConfigure(req resource.ConfigureRequest, resp *resource.ConfigureResponse) *client.Client {
	if req.ProviderData == nil {
		return nil
	}
	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected Provider Data Type", fmt.Sprintf("Expected *client.Client, got %T", req.ProviderData))
		return nil
	}
	return c
}
func (r *vpcRouteTableResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData != nil {
		r.client = vpcRoutingConfigure(req, resp)
	}
}
func (r *vpcRouteTableResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan vpcRouteTableModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	obj, err := r.client.CreateVPCRouteTable(ctx, plan.VPCID.ValueString(), map[string]any{"name": plan.Name.ValueString()})
	if err != nil {
		resp.Diagnostics.Append(diagFromErr("Error creating VPC route table", err))
		return
	}
	if id, ok := obj["id"].(string); !ok || id == "" {
		resp.Diagnostics.AddError("Missing route table ID", "The API committed no identifiable route table. Import the table if creation succeeded.")
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, vpcRouteTableState(obj, plan))...)
}
func (r *vpcRouteTableResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state vpcRouteTableModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	obj, err := r.client.GetVPCRouteTable(ctx, state.VPCID.ValueString(), state.ID.ValueString())
	if err != nil {
		if client.IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.Append(diagFromErr("Error reading VPC route table", err))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, vpcRouteTableState(obj, state))...)
}
func (r *vpcRouteTableResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan vpcRouteTableModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	obj, err := r.client.UpdateVPCRouteTable(ctx, plan.VPCID.ValueString(), plan.ID.ValueString(), map[string]any{"name": plan.Name.ValueString()})
	if err != nil {
		resp.Diagnostics.Append(diagFromErr("Error updating VPC route table", err))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, vpcRouteTableState(obj, plan))...)
}
func (r *vpcRouteTableResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state vpcRouteTableModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.DeleteVPCRouteTable(ctx, state.VPCID.ValueString(), state.ID.ValueString()); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.Append(diagFromErr("Error deleting VPC route table", err))
	}
}
func vpcRouteTableState(obj map[string]any, prior vpcRouteTableModel) vpcRouteTableModel {
	main, _ := obj["is_main"].(bool)
	available := types.BoolNull()
	if value, ok := obj["available"].(bool); ok {
		available = types.BoolValue(value)
	}
	return vpcRouteTableModel{ID: stringFromAPI(obj, "id", prior.ID), VPCID: prior.VPCID, Name: stringFromAPI(obj, "name", prior.Name), IsMain: types.BoolValue(main), Available: available, SyncState: stringFromAPI(obj, "sync_state", types.StringNull()), Revision: int64FromAPI(obj, "revision", types.Int64Null())}
}
func (r *vpcRouteTableResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts, ok := vpcRoutingImportParts(req.ID, 2)
	if !ok {
		resp.Diagnostics.AddError("Invalid Import ID", "Expected vpc_id/route_table_id.")
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("vpc_id"), parts[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), parts[1])...)
}
func vpcRoutingImportParts(id string, count int) ([]string, bool) {
	parts := strings.Split(id, "/")
	if len(parts) != count {
		return nil, false
	}
	for _, part := range parts {
		if strings.TrimSpace(part) == "" || part != strings.TrimSpace(part) || part == "." || part == ".." || strings.ContainsAny(part, "\\?#%") {
			return nil, false
		}
	}
	return parts, true
}
