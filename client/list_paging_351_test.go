package client

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// pagedServer serves `total` rows, perPage at a time. shape "meta" is the admin
// api/v1 envelope ({success,data,meta:{...}}), shape "top" the raw Laravel
// paginator, shape "named" a paginator nested under a key. It counts requests
// and records the last per_page it saw.
func pagedServer(t *testing.T, total, defaultPer int, shape, key string, hits *int32, perPageSeen *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(hits, 1)
		per := defaultPer
		if v := r.URL.Query().Get("per_page"); v != "" {
			per, _ = strconv.Atoi(v)
			*perPageSeen = v
		}
		page := 1
		if v := r.URL.Query().Get("page"); v != "" {
			page, _ = strconv.Atoi(v)
		}
		last := (total + per - 1) / per
		if last < 1 {
			last = 1
		}
		rows := ""
		from := (page-1)*per + 1
		to := page * per
		if to > total {
			to = total
		}
		for i := from; i <= to; i++ {
			if rows != "" {
				rows += ","
			}
			rows += fmt.Sprintf(`{"id":"r%d"}`, i)
		}
		fields := fmt.Sprintf(`"current_page":%d,"per_page":%d,"total":%d,"last_page":%d`, page, per, total, last)
		var body string
		switch shape {
		case "meta":
			body = fmt.Sprintf(`{"success":true,"data":[%s],"meta":{%s}}`, rows, fields)
		case "named":
			body = fmt.Sprintf(`{"success":true,"%s":{"data":[%s],%s}}`, key, rows, fields)
		default:
			body = fmt.Sprintf(`{"data":[%s],%s}`, rows, fields)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}))
}

// MCP-PAGING-351: the admin api/v1 envelope puts current_page/last_page under
// "meta"; doList used to read only top-level fields and returned page 1 only.
func TestDoList_AdminMetaEnvelopePagesEveryPage(t *testing.T) {
	var hits int32
	var pp string
	srv := pagedServer(t, 36, 10, "meta", "", &hits, &pp)
	defer srv.Close()
	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	items, err := c.AdminListImages(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 36 {
		t.Fatalf("got %d items, want 36 (page-1-only regression)", len(items))
	}
	if hits != 4 {
		t.Errorf("requests = %d, want 4", hits)
	}
}

func TestDoList_TopLevelPaginatorStillPages(t *testing.T) {
	var hits int32
	var pp string
	srv := pagedServer(t, 25, 10, "top", "", &hits, &pp)
	defer srv.Close()
	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	items, err := c.doList(context.Background(), http.MethodGet, "/things", nil)
	if err != nil || len(items) != 25 {
		t.Fatalf("items=%d err=%v, want 25", len(items), err)
	}
}

func TestDoList_LimitStopsEarlyAndReturnsExactlyLimit(t *testing.T) {
	var hits int32
	var pp string
	srv := pagedServer(t, 500, 10, "meta", "", &hits, &pp)
	defer srv.Close()
	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	items, err := c.AdminListImages(WithListLimit(context.Background(), 25))
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 25 {
		t.Fatalf("got %d items, want exactly the limit 25", len(items))
	}
	if hits != 3 {
		t.Errorf("requests = %d, want 3 (10+10+5 of the third page), not all 50 pages", hits)
	}
	if pp != "" {
		t.Errorf("per_page = %q; the limit must not add per_page (endpoints validate it differently)", pp)
	}
}

func TestNamedPaginator_LimitStopsEarly(t *testing.T) {
	var hits int32
	var pp string
	srv := pagedServer(t, 500, 10, "named", "clusters", &hits, &pp)
	defer srv.Close()
	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	items, err := c.ListKubernetesClusters(WithListLimit(context.Background(), 15))
	if err != nil || len(items) != 15 || hits != 2 {
		t.Fatalf("items=%d err=%v hits=%d, want 15 items in 2 requests", len(items), err, hits)
	}
}

// Named-key paginators (user API) used to stop at page 1.
func TestNamedPaginatorLists_WalkEveryPage(t *testing.T) {
	cases := []struct {
		name string
		key  string
		call func(*Client) ([]map[string]any, error)
	}{
		{"alert rules", "alert_rules", func(c *Client) ([]map[string]any, error) { return c.ListAlertRules(context.Background()) }},
		{"autoscaling groups", "scaling_groups", func(c *Client) ([]map[string]any, error) { return c.ListAutoscalingGroups(context.Background()) }},
		{"kubernetes clusters", "clusters", func(c *Client) ([]map[string]any, error) { return c.ListKubernetesClusters(context.Background()) }},
		{"load balancers", "load_balancers", func(c *Client) ([]map[string]any, error) { return c.ListLoadBalancers(context.Background()) }},
		{"managed databases", "managed_databases", func(c *Client) ([]map[string]any, error) { return c.ListManagedDatabases(context.Background()) }},
		{"notification channels", "channels", func(c *Client) ([]map[string]any, error) { return c.ListNotificationChannels(context.Background()) }},
		{"vpc subnets", "subnets", func(c *Client) ([]map[string]any, error) { return c.ListVPCSubnets(context.Background(), "vpc-1") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits int32
			var pp string
			srv := pagedServer(t, 23, 10, "named", tc.key, &hits, &pp)
			defer srv.Close()
			c := New(srv.URL+"/api", "tok", 10*time.Second, false)
			items, err := tc.call(c)
			if err != nil {
				t.Fatal(err)
			}
			if len(items) != 23 {
				t.Fatalf("got %d items, want 23 (page-1-only regression)", len(items))
			}
		})
	}
}

func TestDecodeList_EnvelopeDataObjectWithOneArray(t *testing.T) {
	items, err := decodeList([]byte(`{"success":true,"data":{"currencies":[{"code":"USD"},{"code":"INR"}]}}`))
	if err != nil || len(items) != 2 {
		t.Fatalf("items=%v err=%v", items, err)
	}
	if _, err := decodeList([]byte(`{"success":true,"data":{"a":[],"b":[]}}`)); err == nil {
		t.Fatal("two arrays must stay an error (ambiguous)")
	}
}

func TestAdminListImagesFiltered_SendsFiltersAndPages(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.RawQuery)
		page := r.URL.Query().Get("page")
		last := 2
		cur := 1
		if page == "2" {
			cur = 2
		}
		_, _ = fmt.Fprintf(w, `{"success":true,"data":[{"id":"p%d"}],"meta":{"current_page":%d,"last_page":%d}}`, cur, cur, last)
	}))
	defer srv.Close()
	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	items, err := c.AdminListImagesFiltered(context.Background(), AdminImageFilter{Scope: "all", Enabled: "0", Search: "ubu ntu"})
	if err != nil || len(items) != 2 {
		t.Fatalf("items=%v err=%v", items, err)
	}
	if len(seen) != 2 || !contains(seen[0], "enabled=0") || !contains(seen[0], "scope=all") || !contains(seen[0], "search=ubu+ntu") || !contains(seen[1], "page=2") || !contains(seen[1], "scope=all") {
		t.Errorf("queries = %v", seen)
	}
	if _, err := c.AdminListImagesFiltered(context.Background(), AdminImageFilter{}); err != nil || seen[len(seen)-2] != "" {
		t.Errorf("the zero filter must send no query string, got %v", seen)
	}
}

// Review F2: a caller that names a page gets exactly that page (WAF event queries, page=3).
func TestCallerPageIsNeverWalkedOrOverwritten(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.RawQuery)
		_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"a"}],"events":{"data":[{"id":"e"}],"current_page":3,"last_page":9},"meta":{"current_page":3,"last_page":9}}`))
	}))
	defer srv.Close()
	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	if items, err := c.doList(context.Background(), http.MethodGet, "/things?page=3", nil); err != nil || len(items) != 1 || len(seen) != 1 {
		t.Fatalf("doList items=%d err=%v requests=%v", len(items), err, seen)
	}
	seen = nil
	if items, err := c.QueryLBWafEvents(context.Background(), "lb1", map[string]string{"page": "3"}); err != nil || len(items) != 1 || len(seen) != 1 || seen[0] != "page=3" {
		t.Fatalf("waf items=%d err=%v requests=%v", len(items), err, seen)
	}
	seen = nil
	if _, err := c.QueryLBWafEvents(context.Background(), "lb1", nil); err != nil || len(seen) != 1 || seen[0] != "page=1" {
		t.Fatalf("a WAF query without a page must stay one page, requests=%v err=%v", seen, err)
	}
}

// Review F3: a server that ignores ?page must end in an error, not a loop.
func TestDoList_ServerThatIgnoresPageIsAnErrorNotALoop(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"a"}],"meta":{"current_page":1,"last_page":3}}`))
	}))
	defer srv.Close()
	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	if _, err := c.doList(context.Background(), http.MethodGet, "/things", nil); err == nil {
		t.Fatal("expected an error for a server that never advances")
	}
	if hits > 3 {
		t.Errorf("requests = %d, want the walk to stop at the first repeated page", hits)
	}
	hits = 0
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write([]byte(`{"success":true,"clusters":{"data":[{"id":"a"}],"current_page":1,"last_page":3}}`))
	}))
	defer srv2.Close()
	c2 := New(srv2.URL+"/api", "tok", 10*time.Second, false)
	if _, err := c2.ListKubernetesClusters(context.Background()); err == nil || hits > 3 {
		t.Fatalf("named walk: err=%v requests=%d", err, hits)
	}
}

func TestListPageSize_AddsPerPageOnlyWhenAbsent(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		_, _ = w.Write([]byte(`{"success":true,"data":[],"meta":{"current_page":1,"last_page":1}}`))
	}))
	defer srv.Close()
	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	ctx := WithListPageSize(context.Background(), 100)
	_, _ = c.doList(ctx, http.MethodGet, "/things", nil)
	_, _ = c.doList(ctx, http.MethodGet, "/things?per_page=7&x=1", nil)
	_, _ = c.doList(context.Background(), http.MethodGet, "/things", nil)
	if len(queries) != 3 || queries[0] != "per_page=100" || queries[1] != "per_page=7&x=1" || queries[2] != "" {
		t.Errorf("queries = %v", queries)
	}
}

// An empty page ends the walk even when the server claims 50000 pages.
func TestWalks_StopOnAnEmptyPage(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page == 0 {
			page = 1
		}
		rows := `[]`
		if page == 1 {
			rows = `[{"id":"a"}]`
		}
		fmt.Fprintf(w, `{"success":true,"data":%s,"clusters":{"data":%s,"current_page":%d,"last_page":50000},"meta":{"current_page":%d,"last_page":50000}}`, rows, rows, page, page)
	}))
	defer srv.Close()
	c := New(srv.URL+"/api", "tok", 10*time.Second, false)
	items, err := c.doList(context.Background(), http.MethodGet, "/things", nil)
	if err != nil || len(items) != 1 || hits > 2 {
		t.Fatalf("doList items=%d err=%v requests=%d, want 1 item in at most 2 requests", len(items), err, hits)
	}
	hits = 0
	items, err = c.ListKubernetesClusters(context.Background())
	if err != nil || len(items) != 1 || hits > 2 {
		t.Fatalf("named items=%d err=%v requests=%d, want 1 item in at most 2 requests", len(items), err, hits)
	}
}
