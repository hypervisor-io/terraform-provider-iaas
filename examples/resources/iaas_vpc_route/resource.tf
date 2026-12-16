resource "iaas_vpc_route" "example" {
  vpc_id           = iaas_vpc.example.id
  route_table_id   = iaas_vpc_route_table.example.id
  destination_cidr = "0.0.0.0/0"
  target_type      = "blackhole"
}
