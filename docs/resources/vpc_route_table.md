---
page_title: "iaas_vpc_route_table Resource - iaas"
subcategory: "Networking"
description: |-
  Manages an unbilled IPv4 route table in a VPC.
---

# iaas_vpc_route_table (Resource)

Creates a custom IPv4 route table. Local VPC and VPN managed destinations retain priority. The location must support custom routing and the VPC can have at most 151 subnets. The API commits changes immediately; `sync_state` reports asynchronous application for `revision`. Apply does not wait for routing convergence.

```terraform
resource "iaas_vpc_route_table" "application" {
  vpc_id = iaas_vpc.example.id
  name   = "Application routes"
}
```

## Schema

Required: `vpc_id` (String, replacement on change), `name` (String, 1 to 100 characters, mutable).

Read-only: `available` (Boolean, current routing write eligibility), `id` (String), `is_main` (Boolean), `sync_state` (String: `pending`, `applied`, `failed`), `revision` (Number).

The API creates a main table automatically. It can be imported to manage its name, but the API refuses to delete it. A custom table cannot be deleted while subnets remain associated; delete associations first. Manage individual routes with `iaas_vpc_route`.

## Import

```shell
terraform import iaas_vpc_route_table.application VPC_UUID/TABLE_UUID
```

Reads continue returning stored desired state during capability loss, with `available = false` and the current `sync_state`. Writes can return `409 vpc_route_tables_unavailable`. Active nodes count only after their first metrics heartbeat. Existing custom routing stays enforced on capable nodes; placing its instances or gateways on an incapable node returns the same typed refusal instead of restoring legacy egress. Admins see a node warning.

Refresh removes state only for an HTTP 404, or a route UUID absent from a valid parent route list. Other errors and malformed success payloads retain state and report an error. Hidden, foreign and unknown references share `404 not_found`; the API redacts hidden target IDs to null. A non-blackhole route resource whose target is redacted retains prior state and returns a diagnostic, avoiding a destructive replacement plan caused only by lost view permission.
