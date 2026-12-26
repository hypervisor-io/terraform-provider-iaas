# List the account's Virtual Desktops (Beta), oldest first. Filters are
# optional: search text, state (ready, preparing, attention, in_use), the
# desktop user and the project (a UUID or "unassigned").
data "iaas_desktops" "ready" {
  state = "ready"
}

output "ready_desktop_servers" {
  value = [for d in data.iaas_desktops.ready.desktops : d.instance_id]
}
