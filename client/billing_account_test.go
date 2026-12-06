package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBillingReads(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		switch r.URL.Path {
		case "/api/billing/account":
			_, _ = w.Write([]byte(`{"success":true,"data":{"mode":"prepaid"}}`))
		case "/api/billing/usage/current":
			_, _ = w.Write([]byte(`{"success":true,"data":{"period":"2026-12"}}`))
		case "/api/invoices":
			_, _ = w.Write([]byte(`{"current_page":1,"last_page":1,"data":[{"id":"i1"}]}`))
		case "/api/invoices/i1":
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"i1"}}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c := New(srv.URL+"/api", "tok", 0, false)
	ctx := context.Background()
	if a, err := c.GetBillingAccount(ctx); err != nil || a["mode"] != "prepaid" {
		t.Fatalf("account: %v %v", a, err)
	}
	if u, err := c.GetBillingUsage(ctx); err != nil || u["period"] != "2026-12" {
		t.Fatalf("usage: %v %v", u, err)
	}
	if l, err := c.ListInvoices(ctx, "issued", "usage"); err != nil || len(l) != 1 {
		t.Fatalf("list: %v %v", l, err)
	}
	if i, err := c.GetInvoice(ctx, "i1"); err != nil || i["id"] != "i1" {
		t.Fatalf("get: %v %v", i, err)
	}
	if paths[2] != "/api/invoices?source=usage&status=issued" {
		t.Fatalf("query: %s", paths[2])
	}
}

func TestListPaymentMethods(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/billing/payment-methods" {
			w.WriteHeader(404)
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"m1","last4":"4242","is_default":true}]}`))
	}))
	defer srv.Close()
	c := New(srv.URL+"/api", "tok", 0, false)
	l, err := c.ListPaymentMethods(context.Background())
	if err != nil || len(l) != 1 || l[0]["last4"] != "4242" {
		t.Fatalf("list: %v %v", l, err)
	}
}
