package client

import (
	"context"
	"fmt"
	"net/url"
)

// VPC subnet endpoints (verified against the real controller, routes/user_api.php).
//
// vpc_subnet is a CHILD resource of vpc: the parent VPC id is part of every URL
// path. Note the path asymmetry the controller exposes - the collection/create
// path is PLURAL but the item paths are SINGULAR:
//
//	CREATE  POST   /vpc/{vpcId}/subnets       (PLURAL)  body {cidr (required IPv4),
//	                                           name?, type? public|private}
//	                                           → 200 {success,message,subnet:{...}}
//	SHOW    GET    /vpc/{vpcId}/subnet/{id}    (SINGULAR) → {success,subnet:{...,ips:[...]}};
//	                                           404 when absent / wrong vpc
//	UPDATE  PATCH  /vpc/{vpcId}/subnet/{id}    (SINGULAR) body {name?, route_table_id?} → 200 {success,message,subnet}
//	DELETE  DELETE /vpc/{vpcId}/subnet/{id}    (SINGULAR) → 200 {success,message};
//	                                           200 success:false on failure (IP in use)
//
// Notes:
//   - Create is SYNCHRONOUS and HTTP 200 (not 201): the subnet ROW is returned
//     immediately with its id and the server-DERIVED gateway/netmask. The gateway
//     and netmask are computed server-side from the cidr, so they are NEVER sent
//     in the request body. IP generation (which populates used/free) is async on
//     a queue - there is NO status field to wait on, so there is no waiter.
//   - Failure is signalled with success:false at HTTP 200 (overlap, out-of-range,
//     IP-in-use on delete). doItem/doVoid surface this as an error.
//   - CreateVPCSubnet takes a prebuilt body so the resource controls which
//     optional fields are sent (name/type are omitted from the map when unset
//     rather than sent as null).
//   - Both vpcID and id are url.PathEscape'd into the path.

// ListVPCSubnets returns every subnet under the given VPC. The INDEX route
// GET /vpc/{vpcId}/subnets returns {success,vpc,subnets:{data:[...]}} (a
// named-key Laravel paginator under "subnets"), so this unwraps "subnets" then
// its "data" array. Page 1 only (mirrors ListManagedDatabases).
//
// This read has no dedicated Terraform data source (the provider works per-id);
// it exists for the MCP server's user.vpc_subnet.list tool. Additive.
func (c *Client) ListVPCSubnets(ctx context.Context, vpcID string) ([]map[string]any, error) {
	if !validVPCRoutingID(vpcID) {
		return nil, fmt.Errorf("ListVPCSubnets: empty vpcID")
	}
	paginator, err := c.doItem(ctx, "GET", "/vpc/"+url.PathEscape(vpcID)+"/subnets", nil, "subnets")
	if err != nil {
		return nil, err
	}
	dataRaw, ok := paginator["data"].([]any)
	if !ok {
		return []map[string]any{}, nil
	}
	out := make([]map[string]any, 0, len(dataRaw))
	for _, v := range dataRaw {
		if obj, ok := v.(map[string]any); ok {
			out = append(out, obj)
		}
	}
	return out, nil
}

// CreateVPCSubnet creates a subnet under the given VPC from the supplied body
// (cidr required; name/type optional). The create is synchronous: the returned
// object carries id plus the server-derived gateway/netmask. The collection
// path is PLURAL (/subnets).
func (c *Client) CreateVPCSubnet(ctx context.Context, vpcID string, body map[string]any) (map[string]any, error) {
	if raw := body["route_table_id"]; raw != nil {
		if target, ok := raw.(string); !ok || !validVPCRoutingID(target) {
			return nil, fmt.Errorf("route_table_id must be a non-empty ID or null")
		}
	}
	if !validVPCRoutingID(vpcID) {
		return nil, fmt.Errorf("CreateVPCSubnet: empty vpcID")
	}
	path := "/vpc/" + url.PathEscape(vpcID) + "/subnets"
	return c.doItem(ctx, "POST", path, body, "subnet")
}

// GetVPCSubnet fetches a single subnet by id under the given VPC. The SHOW route
// is SINGULAR (/subnet/{id}). A 404 (absent or belonging to a different VPC) is
// returned as an *APIError recognised by IsNotFound.
func (c *Client) GetVPCSubnet(ctx context.Context, vpcID, id string) (map[string]any, error) {
	if !validVPCRoutingID(vpcID) || !validVPCRoutingID(id) {
		return nil, fmt.Errorf("VPC subnet requires non-empty IDs without path segments")
	}
	path := "/vpc/" + url.PathEscape(vpcID) + "/subnet/" + url.PathEscape(id)
	obj, err := c.vpcRoutingRequest(ctx, "GET", path, nil, "subnet", false)
	if err != nil {
		return nil, err
	}
	if obj["id"] != id {
		return nil, fmt.Errorf("VPC subnet response ID does not match requested subnet")
	}
	if parent, present := obj["vpc_id"]; present && parent != vpcID {
		return nil, fmt.Errorf("VPC subnet response belongs to a different VPC")
	}
	return obj, nil
}

// UpdateVPCSubnet patches the mutable name and nullable route_table_id;
// cidr/type/gateway are immutable. Omission preserves an association; explicit
// null restores main-table inheritance. The UPDATE route is SINGULAR. The response
// is a fresh full subnet object the caller can rehydrate state from.
func (c *Client) UpdateVPCSubnet(ctx context.Context, vpcID, id string, fields map[string]any) (map[string]any, error) {
	if raw := fields["route_table_id"]; raw != nil {
		if target, ok := raw.(string); !ok || !validVPCRoutingID(target) {
			return nil, fmt.Errorf("route_table_id must be a non-empty ID or null")
		}
	}
	if !validVPCRoutingID(vpcID) || !validVPCRoutingID(id) {
		return nil, fmt.Errorf("VPC subnet requires non-empty IDs without path segments")
	}
	path := "/vpc/" + url.PathEscape(vpcID) + "/subnet/" + url.PathEscape(id)
	return c.doItem(ctx, "PATCH", path, fields, "subnet")
}

// DeleteVPCSubnet deletes a subnet by id under the given VPC. The DELETE route
// returns 409 vpc_subnet_in_use while addresses are assigned. Older panels
// return HTTP 200 with success:false, so doVoid also checks the flag.
func (c *Client) DeleteVPCSubnet(ctx context.Context, vpcID, id string) error {
	if !validVPCRoutingID(vpcID) {
		return fmt.Errorf("DeleteVPCSubnet: empty vpcID")
	}
	if !validVPCRoutingID(id) {
		return fmt.Errorf("DeleteVPCSubnet: empty id")
	}
	path := "/vpc/" + url.PathEscape(vpcID) + "/subnet/" + url.PathEscape(id)
	return c.doVoid(ctx, "DELETE", path, nil)
}
