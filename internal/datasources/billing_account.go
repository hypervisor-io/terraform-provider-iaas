package datasources

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/hypervisor-io/terraform-provider-iaas/client"
	"github.com/hypervisor-io/terraform-provider-iaas/internal/tfdiag"
)

var (
	_ datasource.DataSource              = &billingAccountDataSource{}
	_ datasource.DataSourceWithConfigure = &billingAccountDataSource{}
)

// NewBillingAccountDataSource is the constructor registered with the provider.
func NewBillingAccountDataSource() datasource.DataSource {
	return &billingAccountDataSource{}
}

// billingAccountDataSource is a SINGLETON, read-only view of the billing
// account behind the provider token (GET /billing/account). It lets a plan
// assert headroom before it creates billed resources. It is not
// infrastructure state: there is no resource and no write.
type billingAccountDataSource struct {
	client *client.Client
}

type billingAccountModel struct {
	ID                   types.String  `tfsdk:"id"`
	Mode                 types.String  `tfsdk:"mode"`
	Channel              types.String  `tfsdk:"channel"`
	Currency             types.String  `tfsdk:"currency"`
	CreditBalance        types.Float64 `tfsdk:"credit_balance"`
	HeldCredit           types.Float64 `tfsdk:"held_credit"`
	CreditLimit          types.Float64 `tfsdk:"credit_limit"`
	Exposure             types.Float64 `tfsdk:"exposure"`
	Headroom             types.Float64 `tfsdk:"headroom"`
	State                types.String  `tfsdk:"state"`
	OpenInvoices         types.Int64   `tfsdk:"open_invoices"`
	OpenInvoicesDueMinor types.Int64   `tfsdk:"open_invoices_due_minor"`
	NextInvoiceDate      types.String  `tfsdk:"next_invoice_date"`
	OverdueInvoices      types.Int64   `tfsdk:"overdue_invoices"`
	NewServicesPaused    types.Bool    `tfsdk:"new_services_paused"`
	Suspension           types.String  `tfsdk:"suspension"`
	LimitPercent         types.Float64 `tfsdk:"limit_percent"`
	TerminationDate      types.String  `tfsdk:"termination_date"`
}

func (d *billingAccountDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_billing_account"
}

func (d *billingAccountDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Reads the billing mode of the account behind the provider token (SINGLETON, read only). " +
			"A postpaid account may owe up to its credit limit and is invoiced each month; a prepaid account " +
			"pays from its balance. Use `headroom` in a `check` or `precondition` to refuse a plan that would " +
			"run into the limit.",
		Attributes: map[string]schema.Attribute{
			"id":       schema.StringAttribute{Computed: true, Description: "Always `billing`."},
			"mode":     schema.StringAttribute{Computed: true, Description: "`prepaid` or `postpaid`."},
			"channel":  schema.StringAttribute{Computed: true, Description: "Where invoices are issued and collected: `panel` (this platform) or `external` (an external billing system)."},
			"currency": schema.StringAttribute{Computed: true, Description: "Currency code of the account's invoices, or null when none is set."},
			"credit_balance": schema.Float64Attribute{
				Computed:    true,
				Description: "Current balance in credits. Negative for a postpaid account that has used more than it has paid.",
			},
			"held_credit": schema.Float64Attribute{
				Computed:    true,
				Description: "Credits the account holds that are applied to its invoices after tax (money received above an invoice or kept from a credit note). Not part of `credit_balance`.",
			},
			"credit_limit": schema.Float64Attribute{
				Computed:    true,
				Description: "Credits a postpaid account may owe. Null for a prepaid account.",
			},
			"exposure": schema.Float64Attribute{
				Computed:    true,
				Description: "Credits currently owed (usage not yet invoiced plus invoices not yet paid). Null for a prepaid account.",
			},
			"headroom": schema.Float64Attribute{
				Computed:    true,
				Description: "Credits left before the credit limit is reached. Null for a prepaid account.",
			},
			"state":                   schema.StringAttribute{Computed: true, Description: "Billing state of the account, `good` when nothing needs attention."},
			"open_invoices":           schema.Int64Attribute{Computed: true, Description: "Number of invoices that are not fully paid."},
			"open_invoices_due_minor": schema.Int64Attribute{Computed: true, Description: "Total still owed on open invoices, in minor units of the invoice currency."},
			"next_invoice_date":       schema.StringAttribute{Computed: true, Description: "Date of the next monthly invoice (`YYYY-MM-DD`). Null for a prepaid account."},
			"overdue_invoices":        schema.Int64Attribute{Computed: true, Description: "Number of invoices past their due date. Null for a prepaid account."},
			"new_services_paused":     schema.BoolAttribute{Computed: true, Description: "True while an overdue invoice keeps the account from creating new billed services. Null for a prepaid account."},
			"suspension":              schema.StringAttribute{Computed: true, Description: "Why the services of the account are suspended: `overdue_invoice` or `credit_limit`. Null when they are not."},
			"limit_percent":           schema.Float64Attribute{Computed: true, Description: "Share of the credit limit in use, in percent. Null for a prepaid account."},
			"termination_date":        schema.StringAttribute{Computed: true, Description: "Date (`YYYY-MM-DD`) on which an approved termination deletes the services unless the overdue invoices are paid. Null when none is scheduled."},
		},
	}
}

func (d *billingAccountDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	c, problem := configureClient(req.ProviderData)
	if problem != "" {
		resp.Diagnostics.AddError("Unexpected Provider Data Type", problem)
		return
	}
	d.client = c
}

func nullableFloat(obj map[string]any, key string) types.Float64 {
	if v, ok := obj[key].(float64); ok {
		return types.Float64Value(v)
	}
	return types.Float64Null()
}

func (d *billingAccountDataSource) Read(ctx context.Context, _ datasource.ReadRequest, resp *datasource.ReadResponse) {
	payload, err := d.client.GetBillingAccount(ctx)
	if err != nil {
		resp.Diagnostics.Append(tfdiag.FromErr("Error reading billing account", err))
		return
	}

	dunning, _ := payload["dunning"].(map[string]any)
	state := billingAccountModel{
		ID:                   types.StringValue("billing"),
		Mode:                 types.StringValue(strField(payload, "mode")),
		Channel:              types.StringValue(strField(payload, "channel")),
		Currency:             nullableString(payload["currency"]),
		CreditBalance:        nullableFloat(payload, "credit_balance"),
		HeldCredit:           nullableFloat(payload, "held_credit"),
		CreditLimit:          nullableFloat(payload, "credit_limit"),
		Exposure:             nullableFloat(payload, "exposure"),
		Headroom:             nullableFloat(payload, "headroom"),
		State:                types.StringValue(strField(payload, "state")),
		OpenInvoices:         types.Int64Value(int64Field(payload, "open_invoices")),
		OpenInvoicesDueMinor: types.Int64Value(int64Field(payload, "open_invoices_due_minor")),
		NextInvoiceDate:      nullableString(payload["next_invoice_date"]),
		OverdueInvoices:      types.Int64Null(),
		NewServicesPaused:    types.BoolNull(),
		Suspension:           nullableString(dunning["suspension"]),
		LimitPercent:         nullableFloat(dunning, "limit_percent"),
		TerminationDate:      nullableString(dunning["termination_date"]),
	}
	if dunning != nil {
		state.OverdueInvoices = types.Int64Value(int64Field(dunning, "overdue_invoices"))
		state.NewServicesPaused = types.BoolValue(boolField(dunning, "new_services_paused"))
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}
