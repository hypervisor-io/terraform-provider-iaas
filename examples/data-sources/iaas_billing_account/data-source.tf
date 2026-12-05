data "iaas_billing_account" "current" {}

# Refuse a plan that would start with no room left under the credit limit.
check "billing_headroom" {
  assert {
    condition     = data.iaas_billing_account.current.mode == "prepaid" || data.iaas_billing_account.current.headroom > 100
    error_message = "Less than 100 credits of headroom under the credit limit."
  }
}
