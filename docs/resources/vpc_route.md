---
page_title: "iaas_vpc_route Resource - iaas"
subcategory: "Networking"
description: |-
  Manages an IPv4 route inside a VPC route table.
---

# iaas_vpc_route (Resource)

Destinations must be canonical IPv4 networks without host bits. A destination supports `natgw`, `vpn`, `instance` or `blackhole`. A true default (`0.0.0.0/0`) is allowed. Other destinations must not overlap VPC subnets, the link-local fabric or VPN managed destinations. Each destination must be unique in its table. Changes replace the route.

```terraform
resource "iaas_vpc_route" "blocked_internet" {
  vpc_id           = iaas_vpc.example.id
  route_table_id   = iaas_vpc_route_table.application.id
  destination_cidr = "0.0.0.0/0"
  target_type      = "blackhole"
}
```

## Schema

Required: `vpc_id`, `route_table_id`, `destination_cidr`, `target_type` (all String).

Optional: `target_id` (String). Required for `natgw`, `vpn` and `instance`; omit or use null for `blackhole`. Targets must be viewable and belong to the same VPC. Every associated subnet must be attached to a `natgw` target. An instance target needs VPC source check disabled; upload attribution by source address can then shift to another instance in the same VPC.

Read-only: `id` (String).

The API has no route update or individual route GET. The provider reads the parent table and matches the route UUID. A table without a usable default gets an unreachable default, so removing internet access cannot fall through to a platform default. Changes apply asynchronously; observe the parent table's `sync_state`.

Do not set `create_before_destroy` when replacing a route at the same destination: the API refuses duplicate destinations.

## Import

```shell
terraform import iaas_vpc_route.blocked_internet VPC_UUID/TABLE_UUID/ROUTE_UUID
```

An appliance that forwards with the original source address needs SNAT or a subnet using a different route table to avoid a source-policy routing loop. If the API returns an explicit null target for a non-blackhole route, refresh warns about unresolved target drift and retains the prior route state so planning can continue. The target may have been deleted, become invalid (including source check being re-enabled), or become hidden by view permissions; the API does not distinguish these causes. Check the target and permissions, then explicitly change or remove the route if needed. Null alone never infers deletion or forces replacement. An omitted, empty or wrongly typed target remains an error. Blackhole targets remain null. Reads work even when routing writes are unavailable; inspect the parent table's `available` and `sync_state`.

Warning-only refresh requires complete prior state with a known destination, target type and target ID. Immediately after import, only the three path IDs are known. If the first read returns a null non-blackhole target, refresh fails safely and retains those IDs; check the target and restore visibility if needed, then retry import or refresh. It cannot safely infer the target or accept an incomplete import. Blackhole imports still accept a null target.
