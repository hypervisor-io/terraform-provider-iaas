package resources

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/hypervisor-io/terraform-provider-iaas/client"
	"github.com/hypervisor-io/terraform-provider-iaas/waiter"
)

// defaultUpgradeTimeout is the default wait for an in-place engine version upgrade.
// The panel allows up to 24 hours for the pre-upgrade backup and 22000 seconds
// (~6.1 hours) for the node upgrade step; override with timeouts.update.
const defaultUpgradeTimeout = 6 * time.Hour

const (
	parameterGroupManagedKey      = "parameter_group_managed"
	parameterGroupApplyPendingKey = "parameter_group_apply_pending"
	parameterGroupApplyClearValue = "__clear__"
)

type upgradeRequestRefusedError struct {
	cause error
}

func (e *upgradeRequestRefusedError) Error() string { return e.cause.Error() }
func (e *upgradeRequestRefusedError) Unwrap() error { return e.cause }

type taskRunningTimeoutError struct {
	timeout time.Duration
	cause   error
}

func (e *taskRunningTimeoutError) Error() string {
	return fmt.Sprintf("another operation stayed running for %s; nothing was changed: %s", e.timeout, e.cause.Error())
}

func (e *taskRunningTimeoutError) Unwrap() error {
	return e.cause
}

// Interface assertions - iaas_managed_database is an ASYNC resource backed by a
// REAL instance. It copies the established async-status-poll pattern from
// load_balancer / instance:
//
//   - ASYNC create: POST /databases records the row (status="deploying") and spins
//     up a backing instance + slave deploy task. There is NO task_id - the async
//     signal is the DB's own status, polled via SHOW until "active"
//     (StatePollerWithErrorTolerance). The id is persisted to state BEFORE the wait
//     so a failed wait still leaves a destroyable resource. A timeouts block is
//     exposed.
//   - PARTLY-MUTABLE: db_plan_id is resized IN PLACE (PATCH /database/{id}/resize).
//     engine_version is ALSO mutable in place (T9): changing it invokes the
//     upgrade action (POST /database/{id}/upgrade) - see Update and
//     upgradeEngineVersion. Everything else (name, engine, vpc_id, vpc_subnet_id,
//     hypervisor_group_id) remains immutable → RequiresReplace.
//   - ACTIONS: restart and reset-password are stateless actions (no in-place
//     attribute). reset-password is the ONLY endpoint that returns a cleartext
//     password, surfaced into the Sensitive computed `password` via the
//     reset_password trigger token. resync_replicas (T9) is a second trigger
//     token, using the same write-only-token pattern, that invokes
//     POST /database/{id}/resync-replicas.
//   - T9 also adds read-only `last_error` / `error_acknowledged` computed
//     attributes (surfacing the alert state the acknowledge-error action
//     clears) and implements - but deliberately does NOT auto-invoke -
//     RetryManagedDatabase / AcknowledgeManagedDatabaseError; see the doc
//     comments on those client methods and on Update for the rationale
//     (mirrors T7's kubernetes_cluster upgrade/retry precedent).
//
// The read replica is a SEPARATE resource (iaas_db_replica, the child); it is its
// own ManagedDatabase row and is NOT modelled here.
var (
	_ resource.Resource                = &managedDatabaseResource{}
	_ resource.ResourceWithConfigure   = &managedDatabaseResource{}
	_ resource.ResourceWithImportState = &managedDatabaseResource{}

	_ resource.ResourceWithValidateConfig = &managedDatabaseResource{}
	_ resource.ResourceWithModifyPlan     = &managedDatabaseResource{}
)

// NewManagedDatabaseResource is the resource constructor registered with the provider.
func NewManagedDatabaseResource() resource.Resource {
	return &managedDatabaseResource{}
}

// managedDatabaseResource manages an iaas_managed_database - a managed DB engine
// (MySQL/MariaDB/PostgreSQL) or cache (Valkey/Redis) backed by a dedicated Cloud Service instance.
type managedDatabaseResource struct {
	client *client.Client
}

// managedDatabaseModel maps the Terraform state/plan for iaas_managed_database.
//
// Field groups:
//   - REPLACE inputs (name, engine, vpc_id, vpc_subnet_id,
//     hypervisor_group_id/location_id): immutable; changing any forces a new resource.
//   - IN-PLACE inputs (db_plan_id, engine_version, parameter_group_id):
//     resized, upgraded, or applied in place.
//   - ACTION trigger (reset_password): an optional token whose change invokes
//     reset-password during Update and captures the new password.
//   - server-managed computed (status, host, port, username, role, password).
type managedDatabaseModel struct {
	ID                types.String `tfsdk:"id"`
	Name              types.String `tfsdk:"name"`
	Engine            types.String `tfsdk:"engine"`
	EngineVersion     types.String `tfsdk:"engine_version"`
	DBPlanID          types.String `tfsdk:"db_plan_id"`
	VPCID             types.String `tfsdk:"vpc_id"`
	VPCSubnetID       types.String `tfsdk:"vpc_subnet_id"`
	HypervisorGroupID types.String `tfsdk:"hypervisor_group_id"`
	LocationID        types.String `tfsdk:"location_id"`

	// ParameterGroupID is an optional parameter group of the account (same
	// engine and compatible version) applied at create and changeable in place
	// (PATCH /database/{id}/parameter-group). ParameterGroupRestart controls
	// restart consent ("now" or "later") and is never defaulted silently.
	ParameterGroupID      types.String `tfsdk:"parameter_group_id"`
	ParameterGroupRestart types.String `tfsdk:"parameter_group_restart"`

	// Action triggers (write-only): changing either re-runs the corresponding
	// action. ResetPassword → reset-password; ResyncReplicas (T9) →
	// resync-replicas.
	CacheTopology            types.String `tfsdk:"cache_topology"`
	PersistenceMode          types.String `tfsdk:"persistence_mode"`
	EffectivePersistenceMode types.String `tfsdk:"effective_persistence_mode"`
	TLSMode                  types.String `tfsdk:"tls_mode"`
	RestartRequired          types.Bool   `tfsdk:"restart_required"`
	ParameterStatus          types.String `tfsdk:"parameter_status"`
	ResetPassword            types.String `tfsdk:"reset_password"`
	ResyncReplicas           types.String `tfsdk:"resync_replicas"`

	// DeleteBackups is a delete-time option only: it is sent as delete_backups
	// on DELETE /database/{id} and is never read back from the API.
	DeleteBackups types.Bool `tfsdk:"delete_backups"`

	// Computed read-only.
	Status            types.String `tfsdk:"status"`
	Host              types.String `tfsdk:"host"`
	Port              types.Int64  `tfsdk:"port"`
	Username          types.String `tfsdk:"username"`
	Role              types.String `tfsdk:"role"`
	Password          types.String `tfsdk:"password"`
	LastError         types.String `tfsdk:"last_error"`
	ErrorAcknowledged types.Bool   `tfsdk:"error_acknowledged"`

	// RestoredFrom is the read-only provenance of a database created by restoring a VM backup
	// into a new database ({backup_id, source_name, taken_at, engine_version}); null for any other database.
	RestoredFrom types.Object `tfsdk:"restored_from"`

	Timeouts timeouts.Value `tfsdk:"timeouts"`
}

// Metadata sets the resource type name → "<provider>_managed_database".
func (r *managedDatabaseResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_managed_database"
}

// Schema describes the iaas_managed_database resource.
func (r *managedDatabaseResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Manages a managed database (MySQL, MariaDB, or PostgreSQL) backed by a dedicated " +
			"instance, deployed into a VPC. Creation is ASYNCHRONOUS: the database record and its " +
			"backing instance are created, then this resource waits for the status to become " +
			"\"active\" (the lifecycle is deploying → active). The engine, name, and network placement " +
			"are immutable (changing any forces a new resource); the plan can be changed in place (a " +
			"resize), and the engine_version can be changed in place (an in-place major-version upgrade, " +
			"POST .../upgrade - see the engine_version attribute for the async-timing caveat). The " +
			"connection password is never returned by the API on create or read (it is encrypted and " +
			"hidden server-side); set/rotate it by changing reset_password, which invokes the " +
			"reset-password action and exposes the new cleartext password in the (sensitive) password " +
			"attribute. resync_replicas is a similar write-only trigger that resyncs this primary's " +
			"replicas. Managed databases are a billed add-on: if billing is disabled the create " +
			"fails with HTTP 403; feature/quota limits (plan disabled, engine unsupported, quota reached, " +
			"location not database-enabled, no free IP, NAT gateway required for a private subnet) fail " +
			"with a clear message. Restart, password reset, resize and parameter-group application refuse " +
			"with HTTP 409 while a database restored into a new database has not activated, including a failed " +
			"restore (restore_not_activated). Wait for successful activation before applying those changes.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:    true,
				Description: "UUID of the managed database, assigned by the API.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"name": schema.StringAttribute{
				Required: true,
				Description: "Name of the managed database. Immutable (there is no rename endpoint); " +
					"changing it forces a new resource.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"engine": schema.StringAttribute{
				Required: true,
				Description: "Database engine: \"mysql\", \"mariadb\", \"postgresql\", or for a managed " +
					"cache \"valkey\" or \"redis\". Must be supported by db_plan_id. Immutable; changing it forces a new resource.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"engine_version": schema.StringAttribute{
				Required: true,
				Description: "Engine version (e.g. \"8.4\" for MySQL, \"17\" for PostgreSQL). Must be a " +
					"version offered for the engine. Changeable IN PLACE: raising it starts an " +
					"asynchronous upgrade (POST /database/{id}/upgrade), which checks the server, " +
					"takes a backup first while status stays \"active\", moves status to \"upgrading\", " +
					"and updates engine_version only after completion. This resource follows the returned " +
					"task_id (GET /task/{id}) and engine_version for up to 6 hours by default (override " +
					"with timeouts.update), falling back to status and engine_version when the task cannot " +
					"be read. If parameter_group_id changes in the same apply, it is sent on the upgrade " +
					"request (so version-pinned groups can move together) and then applied afterwards with " +
					"your parameter_group_restart consent. On 409 upgrade_in_progress, it waits for the " +
					"open upgrade and reports an error if a different version finishes. Refused with 409 " +
					"node_upgrade_required when the host needs an update first. Upgrade requests are sent " +
					"once and never replayed automatically.",
			},
			"db_plan_id": schema.StringAttribute{
				Required: true,
				Description: "UUID of the database plan (CPU/RAM/storage sizing). Changeable IN PLACE via " +
					"a resize - the new plan's storage must be >= the current plan's, and it must still " +
					"support the engine. The apply waits until the resize is done (timeouts.update) and fails " +
					"when the panel takes it back, keeping the previous plan. See restart_required.",
			},
			"vpc_id": schema.StringAttribute{
				Required: true,
				Description: "UUID of the VPC to deploy the database into. Immutable; changing it forces a " +
					"new resource.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"vpc_subnet_id": schema.StringAttribute{
				Required: true,
				Description: "UUID of the VPC subnet to place the database in. A public subnet gives the " +
					"database a public IP; a private subnet requires a NAT gateway. Immutable; changing it " +
					"forces a new resource.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"hypervisor_group_id": schema.StringAttribute{
				Optional: true,
				Computed: true,
				DeprecationMessage: "Use location_id instead. hypervisor_group_id is deprecated " +
					"and will be removed in the next release.",
				Description: "Optional UUID of the location (hypervisor group). When omitted it is derived " +
					"from the VPC and returned by the API. Immutable; changing it forces a new resource.",
				PlanModifiers: []planmodifier.String{
					// RequiresReplaceIfConfigured: a user-supplied change forces a replace,
					// but the server-derived value settling into this Computed field does
					// not. UseStateForUnknown keeps the derived value stable across plans.
					stringplanmodifier.RequiresReplaceIfConfigured(),
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"location_id": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: "Optional UUID of the location (hypervisor group). When omitted it is derived " +
					"from the VPC and returned by the API. Immutable; changing it forces a new resource. " +
					"Canonical replacement for hypervisor_group_id; the two are mutually exclusive.",
				Validators: []validator.String{
					stringvalidator.ConflictsWith(path.MatchRoot("hypervisor_group_id")),
				},
				PlanModifiers: []planmodifier.String{
					locationIDFromAliasModifier{},
					stringplanmodifier.RequiresReplaceIfConfigured(),
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"parameter_group_id": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: "Optional UUID of one of your parameter groups (iaas_db_parameter_group) with the " +
					"same engine and compatible version as the database. It is applied at create " +
					"(POST /databases accepts parameter_group_id) and can be changed in place later " +
					"(PATCH /database/{id}/parameter-group), waiting until parameter_status leaves " +
					"\"applying\". A failed apply returns an error and never marks the group as applied. " +
					"Removing this argument from a database where it was previously configured returns the " +
					"database to platform settings (visible in the plan, requiring the same restart consent); " +
					"databases that never had a group in configuration are left alone. An empty string is " +
					"rejected; omit the argument or set it to null instead. The API answers 404 for an " +
					"unknown or foreign group, 422 for an engine or version mismatch, 409 " +
					"restart_confirmation_required when the change requires a restart and " +
					"parameter_group_restart is unset, and 409 node_upgrade_required when the host needs an " +
					"update first.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"parameter_group_restart": schema.StringAttribute{
				Optional: true,
				Description: "Controls whether applying a parameter_group_id change (or returning to platform " +
					"settings) may restart the database: \"now\" restarts the database immediately (cutting " +
					"active connections), while \"later\" applies live settings now and saves " +
					"restart-required settings until the next restart (parameter_status becomes " +
					"\"restart_pending\"). Never defaulted: when omitted and the change needs a restart, " +
					"the API refuses with HTTP 409 restart_confirmation_required and nothing changes. " +
					"Changing only this argument sends nothing, except when it moves from \"later\" to " +
					"\"now\" while parameter_status is \"restart_pending\".",
				Validators: []validator.String{
					stringvalidator.OneOf("now", "later"),
				},
			},
			"cache_topology": cacheStringAttribute(
				"Valkey and Redis only. Only \"standalone\" is accepted, which is the default. Set at create; "+
					"changing it forces a new resource. Empty for the other engines.",
				"standalone"),
			"persistence_mode": persistenceModeAttribute(
				"Valkey and Redis only: \"rdb\" (default), \"rdb+aof\" or \"none\". A cache with \"none\" cannot "+
					"have replicas. Set at create; changing it in configuration forces a new resource, while a "+
					"value changed on the server by a parameter group or the panel never forces a replacement "+
					"(see effective_persistence_mode). If left unset, this attribute follows the server. On import, "+
					"a mismatch against configuration reports an error instead of replacing the cache.",
				"none", "rdb", "rdb+aof"),
			"effective_persistence_mode": schema.StringAttribute{
				Computed: true,
				Description: "Effective persistence mode currently reported by the server for a Valkey or Redis " +
					"cache (\"rdb\", \"rdb+aof\", or \"none\"). Unlike persistence_mode, this always reflects " +
					"changes applied through a parameter group or the control panel. Null for other engines.",
			},
			"tls_mode": cacheStringAttribute(
				"Valkey and Redis only: \"optional\" (default) or \"required\". A public subnet always requires "+
					"TLS. A cache that requires TLS listens on port 6380 only and cannot have replicas. Set at "+
					"create; changing it forces a new resource.",
				"optional", "required"),
			"restart_required": schema.BoolAttribute{
				Computed: true,
				Description: "True when a resize waits for the database server to be stopped and started. Use " +
					"Restart on the database in the panel (a few minutes of downtime); until then it does not " +
					"use more memory than before.",
			},
			"parameter_status": schema.StringAttribute{
				Computed: true,
				Description: "Server-reported parameter application state (for example \"in_sync\", " +
					"\"applying\", \"restart_pending\", or \"failed\"). Empty when unset or on older panels. " +
					"Server-mutable.",
			},
			"reset_password": schema.StringAttribute{
				Optional: true,
				Description: "Write-only trigger token for rotating the admin password. On create it is " +
					"echoed into state and (if set) the password is reset once after deploy; on update, " +
					"changing this value re-runs the reset-password action and refreshes the (sensitive) " +
					"password attribute. Its actual value is arbitrary - use a timestamp or version string " +
					"to force a rotation. Not returned by the API.",
			},
			"resync_replicas": schema.StringAttribute{
				Optional: true,
				Description: "Write-only trigger token (T9): changing this value invokes the " +
					"resync-replicas action (POST /database/{id}/resync-replicas), which resyncs every " +
					"eligible replica of this PRIMARY database from the current primary snapshot. Only " +
					"meaningful on a primary that already has one or more iaas_db_replica children and is " +
					"\"active\" - a rejection (not a primary, not active, no eligible replicas) surfaces as " +
					"an error. Its actual value is arbitrary - use a timestamp or version string to force a " +
					"resync. Not returned by the API.",
			},
			"delete_backups": schema.BoolAttribute{
				Optional: true,
				Description: "Delete-time option, default false. When true, destroying this resource also deletes the " +
					"database's backups (objects, point-in-time archive and records) once the database is gone; " +
					"when false the backups are kept and listed under the account's deleted-database backups. " +
					"The value is read from state at destroy time, so apply it before running destroy. A backup " +
					"destination that refuses the removal never fails the destroy; retention finishes the removal. " +
					"Not returned by the API and not used on create or update.",
			},
			// status is SERVER-MUTABLE (deploying → active → suspended/error/destroying):
			// per the golden guardrail, do NOT attach UseStateForUnknown - that would copy
			// the stale prior value into the plan and MASK real drift.
			"status": schema.StringAttribute{
				Computed: true,
				Description: "Lifecycle status of the managed database: \"deploying\", \"active\", " +
					"\"upgrading\" (an engine version upgrade is running on the server), \"restoring\" " +
					"(a database being created from a VM backup), \"suspended\", \"error\", " +
					"\"destroying\". Server-mutable.",
			},
			"host": schema.StringAttribute{
				Computed: true,
				Description: "Connection host - the database's public IPv4 address (for public-subnet " +
					"databases), extracted from the nested public_ip object. Empty for private-subnet " +
					"databases (reachable only inside the VPC). Stable after create.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"port": schema.Int64Attribute{
				Computed: true,
				Description: "Connection port (3306 for MySQL/MariaDB, 5432 for PostgreSQL, 6379 for " +
					"Valkey/Redis, and 6380 for a cache with tls_mode \"required\"). Stable after create.",
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.UseStateForUnknown(),
				},
			},
			"username": schema.StringAttribute{
				Computed:    true,
				Description: "Admin username (the server-created \"dbadmin\" account). Stable after create.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"role": schema.StringAttribute{
				Computed: true,
				Description: "Replication role: \"primary\" for a standalone/primary database. " +
					"Server-mutable (a replica promotion can change it).",
			},
			// last_error / error_acknowledged (T9) are SERVER-MUTABLE alert state: like
			// status, do NOT attach UseStateForUnknown, so a newly-appeared or newly-cleared
			// error is not masked by a stale prior value.
			"last_error": schema.StringAttribute{
				Computed: true,
				Description: "The most recent action failure recorded for this database (deploy, backup, " +
					"upgrade, resync, health check, ...), or empty when none is outstanding. Cleared by a " +
					"successful subsequent action, or explicitly via the acknowledge-error action " +
					"(AcknowledgeManagedDatabaseError in the client - implemented but not invoked by this " +
					"resource; see error_acknowledged). Server-mutable.",
			},
			"error_acknowledged": schema.BoolAttribute{
				Computed: true,
				Description: "Whether the last_error above has been acknowledged/dismissed. false while an " +
					"unacknowledged error is outstanding. Server-mutable.",
			},
			// restored_from: read-only provenance returned by GET /api/database/{id} for a database created
			// by "restore to a new database"; null otherwise. Server-set once at creation, never written.
			"restored_from": schema.SingleNestedAttribute{
				Computed: true,
				Description: "Where this database came from when it was created by restoring a full VM " +
					"backup into a new database: the backup, the name of the source database, when the " +
					"backup was taken and the engine version. Null for a database that was not restored. " +
					"Read-only.",
				Attributes: map[string]schema.Attribute{
					"backup_id":      schema.StringAttribute{Computed: true, Description: "ID of the backup that was restored."},
					"source_name":    schema.StringAttribute{Computed: true, Description: "Name of the source database (may no longer exist)."},
					"taken_at":       schema.StringAttribute{Computed: true, Description: "When the backup was taken (ISO 8601)."},
					"engine_version": schema.StringAttribute{Computed: true, Description: "Engine version of the restored database."},
				},
			},
			"password": schema.StringAttribute{
				Computed:  true,
				Sensitive: true,
				Description: "Cleartext admin password. The API NEVER returns the password on create or " +
					"read (it is encrypted and hidden server-side), so this is empty until you rotate it " +
					"by changing reset_password - the reset-password action returns the new password, which " +
					"is captured here. Marked sensitive so it is never shown in plan/CLI output.",
				// Server-only secret captured from the reset-password action - keep the
				// prior value stable when no rotation occurs (it is otherwise unreadable).
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
		},
		Blocks: map[string]schema.Block{
			"timeouts": timeouts.Block(ctx, timeouts.Opts{
				Create:            true,
				Update:            true,
				Delete:            true,
				DeleteDescription: databaseDeleteTimeoutDescription,
			}),
		},
	}
}

// Configure pulls the shared *client.Client from the provider (nil-guarded).
func (r *managedDatabaseResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected Provider Data Type",
			fmt.Sprintf("Expected *client.Client, got: %T. This is a provider bug; please report it.", req.ProviderData),
		)
		return
	}
	r.client = c
}

// Create deploys the managed database and waits for it to become active:
//
//  1. CreateManagedDatabase records the row + backing instance and returns the
//     object WITH its id (status="deploying"). There is NO task_id - the async
//     signal is the DB's own status, polled via SHOW.
//  2. The id is saved into state BEFORE the wait, so a provisioning failure or
//     timeout still tracks the database for a subsequent destroy.
//  3. WaitFor polls GetManagedDatabase until status=="active" (fail on "error").
//  4. If reset_password is set, the password is rotated once so the password
//     attribute is populated on create.
//  5. GetManagedDatabase hydrates the computed fields; the immutable inputs are
//     echoed from the PLAN.
func (r *managedDatabaseResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan, cfg managedDatabaseModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}

	origin := persistenceModeOrigin{}
	if !cfg.PersistenceMode.IsNull() && !cfg.PersistenceMode.IsUnknown() {
		origin.configured = cfg.PersistenceMode.ValueString()
	} else {
		origin.unset = true
	}
	pgManaged := !cfg.ParameterGroupID.IsNull() && !cfg.ParameterGroupID.IsUnknown() && cfg.ParameterGroupID.ValueString() != ""

	createTimeout, diags := plan.Timeouts.Create(ctx, defaultCreateTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	body := map[string]any{
		"name":           plan.Name.ValueString(),
		"engine":         plan.Engine.ValueString(),
		"engine_version": plan.EngineVersion.ValueString(),
		"db_plan_id":     plan.DBPlanID.ValueString(),
		"vpc_id":         plan.VPCID.ValueString(),
		"vpc_subnet_id":  plan.VPCSubnetID.ValueString(),
	}
	if hg := effectiveLocationID(plan.LocationID, plan.HypervisorGroupID); hg != "" {
		body["location_id"] = hg
	}
	if !plan.ParameterGroupID.IsNull() && !plan.ParameterGroupID.IsUnknown() && plan.ParameterGroupID.ValueString() != "" {
		body["parameter_group_id"] = plan.ParameterGroupID.ValueString()
	}

	for key, value := range map[string]types.String{
		"cache_topology":   plan.CacheTopology,
		"persistence_mode": plan.PersistenceMode,
		"tls_mode":         plan.TLSMode,
	} {
		if !value.IsNull() && !value.IsUnknown() && value.ValueString() != "" {
			body[key] = value.ValueString()
		}
	}
	resp.Diagnostics.Append(r.checkPublicSubnetTLS(ctx, plan.Engine, plan.TLSMode, plan.VPCID, plan.VPCSubnetID)...)
	if resp.Diagnostics.HasError() {
		return
	}

	created, err := r.client.CreateManagedDatabase(ctx, body)
	if err != nil {
		resp.Diagnostics.Append(diagFromErr("Error creating managed database", err))
		return
	}
	id, _ := created["id"].(string)
	if id == "" {
		resp.Diagnostics.AddError("Error creating managed database", "the create response did not include a managed database id")
		return
	}

	// Persist the id immediately so a failed provisioning/wait still tracks the
	// resource for cleanup on the next destroy.
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(savePersistenceModeOrigin(ctx, resp.Private, origin)...)
	if pgManaged {
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, parameterGroupManagedKey, []byte("1"))...)
	}
	if resp.Diagnostics.HasError() {
		return
	}

	// ── ASYNC convergence: poll SHOW until status="active" ───────────────────
	// Lifecycle deploying → active; "error" is the terminal deploy failure.
	// Tolerance=3 absorbs transient transport blips that bypass the 429/5xx retry.
	waitErr := waiter.WaitFor(ctx, waiter.Options{
		Interval: pollInterval(),
		Timeout:  createTimeout,
		Refresh: waiter.StatePollerWithErrorTolerance(
			func() (map[string]any, error) { return r.client.GetManagedDatabase(ctx, id) },
			"status",
			[]string{"active"},
			[]string{"error"},
			3,
		),
	})
	if waitErr != nil {
		resp.Diagnostics.AddError(
			"Error waiting for managed database provisioning",
			fmt.Sprintf("managed database %s did not become active: %s", id, waitErr.Error()),
		)
		return
	}

	// Optionally rotate the password on create so the password attribute is set.
	password := types.StringValue("")
	if !plan.ResetPassword.IsNull() && !plan.ResetPassword.IsUnknown() && plan.ResetPassword.ValueString() != "" {
		pw, perr := r.rotatePassword(ctx, id, createTimeout)
		if perr != nil {
			resp.Diagnostics.Append(diagFromErr("Error setting managed database password", perr))
			return
		}
		password = pw
	}

	obj, err := r.client.GetManagedDatabase(ctx, id)
	if err != nil {
		resp.Diagnostics.Append(diagFromErr("Error reading managed database after provisioning", err))
		return
	}
	state := managedDatabaseStateFromAPI(obj, plan, origin)
	state.Password = password
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

// Read refreshes state from the API. A 404 means the database was deleted out of
// band - remove it from state so Terraform plans a recreate. The reset_password
// trigger and the captured password are write-only/server-only and are preserved
// from prior state (SHOW never returns them).
func (r *managedDatabaseResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state managedDatabaseModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	origin, odiags := loadPersistenceModeOrigin(ctx, req.Private)
	resp.Diagnostics.Append(odiags...)
	if resp.Diagnostics.HasError() {
		return
	}

	obj, err := r.client.GetManagedDatabase(ctx, state.ID.ValueString())
	if err != nil {
		if client.IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.Append(diagFromErr("Error reading managed database", err))
		return
	}

	resp.Diagnostics.Append(unprovenPlanWarning(obj)...)
	newState := managedDatabaseStateFromAPI(obj, state, origin)
	resp.Diagnostics.Append(parameterStatusWarning(newState.ParameterStatus)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, newState)...)
}

// Update applies the in-place mutations: a resize (db_plan_id change) via the
// resize PATCH, an engine version upgrade when engine_version changes, a
// parameter group apply/detach when parameter_group_id changes or moves from
// "later" to "now" while restart_pending, a password rotation when
// reset_password changes, and a replica resync when resync_replicas changes.
func (r *managedDatabaseResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state, cfg managedDatabaseModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	origin, odiags := loadPersistenceModeOrigin(ctx, req.Private)
	resp.Diagnostics.Append(odiags...)
	if resp.Diagnostics.HasError() {
		return
	}

	matchesEffective := !plan.PersistenceMode.IsNull() && !plan.PersistenceMode.IsUnknown() &&
		!state.EffectivePersistenceMode.IsNull() && !state.EffectivePersistenceMode.IsUnknown() &&
		plan.PersistenceMode.Equal(state.EffectivePersistenceMode)
	// Unknown means ModifyPlan left the value to the server, not that it changes.
	if !plan.PersistenceMode.IsUnknown() && !plan.PersistenceMode.Equal(state.PersistenceMode) && !matchesEffective {
		resp.Diagnostics.AddAttributeError(
			path.Root("persistence_mode"),
			"persistence_mode cannot be changed in place",
			"persistence_mode is a create-only setting. See effective_persistence_mode for the value currently running on the server.",
		)
		return
	}

	// N2: record user-configured persistence_mode on Update as well as Create so
	// a later server-side parameter-group change never triggers replacement.
	if !cfg.PersistenceMode.IsNull() && !cfg.PersistenceMode.IsUnknown() && cfg.PersistenceMode.ValueString() != "" {
		origin.configured = cfg.PersistenceMode.ValueString()
		origin.unset = false
		origin.imported = false
		resp.Diagnostics.Append(savePersistenceModeOrigin(ctx, resp.Private, origin)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	id := state.ID.ValueString()

	// Resize in place when the plan changed, and wait for the outcome.
	if !plan.DBPlanID.Equal(state.DBPlanID) {
		resp.Diagnostics.Append(resizeDatabaseAndWait(ctx, r.client, id, plan.DBPlanID.ValueString(), plan.Timeouts, "Error resizing managed database")...)
		if resp.Diagnostics.HasError() {
			return
		}
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("db_plan_id"), plan.DBPlanID)...)
	}

	hasPlanPG, hasStatePG, pgChanged, pgRemoving, pgRestartNow := parameterGroupPlanActions(plan, state)
	hasCfgPG := !cfg.ParameterGroupID.IsNull() && !cfg.ParameterGroupID.IsUnknown() && cfg.ParameterGroupID.ValueString() != ""
	pendingPG, pdiags := getPendingParameterGroup(ctx, req.Private)
	resp.Diagnostics.Append(pdiags...)
	if resp.Diagnostics.HasError() {
		return
	}
	clearAlreadyDone := isParameterGroupClearDone(pendingPG, plan, state, hasStatePG)
	if clearAlreadyDone {
		resp.Diagnostics.Append(setPendingParameterGroup(ctx, resp.Private, "")...)
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, parameterGroupManagedKey, nil)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}
	pgPendingRetry := !clearAlreadyDone && ((hasPlanPG && pendingPG == plan.ParameterGroupID.ValueString()) ||
		(plan.ParameterGroupID.IsNull() && pendingPG == parameterGroupApplyClearValue))
	versionChanging := !plan.EngineVersion.Equal(state.EngineVersion)
	applyTimeout, diags := plan.Timeouts.Update(ctx, defaultUpdateTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// If removing the parameter group AND upgrading in the same apply, detach
	// first so UpgradeVersionRequest does not refuse on the old group's version.
	pgDone := false
	if versionChanging && pgRemoving {
		resp.Diagnostics.Append(setPendingParameterGroup(ctx, resp.Private, parameterGroupApplyClearValue)...)
		pgBody := buildParameterGroupBody(plan)
		if settled, ok := r.applyParameterGroupAndWait(ctx, id, pgBody, plan, state, origin, applyTimeout, resp); !ok {
			if settled != nil {
				resp.Diagnostics.Append(resp.State.Set(ctx, *settled)...)
			}
			return
		}
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, parameterGroupManagedKey, nil)...)
		resp.Diagnostics.Append(setPendingParameterGroup(ctx, resp.Private, "")...)
		pgDone = true
	}

	// Engine version upgrade (follows task_id and engine_version; 6h default).
	if versionChanging {
		upgradeTimeout, udiags := plan.Timeouts.Update(ctx, defaultUpgradeTimeout)
		resp.Diagnostics.Append(udiags...)
		if resp.Diagnostics.HasError() {
			return
		}
		upgradePGID := ""
		if pgChanged && hasPlanPG {
			upgradePGID = plan.ParameterGroupID.ValueString()
			// N3: mark the group apply open BEFORE starting the upgrade so any
			// later failure leaves the next plan showing work to do and resends PATCH.
			resp.Diagnostics.Append(setPendingParameterGroup(ctx, resp.Private, upgradePGID)...)
			if hasCfgPG {
				resp.Diagnostics.Append(markParameterGroupConfigured(ctx, req.Private, resp.Private, upgradePGID)...)
			}
			if resp.Diagnostics.HasError() {
				return
			}
		}
		if err := r.upgradeEngineVersion(ctx, id, state.EngineVersion.ValueString(), plan.EngineVersion.ValueString(), upgradePGID, upgradeTimeout); err != nil {
			// T2: clear the pending mark ONLY when the upgrade POST itself was refused.
			var refErr *upgradeRequestRefusedError
			var apiErr *client.APIError
			if upgradePGID != "" && errors.As(err, &refErr) && errors.As(refErr.cause, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500 && apiErr.Reason != client.ReasonUpgradeInProgress {
				resp.Diagnostics.Append(setPendingParameterGroup(ctx, resp.Private, "")...)
			}
			resp.Diagnostics.Append(diagForUpgradeErr(err))
			return
		}
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("engine_version"), plan.EngineVersion)...)
	}

	// Apply or detach a parameter group when parameter_group_id changed, was
	// removed after being managed in config, parameter_group_restart moved from
	// "later" to "now" while parameter_status is "restart_pending", or a prior
	// apply stayed open in private state.
	if !pgDone && (pgChanged || pgRemoving || pgRestartNow || pgPendingRetry) {
		pendingTarget := parameterGroupApplyClearValue
		if hasPlanPG {
			pendingTarget = plan.ParameterGroupID.ValueString()
		}
		resp.Diagnostics.Append(setPendingParameterGroup(ctx, resp.Private, pendingTarget)...)
		if hasCfgPG {
			resp.Diagnostics.Append(markParameterGroupConfigured(ctx, req.Private, resp.Private, pendingTarget)...)
		}
		if resp.Diagnostics.HasError() {
			return
		}
		pgBody := buildParameterGroupBody(plan)
		if settled, ok := r.applyParameterGroupAndWait(ctx, id, pgBody, plan, state, origin, applyTimeout, resp); !ok {
			if settled != nil {
				resp.Diagnostics.Append(resp.State.Set(ctx, *settled)...)
			}
			return
		}
		resp.Diagnostics.Append(setPendingParameterGroup(ctx, resp.Private, "")...)
		if !hasPlanPG {
			resp.Diagnostics.Append(resp.Private.SetKey(ctx, parameterGroupManagedKey, nil)...)
		} else if hasCfgPG {
			resp.Diagnostics.Append(resp.Private.SetKey(ctx, parameterGroupManagedKey, []byte("1"))...)
		}
	} else if hasCfgPG && hasPlanPG && !pgChanged && !pgRemoving && !pgRestartNow && !pgPendingRetry {
		// N6: setting the same id takes ownership with no PATCH so a later removal works.
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, parameterGroupManagedKey, []byte("1"))...)
	}

	// Rotate the password when the trigger token changed (waits out task_running).
	password := state.Password
	if !plan.ResetPassword.Equal(state.ResetPassword) &&
		!plan.ResetPassword.IsNull() && !plan.ResetPassword.IsUnknown() && plan.ResetPassword.ValueString() != "" {
		pw, perr := r.rotatePassword(ctx, id, applyTimeout)
		if perr != nil {
			resp.Diagnostics.Append(diagFromErr("Error resetting managed database password", perr))
			return
		}
		password = pw
	}

	// Resync replicas when the trigger token changed (T9). Only meaningful on a
	// primary that already has replicas; a rejection (no eligible replicas, not
	// active, ...) surfaces as a plain Diagnostics error like the other actions.
	if !plan.ResyncReplicas.Equal(state.ResyncReplicas) &&
		!plan.ResyncReplicas.IsNull() && !plan.ResyncReplicas.IsUnknown() && plan.ResyncReplicas.ValueString() != "" {
		if err := r.client.ResyncManagedDatabaseReplicas(ctx, id); err != nil {
			resp.Diagnostics.Append(diagFromErr("Error resyncing managed database replicas", err))
			return
		}
	}

	obj, err := r.client.GetManagedDatabase(ctx, id)
	if err != nil {
		resp.Diagnostics.Append(diagFromErr("Error reading managed database after update", err))
		return
	}
	newState := managedDatabaseStateFromAPI(obj, plan, origin)
	newState.Password = password
	if pgRemoving && hasStatePG && obj["parameter_group_id"] == nil {
		newState.ParameterGroupID = types.StringNull()
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newState)...)
}

func isParameterGroupClearDone(pendingPG string, plan, state managedDatabaseModel, hasStatePG bool) bool {
	status := state.ParameterStatus.ValueString()
	return pendingPG == parameterGroupApplyClearValue &&
		plan.ParameterGroupID.IsNull() &&
		!hasStatePG &&
		status != "failed" &&
		status != "applying"
}

func parameterGroupPlanActions(plan, state managedDatabaseModel) (hasPlanPG, hasStatePG, pgChanged, pgRemoving, pgRestartNow bool) {
	hasPlanPG = !plan.ParameterGroupID.IsNull() && !plan.ParameterGroupID.IsUnknown() && plan.ParameterGroupID.ValueString() != ""
	hasStatePG = !state.ParameterGroupID.IsNull() && !state.ParameterGroupID.IsUnknown() && state.ParameterGroupID.ValueString() != ""
	pgChanged = hasPlanPG && !plan.ParameterGroupID.Equal(state.ParameterGroupID)
	pgRemoving = hasStatePG && plan.ParameterGroupID.IsNull()
	pgRestartNow = (hasPlanPG || (plan.ParameterGroupID.IsNull() && !hasStatePG)) &&
		state.ParameterGroupRestart.ValueString() == "later" &&
		plan.ParameterGroupRestart.ValueString() == "now" &&
		state.ParameterStatus.ValueString() == "restart_pending"
	return
}

func buildParameterGroupBody(plan managedDatabaseModel) map[string]any {
	body := map[string]any{}
	if plan.ParameterGroupID.IsNull() || plan.ParameterGroupID.IsUnknown() || plan.ParameterGroupID.ValueString() == "" {
		body["parameter_group_id"] = nil
	} else {
		body["parameter_group_id"] = plan.ParameterGroupID.ValueString()
	}
	if !plan.ParameterGroupRestart.IsNull() && !plan.ParameterGroupRestart.IsUnknown() && plan.ParameterGroupRestart.ValueString() != "" {
		body["restart"] = plan.ParameterGroupRestart.ValueString()
	}
	return body
}

// applyParameterGroupAndWait sends PATCH /database/{id}/parameter-group
// (waiting out 409 task_running right after an upgrade or restart) and then
// waits until parameter_status leaves "applying". A "failed" result returns an
// error and gives back the settled server state so the failed group is never
// saved as applied.
func (r *managedDatabaseResource) applyParameterGroupAndWait(
	ctx context.Context,
	id string,
	pgBody map[string]any,
	plan managedDatabaseModel,
	priorState managedDatabaseModel,
	origin persistenceModeOrigin,
	timeout time.Duration,
	resp *resource.UpdateResponse,
) (*managedDatabaseModel, bool) {
	var pgRes map[string]any
	err := waitWhileTaskRunning(ctx, timeout, func() error {
		var callErr error
		pgRes, callErr = r.client.ApplyDatabaseParameterGroupWithResult(ctx, id, pgBody)
		return callErr
	})
	if err != nil {
		resp.Diagnostics.Append(diagForParameterGroupErr(err))
		return nil, false
	}
	if pending, _ := pgRes["restart_pending"].(bool); pending {
		resp.Diagnostics.AddWarning(
			"Managed database restart pending",
			"Settings that need no restart were applied. The remaining settings are saved and take effect after the database restarts (change parameter_group_restart from \"later\" to \"now\", or use Restart in the panel).",
		)
	}

	readErrors := 0
	lastErrWasReadErr := false
	var lastDB map[string]any
	waitErr := waiter.WaitFor(ctx, waiter.Options{
		Interval: pollInterval(),
		Timeout:  timeout,
		Refresh: func() (string, bool, error) {
			db, err := r.client.GetManagedDatabase(ctx, id)
			if err != nil {
				if client.IsNotFound(err) {
					lastErrWasReadErr = true
					return "", false, err
				}
				readErrors++
				if readErrors > 3 {
					lastErrWasReadErr = true
					return "", false, err
				}
				lastErrWasReadErr = false
				return "reading", false, nil
			}
			readErrors = 0
			lastErrWasReadErr = false
			lastDB = db
			ps, present := db["parameter_status"]
			if !present || ps == nil {
				return "settled", true, nil
			}
			status, _ := ps.(string)
			switch status {
			case "":
				return "settled", true, nil
			case "applying":
				return status, false, nil
			case "failed":
				msg := "The host failed to apply the parameter group; the previous settings remain in place (parameter_status is \"failed\")."
				if le, _ := db["last_error"].(string); le != "" {
					msg += " Last error: " + le
				}
				return status, false, errors.New(msg)
			default:
				return status, true, nil
			}
		},
	})
	if waitErr != nil {
		if errors.Is(waitErr, context.DeadlineExceeded) && !lastErrWasReadErr {
			resp.Diagnostics.AddError(
				"Timed out waiting for parameter group apply",
				fmt.Sprintf("Stopped waiting after %s while parameter_status was still \"applying\" on managed database %s. The change may still finish on the server; check parameter_status before retrying.", timeout, id),
			)
			return nil, false
		}
		if lastDB != nil {
			settled := managedDatabaseStateFromAPI(lastDB, plan, origin)
			// Keep the server's actual parameter_group_id (including null) and the
			// prior parameter_group_restart on failure so retry stays visible.
			settled.ParameterGroupID = parameterGroupIDFromAPI(lastDB, types.StringNull())
			settled.ParameterGroupRestart = priorState.ParameterGroupRestart
			// The rotation and the resync come later in Update and never ran, so
			// their tokens stay as they were and the password on file still works.
			settled.ResetPassword = priorState.ResetPassword
			settled.ResyncReplicas = priorState.ResyncReplicas
			settled.Password = priorState.Password
			resp.Diagnostics.AddError("Error applying managed database parameter group", waitErr.Error())
			return &settled, false
		}
		resp.Diagnostics.AddError("Error applying managed database parameter group", waitErr.Error())
		return nil, false
	}
	return nil, true
}

// waitWhileTaskRunning retries fn only while the panel answers 409 task_running
// (guaranteed unchanged) up to timeout. Any other error stops immediately.
func waitWhileTaskRunning(ctx context.Context, timeout time.Duration, fn func() error) error {
	deadline := time.Now().Add(timeout)
	interval := pollInterval()
	for {
		err := fn()
		if err == nil {
			return nil
		}
		var apiErr *client.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != 409 || apiErr.Reason != client.ReasonTaskRunning {
			return err
		}
		if time.Now().Add(interval).After(deadline) {
			return &taskRunningTimeoutError{timeout: timeout, cause: err}
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if interval < 15*time.Second {
			next := time.Duration(float64(interval) * 1.5)
			if next > 15*time.Second {
				next = 15 * time.Second
			}
			interval = next
		}
	}
}

// upgradeEngineVersion starts an asynchronous engine version upgrade (sent once,
// never replayed) and follows task_id via GET /task/{id} together with
// engine_version from GET /database/{id}. When the task cannot be read (403/404
// or absent) or on 409 upgrade_in_progress, it falls back to engine_version and
// status (only treating [upgrade]-prefixed last_error lines as upgrade failures).
func (r *managedDatabaseResource) upgradeEngineVersion(ctx context.Context, id, priorVersion, targetVersion, parameterGroupID string, timeout time.Duration) error {
	priorLastError := ""
	if before, err := r.client.GetManagedDatabase(ctx, id); err == nil {
		priorLastError, _ = before["last_error"].(string)
	}

	attachedExisting := false
	taskID := ""
	res, err := r.client.UpgradeManagedDatabaseWithOptions(ctx, id, targetVersion, parameterGroupID)
	if err != nil {
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.Reason == client.ReasonUpgradeInProgress {
			if cur, gerr := r.client.GetManagedDatabase(ctx, id); gerr == nil {
				if st, _ := cur["status"].(string); st == "error" {
					msg := "An upgrade of this database did not finish. Contact support before changing it."
					if le, _ := cur["last_error"].(string); le != "" {
						msg += " Last error: " + le
					}
					return fmt.Errorf("%s: %w", msg, err)
				}
				if le, _ := cur["last_error"].(string); le != "" {
					priorLastError = le
				}
			}
			attachedExisting = true
			tflog.Info(ctx, "managed database upgrade already in progress; waiting for completion", map[string]any{
				"database_id":    id,
				"target_version": targetVersion,
			})
		} else {
			return &upgradeRequestRefusedError{cause: err}
		}
	} else {
		taskID = res.TaskID
		tflog.Info(ctx, "managed database upgrade queued", map[string]any{
			"database_id":    id,
			"target_version": targetVersion,
			"task_id":        taskID,
		})
	}

	taskUnreadable := taskID == ""
	sawUpgrading := false
	readErrors := 0
	lastErrWasReadErr := false
	lastProgressKey := ""
	lastLogAt := time.Now()

	waitErr := waiter.WaitFor(ctx, waiter.Options{
		Interval: pollInterval(),
		Timeout:  timeout,
		Refresh: func() (string, bool, error) {
			var task map[string]any
			if !taskUnreadable {
				var terr error
				task, terr = r.client.GetTask(ctx, taskID)
				if terr != nil {
					var apiErr *client.APIError
					if errors.As(terr, &apiErr) && (apiErr.Status == 403 || apiErr.Status == 404) {
						taskUnreadable = true
						tflog.Info(ctx, "upgrade task cannot be read; falling back to database status and version", map[string]any{
							"database_id": id,
							"task_id":     taskID,
							"status":      apiErr.Status,
						})
					} else {
						readErrors++
						if readErrors > 3 {
							lastErrWasReadErr = true
							return "", false, terr
						}
						lastErrWasReadErr = false
						return "reading_task", false, nil
					}
				}
			}

			db, derr := r.client.GetManagedDatabase(ctx, id)
			if derr != nil {
				if client.IsNotFound(derr) {
					lastErrWasReadErr = true
					return "", false, derr
				}
				readErrors++
				if readErrors > 3 {
					lastErrWasReadErr = true
					return "", false, derr
				}
				lastErrWasReadErr = false
				return "reading", false, nil
			}
			readErrors = 0
			lastErrWasReadErr = false

			status, _ := db["status"].(string)
			ver, _ := db["engine_version"].(string)
			lastErr, _ := db["last_error"].(string)
			if lastErr == "" {
				priorLastError = ""
			}
			if status == "upgrading" {
				sawUpgrading = true
			}

			taskStatus := ""
			taskMsg := ""
			taskProgress := any(nil)
			if task != nil {
				taskStatus = strings.ToLower(stringValue(task["status"]))
				taskMsg = stringValue(task["message"])
				taskProgress = task["progress"]
			}

			progressKey := fmt.Sprintf("%s|%s|%s|%v|%s", status, ver, taskStatus, taskProgress, taskMsg)
			if progressKey != lastProgressKey || time.Since(lastLogAt) >= 5*time.Minute {
				tflog.Info(ctx, "waiting for managed database upgrade", map[string]any{
					"database_id":    id,
					"target_version": targetVersion,
					"engine_version": ver,
					"status":         status,
					"task_id":        taskID,
					"task_status":    taskStatus,
					"task_progress":  taskProgress,
					"task_message":   taskMsg,
				})
				lastProgressKey = progressKey
				lastLogAt = time.Now()
			}

			// Primary path: follow the task returned by POST /upgrade.
			if task != nil {
				switch taskStatus {
				case "failed", "cancelled", "canceled":
					msg := taskMsg
					if msg == "" {
						msg = fmt.Sprintf("task %s ended with status %q", taskID, taskStatus)
					}
					if lastErr != "" && lastErr != msg && (strings.HasPrefix(lastErr, "[upgrade]") || taskMsg == "") {
						msg += " (" + lastErr + ")"
					}
					if status == "upgrading" {
						msg += " (database status is still \"upgrading\"; check status before retrying)"
					}
					return taskStatus, false, fmt.Errorf("version upgrade failed (task %s): %s", taskID, msg)
				case "done", "completed":
					if ver == targetVersion && (status == "active" || status == "") {
						return "active", true, nil
					}
					if status == "error" {
						msg := taskMsg
						if lastErr != "" && lastErr != msg && strings.HasPrefix(lastErr, "[upgrade]") {
							msg = lastErr
						}
						if msg == "" {
							msg = "status became \"error\""
						}
						return status, false, fmt.Errorf("version upgrade failed (task %s): %s", taskID, msg)
					}
					if status == "upgrading" {
						// The node may mark its task done just before reporting completion.
						return status, false, nil
					}
					if ver != "" && ver != targetVersion && (status == "active" || status == "") {
						if lastErr != "" {
							return status, false, fmt.Errorf("version upgrade ended at version %q instead of %q (task %s): %s", ver, targetVersion, taskID, lastErr)
						}
						return status, false, fmt.Errorf("version upgrade ended at version %q instead of %q (task %s)", ver, targetVersion, taskID)
					}
				default:
					if ver == targetVersion && (status == "active" || status == "") {
						return "active", true, nil
					}
					if status == "error" {
						msg := taskMsg
						if lastErr != "" && strings.HasPrefix(lastErr, "[upgrade]") {
							msg = lastErr
						}
						if msg == "" {
							msg = "status became \"error\""
						}
						return status, false, fmt.Errorf("version upgrade failed (task %s): %s", taskID, msg)
					}
				}
				if status == "" {
					return "pending", false, nil
				}
				return status, false, nil
			}

			// Fallback path (no task_id, unreadable task 403/404, or attached to 409 upgrade_in_progress).
			if ver == targetVersion && (status == "active" || status == "") {
				return "active", true, nil
			}
			if attachedExisting && ver != "" && ver != priorVersion && ver != targetVersion && (status == "active" || status == "") {
				return status, false, fmt.Errorf("an upgrade was already running (its target version is not exposed by the API) and finished at version %q instead of requested %q", ver, targetVersion)
			}
			if status == "error" {
				if lastErr != "" {
					return status, false, fmt.Errorf("version upgrade failed: %s", lastErr)
				}
				return status, false, fmt.Errorf("version upgrade failed with status \"error\"")
			}
			if strings.HasPrefix(lastErr, "[upgrade]") && ver != targetVersion && (sawUpgrading || lastErr != priorLastError) {
				return status, false, fmt.Errorf("version upgrade failed: %s", lastErr)
			}
			if sawUpgrading && (status == "active" || status == "") && ver == priorVersion && (attachedExisting || lastErr != priorLastError) {
				if lastErr != "" {
					return status, false, fmt.Errorf("version upgrade finished without reaching version %q (still at %q): %s", targetVersion, ver, lastErr)
				}
				return status, false, fmt.Errorf("existing upgrade finished without reaching version %q (still at %q)", targetVersion, ver)
			}
			if status == "" {
				return "pending", false, nil
			}
			return status, false, nil
		},
	})
	if waitErr != nil {
		if errors.Is(waitErr, context.DeadlineExceeded) && !lastErrWasReadErr {
			taskNote := ""
			if taskID != "" {
				taskNote = fmt.Sprintf(" (task %s)", taskID)
			}
			return fmt.Errorf("stopped waiting after %s for managed database %s to upgrade to version %s%s. The upgrade continues running in the background; do not start another upgrade while it runs. Run refresh or check the database/task in the panel, or re-run apply to keep waiting", timeout, id, targetVersion, taskNote)
		}
		return waitErr
	}
	return nil
}

func stringValue(v any) string {
	s, _ := v.(string)
	return s
}

func diagForUpgradeErr(err error) diag.Diagnostic {
	var apiErr *client.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Reason {
		case "parameter_group_version_mismatch":
			return diag.NewErrorDiagnostic(
				"Parameter group incompatible with target version",
				fmt.Sprintf("The attached parameter group belongs to another engine version. Set parameter_group_id to a group for the target version in the same apply, set that group to all versions, or remove parameter_group_id to return to platform settings. Server message: %s", apiErr.Message),
			)
		case client.ReasonNodeUpgradeRequired:
			return diag.NewErrorDiagnostic(
				"Host update required",
				fmt.Sprintf("The host running this database needs an update before its engine can be upgraded. Ask your platform administrator to update the host. Server message: %s", apiErr.Message),
			)
		}
	}
	return diag.NewErrorDiagnostic("Error upgrading managed database version", err.Error())
}

// diagForParameterGroupErr translates typed parameter-group apply refusals into
// actionable diagnostics explaining what attribute to set.
func diagForParameterGroupErr(err error) diag.Diagnostic {
	var trErr *taskRunningTimeoutError
	if errors.As(err, &trErr) {
		return diag.NewErrorDiagnostic(
			"Timed out waiting for running operation",
			trErr.Error(),
		)
	}
	var apiErr *client.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Reason {
		case client.ReasonRestartConfirmationRequired:
			return diag.NewErrorDiagnostic(
				"Database restart confirmation required",
				fmt.Sprintf("Applying this parameter group requires restarting the database, which cuts active connections. Set parameter_group_restart = \"now\" to restart immediately, or parameter_group_restart = \"later\" to apply live settings now and keep the rest until the next restart. Server message: %s", apiErr.Message),
			)
		case client.ReasonNodeUpgradeRequired:
			return diag.NewErrorDiagnostic(
				"Host update required",
				fmt.Sprintf("The host running this database needs an update before this parameter group change can be applied. Ask your platform administrator to update the host. Server message: %s", apiErr.Message),
			)
		}
	}
	return diagFromErr("Error applying managed database parameter group", err)
}

// Delete removes the managed database. DELETE flips status->"destroying", bills
// the final hours, destroys the backing instance (releasing its public IP), and
// soft-deletes the row, so a subsequent SHOW 404s. Temporary 409 refusals
// (public_ip_operation_in_flight and database_delete_refused) are repeated
// within the delete timeout; a 404 on a repeat means the database is already
// gone. After a 200 acceptance, we poll GetManagedDatabase until it reports 404
// (IsNotFound) as the convergence signal. Any other refusal (e.g. a primary
// that still has replicas) fails immediately.
func (r *managedDatabaseResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state managedDatabaseModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	deleteTimeout, diags := state.Timeouts.Delete(ctx, defaultDeleteTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	id := state.ID.ValueString()
	deleteBackups := state.DeleteBackups.ValueBool()
	alreadyGone, pollTimeout, err := deleteDatabaseWithRetry(ctx, deleteTimeout, func() error {
		_, err := r.client.DeleteManagedDatabaseWithBackups(ctx, id, deleteBackups)
		return err
	})
	if err != nil {
		resp.Diagnostics.Append(diagFromErr("Error deleting managed database", err))
		return
	}
	if alreadyGone {
		return
	}
	if pollTimeout <= 0 {
		pollTimeout = time.Nanosecond
	}

	waitErr := waiter.WaitFor(ctx, waiter.Options{
		Interval: pollInterval(),
		Timeout:  pollTimeout,
		Refresh: func() (string, bool, error) {
			_, err := r.client.GetManagedDatabase(ctx, id)
			if err != nil {
				if client.IsNotFound(err) {
					return "deleted", true, nil
				}
				return "", false, err
			}
			return "destroying", false, nil
		},
	})
	if waitErr != nil {
		resp.Diagnostics.AddError(
			"Error waiting for managed database deletion",
			fmt.Sprintf("managed database %s was not removed: %s", id, waitErr.Error()),
		)
		return
	}
}

// ImportState lets `terraform import iaas_managed_database.x <uuid>` adopt an
// existing database; the next Read populates the readable attributes. The
// write-only reset_password trigger and the captured password cannot be read
// back, so they are added to the lifecycle test's ImportStateVerifyIgnore.
func (r *managedDatabaseResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, persistenceModeImportedKey, []byte("1"))...)
}

// rotatePassword invokes the reset-password action (waiting out 409 task_running)
// and returns the new cleartext password as a Sensitive types.String. The
// reset-password endpoint is the only one that returns a password.
func (r *managedDatabaseResource) rotatePassword(ctx context.Context, id string, timeout time.Duration) (types.String, error) {
	var res map[string]any
	err := waitWhileTaskRunning(ctx, timeout, func() error {
		var callErr error
		res, callErr = r.client.ResetManagedDatabasePassword(ctx, id)
		return callErr
	})
	if err != nil {
		return types.StringNull(), err
	}
	if pw, ok := res["password"].(string); ok && pw != "" {
		return types.StringValue(pw), nil
	}
	// Action succeeded but no password echoed - leave it empty rather than fail.
	return types.StringValue(""), nil
}

// managedDatabaseStateFromAPI builds the model from a SHOW managed_database object.
// The immutable inputs' authoritative value is the plan/state; the computed
// connection fields come from the API. host is extracted from the nested
// public_ip{ip} object; username maps from admin_user. The write-only
// reset_password trigger and the captured password are preserved verbatim from the
// prior model (SHOW never returns them).
func managedDatabaseStateFromAPI(obj map[string]any, prior managedDatabaseModel, origin persistenceModeOrigin) managedDatabaseModel {
	port := int64FromAPI(obj, "port", prior.Port)
	if p, ok := client.ManagedDatabaseConnectionPort(obj); ok {
		port = types.Int64Value(int64(p))
	}
	effectivePersistence := cacheStringFromAPI(obj, "persistence_mode", types.StringNull())
	var persistence types.String
	switch {
	case origin.configured != "":
		persistence = types.StringValue(origin.configured)
	case origin.unset || origin.imported:
		persistence = cacheStringFromAPI(obj, "persistence_mode", prior.PersistenceMode)
	case !prior.PersistenceMode.IsNull() && !prior.PersistenceMode.IsUnknown():
		// Legacy state without Private metadata: keep prior value so a server or
		// parameter-group change never forces replacement.
		persistence = prior.PersistenceMode
	default:
		persistence = cacheStringFromAPI(obj, "persistence_mode", prior.PersistenceMode)
	}
	paramStatus := optionalStringFromAPI(obj, "parameter_status", prior.ParameterStatus)
	if paramStatus.IsUnknown() {
		paramStatus = types.StringNull()
	}
	return managedDatabaseModel{
		CacheTopology:            cacheStringFromAPI(obj, "cache_topology", prior.CacheTopology),
		PersistenceMode:          persistence,
		EffectivePersistenceMode: effectivePersistence,
		TLSMode:                  cacheStringFromAPI(obj, "tls_mode", prior.TLSMode),
		RestartRequired:          types.BoolValue(client.ManagedDatabaseRestartRequired(obj)),
		ParameterStatus:          paramStatus,

		ID:            stringFromAPI(obj, "id", prior.ID),
		Name:          stringOrPrior(obj, "name", prior.Name),
		Engine:        stringOrPrior(obj, "engine", prior.Engine),
		EngineVersion: stringOrPrior(obj, "engine_version", prior.EngineVersion),
		DBPlanID:      provenPlanFromAPI(obj, prior.DBPlanID),
		VPCID:         stringOrPrior(obj, "vpc_id", prior.VPCID),

		// vpc_subnet_id IS returned by SHOW; preserve prior when absent.
		VPCSubnetID:           optionalStringFromAPI(obj, "vpc_subnet_id", prior.VPCSubnetID),
		HypervisorGroupID:     hypervisorGroupIDFromAPI(obj, prior.HypervisorGroupID),
		LocationID:            locationIDOptionalFromAPI(obj, prior.LocationID),
		ParameterGroupID:      parameterGroupIDFromAPI(obj, prior.ParameterGroupID),
		ParameterGroupRestart: prior.ParameterGroupRestart,

		// Write-only triggers - never in SHOW; preserve prior verbatim.
		ResetPassword:  prior.ResetPassword,
		ResyncReplicas: prior.ResyncReplicas,
		DeleteBackups:  prior.DeleteBackups,

		// Computed read-only.
		Status:   stringFromAPI(obj, "status", prior.Status),
		Host:     nestedStringFromAPI(obj, "public_ip", "ip", prior.Host),
		Port:     port,
		Username: computedStringFromAPI(obj, "admin_user", prior.Username),
		Role:     dbRoleFromAPI(obj, prior.Role),

		// last_error/error_acknowledged (T9) are plain server-mutable columns
		// returned by SHOW like status - no write-only preservation needed.
		LastError:         optionalStringFromAPI(obj, "last_error", prior.LastError),
		ErrorAcknowledged: boolFromIntAPI(obj, "error_acknowledged", prior.ErrorAcknowledged),
		RestoredFrom:      restoredFromObjectFromAPI(obj),

		// password is captured from the reset-password action, never from SHOW -
		// preserve prior (the caller overrides it after a rotation).
		Password: prior.Password,

		Timeouts: prior.Timeouts,
	}
}

// parameterGroupIDFromAPI reads parameter_group_id from SHOW. A present JSON
// null clears the attribute to null (for example after a failed apply or an
// out-of-band detach); only an absent key preserves a known prior value.
func parameterGroupIDFromAPI(obj map[string]any, prior types.String) types.String {
	raw, present := obj["parameter_group_id"]
	if !present {
		if prior.IsUnknown() {
			return types.StringNull()
		}
		return prior
	}
	if raw == nil {
		return types.StringNull()
	}
	if s, ok := raw.(string); ok && s != "" {
		return types.StringValue(s)
	}
	return types.StringNull()
}

var restoredFromAttrTypes = map[string]attr.Type{
	"backup_id":      types.StringType,
	"source_name":    types.StringType,
	"taken_at":       types.StringType,
	"engine_version": types.StringType,
}

// restoredFromObjectFromAPI maps the optional restored_from object of SHOW into a
// types.Object. An absent or null value is a known null object (the database was not
// restored); a missing member is null. Always known after read, never unknown.
func restoredFromObjectFromAPI(obj map[string]any) types.Object {
	raw, ok := obj["restored_from"]
	if !ok || raw == nil {
		return types.ObjectNull(restoredFromAttrTypes)
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return types.ObjectNull(restoredFromAttrTypes)
	}
	str := func(k string) attr.Value {
		if v, ok := m[k].(string); ok {
			return types.StringValue(v)
		}
		return types.StringNull()
	}
	o, _ := types.ObjectValue(restoredFromAttrTypes, map[string]attr.Value{
		"backup_id":      str("backup_id"),
		"source_name":    str("source_name"),
		"taken_at":       str("taken_at"),
		"engine_version": str("engine_version"),
	})
	return o
}

// dbRoleFromAPI reads the role field, defaulting an absent/empty value to
// "primary" (the server leaves role null for a standalone primary until a replica
// is attached). Kept known-after-apply for the Computed attribute.
func dbRoleFromAPI(obj map[string]any, fallback types.String) types.String {
	raw, ok := obj["role"]
	if ok && raw != nil {
		if s, ok := raw.(string); ok && s != "" {
			return types.StringValue(s)
		}
	}
	if !fallback.IsNull() && !fallback.IsUnknown() && fallback.ValueString() != "" {
		return fallback
	}
	return types.StringValue("primary")
}
