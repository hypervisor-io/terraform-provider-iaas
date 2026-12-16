---
page_title: "iaas_vpc_route_table_association Resource - iaas"
subcategory: "Networking"
description: |-
  Associates a VPC subnet with its effective route table.
---

# iaas_vpc_route_table_association (Resource)

Changing `route_table_id` updates the association. Deleting this resource restores inheritance from the VPC main route table. Omit the inline `route_table_id` on `iaas_vpc_subnet` when using a standalone association.

```terraform
resource "iaas_vpc_route_table_association" "application" {
  vpc_id         = iaas_vpc.example.id
  subnet_id      = iaas_vpc_subnet.example.id
  route_table_id = iaas_vpc_route_table.application.id
}
```

## Schema

Required: `vpc_id` and `subnet_id` (String, replacement on change), `route_table_id` (String, mutable).

Read-only: `id` (String, `vpc_id/subnet_id`). All three references must belong to the same VPC. A main-table UUID is valid: the API stores null on the subnet, and the provider resolves its effective UUID when reading.

The API commits association changes before answering; routing applies asynchronously. Observe `sync_state` on the route table.

## Import

Import uses the VPC and subnet IDs. The provider discovers the effective table, including inherited main-table associations.

```shell
terraform import iaas_vpc_route_table_association.application VPC_UUID/SUBNET_UUID
```

Association and disassociation require `vpcs.manage`. Disassociation still requires compatible routing write eligibility; reads remain available when capability is lost. A capable VPC supports at most 151 subnets; creating a 152nd returns `409 subnet_limit_reached`.

Detaching NAT from a subnet that shares an explicit NAT route can create a copied table and move that subnet to it, preserving sibling subnet routes. This appears as association drift and a table outside this resource's state. Review the next plan and import the copied table if you intend to manage it.

A disassociation `404 not_found` can refer to a hidden or missing target in the main table while the subnet still uses its custom table. The provider checks the subnet again and accepts deletion only when the subnet is missing or a valid subnet response explicitly confirms `route_table_id:null`. Existing associations and uncertain responses retain state with a diagnostic. An effective-routes 404 during refresh likewise removes the resource only after confirming the subnet itself is missing.

Effective-route GET never creates a missing main table. Its `404 not_found` may mean the table is absent while the subnet still exists; the provider verifies the subnet and retains association state with a diagnostic in that case. Normal VPC creation provisions the main table.
