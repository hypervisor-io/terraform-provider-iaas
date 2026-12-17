resource "iaas_vpc_route_table_association" "application" {
  vpc_id         = iaas_vpc.example.id
  subnet_id      = iaas_vpc_subnet.example.id
  route_table_id = iaas_vpc_route_table.application.id
}
