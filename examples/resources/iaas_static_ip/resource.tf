# Reserve a static IP in a specific location.
#
# Prerequisites:
#   1. Billing must be enabled on the platform (Cloud Service credits).
#   2. The chosen location must have static_ip_enabled = true.
#
# The platform picks a free address of the location; the address attribute shows it.
# Choosing it with ip_id is deprecated (removal planned in a release after 1 March 2027, the sunset date of the list route) and is no longer needed.
#
# Changing location_id forces a new resource (deallocate + re-allocate).
# Deallocating an IP that is currently attached to an instance will fail - detach it first.

resource "iaas_static_ip" "example" {
  # UUID of the location (hypervisor group) that owns this IP.
  # The location must have static IP support enabled.
  # Changing this forces a new resource.
  location_id = "00000000-0000-0000-0000-000000000000"
}

# The allocated IPv4 address is available as a computed attribute.
output "static_ip_address" {
  value = iaas_static_ip.example.address
}

# The current attachment status ("allocated" or "attached") is refreshed on every plan.
output "static_ip_status" {
  value = iaas_static_ip.example.status
}
