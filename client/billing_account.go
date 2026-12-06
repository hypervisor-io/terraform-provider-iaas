package client

import (
	"context"
	"net/url"
)

// GetBillingAccount returns the billing mode of the account (prepaid or
// postpaid) with its credit limit, exposure, headroom and open invoices.
// Backs the iaas_billing_account data source. The response is
// {"success":true,"data":{...}}, a plain top-level "data" object.
func (c *Client) GetBillingAccount(ctx context.Context) (map[string]any, error) {
	return c.doItem(ctx, "GET", "/billing/account", nil, "data")
}

// GetBillingUsage returns the charges of the open billing period grouped by
// service and resource ({period, total_credits, unbilled_credits, groups}).
func (c *Client) GetBillingUsage(ctx context.Context) (map[string]any, error) {
	return c.doItem(ctx, "GET", "/billing/usage/current", nil, "data")
}

// ListInvoices lists the tax invoices and credit notes of the account, newest
// first (all pages). status and source are optional filters ("" = none).
func (c *Client) ListInvoices(ctx context.Context, status, source string) ([]map[string]any, error) {
	q := url.Values{}
	if status != "" {
		q.Set("status", status)
	}
	if source != "" {
		q.Set("source", source)
	}
	path := "/invoices"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	return c.doList(ctx, "GET", path, nil)
}

// GetInvoice returns one invoice or credit note with lines, tax breakdown and payments.
func (c *Client) GetInvoice(ctx context.Context, id string) (map[string]any, error) {
	return c.doItem(ctx, "GET", "/invoices/"+url.PathEscape(id), nil, "data")
}
