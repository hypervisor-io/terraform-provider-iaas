package resources

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/hypervisor-io/terraform-provider-iaas/client"
	"github.com/hypervisor-io/terraform-provider-iaas/internal/validators"
	"github.com/hypervisor-io/terraform-provider-iaas/waiter"
)

// Interface assertions - instance is the GOLDEN ASYNC resource. It establishes
// the pattern every later async resource (load_balancer, managed_database,
// kubernetes_cluster) copies:
//   - TWO-PHASE create (record row → deploy OS) with a task-poll waiter,
//   - WRITE-ONLY deploy fields the SHOW endpoint cannot return,
//   - a Sensitive computed field (vnc_password),
//   - a timeouts nested block (create/update/delete),
//   - DELETE convergence by polling SHOW until 404.
var (
	_ resource.Resource                = &instanceResource{}
	_ resource.ResourceWithConfigure   = &instanceResource{}
	_ resource.ResourceWithImportState = &instanceResource{}
	_ resource.ResourceWithModifyPlan  = &instanceResource{}
)

// Default timeouts. Create/delete are async (deploy task convergence, then slave
// finalization), so they get the longer default; update is a synchronous PATCH.
const (
	defaultCreateTimeout = 30 * time.Minute
	defaultUpdateTimeout = 10 * time.Minute
	defaultDeleteTimeout = 30 * time.Minute

	// defaultPollInterval is the base poll interval for both the create
	// (task→completed) and delete (SHOW→404) waiters. It is overridable via the
	// IAAS_INSTANCE_POLL_INTERVAL env var purely as a TEST-ONLY knob so the
	// mock-backed lifecycle test does not sleep between polls (see pollInterval).
	defaultPollInterval = 5 * time.Second
)

// pollInterval returns the waiter poll interval. It reads IAAS_INSTANCE_POLL_INTERVAL
// (a Go duration string such as "1ms") when set, falling back to
// defaultPollInterval. This is a TEST-ONLY seam: the mock lifecycle test sets it
// tiny so convergence is instant. An unset/invalid value yields the 5s default,
// so production behaviour is unchanged.
// maxDeleteRetryWait bounds ONE wait before a refused delete (409
// public_ip_operation_in_flight) is repeated; the panel names Retry-After 120.
const maxDeleteRetryWait = 2 * time.Minute

// instanceDeleteRetryWait is a test seam: nil in production.
var instanceDeleteRetryWait func(time.Duration) time.Duration

func pollInterval() time.Duration {
	if v := os.Getenv("IAAS_INSTANCE_POLL_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return defaultPollInterval
}

// NewInstanceResource is the resource constructor registered with the provider.
func NewInstanceResource() resource.Resource {
	return &instanceResource{}
}

// instanceResource manages an iaas_instance (a Cloud Service VM).
type instanceResource struct {
	client *client.Client
}

// instanceModel maps the Terraform state/plan for iaas_instance.
//
// Three groups of fields:
//   - REPLACE inputs (location_id, plan_id, image_id, vpc_id, vpc_subnet_id):
//     immutable; changing any forces a new instance.
//   - WRITE-ONLY deploy inputs (SSHKeys, Timezone, Cloudcfg): consumed by the
//     phase-2 deploy call and NEVER returned by SHOW. Create echoes the plan into
//     state; Read deliberately preserves the prior values so they don't drift.
//   - server-managed metadata/computed (everything else).
type instanceModel struct {
	ID          types.String `tfsdk:"id"`
	LocationID  types.String `tfsdk:"location_id"`
	PlanID      types.String `tfsdk:"plan_id"`
	ImageID     types.String `tfsdk:"image_id"`
	VPCID       types.String `tfsdk:"vpc_id"`
	VPCSubnetID types.String `tfsdk:"vpc_subnet_id"`

	// Write-only deploy fields (not returned by SHOW).
	SSHKeys  types.List   `tfsdk:"ssh_keys"`
	Timezone types.String `tfsdk:"timezone"`
	Cloudcfg types.String `tfsdk:"cloudcfg"`

	// SecurityGroupIDs are the account's security groups attached at create
	// time (sent as security_group_ids in the phase-1 create body; the platform
	// attaches them before any deploy or boot). WRITE-ONLY: SHOW does not
	// return them, so Create echoes the plan into state and Read preserves the
	// prior value - the same contract ssh_keys has. Create-only per the
	// contract: a change forces a new instance (in-place attach/detach lives on
	// iaas_security_group.instance_ids).
	SecurityGroupIDs types.Set `tfsdk:"security_group_ids"`

	// Firmware is the optional BIOS or UEFI choice sent with the deploy. Computed too: SHOW returns the
	// instance's firmware, so it is read back; a change is applied in place through Set Firmware.
	Firmware types.String `tfsdk:"firmware"`

	// Metadata (mutable via PATCH; Computed because the server may auto-assign).
	Hostname    types.String `tfsdk:"hostname"`
	DisplayName types.String `tfsdk:"display_name"`
	Tags        types.String `tfsdk:"tags"`

	// Computed read-only.
	CPUCores         types.Int64  `tfsdk:"cpu_cores"`
	RAM              types.Int64  `tfsdk:"ram"`
	PendingRestart   types.Bool   `tfsdk:"pending_restart"`
	Deployed         types.Bool   `tfsdk:"deployed"`
	Status           types.Int64  `tfsdk:"status"`
	PrimaryPublicIP  types.String `tfsdk:"primary_public_ip"`
	PrimaryPrivateIP types.String `tfsdk:"primary_private_ip"`
	VNCPassword      types.String `tfsdk:"vnc_password"`

	// RescueMode is a live TOGGLE (NUI-V-R18-RESCUE1-TRISYNC), not a plain
	// metadata field: on change, Update calls POST .../rescue {enable} and
	// waits for the resulting task, same as the deploy-task convergence in
	// Create. Optional+Computed+Default(false) so an omitted config value
	// resolves to "not in rescue mode" without forcing a plan diff.
	RescueMode types.Bool `tfsdk:"rescue_mode"`

	// The Rescue{Active,Since,Username,Password} quartet is the read-only
	// {active,since,username,password} block Instance::rescuePayload() (Master
	// 8eb77dcfe) appends to every SHOW as a nested "rescue" object, FLATTENED
	// into top-level attributes (the same convention primary_public_ip/
	// primary_private_ip use for their nested API objects, via
	// nestedStringFromAPI) rather than a schema.SingleNestedAttribute.
	// MEASURED (TestUnitInstance_lifecycle, terraform-plugin-framework
	// v1.19.0 + OpenTofu 1.9.1): a Computed-only SingleNestedAttribute here
	// produced a PERSISTENT non-empty plan after every apply — a real
	// "provider always shows a diff" defect, not a test artifact — even with
	// objectplanmodifier.UseStateForUnknown() attached and confirmed (via
	// TF_LOG=trace) to run and copy the prior object forward; something in
	// this framework version's nested-object plan reconciliation still
	// disagreed on the outcome. The four flat scalar attributes below use the
	// exact same "Computed, no plan modifier" shape as deployed/status
	// (already proven stable by this same test), which is also the right
	// semantics: rescue state is server-mutable out of band (a failed task,
	// an admin exit), so it must never be masked with UseStateForUnknown.
	RescueActive   types.Bool   `tfsdk:"rescue_active"`
	RescueSince    types.String `tfsdk:"rescue_since"`
	RescueUsername types.String `tfsdk:"rescue_username"`
	RescuePassword types.String `tfsdk:"rescue_password"`

	Timeouts timeouts.Value `tfsdk:"timeouts"`
}

// Metadata sets the resource type name → "<provider>_instance" → "iaas_instance".
func (r *instanceResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_instance"
}

// Schema describes the iaas_instance resource.
func (r *instanceResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Manages a Cloud Service virtual machine instance. Creation is two-phase: " +
			"the instance record is created synchronously, then the OS is deployed " +
			"asynchronously via a platform task that this resource waits on. The plan, " +
			"location, image, and network placement are immutable (changing any forces a " +
			"new instance); only the hostname and display_name can be changed in place.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:    true,
				Description: "UUID of the instance, assigned by the API.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"location_id": schema.StringAttribute{
				Required: true,
				Description: "UUID of the deploy location (hypervisor group). The plan_id must be " +
					"offered at this location. Changing this forces a new resource.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"plan_id": schema.StringAttribute{
				Required: true,
				Description: "UUID of the instance plan (CPU/RAM/storage template). Must be offered " +
					"at location_id. Changing this forces a new resource.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"image_id": schema.StringAttribute{
				Required: true,
				Description: "UUID of the OS image deployed onto the instance. Changing the image is " +
					"a destructive reinstall, so changing this forces a new resource.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"vpc_id": schema.StringAttribute{
				Optional: true,
				Description: "Optional UUID of a VPC to attach the instance to at create time. " +
					"Changing this forces a new resource.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"vpc_subnet_id": schema.StringAttribute{
				Optional: true,
				Description: "Optional UUID of a VPC subnet to place the instance in. Changing this " +
					"forces a new resource.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"ssh_keys": schema.ListAttribute{
				ElementType: types.StringType,
				Optional:    true,
				Description: "Optional list of SSH key UUIDs injected at deploy time. WRITE-ONLY: " +
					"the API does not return the keys on read, so this value is echoed from " +
					"configuration and never refreshed. Changing it forces a new resource.",
				PlanModifiers: []planmodifier.List{
					listplanmodifier.RequiresReplace(),
				},
			},
			"security_group_ids": schema.SetAttribute{
				Optional:    true,
				ElementType: types.StringType,
				Description: "Optional UUIDs of security groups of the account (at most 10 distinct groups) " +
					"attached to the instance at create time, before it is deployed or booted; without groups the " +
					"instance is open on every port. WRITE-ONLY: the API does not return the groups on read, so the " +
					"value is echoed from configuration and never refreshed. Create-only: changing this forces a new " +
					"resource; to attach or detach groups on a live instance in place, manage " +
					"iaas_security_group.instance_ids instead. A group that does not exist, is global, or belongs to " +
					"another account is refused with 422 security_group_not_attachable and more than 10 groups with " +
					"422 max_security_groups_exceeded; nothing is created in either case.",
				PlanModifiers: []planmodifier.Set{
					setplanmodifier.RequiresReplace(),
				},
			},
			"timezone": schema.StringAttribute{
				Optional: true,
				Description: "Optional timezone applied at deploy time (e.g. \"UTC\"). WRITE-ONLY: " +
					"not returned by the API on read. Changing it forces a new resource.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"firmware": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: "Firmware the instance starts with: \"bios\" or \"uefi\". When unset the " +
					"instance starts with BIOS (or keeps the firmware it has) and the attribute reports it. An image whose boot_mode (the " +
					"iaas_image attribute) cannot start the choice is refused by the API (422 " +
					"firmware_unsupported_by_image). It is read back from the API, so setting it to the value " +
					"the instance already has (for example after an import) is no change. Changing it updates the instance " +
					"in place through the Set Firmware API (it takes effect at the next stop and start, or on Proxmox at the " +
					"next deploy or rebuild); a change made in the panel shows as an in-place update, never a replacement.",
				Validators: []validator.String{stringvalidator.OneOf("bios", "uefi")},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"cloudcfg": schema.StringAttribute{
				Optional: true,
				Description: "Optional cloud-init user-data (YAML) applied at deploy time. WRITE-ONLY: " +
					"not returned by the API on read. Changing it forces a new resource. It must be YAML that starts with #cloud-config, " +
					"not a script (save a script under User Scripts instead); runcmd, bootcmd, write_files, packages, users and " +
					"ssh_authorized_keys must be lists. The platform checks it when the instance is deployed and refuses a wrong document " +
					"with the key or line named; the instance record is then left tainted and the next apply replaces it.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"hostname": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: "Hostname of the instance. The server auto-generates one when omitted. " +
					"This field is updatable in place (PATCH) and is NOT RequiresReplace. " +
					"It must be a host name (RFC 1123): letters, digits and hyphens, with dots between parts; each part 1-63 characters " +
					"and not starting or ending with a hyphen; 253 characters in all; upper case and a single part are fine; an underscore, " +
					"a space or any other character is refused, and so is a trailing dot. The rule is checked at plan time when the hostname " +
					"is new or changed; a hostname the platform already stores is never re-judged, so an older instance keeps planning clean.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"tags": schema.StringAttribute{
				Optional: true, Computed: true,
				Validators:    []validator.String{stringvalidator.LengthAtMost(255)},
				Description:   "Comma- or semicolon-separated Proxmox VM tags (maximum 255 characters). Omit to leave tags unmanaged; set an empty string to clear. Applied after deployment and refreshed from the instance. KVM instances reject nonempty tags.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"display_name": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: "Display name of the instance. Server-assigned when omitted; updatable " +
					"in place (PATCH).",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"cpu_cores": schema.Int64Attribute{
				Computed:    true,
				Description: "Number of vCPU cores: the plan's value unless an operator changed the instance's resources independently of its plan. Read-only here.",
				// Stable-after-create computed → UseStateForUnknown is safe.
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.UseStateForUnknown(),
				},
			},
			"ram": schema.Int64Attribute{
				Computed:    true,
				Description: "RAM in megabytes: the plan's value unless an operator changed the instance's resources independently of its plan. Read-only here.",
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.UseStateForUnknown(),
				},
			},
			// pending_restart is SERVER-MUTABLE (set by a resource change on a running instance, cleared by its
			// next stop or start): no UseStateForUnknown, so a refresh shows the real value.
			"pending_restart": schema.BoolAttribute{
				Computed: true,
				Description: "True while a RAM, vCPU or CPU-topology change made by an operator waits for the instance's next " +
					"stop and start to take effect. Server-mutable, read-only here.",
			},
			// deployed / status are SERVER-MUTABLE computed fields: a stop, suspend,
			// or admin action changes them over the instance's life. Per the golden
			// guardrail, do NOT attach UseStateForUnknown - that would copy the stale
			// prior value into the plan and MASK real drift. Omitting it lets the plan
			// reflect the server's refreshed value.
			"deployed": schema.BoolAttribute{
				Computed: true,
				Description: "Whether the OS has been deployed (the API's int 0/1 mapped to a bool). " +
					"Server-mutable.",
			},
			"status": schema.Int64Attribute{
				Computed: true,
				Description: "Power/lifecycle status code (0 stopped, 1 running, 2 suspended). " +
					"Server-mutable.",
			},
			"primary_public_ip": schema.StringAttribute{
				Computed:    true,
				Description: "Primary public IPv4 address, extracted from the appended IP object.",
				// Stable after create (the primary IP allocation is fixed at deploy).
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"primary_private_ip": schema.StringAttribute{
				Computed:    true,
				Description: "Primary private IPv4 address, extracted from the appended IP object.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"vnc_password": schema.StringAttribute{
				Computed:  true,
				Sensitive: true,
				Description: "Cleartext VNC console password (server force-generated). Marked " +
					"sensitive so it is never shown in plan/CLI output.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"rescue_mode": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				Description: "Whether the instance is booted into rescue mode (a rescue ISO with a " +
					"generated root password, KVM only). Toggling this attribute calls the " +
					"rescue enter/exit endpoint in place and waits for the resulting task; it " +
					"does not force a new resource. Entering requires the instance to already " +
					"be deployed, not suspended, not migrating, without an active Forge session " +
					"or another task in flight, and is refused (409) on Proxmox hypervisors.",
			},
			"rescue_active": schema.BoolAttribute{
				Computed:    true,
				Description: "Whether rescue mode is currently active, refreshed on every read.",
			},
			"rescue_since": schema.StringAttribute{
				Computed:    true,
				Description: "Timestamp rescue mode was entered; empty when inactive.",
			},
			"rescue_username": schema.StringAttribute{
				Computed:    true,
				Description: "Rescue console username (always \"root\").",
			},
			"rescue_password": schema.StringAttribute{
				Computed:    true,
				Sensitive:   true,
				Description: "Generated rescue root password; empty when inactive.",
			},
		},
		Blocks: map[string]schema.Block{
			// The timeouts nested block (create/update/delete) is the async-resource
			// timeouts pattern later resources copy. Defaults are applied in the
			// CRUD methods (Create/Update/Delete) via the typed default constants.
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
func (r *instanceResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// Create provisions the instance in TWO PHASES and waits for the deploy task to
// converge:
//
//  1. CreateCSInstance records the row synchronously and returns the id.
//  2. DeployInstance deploys the OS and returns a task_id.
//  3. The id is saved into state BEFORE the wait, so a deploy-task failure or
//     timeout still tracks the half-created instance and a subsequent destroy can
//     clean it up.
//  4. WaitFor polls the task until status=="completed" (fail on "failed").
//  5. GetInstance hydrates all computed fields; the write-only deploy fields and
//     the RequiresReplace inputs are echoed from the PLAN (SHOW cannot return them).
func (r *instanceResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan instanceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	createTimeout, diags := plan.Timeouts.Create(ctx, defaultCreateTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// ── PHASE 1: record the instance row (sync, returns id) ──────────────────
	phase1 := map[string]any{
		"location_id": plan.LocationID.ValueString(),
		"plan_id":     plan.PlanID.ValueString(),
	}
	if !plan.VPCID.IsNull() && !plan.VPCID.IsUnknown() {
		phase1["vpc_id"] = plan.VPCID.ValueString()
	}
	if !plan.VPCSubnetID.IsNull() && !plan.VPCSubnetID.IsUnknown() {
		phase1["vpc_subnet_id"] = plan.VPCSubnetID.ValueString()
	}
	if !plan.Hostname.IsNull() && !plan.Hostname.IsUnknown() {
		phase1["hostname"] = plan.Hostname.ValueString()
	}
	// security_group_ids: attach the account's groups at create time (before any
	// deploy or boot). Create-only; sent as an array of UUIDs. An omitted/empty
	// set sends nothing (the instance is open, or keeps platform defaults).
	sgIDs, sgDiags := stringsFromSet(ctx, plan.SecurityGroupIDs)
	resp.Diagnostics.Append(sgDiags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if len(sgIDs) > 0 {
		phase1["security_group_ids"] = sgIDs
	}

	created, err := r.client.CreateCSInstance(ctx, phase1)
	if err != nil {
		resp.Diagnostics.Append(instanceInputDiags("Error creating instance", err, "hostname")...)
		return
	}
	id, _ := created["id"].(string)
	if id == "" {
		resp.Diagnostics.AddError(
			"Error creating instance",
			"phase 1 create response did not include an instance id",
		)
		return
	}

	// Persist the id immediately so a failed deploy/wait still tracks the
	// resource for cleanup on the next destroy.
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// ── PHASE 2: deploy the OS (async, returns task_id) ──────────────────────
	phase2 := map[string]any{
		"image_id": plan.ImageID.ValueString(),
	}
	if keys := stringListValues(plan.SSHKeys); keys != nil {
		phase2["ssh_keys"] = keys
	}
	if !plan.Hostname.IsNull() && !plan.Hostname.IsUnknown() {
		phase2["hostname"] = plan.Hostname.ValueString()
	}
	if !plan.Timezone.IsNull() && !plan.Timezone.IsUnknown() {
		phase2["timezone"] = plan.Timezone.ValueString()
	}
	if !plan.Cloudcfg.IsNull() && !plan.Cloudcfg.IsUnknown() {
		phase2["cloudcfg"] = plan.Cloudcfg.ValueString()
	}
	if !plan.Firmware.IsNull() && !plan.Firmware.IsUnknown() {
		phase2["firmware"] = plan.Firmware.ValueString()
	}

	deployResp, err := r.client.DeployInstance(ctx, id, phase2)
	if err != nil {
		resp.Diagnostics.Append(instanceInputDiags("Error deploying instance", err, "hostname", "cloudcfg")...)
		return
	}
	taskID, _ := deployResp["task_id"].(string)
	if taskID == "" {
		resp.Diagnostics.AddError(
			"Error deploying instance",
			"deploy response did not include a task_id",
		)
		return
	}

	// ── ASYNC convergence: poll the deploy task until completed ──────────────
	// Tolerance=3: up to 3 consecutive transport blips (connection reset, i/o
	// timeout, etc.) are silently skipped so a brief network hiccup during a
	// long deploy does not abort the whole create. The HTTP client only retries
	// 429/5xx; raw transport errors reach here directly, hence the extra guard.
	waitErr := waiter.WaitFor(ctx, waiter.Options{
		Interval: pollInterval(),
		Timeout:  createTimeout,
		Refresh: waiter.StatePollerWithErrorTolerance(
			func() (map[string]any, error) { return r.client.GetInstanceTask(ctx, id, taskID) },
			"status",
			[]string{"completed"},
			[]string{"failed"},
			3,
		),
	})
	if waitErr != nil {
		// The panel checks the cloud-config at submit; a document it could not merge after all ends the deploy task
		// with failure_reason invalid_cloud_config (the message names the key).
		if strings.Contains(waitErr.Error(), "invalid_cloud_config") {
			resp.Diagnostics.AddAttributeError(path.Root("cloudcfg"), "The cloud-init user data was refused",
				fmt.Sprintf("instance %s deploy task %s failed: %s\nFix the user data (cloudcfg: YAML that starts with #cloud-config; runcmd, bootcmd, write_files, packages, users and ssh_authorized_keys must be lists; a script is not accepted here, save it under User Scripts instead). "+
					"The instance record was created and is marked tainted, so the next apply replaces it.", id, taskID, waitErr.Error()))
			return
		}
		// The id is already in state, so the user can `terraform destroy` to
		// clean up the half-created instance.
		resp.Diagnostics.AddError(
			"Error waiting for instance deploy",
			fmt.Sprintf("instance %s deploy task %s did not complete: %s", id, taskID, waitErr.Error()),
		)
		return
	}

	// ── optional rescue_mode = true in the initial config ────────────────────
	// rescue_mode is Optional+Computed+Default(false), so plan.RescueMode is
	// always known by this point. A config that requests rescue mode from
	// create must actually enter it here - otherwise the post-create state
	// (rescue.active=false, since the endpoint was never called) would
	// disagree with the known plan value and the framework would reject the
	// apply as "inconsistent result". This mirrors Update's toggle below,
	// just run once, after the instance is confirmed deployed.
	if plan.RescueMode.ValueBool() {
		if err := r.applyRescueMode(ctx, id, true, createTimeout); err != nil {
			resp.Diagnostics.AddError(
				"Error entering rescue mode",
				fmt.Sprintf("instance %s: %s", id, err.Error()),
			)
			return
		}
	}

	if !plan.Tags.IsUnknown() && !plan.Tags.IsNull() && plan.Tags.ValueString() != "" {
		if err := r.applyInstanceTags(ctx, id, plan.Tags.ValueString()); err != nil {
			resp.Diagnostics.Append(diagFromErr("Error setting instance tags", err))
			return
		}
	}

	// ── hydrate state from the now-deployed instance ─────────────────────────
	obj, err := r.client.GetInstance(ctx, id)
	if err != nil {
		resp.Diagnostics.Append(diagFromErr("Error reading instance after deploy", err))
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, instanceStateFromAPI(obj, plan))...)
}

// applyRescueMode calls POST /instance/{id}/rescue {enable} and waits for the
// resulting task via the SAME GetInstanceTask primitive Create uses for the
// deploy task (rescue enter/exit dispatches exactly one task_id, per
// InstanceService::rescue() at Master 8eb77dcfe). A response with no task_id
// is treated as already-converged rather than hung, defensively, though the
// documented contract always returns one on success.
func (r *instanceResource) applyRescueMode(ctx context.Context, id string, enable bool, timeout time.Duration) error {
	result, err := r.client.RescueInstance(ctx, id, enable)
	if err != nil {
		return err
	}
	taskID, _ := result["task_id"].(string)
	if taskID == "" {
		return nil
	}
	return waiter.WaitFor(ctx, waiter.Options{
		Interval: pollInterval(),
		Timeout:  timeout,
		Refresh: waiter.StatePollerWithErrorTolerance(
			func() (map[string]any, error) { return r.client.GetInstanceTask(ctx, id, taskID) },
			"status",
			[]string{"completed"},
			[]string{"failed"},
			3,
		),
	})
}

// Read refreshes state from the API. A 404 means the instance was deleted out of
// band - remove it from state so Terraform plans a recreate (drift handling).
//
// The write-only deploy fields (ssh_keys/timezone/cloudcfg) are NOT in the SHOW
// payload, so instanceStateFromAPI preserves their prior state values to avoid
// perpetual drift.
func (r *instanceResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state instanceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	obj, err := r.client.GetInstance(ctx, state.ID.ValueString())
	if err != nil {
		if client.IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.Append(diagFromErr("Error reading instance", err))
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, instanceStateFromAPI(obj, state))...)
}

// Update changes the mutable fields - display_name, hostname (a PATCH) - and,
// as of NUI-V-R18-RESCUE1-TRISYNC, rescue_mode (a live enter/exit toggle via
// POST .../rescue + a task wait). Everything else is RequiresReplace, so only
// these ever reach here. We PATCH the changed metadata fields, toggle rescue
// mode if it changed, then GetInstance to refresh, since the PATCH response
// is a thinner envelope than SHOW.
func (r *instanceResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state instanceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	fields := map[string]any{}
	// An omitted (unknown or null) value is never sent: the panel refuses an empty hostname or display name.
	if !plan.DisplayName.IsUnknown() && !plan.DisplayName.IsNull() && !plan.DisplayName.Equal(state.DisplayName) {
		fields["display_name"] = plan.DisplayName.ValueString()
	}
	if !plan.Hostname.IsUnknown() && !plan.Hostname.IsNull() && !plan.Hostname.Equal(state.Hostname) {
		fields["hostname"] = plan.Hostname.ValueString()
	}

	if len(fields) > 0 {
		if _, err := r.client.UpdateInstance(ctx, state.ID.ValueString(), fields); err != nil {
			resp.Diagnostics.Append(instanceInputDiags("Error updating instance", err, "hostname")...)
			return
		}
	}

	// ── rescue_mode toggle (enter/exit + task wait) ───────────────────────────
	if !plan.RescueMode.Equal(state.RescueMode) {
		updateTimeout, diags := plan.Timeouts.Update(ctx, defaultUpdateTimeout)
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
		if err := r.applyRescueMode(ctx, state.ID.ValueString(), plan.RescueMode.ValueBool(), updateTimeout); err != nil {
			resp.Diagnostics.Append(diagFromErr("Error changing rescue mode", err))
			return
		}
	}

	if err := r.applyInstanceFirmware(ctx, state.ID.ValueString(), plan.Firmware, state.Firmware); err != nil {
		resp.Diagnostics.Append(diagFromErr("Error setting instance firmware", err))
		return
	}

	if !plan.Tags.IsUnknown() && !plan.Tags.IsNull() && !plan.Tags.Equal(state.Tags) {
		if err := r.applyInstanceTags(ctx, state.ID.ValueString(), plan.Tags.ValueString()); err != nil {
			resp.Diagnostics.Append(diagFromErr("Error setting instance tags", err))
			return
		}
	}

	// Refresh via SHOW (full model) to rehydrate computed fields.
	obj, err := r.client.GetInstance(ctx, state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.Append(diagFromErr("Error reading instance after update", err))
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, instanceStateFromAPI(obj, plan))...)
}

// Delete removes the instance. DELETE is asynchronous (the slave finalizes and
// the row soft-deletes later), so after the enqueue we poll GetInstance until it
// reports 404 (IsNotFound) - that is the convergence signal. A protection_enabled
// failure surfaces as an error from DeleteCSInstance (success:false at 200).
func (r *instanceResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state instanceModel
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
	// A delete answered 409 delete_in_progress counts as accepted inside the
	// client. A delete refused with 409 public_ip_operation_in_flight (a public
	// address change is on its way to the host; it clears by itself) is repeated
	// after the Retry-After the panel named, within the delete timeout.
	deadline := time.Now().Add(deleteTimeout)
	for {
		err := r.client.DeleteCSInstance(ctx, id)
		if err == nil {
			break
		}
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.Status == 409 && apiErr.Reason == client.ReasonPublicIPOperationInFlight {
			wait := apiErr.RetryAfter
			if wait <= 0 || wait > maxDeleteRetryWait {
				wait = maxDeleteRetryWait
			}
			if instanceDeleteRetryWait != nil {
				wait = instanceDeleteRetryWait(wait)
			}
			if time.Now().Add(wait).Before(deadline) {
				select {
				case <-ctx.Done():
					resp.Diagnostics.Append(diagFromErr("Error deleting instance", ctx.Err()))
					return
				case <-time.After(wait):
					continue
				}
			}
		}
		resp.Diagnostics.Append(diagFromErr("Error deleting instance", err))
		return
	}

	// Converge by polling SHOW until it 404s. The Refresh closure treats an
	// IsNotFound error as "done". delete_state "failed" is terminal at once: the
	// panel gave up after its own retries and the instance still exists, so the
	// error keeps it in state (a later apply sends the delete again). Any other
	// read error is terminal too.
	waitErr := waiter.WaitFor(ctx, waiter.Options{
		Interval: pollInterval(),
		Timeout:  deleteTimeout,
		Refresh: func() (string, bool, error) {
			obj, err := r.client.GetInstance(ctx, id)
			if err != nil {
				if client.IsNotFound(err) {
					return "deleted", true, nil
				}
				return "", false, err
			}
			if failure := client.InstanceDeleteFailure(id, obj); failure != nil {
				return "failed", false, failure
			}
			return "deleting", false, nil
		},
	})
	var delErr *client.InstanceDeleteError
	if errors.As(waitErr, &delErr) {
		// The instance is still there: the error keeps it in state.
		resp.Diagnostics.AddError("Instance delete failed", delErr.Error())
		return
	}
	if waitErr != nil {
		resp.Diagnostics.AddError(
			"Error waiting for instance deletion",
			fmt.Sprintf("instance %s was not removed: %s", id, waitErr.Error()),
		)
		return
	}
}

// ImportState lets `terraform import iaas_instance.x <uuid>` adopt an existing
// instance; the next Read populates the readable attributes. The write-only
// deploy fields (ssh_keys/timezone/cloudcfg) cannot be read back, so they are
// added to the lifecycle test's ImportStateVerifyIgnore.
func (r *instanceResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// instanceStateFromAPI builds the model from a SHOW instance object. Computed and
// metadata fields come from the API; the RequiresReplace inputs and WRITE-ONLY
// deploy fields are preserved from the prior model (plan on create/update, state
// on read) because SHOW does not return them - this is what keeps ssh_keys /
// timezone / cloudcfg drift-free.
func instanceStateFromAPI(obj map[string]any, prior instanceModel) instanceModel {
	return instanceModel{
		ID: stringFromAPI(obj, "id", prior.ID),

		// RequiresReplace inputs - SHOW may or may not echo them; preserve plan.
		LocationID:  stringOrPrior(obj, "location_id", prior.LocationID),
		PlanID:      stringOrPrior(obj, "plan_id", prior.PlanID),
		ImageID:     stringOrPrior(obj, "image_id", prior.ImageID),
		VPCID:       optionalStringFromAPI(obj, "vpc_id", prior.VPCID),
		VPCSubnetID: optionalStringFromAPI(obj, "vpc_subnet_id", prior.VPCSubnetID),

		// WRITE-ONLY deploy fields - never in SHOW; preserve prior verbatim.
		SSHKeys:  prior.SSHKeys,
		Timezone: prior.Timezone,
		Cloudcfg: prior.Cloudcfg,
		// security_group_ids is WRITE-ONLY too (SHOW does not return the create
		// attachments), so preserve the plan/state value verbatim; in-place
		// group management lives on iaas_security_group.instance_ids.
		SecurityGroupIDs: prior.SecurityGroupIDs,
		Firmware:         instanceFirmwareFromAPI(obj, prior.Firmware),

		// Metadata.
		Hostname:    stringFromAPI(obj, "hostname", prior.Hostname),
		DisplayName: stringFromAPI(obj, "display_name", prior.DisplayName),
		Tags:        instanceTagsFromAPI(obj, prior.Tags),

		// Computed read-only.
		CPUCores:         int64FromAPI(obj, "cpu_cores", prior.CPUCores),
		RAM:              int64FromAPI(obj, "ram", prior.RAM),
		PendingRestart:   pendingRestartFromAPI(obj, prior.PendingRestart),
		Deployed:         boolFromIntAPI(obj, "deployed", prior.Deployed),
		Status:           int64FromAPI(obj, "status", prior.Status),
		PrimaryPublicIP:  nestedStringFromAPI(obj, "primary_public_ip", "ip", prior.PrimaryPublicIP),
		PrimaryPrivateIP: nestedStringFromAPI(obj, "primary_private_ip", "ip", prior.PrimaryPrivateIP),
		VNCPassword:      stringFromAPI(obj, "vnc_password", prior.VNCPassword),

		// rescue_mode is a plain (unhidden) model column on the SHOW payload
		// (Instance::$hidden only hides rescue_password); rescue_active/since/
		// username/password are the FLATTENED appended {active,since,username,
		// password} block InstanceShowResource adds via Instance::
		// rescuePayload() - see the instanceModel field comment for why this
		// is flat rather than a nested object. All are server-mutable (a task
		// failure, an admin-initiated exit) so - like deployed/status - NONE
		// carries UseStateForUnknown.
		RescueMode:     boolFromIntAPI(obj, "rescue_mode", prior.RescueMode),
		RescueActive:   nestedBoolFromAPI(obj, "rescue", "active", prior.RescueActive),
		RescueSince:    nestedStringFromAPI(obj, "rescue", "since", prior.RescueSince),
		RescueUsername: nestedStringFromAPI(obj, "rescue", "username", prior.RescueUsername),
		RescuePassword: nestedStringFromAPI(obj, "rescue", "password", prior.RescuePassword),

		Timeouts: prior.Timeouts,
	}
}

// applyInstanceFirmware sets the firmware in place when the plan names one that differs from the state
// (an unset or unknown plan value is never sent).
func (r *instanceResource) applyInstanceFirmware(ctx context.Context, id string, plan, state types.String) error {
	if plan.IsUnknown() || plan.IsNull() || plan.ValueString() == "" || plan.Equal(state) {
		return nil
	}
	return r.client.SetInstanceFirmware(ctx, id, plan.ValueString())
}

// instanceFirmwareFromAPI reads the instance firmware from SHOW (bios or uefi). When SHOW does not carry it the prior value is kept,
// and a still-unknown value (the attribute is Computed) becomes null so the apply never returns an unknown.
func instanceFirmwareFromAPI(obj map[string]any, prior types.String) types.String {
	if raw, ok := obj["firmware"].(string); ok && raw != "" {
		return types.StringValue(raw)
	}
	if prior.IsUnknown() {
		return types.StringNull()
	}
	return prior
}

// nestedBoolFromAPI extracts a bool sub-field (e.g. "active") from an
// appended nested object (e.g. rescue{active:true,...}), mirroring
// nestedStringFromAPI. A missing parent, non-object, or missing/non-bool
// sub-field falls back to the prior value.
func nestedBoolFromAPI(obj map[string]any, parent, sub string, fallback types.Bool) types.Bool {
	raw, ok := obj[parent]
	if !ok || raw == nil {
		return fallback
	}
	nested, ok := raw.(map[string]any)
	if !ok {
		return fallback
	}
	v, ok := nested[sub]
	if !ok || v == nil {
		return fallback
	}
	if b, ok := v.(bool); ok {
		return types.BoolValue(b)
	}
	return fallback
}

// stringOrPrior reads a string field but, unlike stringFromAPI, falls back to the
// prior value when the key is present-but-null (not just absent). Used for the
// RequiresReplace inputs whose authoritative value is the plan, not SHOW.
func stringOrPrior(obj map[string]any, key string, fallback types.String) types.String {
	raw, ok := obj[key]
	if !ok || raw == nil {
		return fallback
	}
	if s, ok := raw.(string); ok && s != "" {
		return types.StringValue(s)
	}
	return fallback
}

// boolFromIntAPI maps an API integer flag (0/1) - or a native bool - to a
// types.Bool. An absent/unrecognised value falls back to the prior value.
func boolFromIntAPI(obj map[string]any, key string, fallback types.Bool) types.Bool {
	raw, ok := obj[key]
	if !ok || raw == nil {
		return fallback
	}
	switch v := raw.(type) {
	case bool:
		return types.BoolValue(v)
	case float64:
		return types.BoolValue(v != 0)
	case int:
		return types.BoolValue(v != 0)
	case int64:
		return types.BoolValue(v != 0)
	default:
		return fallback
	}
}

// nestedStringFromAPI extracts a string sub-field (e.g. "ip") from an appended
// nested object (e.g. primary_public_ip{ip:"…"}). A missing parent, null, or
// missing sub-field falls back to the prior value, so the appended IP objects -
// which are absent before deploy completes - never crash mapping.
//
// Because these map to COMPUTED attributes, the value must be KNOWN after apply:
// if the field is absent and the prior value is null/unknown (the first-create
// case), it resolves to "" rather than leaking an unknown into state.
func nestedStringFromAPI(obj map[string]any, parent, sub string, fallback types.String) types.String {
	// "" means "absent or empty by design" for these Computed string fields -
	// required for known-after-apply. Later async resources copying this pattern
	// should note that an empty string is indistinguishable from a genuinely-absent
	// value; use a sentinel (e.g. "none") if the distinction matters.
	settle := func(v types.String) types.String {
		if v.IsNull() || v.IsUnknown() {
			return types.StringValue("")
		}
		return v
	}
	raw, ok := obj[parent]
	if !ok || raw == nil {
		return settle(fallback)
	}
	nested, ok := raw.(map[string]any)
	if !ok {
		return settle(fallback)
	}
	v, ok := nested[sub]
	if !ok || v == nil {
		return settle(fallback)
	}
	if s, ok := v.(string); ok {
		return types.StringValue(s)
	}
	return types.StringValue(fmt.Sprintf("%v", v))
}

// stringListValues flattens a types.List of strings into a []string suitable for
// the deploy body. A null/unknown/empty list returns nil so the key is omitted
// (the server then injects no keys) rather than sent as an empty array.
func stringListValues(l types.List) []string {
	if l.IsNull() || l.IsUnknown() {
		return nil
	}
	elems := l.Elements()
	if len(elems) == 0 {
		return nil
	}
	out := make([]string, 0, len(elems))
	for _, e := range elems {
		if s, ok := e.(types.String); ok && !s.IsNull() && !s.IsUnknown() {
			out = append(out, s.ValueString())
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Proxmox LifecycleHandler::tags writes config and the Master row synchronously.
// Its task completes with status "done", not the deploy waiter's "completed".
func (r *instanceResource) applyInstanceTags(ctx context.Context, id, tags string) error {
	_, err := r.client.SetInstanceTags(ctx, id, tags)
	return err
}

// Match the server's trim and comma-to-semicolon normalization.
func normalizedInstanceTags(tags string) string {
	return strings.ReplaceAll(strings.Trim(tags, " \t\n\r\v\x00"), ",", ";")
}

func instanceTagsFromAPI(obj map[string]any, prior types.String) types.String {
	raw, exists := obj["tags"]
	if !exists {
		if prior.IsUnknown() || prior.IsNull() {
			return types.StringValue("")
		}
		return prior
	}
	if raw == nil {
		return types.StringValue("")
	}
	if tags, ok := raw.(string); ok {
		// Retain equivalent configured spelling, including commas, so API
		// normalization cannot make apply inconsistent with the known plan.
		if !prior.IsNull() && !prior.IsUnknown() && normalizedInstanceTags(tags) == normalizedInstanceTags(prior.ValueString()) {
			return prior
		}
		return types.StringValue(strings.ReplaceAll(tags, ";", ","))
	}
	return prior
}

// ModifyPlan applies the panel's hostname rule (App\Rules\InstanceHostname, 3.3.8.8) to the CONFIGURED hostname when the
// resource is created or the hostname changes. A hostname equal to the stored one is never judged: the panel accepts it
// unchanged, so an instance created before the rule (an underscore, say) keeps planning clean while its config is untouched.
// Nothing is checked for a hostname that is omitted or not yet known (the panel answers 422 at apply, shown on the attribute).
func (r *instanceResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() { // destroy
		return
	}
	var cfg types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("hostname"), &cfg)...)
	if resp.Diagnostics.HasError() || cfg.IsNull() || cfg.IsUnknown() {
		return
	}
	if !req.State.Raw.IsNull() {
		var prior types.String
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("hostname"), &prior)...)
		if resp.Diagnostics.HasError() {
			return
		}
		if !prior.IsNull() && !prior.IsUnknown() && prior.ValueString() == cfg.ValueString() {
			return
		}
	}
	if msg := validators.InstanceHostnameProblem(cfg.ValueString()); msg != "" {
		resp.Diagnostics.AddAttributeError(path.Root("hostname"), "Invalid hostname", msg)
	}
}

// instanceInputDiags is diagFromErr, plus: a 422 whose errors name one of the given request fields (hostname, cloudcfg) is
// also shown ON that attribute with the panel's own sentence (invalid_hostname, invalid_cloud_config). The full detail
// (every field, reason, request id) stays in the main diagnostic.
func instanceInputDiags(summary string, err error, fields ...string) diag.Diagnostics {
	var out diag.Diagnostics
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusUnprocessableEntity {
		for _, f := range fields {
			msgs := apiErr.FieldErrors[f]
			if len(msgs) == 0 {
				continue
			}
			detail := strings.Join(msgs, " ")
			if f == "cloudcfg" {
				detail += "\nThe cloud-init user data is YAML that starts with #cloud-config. It is not for scripts: save a script under User Scripts instead."
			}
			if summary == "Error deploying instance" {
				detail += "\nThe instance record was created in the first step and is marked tainted, so the next apply replaces it once the value is fixed."
			}
			out.AddAttributeError(path.Root(f), "The platform refused this value", detail)
		}
	}
	out.Append(diagFromErr(summary, err))
	return out
}

// pendingRestartFromAPI reads pending_restart; a panel from before the field does not send it, so an unknown or
// null prior (every create and update plan) becomes false instead of an unknown value after apply.
func pendingRestartFromAPI(obj map[string]any, prior types.Bool) types.Bool {
	v := boolFromIntAPI(obj, "pending_restart", prior)
	if v.IsUnknown() || v.IsNull() {
		return types.BoolValue(false)
	}
	return v
}
