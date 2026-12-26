# Virtual Desktop access (Beta) for one Windows server.
#
# A desktop-enabled server create with security groups: the instance is created
# with the account's security groups attached before it boots, and the desktop
# resource enables Virtual Desktop access on it. Enabling is asynchronous - the
# resource waits until the desktop reports state "ready" (or fails with the
# platform's notice when it needs attention).

data "iaas_image" "windows" {
  name = "windows-server-2022"
}

resource "iaas_security_group" "rdp" {
  name        = "desktop-rdp"
  description = "RDP reachability for the desktop server"
}

resource "iaas_instance" "desktop_server" {
  location_id = var.location_id
  plan_id     = var.plan_id
  image_id    = data.iaas_image.windows.id

  # Attached at create time, before the server is deployed or booted. At most
  # 10 groups; create-only (a change forces a new server).
  security_group_ids = [iaas_security_group.rdp.id]
}

resource "iaas_desktop" "office" {
  instance_id = iaas_instance.desktop_server.id
  mode        = "managed"

  # "new" creates a desktop user; the platform returns its portal password
  # exactly once, into the sensitive password attribute below.
  user         = "new"
  username     = "anna"
  display_name = "Anna"

  clipboard = "both"
}

# The generated one-time portal password. It is never returned by any read
# again; rotate it with the reset_password trigger when it is lost.
output "desktop_password" {
  value     = iaas_desktop.office.password
  sensitive = true
}
