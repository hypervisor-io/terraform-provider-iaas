package client

import "context"

// GetBillingAccount returns the billing mode of the account (prepaid or
// postpaid) with its credit limit, exposure, headroom and open invoices.
// Backs the iaas_billing_account data source. The response is
// {"success":true,"data":{...}}, a plain top-level "data" object.
func (c *Client) GetBillingAccount(ctx context.Context) (map[string]any, error) {
	return c.doItem(ctx, "GET", "/billing/account", nil, "data")
}
