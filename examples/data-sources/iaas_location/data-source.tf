# Look up a deploy location by UUID or exact slug.
data "iaas_location" "nyc" {
  name = "nyc"
}

# Prefer the explicit selector for human names. Legacy name = "New York"
# still works when unambiguous and emits a deprecation warning for display-only matches.
# A slug or UUID matching another location's display name is ambiguous and refused.
data "iaas_location" "by_name" {
  lookup_name = "New York"
}

output "location_id" {
  value = data.iaas_location.nyc.id
}
