package casdoor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// User carries the Casdoor fields Prosky services read and write. Password is
// write-only (set on add-user / update-user, never returned by Casdoor).
// Custom..Custom5 and Properties map Keycloak-style attributes onto real
// columns so the admin API can filter by them (see keycloak_compat.go).
type User struct {
	Owner         string            `json:"owner"`
	Name          string            `json:"name"`
	Id            string            `json:"id"`
	DisplayName   string            `json:"displayName"`
	Email         string            `json:"email"`
	EmailVerified bool              `json:"emailVerified"`
	Phone         string            `json:"phone"`
	CountryCode   string            `json:"countryCode"`
	Type          string            `json:"type"`
	Password      string            `json:"password,omitempty"`
	IsAdmin       bool              `json:"isAdmin"`
	IsForbidden   bool              `json:"isForbidden"`
	IsDeleted     bool              `json:"isDeleted"`
	IsVerified    bool              `json:"isVerified"`
	Birthday      string            `json:"birthday,omitempty"`
	Address       []string          `json:"address,omitempty"`
	CreatedTime   string            `json:"createdTime"`
	UpdatedTime   string            `json:"updatedTime"`
	Avatar        string            `json:"avatar"`
	Custom        string            `json:"custom"`
	Custom2       string            `json:"custom2"`
	Custom3       string            `json:"custom3"`
	Custom4       string            `json:"custom4"`
	Custom5       string            `json:"custom5"`
	Properties    map[string]string `json:"properties"`
}

// userID turns a bare username into the "org/name" id Casdoor expects.
func (c *Client) userID(name string) string {
	for i := 0; i < len(name); i++ {
		if name[i] == '/' {
			return name
		}
	}
	return c.conf.Organization + "/" + name
}

// GetUser fetches one user by "org/name" id or bare username. Returns
// (nil, nil) when not found — same contract as GetUserByEmail.
func (c *Client) GetUser(ctx context.Context, name string) (*User, error) {
	var u User
	q := url.Values{"id": []string{c.userID(name)}}
	if err := c.apiGet(ctx, "/api/get-user", q, &u); err != nil {
		return nil, err
	}
	if u.Name == "" {
		return nil, nil
	}
	return &u, nil
}

// GetUserByEmail finds the first user in the organization with the exact
// email. Returns (nil, nil) when none matches — the keycloak client pattern.
// Quirk (validated v1.1000.1): the field/value filter is silently ignored
// unless pageSize, p, sortField, and sortOrder are also present.
func (c *Client) GetUserByEmail(ctx context.Context, email string) (*User, error) {
	var users []User
	q := url.Values{
		"owner":     []string{c.conf.Organization},
		"field":     []string{"email"},
		"value":     []string{email},
		"pageSize":  []string{"10"},
		"p":         []string{"1"},
		"sortField": []string{"email"},
		"sortOrder": []string{"asc"},
	}
	if err := c.apiGet(ctx, "/api/get-users", q, &users); err != nil {
		return nil, err
	}
	// The filter is a substring match: admin@x.id also returns superadmin@x.id.
	for _, u := range users {
		if strings.EqualFold(u.Email, email) {
			return &u, nil
		}
	}
	return nil, nil
}

// ListUsers returns one server-side page of the organization's users.
// pageSize is 1..1000, page is 1-based. The total count comes from CountUsers.
func (c *Client) ListUsers(ctx context.Context, pageSize, page int) ([]User, error) {
	var users []User
	q := url.Values{
		"owner":    []string{c.conf.Organization},
		"pageSize": []string{strconv.Itoa(pageSize)},
		"p":        []string{strconv.Itoa(page)},
	}
	if err := c.apiGet(ctx, "/api/get-users", q, &users); err != nil {
		return nil, err
	}
	return users, nil
}

// CountUsers returns the number of users in the organization.
func (c *Client) CountUsers(ctx context.Context) (int64, error) {
	q := url.Values{"owner": []string{c.conf.Organization}}
	body, err := c.rawGet(ctx, "/api/get-user-count", q)
	if err != nil {
		return 0, err
	}
	var env apiResponse
	if err := json.Unmarshal(body, &env); err != nil {
		return 0, err
	}
	if !env.ok() {
		return 0, fmt.Errorf("casdoor get-user-count: %s", env.Msg)
	}
	// Casdoor returns the count in data as a JSON number (data2 on some builds).
	var n int64
	if len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, &n); err != nil {
			return 0, err
		}
		return n, nil
	}
	return env.Data2, nil
}

// AddUser creates a user in the configured organization. The organization
// must already own at least one application. Casdoor enforces password
// complexity on the Password field.
func (c *Client) AddUser(ctx context.Context, u *User) error {
	u.Owner = c.conf.Organization
	return c.apiPost(ctx, "/api/add-user", nil, u)
}

// UpdateUser writes the full user body. Fetch with GetUser, mutate, then
// call this — Casdoor's update replaces all columns.
func (c *Client) UpdateUser(ctx context.Context, u *User) error {
	q := url.Values{"id": []string{u.Owner + "/" + u.Name}}
	return c.apiPost(ctx, "/api/update-user", q, u)
}

// DeleteUser removes the user permanently. Casdoor's delete endpoints require
// both the ?id= query param and a JSON body identifying the object.
func (c *Client) DeleteUser(ctx context.Context, name string) error {
	id := c.userID(name)
	owner, uname, _ := strings.Cut(id, "/")
	q := url.Values{"id": []string{id}}
	return c.apiPost(ctx, "/api/delete-user", q, map[string]string{"owner": owner, "name": uname})
}

// SetPassword replaces the user's password (complexity rules apply).
func (c *Client) SetPassword(ctx context.Context, name, password string) error {
	u, err := c.GetUser(ctx, name)
	if err != nil {
		return err
	}
	if u == nil {
		return fmt.Errorf("casdoor user %q not found", name)
	}
	u.Password = password
	return c.UpdateUser(ctx, u)
}

// SetUserEnabled toggles account availability. Disabled = IsForbidden.
func (c *Client) SetUserEnabled(ctx context.Context, name string, enabled bool) error {
	u, err := c.GetUser(ctx, name)
	if err != nil {
		return err
	}
	if u == nil {
		return fmt.Errorf("casdoor user %q not found", name)
	}
	u.IsForbidden = !enabled
	return c.UpdateUser(ctx, u)
}
