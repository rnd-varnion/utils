// Package casdoor is a client for a self-hosted Casdoor (v1.1000.x) acting as
// the Prosky identity provider. It replaces github.com/rnd-varnion/utils/keycloak
// for services that switch Identity.Provider to casdoor.
//
// Model notes (validated against v1.1000.1, see plan/keycloak-to-casdoor.md):
//   - Login: POST /api/login/oauth/access_token, grant_type=password. The old
//     /login/oauth/* paths no longer exist in this version.
//   - User→role assignment lives on the ROLE (role.users = ["org/name", ...]);
//     the user.roles field is computed and ignored on write.
//   - Roles are FLAT: a user is a direct member of its business role and of
//     every permission-slug role it holds. Composite sub-roles are NOT
//     expanded into tokens.
//   - JWT claim "roles" is an array of role OBJECTS; ParseClaims extracts .name.
//   - Admin APIs authorize with Basic auth clientId:clientSecret.
package casdoor

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// AccountConfig is the Casdoor connection configuration. Each service maps its
// own config struct into this type at the wiring point, mirroring the
// keycloak.AccountConfig pattern.
type AccountConfig struct {
	Endpoint     string // e.g. http://localhost:8000, no trailing slash
	ClientID     string // application client id (password grant + basic auth)
	ClientSecret string
	Organization string // e.g. "prosky" — owner of users and roles
	// AdminUsername/AdminPassword are the built-in global admin credentials,
	// used ONLY by the Bootstrap endpoints (EnsureOrganization/
	// EnsureApplication): creating organizations and applications requires a
	// global-admin session; basic auth is rejected there.
	AdminUsername string
	AdminPassword string
	Insecure      bool   // skip TLS verification for self-signed certificates
	CACert        []byte // optional CA bundle for self-hosted deployments
}

// Client talks to the Casdoor admin + token APIs.
type Client struct {
	conf       AccountConfig
	httpClient *http.Client

	mu        sync.RWMutex
	jwks      map[string]*rsa.PublicKey
	jwksUntil time.Time

	sessMu  sync.Mutex
	cookies []*http.Cookie
}

// New returns a Client. No network calls happen until first use.
func New(conf AccountConfig) *Client {
	// HTTP/2 is intentionally disabled: a zero-value Transport enables it
	// automatically, and stale h2 connections to the Casdoor endpoint can
	// wedge requests far beyond the client timeout (verified against the
	// proxy fronting Casdoor; the roundTrip blocks in IO wait indefinitely).
	// HTTP/1.1 with strict per-phase timeouts is resilient here.
	transport := &http.Transport{
		TLSNextProto:          make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
		ForceAttemptHTTP2:     false,
		ResponseHeaderTimeout: 10 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		IdleConnTimeout:       30 * time.Second,
		MaxIdleConnsPerHost:   16,
	}
	if conf.Insecure {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	} else if len(conf.CACert) > 0 {
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM(conf.CACert)
		transport.TLSClientConfig = &tls.Config{RootCAs: pool}
	}
	return &Client{
		conf:       conf,
		httpClient: &http.Client{Timeout: 15 * time.Second, Transport: transport},
		jwks:       map[string]*rsa.PublicKey{},
	}
}

// ValidateAdmin checks that the config is complete enough for admin usage.
func ValidateAdmin(conf AccountConfig) error {
	if conf.Endpoint == "" || conf.ClientID == "" || conf.ClientSecret == "" || conf.Organization == "" {
		return fmt.Errorf("casdoor endpoint, client id, client secret, and organization are required")
	}
	return nil
}

// apiResponse is Casdoor's universal response envelope. data2 carries the
// total count for paginated list endpoints.
type apiResponse struct {
	Status string          `json:"status"`
	Msg    string          `json:"msg"`
	Data   json.RawMessage `json:"data"`
	Data2  int64           `json:"data2"`
}

func (r *apiResponse) ok() bool { return r.Status == "ok" || r.Status == "" }

// apiGet calls a GET admin endpoint and unmarshals data into out.
func (c *Client) apiGet(ctx context.Context, path string, query url.Values, out interface{}) error {
	body, err := c.rawGet(ctx, path, query)
	if err != nil {
		return err
	}
	return decodeData(body, out)
}

// rawGet performs a Basic-auth GET and returns the raw response body.
func (c *Client) rawGet(ctx context.Context, path string, query url.Values) ([]byte, error) {
	endpoint := trimEndpoint(c.conf.Endpoint) + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(c.conf.ClientID, c.conf.ClientSecret)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := readAll(resp)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, fmt.Errorf("casdoor request failed: %s %s", resp.Status, truncate(body))
	}
	return body, nil
}

func trimEndpoint(endpoint string) string { return strings.TrimRight(endpoint, "/") }

func readAll(resp *http.Response) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("casdoor response incomplete: %w", err)
	}
	return body, nil
}

// apiPost calls a POST admin endpoint with a JSON body. Casdoor returns
// {"status":"ok","data":"Affected"} on success.
func (c *Client) apiPost(ctx context.Context, path string, query url.Values, in interface{}) error {
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return err
		}
	}
	endpoint := trimEndpoint(c.conf.Endpoint) + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.SetBasicAuth(c.conf.ClientID, c.conf.ClientSecret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := readAll(resp)
	if err != nil {
		return err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("casdoor request failed: %s %s", resp.Status, truncate(body))
	}
	var env apiResponse
	if err := json.Unmarshal(body, &env); err != nil {
		return err
	}
	if !env.ok() {
		return fmt.Errorf("casdoor %s: %s", path, env.Msg)
	}
	return nil
}

func decodeData(body []byte, out interface{}) error {
	var env apiResponse
	if err := json.Unmarshal(body, &env); err != nil {
		return err
	}
	if !env.ok() {
		return fmt.Errorf("casdoor: %s", env.Msg)
	}
	if out == nil || len(env.Data) == 0 {
		return nil
	}
	return json.Unmarshal(env.Data, out)
}

func truncate(b []byte) string {
	if len(b) > 200 {
		return string(b[:200]) + "..."
	}
	return string(b)
}
