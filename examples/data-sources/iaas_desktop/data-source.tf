# Read the Virtual Desktop (Beta) state of one server: whether it is ready,
# who opens it, and whether a session is live.
data "iaas_desktop" "office" {
  instance_id = iaas_instance.desktop_server.id
}

output "desktop_state" {
  value = data.iaas_desktop.office.state
}

output "desktop_in_use" {
  value = data.iaas_desktop.office.in_use
}
