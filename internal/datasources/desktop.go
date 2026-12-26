package datasources

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/hypervisor-io/terraform-provider-iaas/client"
	"github.com/hypervisor-io/terraform-provider-iaas/internal/tfdiag"
)

// Virtual Desktop data sources (Beta, task 356):
//
//	iaas_desktop        - the desktop of ONE server (GET /instance/{id}/desktop)
//	iaas_desktops       - the account's desktops   (GET /desktops)
//	iaas_desktop_users  - the account's desktop users (GET /desktop-users)
//
// All three sit behind the desktop feature switch: with the feature off the
// platform answers 404 not_found with no existence hint, which surfaces as a
// plain "not found" diagnostic through tfdiag.

var (
	_ datasource.DataSource              = &desktopDataSource{}
	_ datasource.DataSourceWithConfigure = &desktopDataSource{}
	_ datasource.DataSource              = &desktopsDataSource{}
	_ datasource.DataSourceWithConfigure = &desktopsDataSource{}
	_ datasource.DataSource              = &desktopUsersDataSource{}
	_ datasource.DataSourceWithConfigure = &desktopUsersDataSource{}
)

// NewDesktopDataSource registers iaas_desktop: the desktop state of one server.
func NewDesktopDataSource() datasource.DataSource { return &desktopDataSource{} }

// NewDesktopsDataSource registers iaas_desktops: the account's desktops list.
func NewDesktopsDataSource() datasource.DataSource { return &desktopsDataSource{} }

// NewDesktopUsersDataSource registers iaas_desktop_users: the account's
// desktop users list.
func NewDesktopUsersDataSource() datasource.DataSource { return &desktopUsersDataSource{} }

// ---------------------------------------------------------------------------
// iaas_desktop - one server's desktop
// ---------------------------------------------------------------------------

type desktopDataSource struct{ client *client.Client }

type desktopModel struct {
	InstanceID types.String `tfsdk:"instance_id"`

	// Envelope flags.
	CompanyCode types.String `tfsdk:"company_code"`
	Available   types.Bool   `tfsdk:"available"`
	CanManage   types.Bool   `tfsdk:"can_manage"`

	// Desktop fields (flattened like the iaas_desktop resource).
	State           types.String `tfsdk:"state"`
	Reachable       types.Bool   `tfsdk:"reachable"`
	Notice          types.String `tfsdk:"notice"`
	Busy            types.Bool   `tfsdk:"busy"`
	Mode            types.String `tfsdk:"mode"`
	WindowsUsername types.String `tfsdk:"windows_username"`
	WindowsDomain   types.String `tfsdk:"windows_domain"`
	Admin           types.Bool   `tfsdk:"admin"`
	Clipboard       types.String `tfsdk:"clipboard"`
	NeedsReset      types.Bool   `tfsdk:"needs_reset"`
	UserID          types.String `tfsdk:"user_id"`
	UserUsername    types.String `tfsdk:"user_username"`
	UserDisplayName types.String `tfsdk:"user_display_name"`
	UserTotp        types.Bool   `tfsdk:"user_totp"`
	UserCanEdit     types.Bool   `tfsdk:"user_can_edit"`
	SessionClient   types.String `tfsdk:"session_client"`
	SessionAddress  types.String `tfsdk:"session_address"`
	SessionSince    types.String `tfsdk:"session_since"`
	SessionInUse    types.Bool   `tfsdk:"in_use"`
}

func (d *desktopDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_desktop"
}

func (d *desktopDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	str := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{Computed: true, Description: desc}
	}
	bo := func(desc string) schema.BoolAttribute {
		return schema.BoolAttribute{Computed: true, Description: desc}
	}
	resp.Schema = schema.Schema{
		Description: "Reads the Virtual Desktop (Beta) state of one Cloud Service server: whether a desktop " +
			"exists, its state (preparing, ready or attention), reachability, mode, clipboard direction, " +
			"the assigned desktop user and the live session. Errors when the server has no desktop; the " +
			"iaas_desktops data source lists every desktop of the account. With the desktop feature off the " +
			"platform answers 404 with no hint. The one-time portal password is never part of any read.",
		Attributes: map[string]schema.Attribute{
			"instance_id": schema.StringAttribute{
				Required:    true,
				Description: "UUID of the Cloud Service server whose desktop to read.",
			},
			"company_code": str("The account's desktop sign-in company code; null until the first desktop is enabled."),
			"available":    bo("Whether the account can enable desktop access on more servers."),
			"can_manage":   bo("Whether the caller may manage this server's desktop."),

			"state":             str("Desktop state: preparing, ready or attention."),
			"reachable":         bo("Whether a ready desktop has a route to be reached on."),
			"notice":            str("Plain customer sentence when there is something to know or do; null otherwise."),
			"busy":              bo("True while a setup command is queued or in flight."),
			"mode":              str("managed (the platform manages the Windows account) or existing."),
			"windows_username":  str("Windows account name; null in managed mode until the platform reports one."),
			"windows_domain":    str("Windows domain of an existing account; empty when there is none."),
			"admin":             bo("Whether the desktop user opens the desktop as a Windows administrator."),
			"clipboard":         str("Clipboard direction: both, in, out or off."),
			"needs_reset":       bo("True when a password reset must be confirmed (retry with reset)."),
			"user_id":           str("UUID of the assigned desktop user; null when nobody opens the desktop."),
			"user_username":     str("User name of the assigned desktop user; null when absent."),
			"user_display_name": str("Display name of the assigned desktop user; null when absent."),
			"user_totp":         bo("Whether the assigned desktop user signs in with authenticator codes; null when absent."),
			"user_can_edit":     bo("Whether the caller may manage the assigned desktop user; null when absent."),
			"session_client":    str("Kind of client of the live session (app or web); null when no session is live."),
			"session_address":   str("Client address of the live session; null when absent."),
			"session_since":     str("When the live session started (ISO-8601); null when no session is live."),
			"in_use":            bo("Whether a session is currently live on this desktop."),
		},
	}
}

func (d *desktopDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	c, problem := configureClient(req.ProviderData)
	if problem != "" {
		resp.Diagnostics.AddError("Unexpected Provider Data Type", problem)
		return
	}
	d.client = c
}

func (d *desktopDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var config desktopModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := config.InstanceID.ValueString()
	env, err := d.client.GetInstanceDesktop(ctx, id)
	if err != nil {
		resp.Diagnostics.Append(tfdiag.FromErr("Error reading the desktop", err))
		return
	}
	desk, _ := env["desktop"].(map[string]any)
	if desk == nil {
		resp.Diagnostics.AddError("Server has no desktop",
			"Server "+id+" has no Virtual Desktop enabled (Beta); enable one with the iaas_desktop resource or pick a server from the iaas_desktops data source.")
		return
	}
	user, _ := desk["user"].(map[string]any)
	session, _ := desk["session"].(map[string]any)

	config.CompanyCode = nullableString(env["company_code"])
	config.Available = types.BoolValue(boolField(env, "available"))
	config.CanManage = types.BoolValue(boolField(env, "can_manage"))

	config.State = types.StringValue(strField(desk, "state"))
	config.Reachable = types.BoolValue(boolField(desk, "reachable"))
	config.Notice = nullableString(desk["notice"])
	config.Busy = types.BoolValue(boolField(desk, "busy"))
	config.Mode = types.StringValue(strField(desk, "mode"))
	config.WindowsUsername = nullableString(desk["windows_username"])
	config.WindowsDomain = types.StringValue(strField(desk, "windows_domain"))
	config.Admin = types.BoolValue(boolField(desk, "admin"))
	config.Clipboard = types.StringValue(strField(desk, "clipboard"))
	config.NeedsReset = types.BoolValue(boolField(desk, "needs_reset"))
	if user != nil {
		config.UserID = nullableString(user["id"])
		config.UserUsername = nullableString(user["username"])
		config.UserDisplayName = nullableString(user["display_name"])
		config.UserTotp = types.BoolValue(boolField(user, "totp"))
		config.UserCanEdit = types.BoolValue(boolField(user, "can_edit"))
	} else {
		config.UserID = types.StringNull()
		config.UserUsername = types.StringNull()
		config.UserDisplayName = types.StringNull()
		config.UserTotp = types.BoolNull()
		config.UserCanEdit = types.BoolNull()
	}
	if session != nil {
		config.SessionClient = nullableString(session["client"])
		config.SessionAddress = nullableString(session["address"])
		config.SessionSince = nullableString(session["since"])
		config.SessionInUse = types.BoolValue(true)
	} else {
		config.SessionClient = types.StringNull()
		config.SessionAddress = types.StringNull()
		config.SessionSince = types.StringNull()
		config.SessionInUse = types.BoolValue(false)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &config)...)
}

// ---------------------------------------------------------------------------
// iaas_desktops - the account's desktops
// ---------------------------------------------------------------------------

type desktopsDataSource struct{ client *client.Client }

type desktopsModel struct {
	Search        types.String `tfsdk:"search"`
	State         types.String `tfsdk:"state"`
	DesktopUserID types.String `tfsdk:"desktop_user_id"`
	ProjectID     types.String `tfsdk:"project_id"`
	Desktops      types.List   `tfsdk:"desktops"`
}

var desktopRowAttrTypes = map[string]attr.Type{
	"id":                types.StringType,
	"instance_id":       types.StringType,
	"name":              types.StringType,
	"hostname":          types.StringType,
	"state":             types.StringType,
	"reachable":         types.BoolType,
	"in_use":            types.BoolType,
	"user":              types.StringType,
	"last_connected_at": types.StringType,
}

func (d *desktopsDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_desktops"
}

func (d *desktopsDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Lists the account's Virtual Desktops (Beta), oldest first, with optional filters. Each " +
			"row names its server (instance_id), so an id pairs with the iaas_desktop data source and the " +
			"iaas_desktop resource. With the desktop feature off the platform answers 404 with no hint.",
		Attributes: map[string]schema.Attribute{
			"search": schema.StringAttribute{
				Optional:    true,
				Description: "Only desktops whose server name, hostname, desktop user name or display name, or Windows account matches this text.",
			},
			"state": schema.StringAttribute{
				Optional:    true,
				Description: "Only desktops in this state: ready, preparing, attention or in_use.",
			},
			"desktop_user_id": schema.StringAttribute{
				Optional:    true,
				Description: "Only desktops opened by this desktop user (UUID).",
			},
			"project_id": schema.StringAttribute{
				Optional:    true,
				Description: "Only desktops whose server belongs to this project (UUID), or \"unassigned\" for servers in no project.",
			},
			"desktops": schema.ListNestedAttribute{
				Computed: true,
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"id":                schema.StringAttribute{Computed: true, Description: "Desktop UUID."},
					"instance_id":       schema.StringAttribute{Computed: true, Description: "UUID of the server the desktop belongs to."},
					"name":              schema.StringAttribute{Computed: true, Description: "Server display name."},
					"hostname":          schema.StringAttribute{Computed: true, Description: "Server hostname."},
					"state":             schema.StringAttribute{Computed: true, Description: "ready, preparing, attention or in_use."},
					"reachable":         schema.BoolAttribute{Computed: true, Description: "Whether a ready desktop has a route to be reached on."},
					"in_use":            schema.BoolAttribute{Computed: true, Description: "Whether a session is currently live."},
					"user":              schema.StringAttribute{Computed: true, Description: "User name of the desktop user who opens it; null when unassigned."},
					"last_connected_at": schema.StringAttribute{Computed: true, Description: "When the desktop was last connected to (ISO-8601); null when never."},
				}},
			},
		},
	}
}

func (d *desktopsDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	c, problem := configureClient(req.ProviderData)
	if problem != "" {
		resp.Diagnostics.AddError("Unexpected Provider Data Type", problem)
		return
	}
	d.client = c
}

func (d *desktopsDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var config desktopsModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	rows, err := d.client.ListDesktops(ctx, client.DesktopListQuery{
		Search:        config.Search.ValueString(),
		State:         config.State.ValueString(),
		DesktopUserID: config.DesktopUserID.ValueString(),
		ProjectID:     config.ProjectID.ValueString(),
	})
	if err != nil {
		resp.Diagnostics.Append(tfdiag.FromErr("Error listing desktops", err))
		return
	}
	list, diags := rowsToList(rows, desktopRowAttrTypes, desktopRowToValues)
	resp.Diagnostics.Append(diags...)
	config.Desktops = list
	resp.Diagnostics.Append(resp.State.Set(ctx, &config)...)
}

func desktopRowToValues(row map[string]any) map[string]attr.Value {
	return map[string]attr.Value{
		"id":                types.StringValue(strField(row, "id")),
		"instance_id":       types.StringValue(strField(row, "instance_id")),
		"name":              types.StringValue(strField(row, "name")),
		"hostname":          types.StringValue(strField(row, "hostname")),
		"state":             types.StringValue(strField(row, "state")),
		"reachable":         types.BoolValue(boolField(row, "reachable")),
		"in_use":            types.BoolValue(boolField(row, "in_use")),
		"user":              nullableString(row["user"]),
		"last_connected_at": nullableString(row["last_connected_at"]),
	}
}

// ---------------------------------------------------------------------------
// iaas_desktop_users - the account's desktop users
// ---------------------------------------------------------------------------

type desktopUsersDataSource struct{ client *client.Client }

type desktopUsersModel struct {
	Search types.String `tfsdk:"search"`
	Status types.String `tfsdk:"status"`
	Totp   types.String `tfsdk:"totp"`
	Users  types.List   `tfsdk:"desktop_users"`
}

var desktopUserRowAttrTypes = map[string]attr.Type{
	"id":            types.StringType,
	"username":      types.StringType,
	"display_name":  types.StringType,
	"desktops":      types.Int64Type,
	"last_login_at": types.StringType,
	"totp":          types.BoolType,
	"enabled":       types.BoolType,
	"can_manage":    types.BoolType,
}

func (d *desktopUsersDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_desktop_users"
}

func (d *desktopUsersDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Lists the account's Virtual Desktop users (Beta) the caller may see, with optional " +
			"filters. A user id pairs with the user argument of the iaas_desktop resource and the " +
			"desktop_user_id filter of iaas_desktops. Enrolling authenticator codes is a panel-only " +
			"action. With the desktop feature off the platform answers 404 with no hint.",
		Attributes: map[string]schema.Attribute{
			"search": schema.StringAttribute{
				Optional:    true,
				Description: "Only users whose user name or display name matches this text.",
			},
			"status": schema.StringAttribute{
				Optional:    true,
				Description: "Only users in this status: enabled or disabled.",
			},
			"totp": schema.StringAttribute{
				Optional:    true,
				Description: "Only users with authenticator codes on or off.",
			},
			"desktop_users": schema.ListNestedAttribute{
				Computed: true,
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"id":            schema.StringAttribute{Computed: true, Description: "Desktop user UUID."},
					"username":      schema.StringAttribute{Computed: true, Description: "User name (unique per account)."},
					"display_name":  schema.StringAttribute{Computed: true, Description: "Display name; null when absent."},
					"desktops":      schema.Int64Attribute{Computed: true, Description: "How many desktops this user opens."},
					"last_login_at": schema.StringAttribute{Computed: true, Description: "When the user last signed in (ISO-8601); null when never."},
					"totp":          schema.BoolAttribute{Computed: true, Description: "Whether the user signs in with authenticator codes."},
					"enabled":       schema.BoolAttribute{Computed: true, Description: "Whether the user is enabled; a disabled user's sessions and sign-ins are ended."},
					"can_manage":    schema.BoolAttribute{Computed: true, Description: "Whether the caller may manage this user."},
				}},
			},
		},
	}
}

func (d *desktopUsersDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	c, problem := configureClient(req.ProviderData)
	if problem != "" {
		resp.Diagnostics.AddError("Unexpected Provider Data Type", problem)
		return
	}
	d.client = c
}

func (d *desktopUsersDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var config desktopUsersModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	rows, err := d.client.ListDesktopUsers(ctx, client.DesktopUserListQuery{
		Search: config.Search.ValueString(),
		Status: config.Status.ValueString(),
		Totp:   config.Totp.ValueString(),
	})
	if err != nil {
		resp.Diagnostics.Append(tfdiag.FromErr("Error listing desktop users", err))
		return
	}
	list, diags := rowsToList(rows, desktopUserRowAttrTypes, desktopUserRowToValues)
	resp.Diagnostics.Append(diags...)
	config.Users = list
	resp.Diagnostics.Append(resp.State.Set(ctx, &config)...)
}

func desktopUserRowToValues(row map[string]any) map[string]attr.Value {
	return map[string]attr.Value{
		"id":            types.StringValue(strField(row, "id")),
		"username":      types.StringValue(strField(row, "username")),
		"display_name":  nullableString(row["display_name"]),
		"desktops":      snapshotInt(row["desktops"]),
		"last_login_at": nullableString(row["last_login_at"]),
		"totp":          types.BoolValue(boolField(row, "totp")),
		"enabled":       types.BoolValue(boolField(row, "enabled")),
		"can_manage":    types.BoolValue(boolField(row, "can_manage")),
	}
}

// rowsToList builds the computed list of row objects shared by the desktop
// list data sources.
func rowsToList(rows []map[string]any, attrTypes map[string]attr.Type, toValues func(map[string]any) map[string]attr.Value) (types.List, diag.Diagnostics) {
	objectType := types.ObjectType{AttrTypes: attrTypes}
	values := []attr.Value{}
	for _, row := range rows {
		value, diags := types.ObjectValue(attrTypes, toValues(row))
		if diags.HasError() {
			return types.ListNull(objectType), diags
		}
		values = append(values, value)
	}
	list, diags := types.ListValue(objectType, values)
	if diags.HasError() {
		return types.ListNull(objectType), diags
	}
	return list, nil
}
