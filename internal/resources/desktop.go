package resources

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/hypervisor-io/terraform-provider-iaas/client"
	"github.com/hypervisor-io/terraform-provider-iaas/waiter"
)

// Interface assertions - desktop is the Virtual Desktop (Beta) resource for ONE
// server. It follows the golden async pattern of iaas_instance (an action that
// queues platform work, then a waiter that polls to a terminal state) with the
// write-only trigger tokens of iaas_managed_database (reset_password) for the
// imperative actions, and the flattened nested-object convention of the
// instance rescue block (user_*, session_*) instead of computed single-nested
// attributes (see the instanceModel rescue comment for why).
//
// Lifecycle mapped onto the customer API (task 356 contract):
//
//	Create  POST   /instance/{id}/desktop          enable (mode, user, ...)
//	                                                async: poll the GET until
//	                                                busy clears and state is
//	                                                ready (attention = error).
//	Read    GET    /instance/{id}/desktop          desktop null = gone (drift).
//	Update  PUT    /instance/{id}/desktop          clipboard change.
//	        POST   /instance/{id}/desktop          re-enter existing Windows
//	                                                credentials (user "keep").
//	        PUT    /instance/{id}/desktop/user     user/username/display_name
//	                                                change (set-user).
//	        POST   /instance/{id}/desktop/retry    retry_setup trigger
//	                                                (retry_reset = the reset
//	                                                flag); async, poll the GET.
//	        DELETE /instance/{id}/desktop/session  end_session trigger.
//	        POST   /instance/{id}/desktop/password reset_password trigger; the
//	                                                one-time password lands in
//	                                                the sensitive password
//	                                                attribute.
//	Delete  DELETE /instance/{id}/desktop          disable; the desktop is gone
//	                                                from the GET immediately,
//	                                                which the delete waiter
//	                                                confirms.
//	Import  the server id; the GET rebuilds the state.
//
// The generated portal password (enable with user="new", the password
// endpoint, set-user with "new") is returned by the API exactly ONCE and never
// by any read: it is marked Sensitive, is never logged, and is preserved in
// state verbatim like the managed-database password.
var (
	_ resource.Resource                   = &desktopResource{}
	_ resource.ResourceWithConfigure      = &desktopResource{}
	_ resource.ResourceWithImportState    = &desktopResource{}
	_ resource.ResourceWithModifyPlan     = &desktopResource{}
	_ resource.ResourceWithValidateConfig = &desktopResource{}
)

// Default timeouts. Create and update can queue a full desktop setup (which
// waits for the server to be running with no live task), so they share the
// longer instance-create default; disable removes the desktop row immediately.
const (
	defaultDesktopCreateTimeout = 30 * time.Minute
	defaultDesktopUpdateTimeout = 30 * time.Minute
	defaultDesktopDeleteTimeout = 10 * time.Minute

	// defaultDesktopPollInterval matches the panel's own cadence: the desktop
	// tab refreshes every 10 seconds while preparing. The waiter's capped
	// backoff grows it to 30 seconds, the panel's idle cadence, so the poll is
	// never a tight loop.
	defaultDesktopPollInterval = 10 * time.Second
)

// desktopPollInterval returns the waiter poll interval. IAAS_DESKTOP_POLL_INTERVAL
// (a Go duration string such as "1ms") overrides it - the same TEST-ONLY seam
// iaas_instance uses so mock-backed lifecycle tests converge without sleeping.
func desktopPollInterval() time.Duration {
	if v := os.Getenv("IAAS_DESKTOP_POLL_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return defaultDesktopPollInterval
}

// NewDesktopResource is the resource constructor registered with the provider.
func NewDesktopResource() resource.Resource {
	return &desktopResource{}
}

// desktopResource manages an iaas_desktop: Virtual Desktop access (Beta) for
// one Cloud Service server.
type desktopResource struct {
	client *client.Client
}

// desktopModel maps the Terraform state/plan for iaas_desktop.
//
// Field groups:
//   - identity: id (the server id) and instance_id (Required, replace).
//   - enable inputs: mode (replace), user/username/display_name (write-only
//     echo; a change drives set-user), admin (replace, managed only),
//     windows_username/windows_domain (existing mode, refreshed from the GET)
//     and windows_password (existing mode, write-only, sensitive).
//   - settings: clipboard (updatable in place via the PUT).
//   - ACTION triggers (write-only, managed-database style): retry_setup with
//     its retry_reset flag, end_session, reset_password.
//   - server-managed computed: state, reachable, notice, busy, needs_reset and
//     the flattened user_* and session_* fields of the GET.
//   - password: the ONE-TIME generated portal password, sensitive, never
//     returned by any read, preserved verbatim once captured.
type desktopModel struct {
	ID         types.String `tfsdk:"id"`
	InstanceID types.String `tfsdk:"instance_id"`

	// Enable inputs.
	Mode            types.String `tfsdk:"mode"`
	User            types.String `tfsdk:"user"`
	Username        types.String `tfsdk:"username"`
	DisplayName     types.String `tfsdk:"display_name"`
	Admin           types.Bool   `tfsdk:"admin"`
	WindowsUsername types.String `tfsdk:"windows_username"`
	WindowsPassword types.String `tfsdk:"windows_password"`
	WindowsDomain   types.String `tfsdk:"windows_domain"`

	// Settings (updatable in place).
	Clipboard types.String `tfsdk:"clipboard"`

	// Action triggers (write-only).
	RetrySetup    types.String `tfsdk:"retry_setup"`
	RetryReset    types.Bool   `tfsdk:"retry_reset"`
	EndSession    types.String `tfsdk:"end_session"`
	ResetPassword types.String `tfsdk:"reset_password"`

	// Computed desktop state.
	State      types.String `tfsdk:"state"`
	Reachable  types.Bool   `tfsdk:"reachable"`
	Notice     types.String `tfsdk:"notice"`
	Busy       types.Bool   `tfsdk:"busy"`
	NeedsReset types.Bool   `tfsdk:"needs_reset"`

	// The ONE-TIME generated portal password (sensitive, write-once).
	Password types.String `tfsdk:"password"`

	// Flattened desktop.user (null when nobody opens the desktop).
	UserID          types.String `tfsdk:"user_id"`
	UserUsername    types.String `tfsdk:"user_username"`
	UserDisplayName types.String `tfsdk:"user_display_name"`
	UserTotp        types.Bool   `tfsdk:"user_totp"`
	UserCanEdit     types.Bool   `tfsdk:"user_can_edit"`

	// Flattened desktop.session (null when no session is live).
	SessionClient  types.String `tfsdk:"session_client"`
	SessionAddress types.String `tfsdk:"session_address"`
	SessionSince   types.String `tfsdk:"session_since"`

	Timeouts timeouts.Value `tfsdk:"timeouts"`
}

// Metadata sets the resource type name -> "<provider>_desktop" -> "iaas_desktop".
func (r *desktopResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_desktop"
}

// Schema describes the iaas_desktop resource.
func (r *desktopResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Manages Virtual Desktop access (Beta) for one Cloud Service server: enabling it " +
			"(managed or existing Windows credentials), its clipboard setting, its desktop user, and " +
			"disabling it. Enabling and a retry are ASYNCHRONOUS: the platform writes the desktop row, " +
			"queues the preparation and this resource polls the desktop until the setup settles - state " +
			"\"ready\" succeeds, state \"attention\" fails with the platform's notice (the desktop then " +
			"stays in state so a retry_setup trigger can queue another attempt). The setup waits for the " +
			"server to be running with no live task, so enabling on a server that is still deploying " +
			"simply takes longer. The generated portal password (enable with user = \"new\", the " +
			"reset_password trigger, or set-user with \"new\") is returned by the platform exactly ONCE " +
			"and never by any read: it is stored in the sensitive password attribute and is lost when " +
			"the state is lost - rotate it with reset_password. Import uses the server id.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:    true,
				Description: "UUID of the server the desktop belongs to (the same value as instance_id).",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"instance_id": schema.StringAttribute{
				Required: true,
				Description: "UUID of the Cloud Service server (iaas_instance) to give desktop access to. " +
					"The server must support desktop access (a Windows server that is not suspended; a " +
					"server that cannot is refused with 422 not_available). Changing this forces a new " +
					"resource.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"mode": schema.StringAttribute{
				Required: true,
				Description: "How the Windows account is provided: \"managed\" (the platform creates and " +
					"manages the Windows account) or \"existing\" (the platform is given the credentials of " +
					"an existing Windows account). Changing the mode forces a new resource (the desktop is " +
					"disabled and enabled again).",
				Validators: []validator.String{stringvalidator.OneOf("managed", "existing")},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"user": schema.StringAttribute{
				Optional: true,
				Description: "Who opens the desktop: \"new\" (create a desktop user; username is then " +
					"required and the generated portal password is returned once), the UUID of an existing " +
					"desktop user of the account, or \"keep\" (only when re-entering existing Windows " +
					"credentials on an already-enabled existing desktop - never valid at create). Required " +
					"at create. WRITE-ONLY echo: the platform does not return the choice, so the value is " +
					"kept from configuration; the assigned user is visible in user_id/user_username. " +
					"Changing it (or username while this is \"new\") gives the server to another desktop " +
					"user through the set-user API; assigning the same user changes nothing.",
			},
			"username": schema.StringAttribute{
				Optional: true,
				Description: "Desktop user name for user = \"new\": 1-64 characters, lowercased and " +
					"checked as [a-z0-9][a-z0-9._@-]{0,63}, unique per account. Changing it while user is " +
					"\"new\" creates and assigns a NEW desktop user (with a new one-time password). " +
					"WRITE-ONLY: not returned by the platform (see user_username for the assigned user).",
				Validators: []validator.String{stringvalidator.LengthBetween(1, 64)},
			},
			"display_name": schema.StringAttribute{
				Optional: true,
				Description: "Optional display name (up to 100 characters) of the desktop user created or " +
					"assigned. Changing it alone updates the assigned user's display name in place. " +
					"WRITE-ONLY: not returned by the platform (see user_display_name).",
				Validators: []validator.String{stringvalidator.LengthAtMost(100)},
			},
			"admin": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Description: "Managed mode only: whether the desktop user opens the desktop as a Windows " +
					"administrator (default false). Set at enable; changing it forces a new resource " +
					"(desktop access is disabled and enabled again).",
				PlanModifiers: []planmodifier.Bool{
					// Keep the state value when unconfigured, so only a real
					// configuration change triggers the replacement.
					boolplanmodifier.UseStateForUnknown(),
					boolplanmodifier.RequiresReplace(),
				},
			},
			"windows_username": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: "Existing mode only: the Windows account name (up to 64 characters) the " +
					"platform is given at enable. Changing it (with windows_password) re-enters the " +
					"credentials on the already-enabled desktop. Read back from the platform; in managed " +
					"mode it is the account name the platform manages.",
				Validators: []validator.String{stringvalidator.LengthAtMost(64)},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"windows_password": schema.StringAttribute{
				Optional:  true,
				Sensitive: true,
				Description: "Existing mode only: the password of the existing Windows account (up to 256 " +
					"characters, never trimmed). WRITE-ONLY and sensitive: the platform never returns it; " +
					"changing it re-enters the credentials on the already-enabled desktop.",
				Validators: []validator.String{stringvalidator.LengthAtMost(256)},
			},
			"windows_domain": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: "Existing mode only: optional Windows domain (up to 64 characters; letters, " +
					"digits, dots, hyphens). Changing it re-enters the credentials. Read back from the " +
					"platform (empty when there is no domain).",
				Validators: []validator.String{stringvalidator.LengthAtMost(64)},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"clipboard": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: "Clipboard direction between the local machine and the desktop: \"both\", " +
					"\"in\", \"out\" or \"off\". Updated in place through the settings API; read back from " +
					"the platform.",
				Validators: []validator.String{stringvalidator.OneOf("both", "in", "out", "off")},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"retry_setup": schema.StringAttribute{
				Optional: true,
				Description: "Write-only trigger token: changing this value queues another desktop setup " +
					"(the retry API) and waits for it to settle, exactly like the wait at create. Use it " +
					"when state is \"attention\" or a setup stalled. Its actual value is arbitrary - use a " +
					"timestamp or version string. Not returned by the platform.",
			},
			"retry_reset": schema.BoolAttribute{
				Optional: true,
				Description: "Sent as the reset flag with the retry_setup trigger: true confirms a password " +
					"reset and only applies while needs_reset is true (the attention reason is a password " +
					"mismatch); otherwise the platform ignores it. Consulted only when retry_setup changes.",
			},
			"end_session": schema.StringAttribute{
				Optional: true,
				Description: "Write-only trigger token: changing this value ends the live desktop session " +
					"(if any). Its actual value is arbitrary. Not returned by the platform.",
			},
			"reset_password": schema.StringAttribute{
				Optional: true,
				Description: "Write-only trigger token: changing this value creates a new ONE-TIME portal " +
					"password for the desktop user of this server (all of that user's sign-ins end and the " +
					"password must be changed at the next sign-in) and stores it in the sensitive password " +
					"attribute. Its actual value is arbitrary. Not returned by the platform.",
			},
			"state": schema.StringAttribute{
				Computed: true,
				Description: "Desktop state: \"preparing\" (a setup is queued or running), \"ready\", or " +
					"\"attention\" (something needs doing; see notice and needs_reset). Server-mutable.",
			},
			"reachable": schema.BoolAttribute{
				Computed:    true,
				Description: "Whether a ready desktop has a route to be reached on. Server-mutable.",
			},
			"notice": schema.StringAttribute{
				Computed: true,
				Description: "Plain customer sentence when there is something to know or do; null " +
					"otherwise. Server-mutable.",
			},
			"busy": schema.BoolAttribute{
				Computed:    true,
				Description: "True while a setup command is queued or in flight. Server-mutable.",
			},
			"needs_reset": schema.BoolAttribute{
				Computed: true,
				Description: "True when a password reset must be confirmed with the retry_setup trigger " +
					"and retry_reset = true. Server-mutable.",
			},
			"password": schema.StringAttribute{
				Computed:  true,
				Sensitive: true,
				Description: "The generated portal password, returned by the platform exactly ONCE (enable " +
					"with user = \"new\", the reset_password trigger, or set-user with \"new\") and never " +
					"by any read. Sensitive; preserved in state verbatim once captured and null when no " +
					"password was generated. If lost, rotate it with reset_password.",
			},
			"user_id": schema.StringAttribute{
				Computed:    true,
				Description: "UUID of the desktop user currently assigned to this desktop; null when nobody opens it.",
			},
			"user_username": schema.StringAttribute{
				Computed:    true,
				Description: "User name of the assigned desktop user; null when nobody opens the desktop.",
			},
			"user_display_name": schema.StringAttribute{
				Computed:    true,
				Description: "Display name of the assigned desktop user; null when absent.",
			},
			"user_totp": schema.BoolAttribute{
				Computed: true,
				Description: "Whether the assigned desktop user signs in with authenticator codes; null " +
					"when nobody opens the desktop. Enrolling codes is a panel-only action.",
			},
			"user_can_edit": schema.BoolAttribute{
				Computed:    true,
				Description: "Whether the caller may manage the assigned desktop user; null when absent.",
			},
			"session_client": schema.StringAttribute{
				Computed:    true,
				Description: "Kind of client of the live session (\"app\" or \"web\"); null when no session is live.",
			},
			"session_address": schema.StringAttribute{
				Computed:    true,
				Description: "Client address of the live session; null when absent or no session is live.",
			},
			"session_since": schema.StringAttribute{
				Computed:    true,
				Description: "When the live session started (ISO-8601); null when no session is live.",
			},
		},
		Blocks: map[string]schema.Block{
			// The timeouts nested block (create/update/delete) is the async-resource
			// timeouts pattern: create and update bound the desktop-setup wait.
			"timeouts": timeouts.Block(ctx, timeouts.Opts{
				Create: true,
				Update: true,
				Delete: true,
			}),
		},
	}
}

// Configure pulls the shared *client.Client from the provider. It tolerates a
// nil ProviderData (the framework calls Configure once with nil data before the
// provider's own Configure has run).
func (r *desktopResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// ValidateConfig refuses, at plan time, the input combinations the enable API
// can never accept, so the user gets a clear attribute error instead of a 422
// at apply:
//   - user = "keep" at create (keep is only for re-entering existing Windows
//     credentials on an already-enabled existing desktop);
//   - the windows_* credentials in managed mode (they belong to mode
//     "existing" only);
//   - admin = true in existing mode (the platform manages administrators only
//     in managed mode).
func (r *desktopResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config desktopModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if config.Mode.IsNull() || config.Mode.IsUnknown() {
		return
	}
	managed := config.Mode.ValueString() == "managed"
	for _, f := range []struct {
		path  path.Path
		value types.String
		name  string
	}{
		{path.Root("windows_username"), config.WindowsUsername, "windows_username"},
		{path.Root("windows_password"), config.WindowsPassword, "windows_password"},
		{path.Root("windows_domain"), config.WindowsDomain, "windows_domain"},
	} {
		if managed && !f.value.IsNull() && !f.value.IsUnknown() {
			resp.Diagnostics.AddAttributeError(f.path, "Invalid desktop mode for this field",
				fmt.Sprintf("%s is only valid with mode = \"existing\"; a managed desktop's Windows account is created and managed by the platform.", f.name))
		}
	}
	if !managed && !config.Admin.IsNull() && !config.Admin.IsUnknown() && config.Admin.ValueBool() {
		resp.Diagnostics.AddAttributeError(path.Root("admin"), "Invalid desktop mode for this field",
			"admin = true is only valid with mode = \"managed\"; the platform manages Windows administrators only on managed desktops.")
	}
}

// ModifyPlan refuses user = "keep" on a CREATE (there is no already-enabled
// existing desktop to re-enter at create; the platform answers 422
// invalid_request). On update, "keep" is legitimate (a windows_* change
// re-enters the credentials), so only a null state is checked.
func (r *desktopResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || !req.State.Raw.IsNull() {
		return // destroy, or an update where "keep" may be valid
	}
	var user types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("user"), &user)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !user.IsNull() && !user.IsUnknown() && user.ValueString() == "keep" {
		resp.Diagnostics.AddAttributeError(path.Root("user"), "Invalid user at create",
			"user = \"keep\" is only for re-entering existing Windows credentials on an already-enabled existing desktop; at create use \"new\" or the UUID of an existing desktop user.")
	}
}

// Create enables desktop access on the server and waits for the asynchronous
// setup to settle:
//
//  1. POST the enable (sent once: it writes the desktop row and may generate a
//     ONE-TIME password that a replay would burn).
//  2. Save id/instance_id into state BEFORE the wait so a failed or timed-out
//     setup still tracks the half-created desktop and a destroy can disable it.
//  3. Poll the GET until busy clears and state is "ready" ("attention" is a
//     terminal error carrying the platform's notice).
//  4. Hydrate the computed fields from the GET; the write-only inputs are
//     echoed from the plan and the captured one-time password is stored.
func (r *desktopResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan desktopModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if plan.User.IsNull() || plan.User.IsUnknown() || plan.User.ValueString() == "" {
		resp.Diagnostics.AddAttributeError(path.Root("user"), "Missing desktop user",
			"user is required to enable desktop access: \"new\" (create a desktop user; username is then required), or the UUID of an existing desktop user of the account.")
		return
	}

	createTimeout, diags := plan.Timeouts.Create(ctx, defaultDesktopCreateTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	id := plan.InstanceID.ValueString()
	// The plan's id is unknown at create; make it concrete so every state write
	// (including the failure path) carries a known id and a destroy can disable.
	plan.ID = types.StringValue(id)
	body := desktopEnableBody(plan)

	env, err := r.client.EnableInstanceDesktop(ctx, id, body)
	if resp.Diagnostics.Append(desktopRefusalDiags("Error enabling desktop access", err)...); resp.Diagnostics.HasError() {
		// Nothing exists yet: no partial state.
		return
	}
	password := desktopPasswordFromEnvelope(env)
	if warning := desktopWarningFromEnvelope(env); warning != "" {
		resp.Diagnostics.AddWarning("Desktop access enabled with a warning", warning)
	}

	// Persist the identity before the wait so a failed setup is still tracked.
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("instance_id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("mode"), plan.Mode)...)
	if resp.Diagnostics.HasError() {
		return
	}

	waitErr := waitForDesktopReady(ctx, r.client, id, createTimeout)

	// Hydrate from the GET whatever the outcome, so an "attention" desktop keeps
	// a useful state (notice, needs_reset) next to the error.
	env, readErr := r.client.GetInstanceDesktop(ctx, id)
	if readErr != nil && waitErr == nil {
		resp.Diagnostics.Append(diagFromErr("Error reading desktop after enable", readErr))
		return
	}
	if waitErr != nil {
		if readErr == nil {
			if desk := desktopFromEnvelope(env); desk != nil {
				resp.Diagnostics.Append(resp.State.Set(ctx, desktopStateFromAPI(env, plan, password))...)
			}
		}
		resp.Diagnostics.AddError("Error waiting for the desktop setup",
			fmt.Sprintf("server %s: %s. The desktop was enabled and is kept in state; when it needs attention, "+
				"change retry_setup (with retry_reset = true while needs_reset is set) and apply again.", id, waitErr.Error()))
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, desktopStateFromAPI(env, plan, password))...)
}

// Read refreshes state from the desktop GET. The server being gone (404) or
// having no desktop (desktop null: disabled out of band) removes the resource
// from state so Terraform plans a recreate. The write-only fields (user,
// username, display_name, windows_password, the trigger tokens and the one-time
// password) are preserved verbatim - the GET never returns them.
func (r *desktopResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state desktopModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	id := state.ID.ValueString()
	if id == "" {
		id = state.InstanceID.ValueString()
	}
	env, err := r.client.GetInstanceDesktop(ctx, id)
	if err != nil {
		if client.IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.Append(diagFromErr("Error reading desktop", err))
		return
	}
	if desktopFromEnvelope(env) == nil {
		// The desktop was disabled outside Terraform: drift, plan a recreate.
		resp.State.RemoveResource(ctx)
		return
	}

	// An import carries only the id: rebuild instance_id from it.
	if state.InstanceID.IsNull() || state.InstanceID.IsUnknown() || state.InstanceID.ValueString() == "" {
		state.InstanceID = types.StringValue(id)
	}
	state.ID = types.StringValue(id)

	resp.Diagnostics.Append(resp.State.Set(ctx, desktopStateFromAPI(env, state, state.Password))...)
}

// Update applies the in-place changes and the action triggers:
//
//   - clipboard change: the settings PUT (synchronous);
//   - windows_* change in existing mode: re-enter the credentials through the
//     enable POST (with the changed user when it also changed, else "keep");
//   - user/username/display_name change: the set-user PUT (a one-time password
//     is captured when a new desktop user is created);
//   - retry_setup change: the retry POST with the retry_reset flag, then the
//     setup wait;
//   - end_session change: the session DELETE;
//   - reset_password change: the password POST (one-time password captured).
//
// Anything that queued a setup (re-entry, set-user, retry) is waited out like
// create; then the GET hydrates the computed fields and the write-only fields
// are echoed from the plan.
func (r *desktopResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state desktopModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	id := state.ID.ValueString()
	updateTimeout, diags := plan.Timeouts.Update(ctx, defaultDesktopUpdateTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	password := state.Password // preserved unless an action captures a new one
	queuedSetup := false

	// 1. Clipboard setting (synchronous PUT).
	if !plan.Clipboard.Equal(state.Clipboard) && !plan.Clipboard.IsNull() && !plan.Clipboard.IsUnknown() {
		err := r.client.UpdateInstanceDesktop(ctx, id, map[string]any{"clipboard": plan.Clipboard.ValueString()})
		if resp.Diagnostics.Append(desktopRefusalDiags("Error updating the desktop settings", err)...); resp.Diagnostics.HasError() {
			return
		}
	}

	// 2. Re-enter existing Windows credentials, or give the desktop to another
	// user. The windows_* change drives the enable POST (the contract's re-entry
	// path, the only repeat of the enable an already-on desktop accepts); a
	// user/username/display_name change without new credentials drives the
	// set-user PUT.
	windowsChanged := plan.Mode.ValueString() == "existing" &&
		(!plan.WindowsUsername.Equal(state.WindowsUsername) ||
			!plan.WindowsPassword.Equal(state.WindowsPassword) ||
			!plan.WindowsDomain.Equal(state.WindowsDomain))
	userChanged := !plan.User.Equal(state.User) && !plan.User.IsNull() && !plan.User.IsUnknown() && plan.User.ValueString() != ""
	usernameChanged := plan.User.ValueString() == "new" && !plan.Username.Equal(state.Username) &&
		!plan.Username.IsNull() && !plan.Username.IsUnknown()
	displayChanged := !plan.DisplayName.Equal(state.DisplayName) && !plan.DisplayName.IsNull() && !plan.DisplayName.IsUnknown()

	if windowsChanged {
		body := desktopEnableBody(plan)
		// The re-entry names the changed user when it also changed, else keeps
		// the assigned one ("keep" is exactly this re-entry case).
		if userChanged {
			body["user"] = plan.User.ValueString()
		} else {
			body["user"] = "keep"
		}
		env, err := r.client.EnableInstanceDesktop(ctx, id, body)
		if resp.Diagnostics.Append(desktopRefusalDiags("Error re-entering the Windows credentials", err)...); resp.Diagnostics.HasError() {
			return
		}
		if pw := desktopPasswordFromEnvelope(env); !pw.IsNull() {
			password = pw
		}
		if warning := desktopWarningFromEnvelope(env); warning != "" {
			resp.Diagnostics.AddWarning("Windows credentials re-entered with a warning", warning)
		}
		queuedSetup = true
	} else if userChanged || usernameChanged || displayChanged {
		body := map[string]any{}
		switch {
		case userChanged:
			body["user"] = plan.User.ValueString()
		default:
			// Only username/display_name changed: address the assigned user by
			// its uuid so the same desktop keeps its user.
			target := state.User.ValueString()
			if target == "" || target == "new" || target == "keep" {
				target = state.UserID.ValueString()
			}
			if target == "" {
				resp.Diagnostics.AddError("Error updating the desktop user",
					"the desktop has no assigned user to update; set user to \"new\" or to the UUID of a desktop user.")
				return
			}
			body["user"] = target
		}
		if body["user"] == "new" {
			if !plan.Username.IsNull() && !plan.Username.IsUnknown() {
				body["username"] = plan.Username.ValueString()
			}
		}
		if !plan.DisplayName.IsNull() && !plan.DisplayName.IsUnknown() {
			body["display_name"] = plan.DisplayName.ValueString()
		}
		env, err := r.client.SetInstanceDesktopUser(ctx, id, body)
		if resp.Diagnostics.Append(desktopRefusalDiags("Error updating the desktop user", err)...); resp.Diagnostics.HasError() {
			return
		}
		if pw := desktopPasswordFromEnvelope(env); !pw.IsNull() {
			password = pw
		}
		if warning := desktopWarningFromEnvelope(env); warning != "" {
			resp.Diagnostics.AddWarning("Desktop user changed with a warning", warning)
		}
		// The set-user can queue a Windows-account re-preparation.
		queuedSetup = true
	}

	// 3. Action triggers.
	if desktopTriggerChanged(plan.RetrySetup, state.RetrySetup) {
		err := r.client.RetryInstanceDesktop(ctx, id, plan.RetryReset.ValueBool())
		if resp.Diagnostics.Append(desktopRefusalDiags("Error retrying the desktop setup", err)...); resp.Diagnostics.HasError() {
			return
		}
		queuedSetup = true
	}
	if desktopTriggerChanged(plan.EndSession, state.EndSession) {
		err := r.client.EndInstanceDesktopSession(ctx, id)
		if resp.Diagnostics.Append(desktopRefusalDiags("Error ending the desktop session", err)...); resp.Diagnostics.HasError() {
			return
		}
	}
	if desktopTriggerChanged(plan.ResetPassword, state.ResetPassword) {
		env, err := r.client.CreateInstanceDesktopPassword(ctx, id)
		if resp.Diagnostics.Append(desktopRefusalDiags("Error creating the desktop password", err)...); resp.Diagnostics.HasError() {
			return
		}
		if pw := desktopPasswordFromEnvelope(env); !pw.IsNull() {
			password = pw
		}
	}

	// 4. Wait out any setup this update queued (re-entry, set-user, retry).
	if queuedSetup {
		if waitErr := waitForDesktopReady(ctx, r.client, id, updateTimeout); waitErr != nil {
			resp.Diagnostics.AddError("Error waiting for the desktop setup",
				fmt.Sprintf("server %s: %s. The change was applied and the desktop is kept in state; when it "+
					"needs attention, change retry_setup (with retry_reset = true while needs_reset is set) and apply again.", id, waitErr.Error()))
			// Fall through to hydrate so the state shows the real desktop.
		}
	}

	// 5. Hydrate from the GET; write-only fields echo from the plan.
	env, err := r.client.GetInstanceDesktop(ctx, id)
	if err != nil {
		if client.IsNotFound(err) || desktopFromEnvelope(env) == nil {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.Append(diagFromErr("Error reading desktop after update", err))
		return
	}
	if desktopFromEnvelope(env) == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, desktopStateFromAPI(env, plan, password))...)
}

// Delete disables desktop access (DELETE): live sessions end, the desktop row
// is removed and the platform queues the managed Windows account for disable
// (an existing Windows account is left as is). The desktop is gone from the GET
// immediately; a short wait confirms it. A 404 (no desktop) counts as disabled.
func (r *desktopResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state desktopModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	deleteTimeout, diags := state.Timeouts.Delete(ctx, defaultDesktopDeleteTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	id := state.ID.ValueString()
	if id == "" {
		id = state.InstanceID.ValueString()
	}
	if id == "" {
		// Nothing to disable: the state carries no server id.
		return
	}
	err := r.client.DisableInstanceDesktop(ctx, id)
	if err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.Append(desktopRefusalDiags("Error disabling desktop access", err)...)
		return
	}

	// Converge: the GET reports no desktop (or 404) once the disable landed.
	waitErr := waiter.WaitFor(ctx, waiter.Options{
		Interval: desktopPollInterval(),
		Timeout:  deleteTimeout,
		Refresh: func() (string, bool, error) {
			env, err := r.client.GetInstanceDesktop(ctx, id)
			if err != nil {
				if client.IsNotFound(err) {
					return "disabled", true, nil
				}
				return "", false, err
			}
			if desktopFromEnvelope(env) == nil {
				return "disabled", true, nil
			}
			return "disabling", false, nil
		},
	})
	if waitErr != nil {
		resp.Diagnostics.AddError("Error waiting for the desktop to be disabled",
			fmt.Sprintf("server %s: %s", id, waitErr.Error()))
	}
}

// ImportState lets `terraform import iaas_desktop.x <server-uuid>` adopt the
// desktop of an existing server; the next Read rebuilds the state from the GET.
// The write-only fields (user, username, display_name, windows_password, the
// trigger tokens and the one-time password) cannot be read back, so an import
// leaves them null.
func (r *desktopResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// ----------------------------------------------------------------------------
// helpers
// ----------------------------------------------------------------------------

// desktopEnableBody builds the enable POST body from the plan: mode and user
// always; username/display_name when set; admin when known; the windows_*
// credentials when set (existing mode). Unknown values are never sent.
func desktopEnableBody(plan desktopModel) map[string]any {
	body := map[string]any{
		"mode": plan.Mode.ValueString(),
		"user": plan.User.ValueString(),
	}
	if !plan.Username.IsNull() && !plan.Username.IsUnknown() {
		body["username"] = plan.Username.ValueString()
	}
	if !plan.DisplayName.IsNull() && !plan.DisplayName.IsUnknown() {
		body["display_name"] = plan.DisplayName.ValueString()
	}
	if !plan.Admin.IsNull() && !plan.Admin.IsUnknown() {
		body["admin"] = plan.Admin.ValueBool()
	}
	if !plan.WindowsUsername.IsNull() && !plan.WindowsUsername.IsUnknown() {
		body["windows_username"] = plan.WindowsUsername.ValueString()
	}
	if !plan.WindowsPassword.IsNull() && !plan.WindowsPassword.IsUnknown() {
		// Never trimmed, per the contract.
		body["windows_password"] = plan.WindowsPassword.ValueString()
	}
	if !plan.WindowsDomain.IsNull() && !plan.WindowsDomain.IsUnknown() {
		body["windows_domain"] = plan.WindowsDomain.ValueString()
	}
	return body
}

// desktopRefusalDiags maps a desktop API error onto the shared diagnostics
// style (tfdiag renders status, reason, message, field errors and request id),
// adding a how-to-clear hint for the typed refusals that benefit from one.
// A nil error yields no diagnostics.
func desktopRefusalDiags(summary string, err error) diag.Diagnostics {
	if err == nil {
		return nil
	}
	diags := diag.Diagnostics{diagFromErr(summary, err)}
	var apiErr *client.APIError
	if errors.As(err, &apiErr) {
		if hint := desktopRefusalHint(apiErr); hint != "" {
			diags.AddWarning("How to clear this refusal", hint)
		}
	}
	return diags
}

// desktopRefusalHint returns the plain hint sentence for the desktop-domain
// refusals whose path forward is not obvious from the API message alone.
func desktopRefusalHint(apiErr *client.APIError) string {
	switch {
	case apiErr.Status == 403 && apiErr.Reason == client.ReasonDesktopNotAllowed:
		return "The acting member may not manage every server this desktop user opens; ask an account administrator to act, or narrow the desktop user's servers."
	case apiErr.Status == 404 && apiErr.Reason == "not_found":
		return "Desktop endpoints answer 404 with no hint when the desktop feature is off for the account, when the server is unknown or belongs to another account, or when the server has no desktop."
	case apiErr.Status == 409 && apiErr.Reason == client.ReasonDesktopNotAllowed:
		return "A 409 means the action conflicts with the current state: desktop access is already on, the user still opens servers (reassign or disable those desktops first), or the server is suspended (start it, then retry)."
	case apiErr.Status == 422 && apiErr.Reason == client.ReasonDesktopNotAvailable:
		return "The server cannot have desktop access: it must be a Windows server that is not suspended."
	case apiErr.Status == 422 && apiErr.Reason == client.ReasonDesktopWeakPassword:
		return "The supplied password fails the desktop password rules; choose a stronger one."
	case apiErr.Status == 503 && apiErr.Reason == client.ReasonDesktopNotAvailable:
		return "Automatic desktop setup is currently unavailable for this server, or the password did not persist; retry later."
	}
	return ""
}

// desktopTriggerChanged reports whether a write-only trigger token changed to a
// non-empty value (the managed-database reset_password convention).
func desktopTriggerChanged(plan, state types.String) bool {
	return !plan.IsNull() && !plan.IsUnknown() && plan.ValueString() != "" && !plan.Equal(state)
}

// desktopFromEnvelope extracts the nested desktop object; nil when the server
// has no desktop (desktop null), which is not an error of the GET.
func desktopFromEnvelope(env map[string]any) map[string]any {
	desk, _ := env["desktop"].(map[string]any)
	return desk
}

// desktopPasswordFromEnvelope reads the ONE-TIME password of an enable,
// password or set-user response. Absent (no new desktop user was created) is a
// null value, never an error. The password is a secret: it is only ever stored
// in state and never logged or echoed into a diagnostic.
func desktopPasswordFromEnvelope(env map[string]any) types.String {
	if pw, ok := env["password"].(string); ok && pw != "" {
		return types.StringValue(pw)
	}
	return types.StringNull()
}

// desktopWarningFromEnvelope reads the optional warning sentence (an existing
// Windows account replaced another desktop account).
func desktopWarningFromEnvelope(env map[string]any) string {
	w, _ := env["warning"].(string)
	return w
}

// waitForDesktopReady polls the desktop GET until the setup settles: busy
// clears and state is "ready" (done) or "attention" (terminal, carrying the
// platform's notice and the needs_reset hint). Up to three consecutive
// transport errors are tolerated so a brief blip during a long preparation does
// not abort the wait (the same tolerance the instance create waiter uses).
func waitForDesktopReady(ctx context.Context, c *client.Client, instanceID string, timeout time.Duration) error {
	consecutive := 0
	return waiter.WaitFor(ctx, waiter.Options{
		Interval: desktopPollInterval(),
		Timeout:  timeout,
		Refresh: func() (string, bool, error) {
			env, err := c.GetInstanceDesktop(ctx, instanceID)
			if err != nil {
				consecutive++
				if consecutive <= 3 {
					return "", false, nil
				}
				return "", false, err
			}
			consecutive = 0
			desk := desktopFromEnvelope(env)
			if desk == nil {
				return "gone", false, errors.New("the desktop was removed while its setup was being prepared")
			}
			state, _ := desk["state"].(string)
			if busy, _ := desk["busy"].(bool); busy {
				return state, false, nil
			}
			switch state {
			case "ready":
				return state, true, nil
			case "attention":
				return state, false, desktopAttentionError(desk)
			default:
				return state, false, nil
			}
		},
	})
}

// desktopAttentionError renders the terminal "attention" state: the platform's
// plain notice plus the reset hint when a password reset must be confirmed.
func desktopAttentionError(desk map[string]any) error {
	msg := "the desktop needs attention"
	if notice, _ := desk["notice"].(string); notice != "" {
		msg += ": " + notice
	}
	if needsReset, _ := desk["needs_reset"].(bool); needsReset {
		msg += " (a password reset must be confirmed: retry with reset = true)"
	}
	return errors.New(msg)
}

// desktopStateFromAPI builds the model from the desktop GET envelope. The
// computed fields come from the nested desktop object (flattened user_* and
// session_* like the instance rescue block); the write-only fields (user,
// username, display_name, windows_password, the trigger tokens) and the
// one-time password are preserved from prior verbatim; windows_username,
// windows_domain, admin and clipboard are refreshed when present.
func desktopStateFromAPI(env map[string]any, prior desktopModel, password types.String) desktopModel {
	desk := desktopFromEnvelope(env)
	if desk == nil {
		desk = map[string]any{}
	}
	user, _ := desk["user"].(map[string]any)
	session, _ := desk["session"].(map[string]any)

	m := desktopModel{
		ID:         prior.ID,
		InstanceID: prior.InstanceID,

		Mode:            stringFromAPI(desk, "mode", prior.Mode),
		User:            prior.User,
		Username:        prior.Username,
		DisplayName:     prior.DisplayName,
		Admin:           desktopBoolFromAPI(desk, "admin", prior.Admin),
		WindowsUsername: stringFromAPI(desk, "windows_username", prior.WindowsUsername),
		WindowsPassword: prior.WindowsPassword,
		WindowsDomain:   stringFromAPI(desk, "windows_domain", prior.WindowsDomain),

		Clipboard: stringFromAPI(desk, "clipboard", prior.Clipboard),

		RetrySetup:    prior.RetrySetup,
		RetryReset:    prior.RetryReset,
		EndSession:    prior.EndSession,
		ResetPassword: prior.ResetPassword,

		State:      stringFromAPI(desk, "state", prior.State),
		Reachable:  desktopBoolFromAPI(desk, "reachable", prior.Reachable),
		Notice:     desktopNullableStringFromAPI(desk, "notice", prior.Notice),
		Busy:       desktopBoolFromAPI(desk, "busy", prior.Busy),
		NeedsReset: desktopBoolFromAPI(desk, "needs_reset", prior.NeedsReset),

		Password: password,

		UserID:          desktopNestedNullableString(user, "id"),
		UserUsername:    desktopNestedNullableString(user, "username"),
		UserDisplayName: desktopNestedNullableString(user, "display_name"),
		UserTotp:        desktopNestedNullableBool(user, "totp"),
		UserCanEdit:     desktopNestedNullableBool(user, "can_edit"),

		SessionClient:  desktopNestedNullableString(session, "client"),
		SessionAddress: desktopNestedNullableString(session, "address"),
		SessionSince:   desktopNestedNullableString(session, "since"),

		Timeouts: prior.Timeouts,
	}
	return m
}

// desktopBoolFromAPI reads a boolean desktop field. A present null or an absent
// key falls back to the prior value; a still-unknown prior (a Computed first
// create) settles to false so the apply never returns an unknown.
func desktopBoolFromAPI(obj map[string]any, key string, prior types.Bool) types.Bool {
	v := boolFromIntAPI(obj, key, prior)
	if v.IsUnknown() || v.IsNull() {
		return types.BoolValue(false)
	}
	return v
}

// desktopNullableStringFromAPI reads a nullable string desktop field (notice):
// a present null stays null, a present string wins, an absent key falls back to
// the prior value and a still-unknown prior settles to null.
func desktopNullableStringFromAPI(obj map[string]any, key string, prior types.String) types.String {
	raw, ok := obj[key]
	if !ok {
		if prior.IsUnknown() {
			return types.StringNull()
		}
		return prior
	}
	if raw == nil {
		return types.StringNull()
	}
	if s, ok := raw.(string); ok {
		return types.StringValue(s)
	}
	return types.StringValue(fmt.Sprintf("%v", raw))
}

// desktopNestedNullableString reads a string sub-field of a nullable nested
// object (desktop.user, desktop.session): a missing object or sub-field, or a
// present null, is a null value.
func desktopNestedNullableString(obj map[string]any, key string) types.String {
	if obj == nil {
		return types.StringNull()
	}
	raw, ok := obj[key]
	if !ok || raw == nil {
		return types.StringNull()
	}
	if s, ok := raw.(string); ok {
		return types.StringValue(s)
	}
	return types.StringValue(fmt.Sprintf("%v", raw))
}

// desktopNestedNullableBool reads a bool sub-field of a nullable nested object
// (desktop.user): a missing object or sub-field is null (nobody opens the
// desktop), never false.
func desktopNestedNullableBool(obj map[string]any, key string) types.Bool {
	if obj == nil {
		return types.BoolNull()
	}
	raw, ok := obj[key]
	if !ok || raw == nil {
		return types.BoolNull()
	}
	if b, ok := raw.(bool); ok {
		return types.BoolValue(b)
	}
	return types.BoolNull()
}
