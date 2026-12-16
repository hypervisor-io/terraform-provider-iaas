package datasources

import (
	"context"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/hypervisor-io/terraform-provider-iaas/client"
	"github.com/hypervisor-io/terraform-provider-iaas/internal/tfdiag"
)

// Interface assertions - location is the golden data source and implements the
// Configure-capable data-source contract every later data source copies.
var (
	_ datasource.DataSource              = &locationDataSource{}
	_ datasource.DataSourceWithConfigure = &locationDataSource{}
)

// NewLocationDataSource is the constructor registered with the provider.
func NewLocationDataSource() datasource.DataSource {
	return &locationDataSource{}
}

// locationDataSource looks up a cloud-service location (hypervisor group) by
// UUID or slug, or explicitly by name. Locations are the deploy targets every instance-essential data source
// is ultimately scoped to.
type locationDataSource struct {
	client *client.Client
}

// locationModel keeps UUID/slug and explicit name selectors separate.
type locationModel struct {
	LookupName  types.String `tfsdk:"lookup_name"`
	Name        types.String `tfsdk:"name"`
	ID          types.String `tfsdk:"id"`
	Slug        types.String `tfsdk:"slug"`
	DisplayName types.String `tfsdk:"display_name"`
	Country     types.String `tfsdk:"country"`
}

func (d *locationDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_location"
}

func (d *locationDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Looks up a cloud-service location by UUID or exact slug using `name`, or by exact name or display name using `lookup_name`. For compatibility, `name` also accepts an unambiguous exact display name with a deprecation warning for display-only matches; a UUID, slug or display name matching different locations is ambiguous. Set exactly one selector. Exactly one location must match.",
		Attributes: map[string]schema.Attribute{
			"name": schema.StringAttribute{
				Optional:    true,
				Description: "UUID or exact location slug (e.g. `nyc`). An exact display name is also accepted with a deprecation warning for display-only matches; matches across different locations are refused as ambiguous; use a UUID, slug or `lookup_name` instead. Set exactly one of `name` and `lookup_name`.",
			},
			"lookup_name": schema.StringAttribute{
				Optional:    true,
				Description: "Explicit exact name or display name lookup (e.g. `New York`). Does not match UUIDs or slugs. Set exactly one of `name` and `lookup_name`; ambiguous matches are refused.",
			},
			"id": schema.StringAttribute{
				Computed:    true,
				Description: "UUID of the matched location (hypervisor group).",
			},
			"slug": schema.StringAttribute{Computed: true, Description: "Location slug used by the CLI. Null on older panels that omit it."},
			"display_name": schema.StringAttribute{
				Computed:    true,
				Description: "Human-readable name of the location.",
			},
			"country": schema.StringAttribute{
				Computed:    true,
				Description: "Country code of the location.",
			},
		},
	}
}

// Configure pulls the shared *client.Client from the provider (nil-guard +
// typed-mismatch error), identically to resources.
func (d *locationDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	c, problem := configureClient(req.ProviderData)
	if problem != "" {
		resp.Diagnostics.AddError("Unexpected Provider Data Type", problem)
		return
	}
	d.client = c
}

// Read lists all locations, finds the unique match for the chosen selector, and
// populates the computed attributes.
func (d *locationDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var cfg locationModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}

	name := cfg.Name.ValueString()
	lookupName := cfg.LookupName.ValueString()
	if (name == "") == (lookupName == "") {
		resp.Diagnostics.AddError("Location lookup failed", "Set exactly one non-empty selector: name (UUID or slug) or lookup_name (name or display name).")
		return
	}
	selector := name
	if lookupName != "" {
		selector = lookupName
	}

	locations, err := d.client.ListLocations(ctx)
	if err != nil {
		resp.Diagnostics.Append(tfdiag.FromErr("Error reading locations", err))
		return
	}

	// A legacy display name and an identifier on different rows are ambiguous.
	// Match the union once so a location matching both is counted only once.
	matchesIdentifier := func(loc map[string]any) bool {
		return strings.EqualFold(strField(loc, "id"), name) || strField(loc, "slug") == name
	}
	match, err := findUnique(locations, "location", selector, func(loc map[string]any) bool {
		if lookupName != "" {
			return strField(loc, "name") == lookupName || strField(loc, "display_name") == lookupName
		}
		return matchesIdentifier(loc) || strField(loc, "display_name") == name
	})
	if err != nil {
		resp.Diagnostics.AddError("Location lookup failed", err.Error())
		return
	}

	if lookupName == "" && !matchesIdentifier(match) {
		resp.Diagnostics.AddWarning("Display name lookup through name is deprecated", "iaas_location.name matched an exact display name. Use the location id (UUID), its slug, or the explicit lookup_name attribute instead.")
	}

	cfg.ID = types.StringValue(strField(match, "id"))
	cfg.Slug = nullableString(match["slug"])
	cfg.DisplayName = types.StringValue(strField(match, "display_name"))
	cfg.Country = types.StringValue(strField(match, "country"))

	resp.Diagnostics.Append(resp.State.Set(ctx, &cfg)...)
}
