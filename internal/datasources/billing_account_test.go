package datasources_test

import (
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"github.com/hypervisor-io/terraform-provider-iaas/internal/acctest"
)

// TestUnitBillingAccount_postpaid - a postpaid account maps every field,
// including the nullable limit, exposure and headroom (response shape of
// UserApi\BillingAccountController::show).
func TestUnitBillingAccount_postpaid(t *testing.T) {
	ensureTFBinary(t)

	srv := acctest.NewMockServer(t)
	srv.Handle("GET", "/billing/account", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"data":{"mode":"postpaid","channel":"panel","currency":"USD","credit_balance":-120.5,"held_credit":2.5,"credit_limit":500,"exposure":120.5,"headroom":379.5,"state":"good","open_invoices":1,"open_invoices_due_minor":1200,"next_invoice_date":"2027-01-01","dunning":{"overdue_invoices":2,"new_services_paused":true,"suspension":"overdue_invoice","limit_percent":24.1,"termination_date":null}}}`))
	})

	cfg := acctest.ProviderConfig(srv.Endpoint()) + `
data "iaas_billing_account" "current" {}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{{
			Config: cfg,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("data.iaas_billing_account.current", "id", "billing"),
				resource.TestCheckResourceAttr("data.iaas_billing_account.current", "mode", "postpaid"),
				resource.TestCheckResourceAttr("data.iaas_billing_account.current", "channel", "panel"),
				resource.TestCheckResourceAttr("data.iaas_billing_account.current", "currency", "USD"),
				resource.TestCheckResourceAttr("data.iaas_billing_account.current", "credit_balance", "-120.5"),
				resource.TestCheckResourceAttr("data.iaas_billing_account.current", "credit_limit", "500"),
				resource.TestCheckResourceAttr("data.iaas_billing_account.current", "exposure", "120.5"),
				resource.TestCheckResourceAttr("data.iaas_billing_account.current", "headroom", "379.5"),
				resource.TestCheckResourceAttr("data.iaas_billing_account.current", "state", "good"),
				resource.TestCheckResourceAttr("data.iaas_billing_account.current", "open_invoices", "1"),
				resource.TestCheckResourceAttr("data.iaas_billing_account.current", "open_invoices_due_minor", "1200"),
				resource.TestCheckResourceAttr("data.iaas_billing_account.current", "held_credit", "2.5"),
				resource.TestCheckResourceAttr("data.iaas_billing_account.current", "overdue_invoices", "2"),
				resource.TestCheckResourceAttr("data.iaas_billing_account.current", "new_services_paused", "true"),
				resource.TestCheckResourceAttr("data.iaas_billing_account.current", "suspension", "overdue_invoice"),
				resource.TestCheckResourceAttr("data.iaas_billing_account.current", "next_invoice_date", "2027-01-01"),
			),
		}},
	})
}

// TestUnitBillingAccount_prepaid - a prepaid account answers null for the
// limit, exposure, headroom and next invoice date.
func TestUnitBillingAccount_prepaid(t *testing.T) {
	ensureTFBinary(t)

	srv := acctest.NewMockServer(t)
	srv.Handle("GET", "/billing/account", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"data":{"mode":"prepaid","channel":"panel","currency":null,"credit_balance":25,"credit_limit":null,"exposure":null,"headroom":null,"state":"good","open_invoices":0,"open_invoices_due_minor":0,"next_invoice_date":null}}`))
	})

	cfg := acctest.ProviderConfig(srv.Endpoint()) + `
data "iaas_billing_account" "current" {}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories,
		Steps: []resource.TestStep{{
			Config: cfg,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("data.iaas_billing_account.current", "mode", "prepaid"),
				resource.TestCheckResourceAttr("data.iaas_billing_account.current", "credit_balance", "25"),
				resource.TestCheckNoResourceAttr("data.iaas_billing_account.current", "credit_limit"),
				resource.TestCheckNoResourceAttr("data.iaas_billing_account.current", "headroom"),
				resource.TestCheckNoResourceAttr("data.iaas_billing_account.current", "next_invoice_date"),
			),
		}},
	})
}
