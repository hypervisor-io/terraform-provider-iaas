resource "iaas_vpc_route_table" "example" {
  vpc_id = iaas_vpc.example.id
  name   = "Application routes"
}
