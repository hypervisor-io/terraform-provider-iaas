# List the account's Virtual Desktop users (Beta). Filters are optional:
# search text, status (enabled, disabled) and totp (on, off). A user id pairs
# with the user argument of the iaas_desktop resource.
data "iaas_desktop_users" "enabled" {
  status = "enabled"
}

output "desktop_user_ids" {
  value = [for u in data.iaas_desktop_users.enabled.desktop_users : u.id]
}
