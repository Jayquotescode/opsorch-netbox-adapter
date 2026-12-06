// Package service implements an OpsOrch service provider backed by NetBox.
//
// NetBox objects (devices, virtual machines, or IPAM services) are exposed as
// read-only OpsOrch services. OpsOrch query fields are translated into NetBox
// REST API filters, so filtering happens server-side in NetBox.
package service

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/opsorch/opsorch-core/schema"
	coreservice "github.com/opsorch/opsorch-core/service"
)

// ProviderName is the name the provider registers under with OpsOrch Core.
const ProviderName = "netbox"

// objectTypes maps the configurable objectType to its NetBox API path.
var objectTypes = map[string]string{
	"devices":          "/api/dcim/devices/",
	"virtual-machines": "/api/virtualization/virtual-machines/",
	"services":         "/api/ipam/services/",
}

// passthroughTagKeys are OpsOrch tag keys sent to NetBox as filters of the same
// name. Their values are NetBox slugs (or the status value, e.g. "active").
var passthroughTagKeys = map[string]bool{
	"site": true, "site_group": true, "region": true, "tenant": true,
	"tenant_group": true, "role": true, "status": true, "platform": true,
	"cluster": true, "location": true,
}

const (
	defaultObjectType  = "devices"
	defaultTeamFilter  = "tenant"
	defaultEnvFilter   = "tag"
	defaultMaxResults  = 1000
	defaultTimeoutSecs = 15
	maxPageSize        = 1000
)

// Config is the adapter configuration, passed by OpsOrch Core as a JSON map
// (OPSORCH_SERVICE_CONFIG).
type Config struct {
	// APIURL is the NetBox base URL, e.g. https://netbox.example.com.
	APIURL string
	// Token is a NetBox API token. v2 tokens ("nbt_...") are sent as
	// "Bearer <token>"; legacy v1 tokens as "Token <token>".
	Token string
	// ObjectType selects what is exposed as services: devices,
	// virtual-machines, or services (IPAM services).
	ObjectType string
	// TeamFilter is the NetBox filter that scope.team maps to (default tenant).
	TeamFilter string
	// EnvironmentFilter is the NetBox filter that scope.environment maps to
	// (default tag). Use e.g. "cf_environment" for a custom field.
	EnvironmentFilter string
	// MaxResults caps results when the query sets no limit.
	MaxResults int
	// Timeout is the per-request HTTP timeout.
	Timeout time.Duration
	// CACertFile is an optional PEM bundle for NetBox behind a private CA.
	CACertFile string
}

// Provider queries NetBox and returns normalized OpsOrch services.
type Provider struct {
	cfg    Config
	path   string
	client *http.Client
}

func init() {
	_ = coreservice.RegisterProvider(ProviderName, func(cfg map[string]any) (coreservice.Provider, error) {
		return New(cfg)
	})
}

// New builds a provider from the decrypted config map.
func New(raw map[string]any) (*Provider, error) {
	cfg, err := parseConfig(raw)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.CACertFile != "" {
		pem, err := os.ReadFile(cfg.CACertFile)
		if err != nil {
			return nil, fmt.Errorf("netbox: read caCertFile: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("netbox: caCertFile contains no PEM certificates")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &Provider{
		cfg:    cfg,
		path:   objectTypes[cfg.ObjectType],
		client: &http.Client{Timeout: cfg.Timeout, Transport: transport},
	}, nil
}

func parseConfig(raw map[string]any) (Config, error) {
	cfg := Config{
		APIURL:            strings.TrimRight(str(raw, "apiURL"), "/"),
		Token:             str(raw, "token"),
		ObjectType:        str(raw, "objectType"),
		TeamFilter:        str(raw, "teamFilter"),
		EnvironmentFilter: str(raw, "environmentFilter"),
		CACertFile:        str(raw, "caCertFile"),
		MaxResults:        num(raw, "maxResults"),
		Timeout:           time.Duration(num(raw, "timeoutSeconds")) * time.Second,
	}
	if cfg.APIURL == "" {
		return cfg, errors.New("netbox: apiURL is required")
	}
	if u, err := url.Parse(cfg.APIURL); err != nil || u.Scheme == "" || u.Host == "" {
		return cfg, fmt.Errorf("netbox: apiURL %q is not an absolute URL", cfg.APIURL)
	}
	if cfg.Token == "" {
		return cfg, errors.New("netbox: token is required")
	}
	if cfg.ObjectType == "" {
		cfg.ObjectType = defaultObjectType
	}
	if _, ok := objectTypes[cfg.ObjectType]; !ok {
		return cfg, fmt.Errorf("netbox: objectType %q must be devices, virtual-machines or services", cfg.ObjectType)
	}
	if cfg.TeamFilter == "" {
		cfg.TeamFilter = defaultTeamFilter
	}
	if cfg.EnvironmentFilter == "" {
		cfg.EnvironmentFilter = defaultEnvFilter
	}
	if cfg.MaxResults <= 0 {
		cfg.MaxResults = defaultMaxResults
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeoutSecs * time.Second
	}
	return cfg, nil
}

// Query lists NetBox objects matching the query, following pagination until
// the limit is reached.
func (p *Provider) Query(ctx context.Context, q schema.ServiceQuery) ([]schema.Service, error) {
	params, err := p.buildParams(q)
	if err != nil {
		return nil, err
	}
	limit := q.Limit
	if limit <= 0 || limit > p.cfg.MaxResults {
		limit = p.cfg.MaxResults
	}
	params.Set("limit", strconv.Itoa(min(limit, maxPageSize)))

	next := p.cfg.APIURL + p.path + "?" + params.Encode()
	out := []schema.Service{}
	for next != "" && len(out) < limit {
		page, err := p.fetchPage(ctx, next)
		if err != nil {
			return nil, err
		}
		for _, obj := range page.Results {
			out = append(out, p.normalize(obj))
			if len(out) == limit {
				break
			}
		}
		next = page.Next
	}
	return out, nil
}

// buildParams translates an OpsOrch query into NetBox filter parameters.
func (p *Provider) buildParams(q schema.ServiceQuery) (url.Values, error) {
	v := url.Values{}
	for _, id := range q.IDs {
		if _, err := strconv.Atoi(id); err != nil {
			return nil, fmt.Errorf("netbox: service id %q must be a numeric NetBox id", id)
		}
		v.Add("id", id)
	}
	switch {
	case q.Name != "":
		v.Set("name__ic", q.Name)
	case q.Scope.Service != "":
		v.Set("name__ie", q.Scope.Service)
	}
	for k, val := range q.Tags {
		switch {
		case passthroughTagKeys[k]:
			v.Add(k, val)
		case val == "" || val == "true":
			v.Add("tag", k) // bare tag: {"backup": "true"} -> tag=backup
		default:
			v.Add("cf_"+k, val) // anything else is treated as a custom field
		}
	}
	if q.Scope.Team != "" {
		v.Add(p.cfg.TeamFilter, q.Scope.Team)
	}
	if q.Scope.Environment != "" {
		v.Add(p.cfg.EnvironmentFilter, q.Scope.Environment)
	}
	// Escape hatch: metadata.filters is passed through as raw NetBox filters,
	// e.g. {"filters": {"manufacturer": "cisco", "has_primary_ip": "true"}}.
	if filters, ok := q.Metadata["filters"].(map[string]any); ok {
		for k, raw := range filters {
			switch val := raw.(type) {
			case []any:
				for _, item := range val {
					v.Add(k, fmt.Sprint(item))
				}
			default:
				v.Add(k, fmt.Sprint(val))
			}
		}
	}
	return v, nil
}

type nbRef struct {
	ID      int    `json:"id"`
	Name    string `json:"name"`
	Slug    string `json:"slug"`
	Display string `json:"display"`
}

type nbChoice struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

type nbObject struct {
	ID             int            `json:"id"`
	Name           *string        `json:"name"` // devices may be unnamed
	Display        string         `json:"display"`
	DisplayURL     string         `json:"display_url"`
	Status         *nbChoice      `json:"status"`
	Site           *nbRef         `json:"site"`
	Tenant         *nbRef         `json:"tenant"`
	Role           *nbRef         `json:"role"`
	DeviceRole     *nbRef         `json:"device_role"` // NetBox < 3.6
	Platform       *nbRef         `json:"platform"`
	Cluster        *nbRef         `json:"cluster"`
	Device         *nbRef         `json:"device"`
	VirtualMachine *nbRef         `json:"virtual_machine"`
	Parent         *nbRef         `json:"parent"` // IPAM services, NetBox >= 4.3
	PrimaryIP      *struct {
		Address string `json:"address"`
	} `json:"primary_ip"`
	Serial       string         `json:"serial"`
	Description  string         `json:"description"`
	Protocol     *nbChoice      `json:"protocol"`
	Ports        []int          `json:"ports"`
	Tags         []nbRef        `json:"tags"`
	CustomFields map[string]any `json:"custom_fields"`
}

type nbPage struct {
	Count   int        `json:"count"`
	Next    string     `json:"next"`
	Results []nbObject `json:"results"`
}

func (p *Provider) fetchPage(ctx context.Context, pageURL string) (*nbPage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
	if err != nil {
		return nil, fmt.Errorf("netbox: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", authHeader(p.cfg.Token))

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("netbox: request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("netbox: %s returned %d: %s", p.path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var page nbPage
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		return nil, fmt.Errorf("netbox: decode response: %w", err)
	}
	return &page, nil
}

func authHeader(token string) string {
	if strings.HasPrefix(token, "nbt_") {
		return "Bearer " + token
	}
	return "Token " + token
}

// normalize converts a NetBox object to an OpsOrch service.
func (p *Provider) normalize(o nbObject) schema.Service {
	name := o.Display
	if o.Name != nil && *o.Name != "" {
		name = *o.Name
	}
	link := o.DisplayURL
	if link == "" { // NetBox < 4.0 has no display_url
		link = p.cfg.APIURL + strings.TrimPrefix(p.path, "/api") + strconv.Itoa(o.ID) + "/"
	}

	tags := map[string]string{}
	meta := map[string]any{
		"source":     "netbox",
		"objectType": p.cfg.ObjectType,
		"netboxId":   o.ID,
	}
	role := o.Role
	if role == nil {
		role = o.DeviceRole
	}
	for key, ref := range map[string]*nbRef{
		"site": o.Site, "tenant": o.Tenant, "role": role,
		"platform": o.Platform, "cluster": o.Cluster,
	} {
		if ref == nil {
			continue
		}
		if ref.Slug != "" {
			tags[key] = ref.Slug
		} else {
			tags[key] = ref.Name
		}
		meta[key] = ref.Display
	}
	if o.Status != nil {
		tags["status"] = o.Status.Value
	}
	for _, t := range o.Tags {
		tags[t.Slug] = "true"
	}

	if o.PrimaryIP != nil {
		meta["primaryIP"] = o.PrimaryIP.Address
	}
	if o.Serial != "" {
		meta["serial"] = o.Serial
	}
	if o.Description != "" {
		meta["description"] = o.Description
	}
	if o.Protocol != nil {
		meta["protocol"] = o.Protocol.Value
	}
	if len(o.Ports) > 0 {
		meta["ports"] = o.Ports
	}
	for key, ref := range map[string]*nbRef{"device": o.Device, "virtualMachine": o.VirtualMachine, "parent": o.Parent} {
		if ref != nil {
			meta[key] = ref.Display
		}
	}
	if len(o.CustomFields) > 0 {
		meta["customFields"] = o.CustomFields
	}

	return schema.Service{
		ID:       strconv.Itoa(o.ID),
		Name:     name,
		URL:      link,
		Tags:     tags,
		Metadata: meta,
	}
}

func str(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return strings.TrimSpace(s)
}

func num(m map[string]any, key string) int {
	switch v := m[key].(type) {
	case float64: // JSON numbers
		return int(v)
	case int:
		return v
	case string:
		n, _ := strconv.Atoi(v)
		return n
	}
	return 0
}
