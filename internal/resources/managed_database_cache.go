package resources

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/hypervisor-io/terraform-provider-iaas/client"
)

// Cache engine (Valkey/Redis) parts of iaas_managed_database, and the resize
// wait shared with iaas_db_replica.

const (
	persistenceModeConfiguredKey = "persistence_mode_configured"
	persistenceModeUnsetKey      = "persistence_mode_unset"
	persistenceModeImportedKey   = "persistence_mode_imported"
)

type persistenceModeOrigin struct {
	configured string
	unset      bool
	imported   bool
}

type privateKeyGetter interface {
	GetKey(context.Context, string) ([]byte, diag.Diagnostics)
}

type privateKeySetter interface {
	SetKey(context.Context, string, []byte) diag.Diagnostics
}

func loadPersistenceModeOrigin(ctx context.Context, private privateKeyGetter) (persistenceModeOrigin, diag.Diagnostics) {
	var o persistenceModeOrigin
	var diags diag.Diagnostics
	if private == nil {
		return o, diags
	}
	if v, d := private.GetKey(ctx, persistenceModeConfiguredKey); !d.HasError() && len(v) > 0 {
		var s string
		if err := json.Unmarshal(v, &s); err == nil {
			o.configured = s
		} else {
			o.configured = string(v)
		}
	} else {
		diags.Append(d...)
	}
	if v, d := private.GetKey(ctx, persistenceModeUnsetKey); !d.HasError() && len(v) > 0 {
		o.unset = true
	} else {
		diags.Append(d...)
	}
	if v, d := private.GetKey(ctx, persistenceModeImportedKey); !d.HasError() && len(v) > 0 {
		o.imported = true
	} else {
		diags.Append(d...)
	}
	return o, diags
}

func getPendingParameterGroup(ctx context.Context, private privateKeyGetter) (string, diag.Diagnostics) {
	if private == nil {
		return "", nil
	}
	raw, diags := private.GetKey(ctx, parameterGroupApplyPendingKey)
	if diags.HasError() || len(raw) == 0 {
		return "", diags
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, diags
	}
	return string(raw), diags
}

func setPendingParameterGroup(ctx context.Context, private privateKeySetter, target string) diag.Diagnostics {
	var diags diag.Diagnostics
	if private == nil {
		return diags
	}
	if target == "" {
		return private.SetKey(ctx, parameterGroupApplyPendingKey, nil)
	}
	encoded, err := json.Marshal(target)
	if err != nil {
		diags.AddError("Error encoding private state", err.Error())
		return diags
	}
	return private.SetKey(ctx, parameterGroupApplyPendingKey, encoded)
}

// markParameterGroupConfigured records the configured group before its apply is
// proven. The mark counts only while that very group is attached; an ownership
// mark that is already there is kept.
func markParameterGroupConfigured(ctx context.Context, prior privateKeyGetter, private privateKeySetter, id string) diag.Diagnostics {
	managed, diags := prior.GetKey(ctx, parameterGroupManagedKey)
	if diags.HasError() || string(managed) == "1" {
		return diags
	}
	diags.Append(private.SetKey(ctx, parameterGroupManagedKey, []byte(strconv.Quote(id)))...)
	return diags
}

func savePersistenceModeOrigin(ctx context.Context, private privateKeySetter, o persistenceModeOrigin) diag.Diagnostics {
	var diags diag.Diagnostics
	if private == nil {
		return diags
	}
	if o.configured != "" {
		encoded, err := json.Marshal(o.configured)
		if err != nil {
			diags.AddError("Error encoding private state", err.Error())
		} else {
			diags.Append(private.SetKey(ctx, persistenceModeConfiguredKey, encoded)...)
		}
	}
	if o.unset {
		diags.Append(private.SetKey(ctx, persistenceModeUnsetKey, []byte("1"))...)
	} else {
		diags.Append(private.SetKey(ctx, persistenceModeUnsetKey, nil)...)
	}
	if o.imported {
		diags.Append(private.SetKey(ctx, persistenceModeImportedKey, []byte("1"))...)
	} else {
		diags.Append(private.SetKey(ctx, persistenceModeImportedKey, nil)...)
	}
	return diags
}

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

func parameterStatusWarning(status types.String) diag.Diagnostics {
	var diags diag.Diagnostics
	switch status.ValueString() {
	case "changes_waiting":
		diags.AddWarning(
			"Parameter group changes waiting",
			"This database's parameter group has edits that are not applied yet (parameter_status is \"changes_waiting\"). Editing a parameter group changes no database automatically; apply it in the panel, via PATCH /database/{id}/parameter-group, or with MCP user.managed_database.apply_parameter_group (with restart consent if required).",
		)
	case "restart_pending":
		diags.AddWarning(
			"Managed database restart pending",
			"Accepted parameter group changes are waiting for a database restart (parameter_status is \"restart_pending\"). To apply them now, change parameter_group_restart from \"later\" to \"now\" (when it was \"later\"), or use Restart in the panel.",
		)
	case "failed":
		diags.AddWarning(
			"Parameter group apply failed",
			"The last parameter group apply failed (parameter_status is \"failed\"); the previous settings remain in place. Check last_error and re-run apply to retry.",
		)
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

// persistenceModeAttribute deliberately omits RequiresReplaceIfConfigured so
// ModifyPlan can distinguish a user configuration change from a server-side
// parameter-group change or an imported cache mismatch.
func persistenceModeAttribute(description string, values ...string) schema.StringAttribute {
	return schema.StringAttribute{
		Optional:    true,
		Computed:    true,
		Description: description,
		Validators:  []validator.String{stringvalidator.OneOf(values...)},
		PlanModifiers: []planmodifier.String{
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

// ValidateConfig refuses the cache arguments on non-cache engines and rejects
// an empty parameter_group_id string (directing callers to omit or use null).
func (r *managedDatabaseResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg managedDatabaseModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !cfg.ParameterGroupID.IsNull() && !cfg.ParameterGroupID.IsUnknown() && cfg.ParameterGroupID.ValueString() == "" {
		resp.Diagnostics.AddAttributeError(
			path.Root("parameter_group_id"),
			"Invalid parameter_group_id",
			"parameter_group_id cannot be an empty string. Omit parameter_group_id (or set it to null) to return the database to platform settings.",
		)
	}
	if cfg.Engine.IsUnknown() || cfg.Engine.IsNull() || client.IsCacheEngine(cfg.Engine.ValueString()) {
		return
	}
	for name, value := range map[string]types.String{
		"cache_topology":   cfg.CacheTopology,
		"persistence_mode": cfg.PersistenceMode,
		"tls_mode":         cfg.TLSMode,
	} {
		if !value.IsNull() && !value.IsUnknown() {
			resp.Diagnostics.AddAttributeError(path.Root(name), "Argument only for caches",
				name+" can only be set when engine is \"valkey\" or \"redis\".")
		}
	}
}

// ModifyPlan handles:
//  1. persistence_mode replacement only on an intentional user config change
//     (never on a server/parameter-group change or an import mismatch),
//  2. making parameter_group_id removal visible in the plan (only when the group
//     was previously configured in this resource),
//  3. warnings when an apply may restart the database or when parameter changes
//     wait on the server, and
//  4. refusing tls_mode "optional" on a public subnet before destroy/create.
func (r *managedDatabaseResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var cfg managedDatabaseModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if !req.State.Raw.IsNull() {
		var state, plan managedDatabaseModel
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
		if resp.Diagnostics.HasError() {
			return
		}
		origin, odiags := loadPersistenceModeOrigin(ctx, req.Private)
		resp.Diagnostics.Append(odiags...)
		if resp.Diagnostics.HasError() {
			return
		}

		// 1. persistence_mode: replace only when the user changed it in config
		//    and it does not already match effective_persistence_mode.
		if !cfg.PersistenceMode.IsNull() && !cfg.PersistenceMode.IsUnknown() &&
			!state.PersistenceMode.IsNull() && !state.PersistenceMode.IsUnknown() &&
			!cfg.PersistenceMode.Equal(state.PersistenceMode) {
			matchesEffective := !state.EffectivePersistenceMode.IsNull() &&
				!state.EffectivePersistenceMode.IsUnknown() &&
				cfg.PersistenceMode.Equal(state.EffectivePersistenceMode)
			switch {
			case matchesEffective:
				// T3: configured value already matches what runs on the server; adopt in place.
			case origin.imported:
				resp.Diagnostics.AddAttributeError(
					path.Root("persistence_mode"),
					"Imported cache persistence_mode differs from configuration",
					fmt.Sprintf("This cache was imported and the server reports persistence_mode %q (see effective_persistence_mode), which differs from configured %q. Automatic replacement is refused to avoid destroying a cache whose server value may come from a parameter group. Omit persistence_mode or set it to %q to adopt the server value, or run tofu taint on this resource address (not -replace) to recreate the cache intentionally.", state.PersistenceMode.ValueString(), cfg.PersistenceMode.ValueString(), state.PersistenceMode.ValueString()),
				)
			case origin.unset || origin.configured == "":
				resp.Diagnostics.AddAttributeError(
					path.Root("persistence_mode"),
					"Cache persistence_mode differs from server value",
					fmt.Sprintf("persistence_mode was unset at create (or state predates origin tracking) and the server now reports %q (see effective_persistence_mode), which differs from configured %q. Automatic replacement is refused to avoid destroying the cache. Omit persistence_mode or set it to %q to adopt the server value, or run tofu taint on this resource address (not -replace) to recreate the cache intentionally.", state.PersistenceMode.ValueString(), cfg.PersistenceMode.ValueString(), state.PersistenceMode.ValueString()),
				)
			default:
				resp.RequiresReplace.Append(path.Root("persistence_mode"))
			}
		}

		// 2. Removing a previously configured parameter_group_id returns the database
		//    to platform settings (visible in plan). Databases that never had a group
		//    in config are left alone, with a warning so the user knows it stays attached.
		//    N6: setting the same parameter_group_id takes the group over (sets the
		//    managed mark in Update with no HTTP request) so a later removal works.
		managed, mdiags := req.Private.GetKey(ctx, parameterGroupManagedKey)
		resp.Diagnostics.Append(mdiags...)
		if cfg.ParameterGroupID.IsNull() &&
			!state.ParameterGroupID.IsNull() && !state.ParameterGroupID.IsUnknown() && state.ParameterGroupID.ValueString() != "" {
			if !resp.Diagnostics.HasError() && (string(managed) == "1" || string(managed) == strconv.Quote(state.ParameterGroupID.ValueString())) {
				resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("parameter_group_id"), types.StringNull())...)
				resp.Diagnostics.Append(markServerValuesUnknown(ctx, &resp.Plan)...)
				plan.ParameterGroupID = types.StringNull()
			} else if !resp.Diagnostics.HasError() {
				resp.Diagnostics.AddWarning(
					"Parameter group stays attached",
					fmt.Sprintf("Parameter group %s is attached on the server, but parameter_group_id is omitted and was not set by this provider version. The group stays attached and nothing is changed. Detach it in the panel (or via PATCH /database/{id}/parameter-group with parameter_group_id: null) to return to platform settings.", state.ParameterGroupID.ValueString()),
				)
			}
		}

		// 3. Warnings for restarts, unfinished prior parameter-group applies, and pending server states.
		hasPlanPG, hasStatePG, pgChanged, pgRemoving, pgRestartNow := parameterGroupPlanActions(plan, state)
		pendingPG, pdiags := getPendingParameterGroup(ctx, req.Private)
		resp.Diagnostics.Append(pdiags...)
		clearAlreadyDone := isParameterGroupClearDone(pendingPG, plan, state, hasStatePG)
		pgPendingRetry := !resp.Diagnostics.HasError() && !clearAlreadyDone && ((hasPlanPG && pendingPG == plan.ParameterGroupID.ValueString()) ||
			(plan.ParameterGroupID.IsNull() && pendingPG == parameterGroupApplyClearValue))
		if pgPendingRetry && !pgChanged && !pgRemoving && !pgRestartNow {
			resp.Diagnostics.Append(markServerValuesUnknown(ctx, &resp.Plan)...)
			resp.Diagnostics.AddWarning(
				"Parameter group apply still pending",
				"A previous apply of this parameter group did not finish. This apply will send PATCH /database/{id}/parameter-group again (set parameter_group_restart = \"now\" if a restart is required).",
			)
		}
		// A cache left without persistence_mode follows the server, and applying a
		// parameter group writes the group's mode into it. A detach does not.
		if (pgChanged || pgRestartNow || pgPendingRetry || cfg.ParameterGroupID.IsUnknown()) &&
			cfg.PersistenceMode.IsNull() && origin.configured == "" && client.IsCacheEngine(state.Engine.ValueString()) {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("persistence_mode"), types.StringUnknown())...)
		}
		if (pgChanged || pgRemoving || pgRestartNow || pgPendingRetry) && cfg.ParameterGroupRestart.ValueString() == "now" {
			detail := "parameter_group_restart is \"now\": this apply restarts the database server and cuts active connections if a restart is required."
			if pgRestartNow {
				detail = "parameter_group_restart changed from \"later\" to \"now\" while parameter_status is \"restart_pending\": this apply restarts the database server and cuts active connections."
			}
			resp.Diagnostics.AddWarning("Applying parameter group may restart the database", detail)
		} else if pgRemoving && cfg.ParameterGroupRestart.IsNull() {
			resp.Diagnostics.AddWarning(
				"Returning database to platform settings",
				"Removing parameter_group_id returns the database to platform settings. If that requires a restart, the API refuses with 409 restart_confirmation_required until you set parameter_group_restart = \"now\" or \"later\".",
			)
		}
		if state.ParameterStatus.ValueString() == "failed" || (!pgChanged && !pgRemoving && !pgRestartNow && !pgPendingRetry) {
			resp.Diagnostics.Append(parameterStatusWarning(state.ParameterStatus)...)
		}

		if !cfg.ResetPassword.Equal(state.ResetPassword) &&
			!cfg.ResetPassword.IsNull() && !cfg.ResetPassword.IsUnknown() && cfg.ResetPassword.ValueString() != "" {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("password"), types.StringUnknown())...)
		}

		if r.client == nil || cfg.TLSMode.Equal(state.TLSMode) {
			return
		}
	}

	if r.client == nil {
		return
	}
	resp.Diagnostics.Append(r.checkPublicSubnetTLS(ctx, cfg.Engine, cfg.TLSMode, cfg.VPCID, cfg.VPCSubnetID)...)
}

// markServerValuesUnknown plans as unknown every attribute the panel may change
// while it applies or detaches a parameter group. The framework does that only
// when the configuration differs from the state, which it does not when the
// parameter_group_id line is the only one removed or an apply is only repeated.
// persistence_mode depends on the configuration and is handled by ModifyPlan.
func markServerValuesUnknown(ctx context.Context, plan *tfsdk.Plan) diag.Diagnostics {
	var diags diag.Diagnostics
	for name, unknown := range map[string]attr.Value{
		"parameter_status":           types.StringUnknown(),
		"effective_persistence_mode": types.StringUnknown(),
		"restart_required":           types.BoolUnknown(),
		"status":                     types.StringUnknown(),
		"role":                       types.StringUnknown(),
		"last_error":                 types.StringUnknown(),
		"error_acknowledged":         types.BoolUnknown(),
	} {
		diags.Append(plan.SetAttribute(ctx, path.Root(name), unknown)...)
	}
	return diags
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
