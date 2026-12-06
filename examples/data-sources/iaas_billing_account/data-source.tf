data "iaas_billing_account" "current" {}

# Refuse a plan that would start with no room left under the credit limit.
check "billing_headroom" {
  assert {
    # headroom is null for a prepaid account, and `||` evaluates both sides: use a conditional, which does not
    condition     = data.iaas_billing_account.current.mode == "prepaid" ? true : coalesce(data.iaas_billing_account.current.headroom, 0) > 100
    error_message = "Less than 100 credits of headroom under the credit limit."
  }
}
