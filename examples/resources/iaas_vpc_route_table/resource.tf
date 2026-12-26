resource "iaas_vpc_route_table" "application" {
  vpc_id = iaas_vpc.example.id
  name   = "Application routes"
}
