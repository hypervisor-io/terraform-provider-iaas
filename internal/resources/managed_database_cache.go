package resources

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/hypervisor-io/terraform-provider-iaas/client"
)

// Cache engine (Valkey/Redis) parts of iaas_managed_database, and the resize
// wait shared with iaas_db_replica.

// resizeDatabaseAndWait resizes and waits until the new plan is proven, so a
// resize the panel takes back is an error and never reaches the state.
func resizeDatabaseAndWait(ctx context.Context, c *client.Client, id, planID string, configured timeouts.Value, summary string) diag.Diagnostics {
	timeout, diags := configured.Update(ctx, defaultUpdateTimeout)
	if diags.HasError() {
		return diags
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err := c.ResizeManagedDatabaseAndWait(ctx, id, planID, pollInterval())
	if err != nil {
		diags.Append(diagFromErr(summary, err))
		return diags
	}
	if result.RestartRequired {
		diags.AddWarning("Managed database restart required",
			"The new size takes effect after the database server is stopped and started: use Restart on "+
				"this database in the panel (a few minutes of downtime).")
	}
	return diags
}

// provenPlanFromAPI is db_plan_id, except that while a resize is pending the
// plan already in state is kept: the shown one can still be taken back.
func provenPlanFromAPI(obj map[string]any, prior types.String) types.String {
	if pending, _ := client.ManagedDatabaseResizePending(obj); pending && !prior.IsNull() && !prior.IsUnknown() {
		return prior
	}
	return stringOrPrior(obj, "db_plan_id", prior)
}

// unprovenPlanWarning tells a refresh that a resize is still being applied.
func unprovenPlanWarning(obj map[string]any) diag.Diagnostics {
	var diags diag.Diagnostics
	if pending, _ := client.ManagedDatabaseResizePending(obj); pending {
		diags.AddWarning("Managed database resize still pending",
			"A plan change of this database is not proven yet, so state keeps the plan it had. "+
				"Refresh again later; applying now waits for the resize to finish.")
	}
	return diags
}

// cacheStringAttribute is a create-only choice of a cache: replaced only when the
// configuration changes it, and filled by the server when left out.
func cacheStringAttribute(description string, values ...string) schema.StringAttribute {
	return schema.StringAttribute{
		Optional:    true,
		Computed:    true,
		Description: description,
		Validators:  []validator.String{stringvalidator.OneOf(values...)},
		PlanModifiers: []planmodifier.String{
			stringplanmodifier.RequiresReplaceIfConfigured(),
			stringplanmodifier.UseStateForUnknown(),
		},
	}
}

// cacheStringFromAPI maps a cache column, null for the other engines and on an
// older panel. A value the server leaves out keeps a known prior value.
func cacheStringFromAPI(obj map[string]any, key string, prior types.String) types.String {
	if s, ok := obj[key].(string); ok && s != "" {
		return types.StringValue(s)
	}
	if _, present := obj[key]; present || prior.IsUnknown() {
		return types.StringNull()
	}
	return prior
}

// ValidateConfig refuses the cache arguments on the other engines: the panel
// ignores them there, which would leave the plan and the result different.
func (r *managedDatabaseResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg managedDatabaseModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() || cfg.Engine.IsUnknown() || cfg.Engine.IsNull() || client.IsCacheEngine(cfg.Engine.ValueString()) {
		return
	}
	for name, value := range map[string]types.String{
		"cache_topology":   cfg.CacheTopology,
		"persistence_mode": cfg.PersistenceMode,
		"tls_mode":         cfg.TLSMode,
	} {
		if !value.IsNull() {
			resp.Diagnostics.AddAttributeError(path.Root(name), "Argument only for caches",
				name+" can only be set when engine is \"valkey\" or \"redis\".")
		}
	}
}

// ModifyPlan refuses tls_mode "optional" on a public subnet while planning, so a
// replacement never destroys a database whose successor cannot be created as
// configured.
func (r *managedDatabaseResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || r.client == nil {
		return
	}
	var cfg managedDatabaseModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !req.State.Raw.IsNull() {
		var state managedDatabaseModel
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		if resp.Diagnostics.HasError() || cfg.TLSMode.Equal(state.TLSMode) {
			return
		}
	}
	resp.Diagnostics.Append(r.checkPublicSubnetTLS(ctx, cfg.Engine, cfg.TLSMode, cfg.VPCID, cfg.VPCSubnetID)...)
}

func (r *managedDatabaseResource) checkPublicSubnetTLS(ctx context.Context, engine, tlsMode, vpcID, subnetID types.String) diag.Diagnostics {
	var diags diag.Diagnostics
	if tlsMode.ValueString() != "optional" || !client.IsCacheEngine(engine.ValueString()) ||
		vpcID.ValueString() == "" || subnetID.ValueString() == "" {
		return diags
	}
	subnet, err := r.client.GetVPCSubnet(ctx, vpcID.ValueString(), subnetID.ValueString())
	if err != nil {
		diags.Append(diagFromErr("Error reading the subnet of the cache", err))
		return diags
	}
	if subnet["type"] == "public" {
		diags.AddAttributeError(path.Root("tls_mode"), "A public subnet requires TLS",
			"A cache in a public subnet always requires TLS. Set tls_mode to \"required\" or remove it.")
	}
	return diags
}
