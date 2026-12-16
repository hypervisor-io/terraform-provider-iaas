# VPC routing availability

The API evaluates every routing write, including deletion of a route, table or association, against the designated NAT gateway's current routing proof when one exists. An unreported gateway or missing proof returns `409 vpc_route_tables_unavailable`, even if another participant is capable. The provider preserves this typed refusal and existing state; it does not retry the write or treat it as a missing resource. Retry after capability recovers or the gateway moves to a capable member. Unrelated offline or unreported peers do not block healthy participants.

Reads continue returning stored desired routes and `sync_state`; `available = false` describes write eligibility. An existing same-kernel and same-boot proof can survive a transient probe error or the first unsupported result without refreshing its original age. A second unsupported result revokes it. Collection outages preserve only evidence valid when collection stopped, through one recovery collection cycle. New placement still requires fresh successful metrics.

Creating a replacement gateway in a VPC with existing routing intent preserves a missing main-table default. Add an explicit default route to the gateway when internet access is intended. Review copied route tables and changed subnet associations after NAT detach before applying another plan.
