package casdoor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
)

// Bootstrap provisions the Casdoor layout an identity provider needs:
// organization + application. These endpoints require a global-admin session
// (basic auth is rejected), hence the session machinery below.
//
// Casdoor requires an organization to own at least one application before
// users can be added, so EnsureOrganization → EnsureApplication → users.

// ApplicationConfig describes the application Bootstrap ensures. Password
// grant and refresh must be enabled for be-admin's login endpoint; token
// lifetimes live on the application.
type ApplicationConfig struct {
	Name               string // application name, e.g. "app-prosky-admin"
	ClientID           string
	ClientSecret       string
	Organization       string
	ExpireHours        int // access token TTL (keep short, e.g. 8)
	RefreshExpireHours int
}

// EnsureOrganization creates the organization when missing. Idempotent.
func (c *Client) EnsureOrganization(ctx context.Context, name, displayName string) error {
	var orgs []map[string]any
	if err := c.sessionDo(ctx, http.MethodGet, "/api/get-organizations", nil, nil, &orgs); err != nil {
		return fmt.Errorf("list organizations: %w", err)
	}
	for _, o := range orgs {
		if s, _ := o["name"].(string); s == name {
			return nil
		}
	}
	return c.sessionDo(ctx, http.MethodPost, "/api/add-organization", nil, map[string]any{
		"owner": "admin", "name": name, "displayName": displayName,
		"websiteUrl": "https://prosky.id",
	}, nil)
}

// EnsureApplication creates or repairs the application: it enforces password +
// refresh grants, the configured client credentials, and the token TTLs.
// New applications are cloned from the app-built-in template so every Casdoor
// default field is populated.
func (c *Client) EnsureApplication(ctx context.Context, app ApplicationConfig) error {
	body := map[string]any{}
	exists := false
	q := url.Values{"id": []string{"admin/" + app.Name}}
	if err := c.sessionDo(ctx, http.MethodGet, "/api/get-application", q, nil, &body); err == nil && body["name"] != nil {
		exists = true
	} else {
		q := url.Values{"id": []string{"admin/app-built-in"}}
		if err := c.sessionDo(ctx, http.MethodGet, "/api/get-application", q, nil, &body); err != nil {
			return fmt.Errorf("load application template: %w", err)
		}
		body["name"] = app.Name
		body["displayName"] = app.Name
		body["organization"] = app.Organization
		body["redirectUris"] = []any{}
	}
	body["clientId"] = app.ClientID
	body["clientSecret"] = app.ClientSecret
	grants := map[string]bool{}
	if list, ok := body["grantTypes"].([]any); ok {
		for _, g := range list {
			if s, _ := g.(string); s != "" {
				grants[s] = true
			}
		}
	}
	grants["authorization_code"] = true
	grants["password"] = true
	grants["refresh_token"] = true
	grantList := make([]string, 0, len(grants))
	for g := range grants {
		grantList = append(grantList, g)
	}
	sort.Strings(grantList)
	body["grantTypes"] = grantList
	body["enablePassword"] = true
	// JWT-Custom keeps tokens small (role names only, not full role objects)
	// and makes the roles claim a plain string array — what KrakenD's
	// roles_key expects. Without this the default JWT format emits ~29KB
	// object-array tokens for super_admin.
	// Claim name must NOT be "roles": Casdoor's own refresh-token parser
	// decodes the top-level "roles" claim into User.Roles ([]*Role objects)
	// and fails with "invalid_grant" on string arrays (casdoor#4622, fixed
	// upstream only in v2.183.0 — we pin v1.1000.1).
	body["tokenFormat"] = "JWT-Custom"
	body["tokenFields"] = []string{"Id", "Name", "DisplayName", "Email"}
	body["tokenAttributes"] = []any{map[string]any{
		"name":     "proskyRoles",
		"category": "Existing Field",
		"value":    "Roles",
		"type":     "Array",
	}}
	if app.ExpireHours > 0 {
		body["expireInHours"] = app.ExpireHours
	}
	if app.RefreshExpireHours > 0 {
		body["refreshExpireInHours"] = app.RefreshExpireHours
	}
	if exists {
		q := url.Values{"id": []string{"admin/" + app.Name}}
		return c.sessionDo(ctx, http.MethodPost, "/api/update-application", q, body, nil)
	}
	// Casdoor answers status "ok" + data "Unaffected" when the insert is
	// rejected (e.g. clientId already used by another application).
	var res string
	if err := c.sessionDo(ctx, http.MethodPost, "/api/add-application", nil, body, &res); err != nil {
		return err
	}
	if res != "Affected" {
		return fmt.Errorf("add application %s: %s (clientId must be unique across applications)", app.Name, res)
	}
	return nil
}

// sessionDo performs an admin-session request, transparently logging in and
// retrying once when the session has expired.
func (c *Client) sessionDo(ctx context.Context, method, path string, query url.Values, in, out any) error {
	for attempt := 0; attempt < 2; attempt++ {
		if err := c.ensureSession(ctx); err != nil {
			return err
		}
		body, expired, err := c.sessionRequest(ctx, method, path, query, in)
		if err != nil {
			return err
		}
		if !expired {
			return decodeData(body, out)
		}
		c.sessMu.Lock()
		c.cookies = nil
		c.sessMu.Unlock()
	}
	return errors.New("casdoor admin session expired after relogin")
}

func (c *Client) sessionRequest(ctx context.Context, method, path string, query url.Values, in any) (body []byte, expired bool, err error) {
	var payload []byte
	if in != nil {
		if payload, err = json.Marshal(in); err != nil {
			return nil, false, err
		}
	}
	endpoint := trimEndpoint(c.conf.Endpoint) + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, false, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c.sessMu.Lock()
	for _, ck := range c.cookies {
		req.AddCookie(ck)
	}
	c.sessMu.Unlock()
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	body, err = readAll(resp)
	if err != nil {
		return nil, false, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, true, nil
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, false, fmt.Errorf("casdoor request failed: %s %s", resp.Status, truncate(body))
	}
	if bytes.Contains(body, []byte("Unauthorized operation")) {
		return nil, true, nil
	}
	// The login call itself carries no cookie; capture the fresh session it
	// sets. Cookie-bearing calls never hit this branch.
	// Casdoor may set the same cookie name twice (observed: two
	// casdoor_session_id); only the last value is valid — sending both gets
	// "Please sign in first". Dedupe by name, last wins.
	if len(req.Cookies()) == 0 && len(resp.Cookies()) > 0 {
		var kept []*http.Cookie
		for _, ck := range resp.Cookies() {
			replaced := false
			for i, ex := range kept {
				if ex.Name == ck.Name {
					kept[i] = ck
					replaced = true
				}
			}
			if !replaced {
				kept = append(kept, ck)
			}
		}
		c.sessMu.Lock()
		c.cookies = kept
		c.sessMu.Unlock()
	}
	return body, false, nil
}

// ensureSession logs into the built-in admin UI account when no session cookie
// is held.
func (c *Client) ensureSession(ctx context.Context) error {
	c.sessMu.Lock()
	have := len(c.cookies) > 0
	c.sessMu.Unlock()
	if have {
		return nil
	}
	if c.conf.AdminUsername == "" || c.conf.AdminPassword == "" {
		return errors.New("casdoor admin username/password required for bootstrap operations")
	}
	payload := map[string]any{
		"type": "login", "username": c.conf.AdminUsername, "password": c.conf.AdminPassword,
		"application": "app-built-in", "organization": "built-in", "autoSignin": true,
	}
	body, expired, err := c.sessionRequest(ctx, http.MethodPost, "/api/login", nil, payload)
	if err != nil {
		return err
	}
	if expired {
		return errors.New("casdoor login rejected")
	}
	var env apiResponse
	if err := json.Unmarshal(body, &env); err != nil {
		return err
	}
	if !env.ok() {
		return fmt.Errorf("casdoor login failed: %s", env.Msg)
	}
	return nil
}
