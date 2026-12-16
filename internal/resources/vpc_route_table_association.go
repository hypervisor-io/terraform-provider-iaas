package resources

import (
	"context"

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
	_ resource.Resource                = &vpcRouteTableAssociationResource{}
	_ resource.ResourceWithConfigure   = &vpcRouteTableAssociationResource{}
	_ resource.ResourceWithImportState = &vpcRouteTableAssociationResource{}
)

type vpcRouteTableAssociationResource struct{ client *client.Client }
type vpcRouteTableAssociationModel struct {
	ID           types.String `tfsdk:"id"`
	VPCID        types.String `tfsdk:"vpc_id"`
	SubnetID     types.String `tfsdk:"subnet_id"`
	RouteTableID types.String `tfsdk:"route_table_id"`
}

func NewVPCRouteTableAssociationResource() resource.Resource {
	return &vpcRouteTableAssociationResource{}
}
func (r *vpcRouteTableAssociationResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_vpc_route_table_association"
}
func (r *vpcRouteTableAssociationResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{Description: "Associates a subnet with a VPC route table. Removing this resource restores main-table inheritance. Leave route_table_id unset on the subnet resource when using this resource.", Attributes: map[string]schema.Attribute{
		"id":             schema.StringAttribute{Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
		"vpc_id":         vpcRoutingParentAttribute("UUID of the parent VPC."),
		"subnet_id":      vpcRoutingParentAttribute("UUID of the associated subnet."),
		"route_table_id": schema.StringAttribute{Required: true, Description: "UUID of the selected table, including the main table UUID when desired.", Validators: []validator.String{stringvalidator.LengthAtLeast(1)}},
	}}
}
func (r *vpcRouteTableAssociationResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData != nil {
		r.client = vpcRoutingConfigure(req, resp)
	}
}
func (r *vpcRouteTableAssociationResource) associate(ctx context.Context, model vpcRouteTableAssociationModel) (vpcRouteTableAssociationModel, error) {
	_, err := r.client.AssociateVPCRouteTable(ctx, model.VPCID.ValueString(), model.RouteTableID.ValueString(), model.SubnetID.ValueString())
	if err != nil {
		return model, err
	}
	model.ID = types.StringValue(model.VPCID.ValueString() + "/" + model.SubnetID.ValueString())
	// The main table is normalized to null in the subnet row; the requested UUID
	// still identifies its effective table. Read resolves it through effective-routes.
	return model, nil
}
func (r *vpcRouteTableAssociationResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan vpcRouteTableAssociationModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	state, err := r.associate(ctx, plan)
	if err != nil {
		resp.Diagnostics.Append(diagFromErr("Error associating VPC route table", err))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}
func (r *vpcRouteTableAssociationResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan vpcRouteTableAssociationModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	state, err := r.associate(ctx, plan)
	if err != nil {
		resp.Diagnostics.Append(diagFromErr("Error associating VPC route table", err))
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}
func (r *vpcRouteTableAssociationResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state vpcRouteTableAssociationModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	obj, err := r.client.GetVPCEffectiveRoutes(ctx, state.VPCID.ValueString(), state.SubnetID.ValueString())
	if err != nil {
		if client.IsNotFound(err) {
			// Effective routing can be missing while the subnet still exists (for
			// example a dangling table reference). Confirm the actual child is gone.
			_, subnetErr := r.client.GetVPCSubnet(ctx, state.VPCID.ValueString(), state.SubnetID.ValueString())
			if client.IsNotFound(subnetErr) {
				resp.State.RemoveResource(ctx)
				return
			}
			if subnetErr != nil {
				resp.Diagnostics.Append(diagFromErr("Error verifying VPC route table association", subnetErr))
				return
			}
		}
		resp.Diagnostics.Append(diagFromErr("Error reading VPC route table association", err))
		return
	}
	tableID, ok := obj["route_table_id"].(string)
	if !ok || tableID == "" {
		resp.Diagnostics.AddError("Missing effective route table", "The API returned no effective route_table_id.")
		return
	}
	state.RouteTableID = types.StringValue(tableID)
	state.ID = types.StringValue(state.VPCID.ValueString() + "/" + state.SubnetID.ValueString())
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}
func (r *vpcRouteTableAssociationResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state vpcRouteTableAssociationModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	_, err := r.client.DisassociateVPCRouteTable(ctx, state.VPCID.ValueString(), state.SubnetID.ValueString())
	if err == nil {
		return
	}
	if client.IsNotFound(err) {
		// A hidden or deleted target in the main table also yields 404 before
		// clearing the association. Verify completion against the subnet itself.
		subnet, subnetErr := r.client.GetVPCSubnet(ctx, state.VPCID.ValueString(), state.SubnetID.ValueString())
		if client.IsNotFound(subnetErr) {
			return
		}
		if subnetErr != nil {
			resp.Diagnostics.Append(diagFromErr("Error verifying VPC route table disassociation", subnetErr))
			return
		}
		if table, present := subnet["route_table_id"]; present && table == nil {
			return
		}
	}
	resp.Diagnostics.Append(diagFromErr("Error disassociating VPC route table", err))
}
func (r *vpcRouteTableAssociationResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts, ok := vpcRoutingImportParts(req.ID, 2)
	if !ok {
		resp.Diagnostics.AddError("Invalid Import ID", "Expected vpc_id/subnet_id.")
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("vpc_id"), parts[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("subnet_id"), parts[1])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}
