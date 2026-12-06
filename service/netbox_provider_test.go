package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/opsorch/opsorch-core/schema"
	coreservice "github.com/opsorch/opsorch-core/service"
)

func newTestProvider(t *testing.T, srv *httptest.Server, extra map[string]any) *Provider {
	t.Helper()
	cfg := map[string]any{"apiURL": srv.URL, "token": "abc123"}
	for k, v := range extra {
		cfg[k] = v
	}
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

const deviceJSON = `{
  "id": 42, "name": "core-sw-01", "display": "core-sw-01",
  "display_url": "https://netbox.example.com/dcim/devices/42/",
  "status": {"value": "active", "label": "Active"},
  "site": {"id": 1, "name": "London 1", "slug": "lon1", "display": "London 1"},
  "tenant": {"id": 2, "name": "Network Team", "slug": "netops", "display": "Network Team"},
  "role": {"id": 3, "name": "Core Switch", "slug": "core-switch", "display": "Core Switch"},
  "platform": null,
  "primary_ip": {"address": "10.0.0.1/24"},
  "serial": "SN123",
  "tags": [{"id": 9, "name": "Prod", "slug": "prod"}],
  "custom_fields": {"owner": "alice"}
}`

func TestRegisteredWithCore(t *testing.T) {
	if _, ok := coreservice.LookupProvider(ProviderName); !ok {
		t.Fatal("netbox provider not registered with core service registry")
	}
}

func TestConfigValidation(t *testing.T) {
	cases := map[string]map[string]any{
		"missing url":     {"token": "x"},
		"relative url":    {"apiURL": "netbox.local", "token": "x"},
		"missing token":   {"apiURL": "https://nb"},
		"bad object type": {"apiURL": "https://nb", "token": "x", "objectType": "cables"},
	}
	for name, cfg := range cases {
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestQueryTranslatesFiltersAndNormalizes(t *testing.T) {
	var got url.Values
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/dcim/devices/" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		got, auth = r.URL.Query(), r.Header.Get("Authorization")
		fmt.Fprintf(w, `{"count":1,"next":null,"results":[%s]}`, deviceJSON)
	}))
	defer srv.Close()

	p := newTestProvider(t, srv, map[string]any{"environmentFilter": "cf_environment"})
	res, err := p.Query(context.Background(), schema.ServiceQuery{
		IDs:   []string{"42", "43"},
		Name:  "core",
		Tags:  map[string]string{"site": "lon1", "prod": "true", "owner": "alice"},
		Limit: 5,
		Scope: schema.QueryScope{Team: "netops", Environment: "production"},
		Metadata: map[string]any{"filters": map[string]any{
			"manufacturer": "cisco", "model": []any{"c9300", "c9500"},
		}},
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}

	if auth != "Token abc123" {
		t.Errorf("auth header = %q", auth)
	}
	want := map[string][]string{
		"id":             {"42", "43"},
		"name__ic":       {"core"},
		"site":           {"lon1"},
		"tag":            {"prod"},
		"cf_owner":       {"alice"},
		"tenant":         {"netops"},
		"cf_environment": {"production"},
		"manufacturer":   {"cisco"},
		"model":          {"c9300", "c9500"},
		"limit":          {"5"},
	}
	for k, v := range want {
		if strings.Join(got[k], ",") != strings.Join(v, ",") {
			t.Errorf("param %s = %v, want %v", k, got[k], v)
		}
	}

	if len(res) != 1 {
		t.Fatalf("got %d services", len(res))
	}
	s := res[0]
	if s.ID != "42" || s.Name != "core-sw-01" || s.URL != "https://netbox.example.com/dcim/devices/42/" {
		t.Errorf("unexpected service %+v", s)
	}
	wantTags := map[string]string{"site": "lon1", "tenant": "netops", "role": "core-switch", "status": "active", "prod": "true"}
	for k, v := range wantTags {
		if s.Tags[k] != v {
			t.Errorf("tag %s = %q, want %q", k, s.Tags[k], v)
		}
	}
	if _, ok := s.Tags["platform"]; ok {
		t.Error("null platform should not produce a tag")
	}
	if s.Metadata["primaryIP"] != "10.0.0.1/24" || s.Metadata["serial"] != "SN123" || s.Metadata["source"] != "netbox" {
		t.Errorf("unexpected metadata %+v", s.Metadata)
	}
}

func TestQueryFollowsPaginationUpToLimit(t *testing.T) {
	calls := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		offset := r.URL.Query().Get("offset")
		page := map[string]any{"count": 5}
		switch offset {
		case "":
			page["results"] = []map[string]any{{"id": 1, "name": "a"}, {"id": 2, "name": "b"}}
			page["next"] = srv.URL + "/api/dcim/devices/?limit=2&offset=2"
		case "2":
			page["results"] = []map[string]any{{"id": 3, "name": "c"}, {"id": 4, "name": "d"}}
			page["next"] = srv.URL + "/api/dcim/devices/?limit=2&offset=4"
		default:
			t.Errorf("fetched past the limit (offset %s)", offset)
		}
		_ = json.NewEncoder(w).Encode(page)
	}))
	defer srv.Close()

	p := newTestProvider(t, srv, nil)
	res, err := p.Query(context.Background(), schema.ServiceQuery{Limit: 3})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(res) != 3 || res[2].ID != "3" || calls != 2 {
		t.Fatalf("got %d results after %d calls: %+v", len(res), calls, res)
	}
}

func TestObjectTypesAndFallbacks(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		// Unnamed object with no display_url (NetBox < 4.0) and a legacy device_role.
		fmt.Fprint(w, `{"count":1,"next":null,"results":[{"id":7,"name":null,"display":"Unnamed 7",
			"device_role":{"id":1,"name":"Leaf","slug":"leaf"},"protocol":{"value":"tcp"},"ports":[443],
			"virtual_machine":{"id":3,"display":"vm-3"}}]}`)
	}))
	defer srv.Close()

	p := newTestProvider(t, srv, map[string]any{"objectType": "services", "token": "nbt_key.secret"})
	res, err := p.Query(context.Background(), schema.ServiceQuery{Scope: schema.QueryScope{Service: "https"}})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if path != "/api/ipam/services/" {
		t.Errorf("path = %s", path)
	}
	s := res[0]
	if s.Name != "Unnamed 7" || s.URL != srv.URL+"/ipam/services/7/" || s.Tags["role"] != "leaf" {
		t.Errorf("unexpected fallbacks %+v", s)
	}
	if s.Metadata["protocol"] != "tcp" || s.Metadata["virtualMachine"] != "vm-3" {
		t.Errorf("unexpected metadata %+v", s.Metadata)
	}
}

func TestV2TokenUsesBearer(t *testing.T) {
	if got := authHeader("nbt_abc.def"); got != "Bearer nbt_abc.def" {
		t.Errorf("authHeader = %q", got)
	}
}

func TestQueryErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"detail":"Invalid token"}`, http.StatusForbidden)
	}))
	defer srv.Close()
	p := newTestProvider(t, srv, nil)

	_, err := p.Query(context.Background(), schema.ServiceQuery{})
	if err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "Invalid token") {
		t.Errorf("expected 403 error with body, got %v", err)
	}
	if _, err := p.Query(context.Background(), schema.ServiceQuery{IDs: []string{"core-sw-01"}}); err == nil {
		t.Error("expected error for non-numeric id")
	}
}
