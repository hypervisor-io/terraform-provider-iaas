resource "iaas_vpc_route" "blocked_internet" {
  vpc_id           = iaas_vpc.example.id
  route_table_id   = iaas_vpc_route_table.application.id
  destination_cidr = "0.0.0.0/0"
  target_type      = "blackhole"
}
