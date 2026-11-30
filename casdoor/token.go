package casdoor

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const SuperAdminSlug = "super_admin"

// TokenResponse mirrors keycloak.TokenResponse. Casdoor also returns an
// id_token; it is carried but unused by Prosky services.
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
}

// TokenError carries the Casdoor HTTP status and response body for a failed
// token-endpoint call. Callers use Transient to decide whether to retry.
type TokenError struct {
	StatusCode int
	Body       string
}

func (e *TokenError) Error() string {
	return fmt.Sprintf("casdoor token failed: %d %s", e.StatusCode, e.Body)
}

// Transient reports whether the failure is likely temporary (server error,
// rate limiting, or a network-level failure with no response) and worth
// retrying. Casdoor reports OAuth errors (invalid_grant etc.) as HTTP 200
// with an error field; those get StatusCode 200 here and are permanent.
func (e *TokenError) Transient() bool {
	return e.StatusCode == 0 || e.StatusCode >= 500 || e.StatusCode == 429
}

// Claims is the verified token payload. The proskyRoles claim (set via the
// application's tokenAttributes) is a flat string array of role names —
// business roles and permission slugs alike.
type Claims struct {
	Subject string // Casdoor user UUID (field id)
	Email   string
	Name    string // username
	Roles   []string
	Raw     jwt.MapClaims
}

func (cl *Claims) HasRole(name string) bool {
	for _, r := range cl.Roles {
		if r == name {
			return true
		}
	}
	return false
}

func (cl *Claims) IsSuperAdmin() bool { return cl.HasRole(SuperAdminSlug) }

// PasswordGrant authenticates a user with username/password against the
// configured organization. scope=profile so email and name land in the JWT.
func (c *Client) PasswordGrant(ctx context.Context, username, password string) (*TokenResponse, error) {
	form := url.Values{}
	form.Set("grant_type", "password")
	form.Set("client_id", c.conf.ClientID)
	form.Set("client_secret", c.conf.ClientSecret)
	form.Set("username", username)
	form.Set("password", password)
	form.Set("organization", c.conf.Organization)
	form.Set("scope", "profile")
	return c.token(ctx, form)
}

// Refresh exchanges a refresh token for a new access token.
func (c *Client) Refresh(ctx context.Context, refreshToken string) (*TokenResponse, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", c.conf.ClientID)
	form.Set("client_secret", c.conf.ClientSecret)
	form.Set("refresh_token", refreshToken)
	return c.token(ctx, form)
}

// Logout revokes the refresh token. Best-effort: Casdoor community edition
// does not persist tokens by default, and an unknown/unsupported revoke
// endpoint must not break the UX logout path.
func (c *Client) Logout(ctx context.Context, refreshToken string) error {
	form := url.Values{
		"token":         []string{refreshToken},
		"client_id":     []string{c.conf.ClientID},
		"client_secret": []string{c.conf.ClientSecret},
	}
	endpoint := strings.TrimRight(c.conf.Endpoint, "/") + "/api/login/oauth/revoke"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return nil
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("casdoor revoke failed: %s", resp.Status)
	}
	return nil
}

func (c *Client) token(ctx context.Context, form url.Values) (*TokenResponse, error) {
	endpoint := strings.TrimRight(c.conf.Endpoint, "/") + "/api/login/oauth/access_token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, &TokenError{StatusCode: 0, Body: err.Error()}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, &TokenError{StatusCode: resp.StatusCode, Body: truncate(body)}
	}
	var errEnv struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	_ = json.Unmarshal(body, &errEnv)
	if errEnv.Error != "" {
		msg := errEnv.Error
		if errEnv.ErrorDescription != "" {
			msg += ": " + errEnv.ErrorDescription
		}
		return nil, &TokenError{StatusCode: resp.StatusCode, Body: msg}
	}
	var out TokenResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	if out.AccessToken == "" {
		return nil, &TokenError{StatusCode: resp.StatusCode, Body: truncate(body)}
	}
	return &out, nil
}

// VerifyAccessToken validates the JWT signature (RS256 via JWKS, cached
// 15 minutes), expiry, and audience, then returns the extracted claims.
func (c *Client) VerifyAccessToken(ctx context.Context, tokenString string) (*Claims, error) {
	token, err := jwt.ParseWithClaims(tokenString, jwt.MapClaims{}, func(t *jwt.Token) (interface{}, error) {
		if _, ok := t.Method.(*jwt.SigningMethodRSA); !ok {
			return nil, fmt.Errorf("unexpected signing method")
		}
		kid, _ := t.Header["kid"].(string)
		if kid == "" {
			return nil, errors.New("missing kid")
		}
		return c.publicKey(ctx, kid)
	})
	if err != nil || !token.Valid {
		return nil, fmt.Errorf("invalid token: %w", err)
	}
	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil, errors.New("invalid claims")
	}
	if !c.validClient(claims) {
		return nil, fmt.Errorf("invalid token client: configured client_id=%q not found in token aud", c.conf.ClientID)
	}
	return extractClaims(claims), nil
}

// ParseUnverified extracts claims without signature validation. Only for
// diagnostics and opt-in endpoints, never for authorization.
func (c *Client) ParseUnverified(tokenString string) *Claims {
	claims := jwt.MapClaims{}
	_, _, _ = jwt.NewParser().ParseUnverified(tokenString, claims)
	return extractClaims(claims)
}

func extractClaims(raw jwt.MapClaims) *Claims {
	return &Claims{
		Subject: stringClaim(raw, "sub"),
		Email:   stringClaim(raw, "email"),
		Name:    firstString(raw, "name", "preferred_username"),
		Roles:   roleNames(raw["proskyRoles"]),
		Raw:     raw,
	}
}

func stringClaim(raw jwt.MapClaims, key string) string {
	s, _ := raw[key].(string)
	return s
}

func firstString(raw jwt.MapClaims, keys ...string) string {
	for _, k := range keys {
		if s := stringClaim(raw, k); s != "" {
			return s
		}
	}
	return ""
}

// roleNames flattens the Casdoor roles claim: an array of role objects
// ({"name": "super_admin"}). A plain string array is also accepted so the
// parser survives a future Casdoor release switching the claim shape.
func roleNames(v interface{}) []string {
	items, ok := v.([]interface{})
	if !ok {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		switch r := item.(type) {
		case string:
			out = append(out, r)
		case map[string]interface{}:
			if name, _ := r["name"].(string); name != "" {
				out = append(out, name)
			}
		}
	}
	return out
}

func (c *Client) validClient(raw jwt.MapClaims) bool {
	switch aud := raw["aud"].(type) {
	case nil:
		return true
	case string:
		return aud == c.conf.ClientID
	case []interface{}:
		for _, a := range aud {
			if s, _ := a.(string); s == c.conf.ClientID {
				return true
			}
		}
	}
	return false
}

func (c *Client) publicKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	c.mu.RLock()
	key := c.jwks[kid]
	fresh := time.Now().Before(c.jwksUntil)
	c.mu.RUnlock()
	if key != nil && fresh {
		return key, nil
	}
	if err := c.refreshJWKS(ctx); err != nil {
		return nil, err
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if key = c.jwks[kid]; key == nil {
		return nil, fmt.Errorf("unknown kid %q", kid)
	}
	return key, nil
}

func (c *Client) refreshJWKS(ctx context.Context) error {
	endpoint := strings.TrimRight(c.conf.Endpoint, "/") + "/.well-known/jwks"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("casdoor jwks failed: %s", resp.Status)
	}
	var data jwksResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	keys := map[string]*rsa.PublicKey{}
	for _, jwk := range data.Keys {
		if key, err := rsaKey(jwk); err == nil && key != nil {
			keys[jwk.Kid] = key
		}
	}
	c.jwks = keys
	c.jwksUntil = time.Now().Add(15 * time.Minute)
	return nil
}

type jwksResponse struct {
	Keys []jwkKey `json:"keys"`
}

type jwkKey struct {
	Kid string `json:"kid"`
	Kty string `json:"kty"`
	N   string `json:"n"`
	E   string `json:"e"`
}

func rsaKey(jwk jwkKey) (*rsa.PublicKey, error) {
	if jwk.Kty != "RSA" {
		return nil, fmt.Errorf("unsupported kty %q", jwk.Kty)
	}
	nBytes, err := base64.RawURLEncoding.DecodeString(jwk.N)
	if err != nil {
		return nil, err
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(jwk.E)
	if err != nil {
		return nil, err
	}
	if len(eBytes) < 1 || len(eBytes) > 8 {
		return nil, errors.New("bad exponent length")
	}
	e := 0
	for _, b := range eBytes {
		e = e<<8 | int(b)
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: e}, nil
}
