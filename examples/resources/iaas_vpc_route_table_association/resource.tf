# Leave route_table_id unset on iaas_vpc_subnet.example.
resource "iaas_vpc_route_table_association" "example" {
  vpc_id         = iaas_vpc.example.id
  subnet_id      = iaas_vpc_subnet.example.id
  route_table_id = iaas_vpc_route_table.example.id
}
