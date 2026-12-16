package client

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

// Route changes commit synchronously; sync_state describes asynchronous application.
const ReasonVPCRouteTablesUnavailable = "vpc_route_tables_unavailable"

func vpcRoutingBase(vpcID string) (string, error) {
	if !validVPCRoutingID(vpcID) {
		return "", fmt.Errorf("VPC routing requires a non-empty vpcID")
	}
	return "/vpc/" + url.PathEscape(vpcID), nil
}
func vpcRouteTablePath(vpcID, tableID string) (string, error) {
	base, err := vpcRoutingBase(vpcID)
	if err != nil {
		return "", err
	}
	if !validVPCRoutingID(tableID) {
		return "", fmt.Errorf("VPC routing requires a non-empty route table ID")
	}
	return base + "/route-tables/" + url.PathEscape(tableID), nil
}

// VPCRouteTableList preserves availability even when the collection is empty.
type VPCRouteTableList struct {
	RouteTables []map[string]any
	Available   *bool
}

func validVPCRoutingID(id string) bool {
	return strings.TrimSpace(id) != "" && id == strings.TrimSpace(id) && id != "." && id != ".." && !strings.ContainsAny(id, "/\\?#%")
}

// vpcRoutingRequest validates this API's explicit success envelope, without
// changing legacy resource decoding. Only HTTP 404 is a missing resource.
func (c *Client) vpcRoutingRequest(ctx context.Context, method, path string, body any, key string, once bool) (map[string]any, error) {
	var top map[string]any
	var err error
	if once {
		top, err = c.doItemOnce(ctx, method, path, body, "")
	} else {
		top, err = c.doItem(ctx, method, path, body, "")
	}
	if err != nil {
		return nil, err
	}
	if top["success"] != true {
		return nil, fmt.Errorf("VPC routing response did not confirm success")
	}
	if key == "" {
		return top, nil
	}
	obj, ok := top[key].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("VPC routing response must contain %s object", key)
	}
	idKey := "id"
	if key == "effective_routes" {
		idKey = "route_table_id"
	}
	if id, ok := obj[idKey].(string); !ok || !validVPCRoutingID(id) {
		return nil, fmt.Errorf("VPC routing %s response has no valid %s", key, idKey)
	}
	if value, exists := top["available"]; exists {
		available, ok := value.(bool)
		if !ok {
			return nil, fmt.Errorf("VPC routing available must be boolean")
		}
		obj["available"] = available
	} else if method != http.MethodGet {
		obj["available"] = true
	}
	return obj, nil
}

// ListVPCRouteTables is the collection-only compatibility helper. Use
// ListVPCRouteTablesWithAvailability to retain the top-level availability flag.
func (c *Client) ListVPCRouteTables(ctx context.Context, vpcID string) ([]map[string]any, error) {
	result, err := c.ListVPCRouteTablesWithAvailability(ctx, vpcID)
	if err != nil {
		return nil, err
	}
	return result.RouteTables, nil
}
func (c *Client) ListVPCRouteTablesWithAvailability(ctx context.Context, vpcID string) (*VPCRouteTableList, error) {
	base, err := vpcRoutingBase(vpcID)
	if err != nil {
		return nil, err
	}
	top, err := c.vpcRoutingRequest(ctx, http.MethodGet, base+"/route-tables", nil, "", false)
	if err != nil {
		return nil, err
	}
	rows, ok := top["route_tables"].([]any)
	if !ok {
		return nil, fmt.Errorf("route_tables response must contain an array")
	}
	result := &VPCRouteTableList{RouteTables: make([]map[string]any, 0, len(rows))}
	if value, exists := top["available"]; exists {
		available, ok := value.(bool)
		if !ok {
			return nil, fmt.Errorf("VPC routing available must be boolean")
		}
		result.Available = &available
	}
	for _, row := range rows {
		obj, ok := row.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("route_tables array contains a non-object")
		}
		if id, ok := obj["id"].(string); !ok || !validVPCRoutingID(id) {
			return nil, fmt.Errorf("route_tables array contains a table without a valid ID")
		}
		if result.Available != nil {
			obj["available"] = *result.Available
		}
		result.RouteTables = append(result.RouteTables, obj)
	}
	return result, nil
}
func (c *Client) CreateVPCRouteTable(ctx context.Context, vpcID string, body map[string]any) (map[string]any, error) {
	base, err := vpcRoutingBase(vpcID)
	if err != nil {
		return nil, err
	}
	return c.vpcRoutingRequest(ctx, http.MethodPost, base+"/route-tables", body, "route_table", true)
}
func (c *Client) GetVPCRouteTable(ctx context.Context, vpcID, tableID string) (map[string]any, error) {
	path, err := vpcRouteTablePath(vpcID, tableID)
	if err != nil {
		return nil, err
	}
	return c.vpcRoutingRequest(ctx, http.MethodGet, path, nil, "route_table", false)
}
func (c *Client) UpdateVPCRouteTable(ctx context.Context, vpcID, tableID string, body map[string]any) (map[string]any, error) {
	path, err := vpcRouteTablePath(vpcID, tableID)
	if err != nil {
		return nil, err
	}
	return c.vpcRoutingRequest(ctx, http.MethodPatch, path, body, "route_table", false)
}
func (c *Client) DeleteVPCRouteTable(ctx context.Context, vpcID, tableID string) error {
	path, err := vpcRouteTablePath(vpcID, tableID)
	if err != nil {
		return err
	}
	_, err = c.vpcRoutingRequest(ctx, http.MethodDelete, path, nil, "", false)
	return err
}
func (c *Client) CreateVPCRoute(ctx context.Context, vpcID, tableID string, body map[string]any) (map[string]any, error) {
	destination, _ := body["destination_cidr"].(string)
	prefix, err := netip.ParsePrefix(destination)
	if err != nil || !prefix.Addr().Is4() || prefix.Masked().String() != destination {
		return nil, fmt.Errorf("destination_cidr must be a canonical IPv4 network")
	}
	kind, _ := body["target_type"].(string)
	switch kind {
	case "blackhole":
		if body["target_id"] != nil {
			return nil, fmt.Errorf("blackhole routes have no target_id")
		}
	case "natgw", "vpn", "instance":
		target, ok := body["target_id"].(string)
		if !ok || strings.TrimSpace(target) == "" {
			return nil, fmt.Errorf("%s routes require target_id", kind)
		}
	default:
		return nil, fmt.Errorf("target_type must be natgw, vpn, instance or blackhole")
	}

	path, err := vpcRouteTablePath(vpcID, tableID)
	if err != nil {
		return nil, err
	}
	return c.vpcRoutingRequest(ctx, http.MethodPost, path+"/routes", body, "route", true)
}

// There is no individual GET route. Read the parent and match its route UUID.
func (c *Client) GetVPCRoute(ctx context.Context, vpcID, tableID, routeID string) (map[string]any, error) {
	if !validVPCRoutingID(routeID) {
		return nil, fmt.Errorf("VPC routing requires a non-empty route ID")
	}
	table, err := c.GetVPCRouteTable(ctx, vpcID, tableID)
	if err != nil {
		return nil, err
	}
	rows, ok := table["routes"].([]any)
	if !ok {
		return nil, fmt.Errorf("route table response must contain routes array")
	}
	var found map[string]any
	for _, raw := range rows {
		row, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("routes array contains a non-object")
		}
		id, ok := row["id"].(string)
		if !ok || !validVPCRoutingID(id) {
			return nil, fmt.Errorf("routes array contains a route without a valid ID")
		}
		if id == routeID {
			found = row
		}
	}
	if found != nil {
		return found, nil
	}
	return nil, &APIError{Status: http.StatusNotFound, Reason: "not_found", Message: "Route not found"}
}
func (c *Client) DeleteVPCRoute(ctx context.Context, vpcID, tableID, routeID string) error {
	path, err := vpcRouteTablePath(vpcID, tableID)
	if err != nil {
		return err
	}
	if !validVPCRoutingID(routeID) {
		return fmt.Errorf("VPC routing requires a non-empty route ID")
	}
	_, err = c.vpcRoutingRequest(ctx, http.MethodDelete, path+"/routes/"+url.PathEscape(routeID), nil, "", false)
	return err
}
func (c *Client) AssociateVPCRouteTable(ctx context.Context, vpcID, tableID, subnetID string) (map[string]any, error) {
	path, err := vpcRouteTablePath(vpcID, tableID)
	if err != nil {
		return nil, err
	}
	if !validVPCRoutingID(subnetID) {
		return nil, fmt.Errorf("VPC routing requires a non-empty subnet ID")
	}
	return c.vpcRoutingRequest(ctx, http.MethodPut, path+"/subnets/"+url.PathEscape(subnetID), nil, "subnet", false)
}
func (c *Client) DisassociateVPCRouteTable(ctx context.Context, vpcID, subnetID string) (map[string]any, error) {
	base, err := vpcRoutingBase(vpcID)
	if err != nil {
		return nil, err
	}
	if !validVPCRoutingID(subnetID) {
		return nil, fmt.Errorf("VPC routing requires a non-empty subnet ID")
	}
	return c.vpcRoutingRequest(ctx, http.MethodDelete, base+"/subnet/"+url.PathEscape(subnetID)+"/route-table", nil, "subnet", false)
}
func (c *Client) GetVPCEffectiveRoutes(ctx context.Context, vpcID, subnetID string) (map[string]any, error) {
	base, err := vpcRoutingBase(vpcID)
	if err != nil {
		return nil, err
	}
	if !validVPCRoutingID(subnetID) {
		return nil, fmt.Errorf("VPC routing requires a non-empty subnet ID")
	}
	return c.vpcRoutingRequest(ctx, http.MethodGet, base+"/subnet/"+url.PathEscape(subnetID)+"/effective-routes", nil, "effective_routes", false)
}
