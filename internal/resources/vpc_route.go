package resources

import (
	"context"
	"net/netip"
	"regexp"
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
	"github.com/hypervisor-io/terraform-provider-iaas/internal/validators"
)

var (
	_ resource.Resource                   = &vpcRouteResource{}
	_ resource.ResourceWithConfigure      = &vpcRouteResource{}
	_ resource.ResourceWithImportState    = &vpcRouteResource{}
	_ resource.ResourceWithValidateConfig = &vpcRouteResource{}
)

type vpcRouteResource struct{ client *client.Client }
type vpcRouteModel struct {
	ID              types.String `tfsdk:"id"`
	VPCID           types.String `tfsdk:"vpc_id"`
	RouteTableID    types.String `tfsdk:"route_table_id"`
	DestinationCIDR types.String `tfsdk:"destination_cidr"`
	TargetType      types.String `tfsdk:"target_type"`
	TargetID        types.String `tfsdk:"target_id"`
}

func NewVPCRouteResource() resource.Resource { return &vpcRouteResource{} }
func (r *vpcRouteResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_vpc_route"
}
func (r *vpcRouteResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{Description: "Manages an IPv4 route in a VPC route table. Routes are replaced when changed. Custom routes cannot override local or VPN managed destinations. An instance target requires source check disabled on its VPC interface; upload attribution can then shift to another instance in the same VPC.", Attributes: map[string]schema.Attribute{
		"id":               schema.StringAttribute{Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
		"vpc_id":           vpcRoutingParentAttribute("UUID of the parent VPC."),
		"route_table_id":   vpcRoutingParentAttribute("UUID of the parent route table."),
		"destination_cidr": schema.StringAttribute{Required: true, Description: "IPv4 destination network, including 0.0.0.0/0.", Validators: []validator.String{validators.IPv4CIDR()}, PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}},
		"target_type":      schema.StringAttribute{Required: true, Validators: []validator.String{stringvalidator.OneOf("natgw", "vpn", "instance", "blackhole")}, PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}},
		"target_id":        schema.StringAttribute{Optional: true, Description: "Viewable target UUID in this VPC; null or omitted for blackhole.", PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}},
	}}
}
func (r *vpcRouteResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config vpcRouteModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !config.DestinationCIDR.IsUnknown() && !config.DestinationCIDR.IsNull() {
		value := config.DestinationCIDR.ValueString()
		prefix, err := netip.ParsePrefix(value)
		if err != nil || !prefix.Addr().Is4() || prefix.Masked().String() != value {
			resp.Diagnostics.AddAttributeError(path.Root("destination_cidr"), "Invalid destination", "Use a canonical IPv4 network without host bits, including 0.0.0.0/0.")
		}
	}
	if config.TargetType.IsUnknown() {
		return
	}
	if config.TargetType.ValueString() == "blackhole" {
		if !config.TargetID.IsNull() && !config.TargetID.IsUnknown() {
			resp.Diagnostics.AddAttributeError(path.Root("target_id"), "Unexpected target", "A blackhole route has no target_id.")
		}
	} else if !config.TargetType.IsNull() && !config.TargetID.IsUnknown() && (config.TargetID.IsNull() || strings.TrimSpace(config.TargetID.ValueString()) == "") {
		resp.Diagnostics.AddAttributeError(path.Root("target_id"), "Missing target", "A natgw, vpn or instance route requires target_id.")
	}
	if !config.TargetType.IsNull() {
		switch config.TargetType.ValueString() {
		case "blackhole", "natgw", "vpn", "instance":
		default:
			resp.Diagnostics.AddAttributeError(path.Root("target_type"), "Invalid target type", "Use natgw, vpn, instance or blackhole.")
		}
	}
}
func (r *vpcRouteResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData != nil {
		r.client = vpcRoutingConfigure(req, resp)
	}
}
func (r *vpcRouteResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan vpcRouteModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	body := map[string]any{"destination_cidr": plan.DestinationCIDR.ValueString(), "target_type": plan.TargetType.ValueString()}
	if plan.TargetType.ValueString() != "blackhole" {
		body["target_id"] = plan.TargetID.ValueString()
	}
	obj, err := r.client.CreateVPCRoute(ctx, plan.VPCID.ValueString(), plan.RouteTableID.ValueString(), body)
	if err != nil {
		resp.Diagnostics.Append(diagFromErr("Error creating VPC route", err))
		return
	}
	if id, ok := obj["id"].(string); !ok || id == "" {
		resp.Diagnostics.AddError("Missing route ID", "The API returned no route ID. Import the route if creation succeeded.")
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, vpcRouteState(obj, plan))...)
}
func (r *vpcRouteResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state vpcRouteModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	obj, err := r.client.GetVPCRoute(ctx, state.VPCID.ValueString(), state.RouteTableID.ValueString(), state.ID.ValueString())
	if err != nil {
		if client.IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.Append(diagFromErr("Error reading VPC route", err))
		return
	}
	// Null covers deleted or invalid targets as well as visibility loss.
	// Without a reason from the API, retain state and make the ambiguity visible.
	kind := stringFromAPI(obj, "target_type", state.TargetType).ValueString()
	target, present := obj["target_id"]
	targetID, identifiable := target.(string)
	if kind != "blackhole" && present && target == nil {
		if !vpcRouteHasUsablePriorState(state) {
			resp.Diagnostics.AddError("VPC route target is unavailable", "The API returned a null target and there is no complete prior route state to retain. Import or refresh cannot safely continue without a known destination, target type and target ID. Check the target and restore view permission if needed, then retry; the existing IDs have been retained.")
			return
		}
		resp.Diagnostics.AddWarning("VPC route target drift cannot be resolved", "The API returned a null target for this non-blackhole route. Its target may have been deleted, become invalid (including source check being re-enabled), or become hidden by view permissions. The prior route state has been retained so planning can continue without inferring deletion or replacement. Check the target and its permissions, then explicitly change or remove the route if needed.")
		return
	}
	if kind != "blackhole" && (!present || !identifiable || strings.TrimSpace(targetID) == "") {
		resp.Diagnostics.AddError("VPC route target is unavailable", "The API omitted the target or returned an invalid target value for this non-blackhole route. Check the API response before refreshing; the prior route state has been retained.")
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, vpcRouteState(obj, state))...)
}
func (r *vpcRouteResource) Update(_ context.Context, _ resource.UpdateRequest, resp *resource.UpdateResponse) {
	resp.Diagnostics.AddError("Route replacement required", "The API supports route creation and deletion. Route changes require replacement.")
}
func (r *vpcRouteResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state vpcRouteModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.DeleteVPCRoute(ctx, state.VPCID.ValueString(), state.RouteTableID.ValueString(), state.ID.ValueString()); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.Append(diagFromErr("Error deleting VPC route", err))
	}
}

var vpcRouteTargetUUIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Imports initially contain only IDs. A null response must not make that
// incomplete state look refreshed and permit a replacement based on redaction.
func vpcRouteHasUsablePriorState(prior vpcRouteModel) bool {
	for _, value := range []types.String{prior.DestinationCIDR, prior.TargetType, prior.TargetID} {
		if value.IsNull() || value.IsUnknown() || strings.TrimSpace(value.ValueString()) == "" {
			return false
		}
	}
	switch prior.TargetType.ValueString() {
	case "natgw", "vpn", "instance":
	default:
		return false
	}
	prefix, err := netip.ParsePrefix(prior.DestinationCIDR.ValueString())
	return err == nil && prefix.Addr().Is4() && prefix.Masked().String() == prior.DestinationCIDR.ValueString()
}

func vpcRouteState(obj map[string]any, prior vpcRouteModel) vpcRouteModel {
	target := optionalStringFromAPI(obj, "target_id", prior.TargetID)
	// The API canonicalizes UUIDs; retain the configured spelling only for the
	// same known UUID so a case-only normalization cannot require replacement.
	if !prior.TargetID.IsNull() && !prior.TargetID.IsUnknown() && vpcRouteTargetUUIDPattern.MatchString(prior.TargetID.ValueString()) && !target.IsNull() && !target.IsUnknown() && strings.EqualFold(prior.TargetID.ValueString(), target.ValueString()) {
		target = prior.TargetID
	}

	return vpcRouteModel{ID: stringFromAPI(obj, "id", prior.ID), VPCID: prior.VPCID, RouteTableID: prior.RouteTableID, DestinationCIDR: stringFromAPI(obj, "destination_cidr", prior.DestinationCIDR), TargetType: stringFromAPI(obj, "target_type", prior.TargetType), TargetID: target}
}
func (r *vpcRouteResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts, ok := vpcRoutingImportParts(req.ID, 3)
	if !ok {
		resp.Diagnostics.AddError("Invalid Import ID", "Expected vpc_id/route_table_id/route_id.")
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("vpc_id"), parts[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("route_table_id"), parts[1])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), parts[2])...)
}
