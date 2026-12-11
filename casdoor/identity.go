package casdoor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// User.Type values. "admin" marks users holding an administrative business
// role (anything except "user"), so list endpoints can filter server-side
// with field=type instead of walking role memberships.
const (
	UserTypeAdmin = "admin"
	UserTypeUser  = "user"
)

func IsBusinessRole(name string) bool {
	return name != "" && !strings.Contains(name, ".")
}

// SanitizeUsername maps a login id onto Casdoor's username charset
// (alnum, "-", "_"; no consecutive separators, no edges). Keycloak allowed
// emails as usernames; separators become dashes so the full email stays
// unique ("smoke01@x.id" → "smoke01-x-id").
func SanitizeUsername(name string) string {
	var b []byte
	last := byte(0)
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
			b = append(b, c)
			last = c
		case c == '.', c == '@', c == '+':
			if len(b) > 0 && last != '-' && last != '_' {
				b = append(b, '-')
				last = '-'
			}
		}
	}
	for len(b) > 0 && (b[0] == '-' || b[0] == '_') {
		b = b[1:]
	}
	for len(b) > 0 && (b[len(b)-1] == '-' || b[len(b)-1] == '_') {
		b = b[:len(b)-1]
	}
	if out := string(b); out != "" {
		return out
	}
	return "user"
}

// isAdminBusinessRole mirrors be-admin's admin list semantics: every business
// role except the plain "user" role.
func isAdminBusinessRole(name string) bool {
	return IsBusinessRole(name) && name != "user"
}

// ── paged listing (the ONLY listing pattern services should use) ──

// ListOptions drives server-side paging. Field/Value is a single-column
// substring filter; the match is substring, so exact semantics must be
// enforced by the caller when it matters (see ListUsersByField).
type ListOptions struct {
	Field, Value   string
	Page, PageSize int
}

// UserPage is one page of users plus the filtered total (data2).
type UserPage struct {
	Users []User
	Total int64
}

func (o ListOptions) normalize() ListOptions {
	if o.PageSize <= 0 || o.PageSize > 1000 {
		o.PageSize = 100
	}
	if o.Page <= 0 {
		o.Page = 1
	}
	return o
}

// ListUsersPaged returns exactly one server-side page plus the total that
// matches the filter. One HTTP call.
func (c *Client) ListUsersPaged(ctx context.Context, opts ListOptions) (*UserPage, error) {
	opts = opts.normalize()
	field := opts.Field
	if field == "" {
		field = "name"
	}
	q := url.Values{
		"owner":    []string{c.conf.Organization},
		"pageSize": []string{strconv.Itoa(opts.PageSize)},
		"p":        []string{strconv.Itoa(opts.Page)},
		// Sort by the unique username, never by the filter field: rows share
		// the filter value (e.g. type=user), and sorting on a fully-tied key
		// makes the server-side OFFSET pagination unstable — the same user
		// shows up on several pages while others never surface. The field
		// filter itself works with any sortField as long as p/pageSize/
		// sortField/sortOrder are all present.
		"sortField": []string{"name"},
		"sortOrder": []string{"asc"},
	}
	if opts.Value != "" {
		q.Set("field", field)
		q.Set("value", opts.Value)
	}
	endpoint := trimEndpoint(c.conf.Endpoint) + "/api/get-users"
	if len(q) > 0 {
		endpoint += "?" + q.Encode()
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
	var env apiResponse
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, err
	}
	if !env.ok() {
		return nil, fmt.Errorf("casdoor /api/get-users: %s", env.Msg)
	}
	page := &UserPage{Total: env.Data2}
	if len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, &page.Users); err != nil {
			return nil, err
		}
	}
	return page, nil
}

// attribute-ish field aliases so callers can keep keycloak-style keys.
// Quirk (v1.1000.1): update-user silently ignores custom2..custom10, so
// filterable business attributes that must be updatable live in Properties
// (a JSON column that IS written on update and substring-filterable).
var filterField = map[string]string{
	"phone_number":    "phone",
	"is_verified":     "isVerified",
	"is_onboarded":    "custom",
	"program_consent": "properties",
	"province_id":     "properties",
	"city_id":         "properties",
	"import_job_id":   "properties",
	"email":           "email",
	"name":            "name",
	"id":              "id",
	"type":            "type",
}

// ListUsersByField fetches up to max users whose column contains value,
// keeping only EXACT matches (the API filter is substring).
func (c *Client) ListUsersByField(ctx context.Context, field, value string, max int) ([]User, error) {
	col, ok := filterField[field]
	if !ok {
		return nil, fmt.Errorf("casdoor: unsupported filter field %q", field)
	}
	if max <= 0 || max > 1000 {
		max = 100
	}
	page, err := c.ListUsersPaged(ctx, ListOptions{Field: col, Value: value, PageSize: max})
	if err != nil {
		return nil, err
	}
	out := make([]User, 0, len(page.Users))
	for _, u := range page.Users {
		if col == "properties" {
			// Substring hit on the serialized JSON; exact key check needed.
			if u.Properties[field] == value {
				out = append(out, u)
			}
			continue
		}
		if userFieldEquals(&u, col, value) {
			out = append(out, u)
		}
	}
	return out, nil
}

func userFieldEquals(u *User, col, value string) bool {
	switch col {
	case "phone":
		return u.Phone == value
	case "isVerified":
		return strconv.FormatBool(u.IsVerified) == value
	case "email":
		return strings.EqualFold(u.Email, value)
	case "name":
		return u.Name == value
	case "id":
		return u.Id == value
	case "type":
		return u.Type == value
	default:
		return userRawColumn(u, col) == value
	}
}

func userRawColumn(u *User, col string) string {
	switch col {
	case "custom":
		return u.Custom
	case "custom2":
		return u.Custom2
	case "custom3":
		return u.Custom3
	case "custom4":
		return u.Custom4
	case "custom5":
		return u.Custom5
	}
	return ""
}

// ListAllUsers walks every page sequentially. Only for aggregate consumers
// (dashboard stats); list endpoints must use ListUsersPaged.
func (c *Client) ListAllUsers(ctx context.Context, maxResults int) ([]User, error) {
	var all []User
	for p := 1; ; p++ {
		page, err := c.ListUsersPaged(ctx, ListOptions{Page: p, PageSize: 1000})
		if err != nil {
			return nil, err
		}
		all = append(all, page.Users...)
		if len(page.Users) < 1000 || (maxResults > 0 && len(all) >= maxResults) {
			if maxResults > 0 && len(all) > maxResults {
				all = all[:maxResults]
			}
			return all, nil
		}
	}
}

// GetUserByID resolves a user by Casdoor UUID (the JWT sub).
func (c *Client) GetUserByID(ctx context.Context, userID string) (*User, error) {
	users, err := c.ListUsersByField(ctx, "id", userID, 10)
	if err != nil {
		return nil, err
	}
	if len(users) == 0 {
		return nil, nil // not found — same contract as GetUserByEmail
	}
	return &users[0], nil
}

func (c *Client) UserExistsByEmail(ctx context.Context, email string) (bool, error) {
	u, err := c.GetUserByEmail(ctx, email)
	return u != nil, err
}

// ── user creation / role assignment ──

// CreateUserWithIdentifier creates the user (fields from u; password set
// separately) and assigns the business role. CountryCode defaults to ID so
// the phone column is searchable.
func (c *Client) CreateUserWithIdentifier(ctx context.Context, u *User, password, roleName string) error {
	if u.Name == "" {
		return fmt.Errorf("username is required")
	}
	u.Name = SanitizeUsername(u.Name)
	// GetUser errors with "not found" for new usernames — only an existing
	// user blocks creation.
	if existing, err := c.GetUser(ctx, u.Name); err == nil && existing != nil {
		return fmt.Errorf("user already exists: %s", u.Name)
	}
	if u.Email != "" && u.Email != u.Name {
		if byEmail, err := c.GetUserByEmail(ctx, u.Email); err != nil {
			return err
		} else if byEmail != nil {
			return fmt.Errorf("user already exists: %s", u.Email)
		}
	}
	if u.DisplayName == "" {
		u.DisplayName = u.Name
	}
	if password != "" {
		u.Password = password
	}
	if u.Phone != "" && u.CountryCode == "" {
		u.CountryCode = "ID"
	}
	if u.Type == "" {
		u.Type = UserTypeUser
		if isAdminBusinessRole(roleName) {
			u.Type = UserTypeAdmin
		}
	}
	if err := c.AddUser(ctx, u); err != nil {
		return err
	}
	if roleName != "" {
		return c.AddUserToRole(ctx, roleName, u.Name)
	}
	return nil
}

// CreateUser uses the email as username (register flow).
func (c *Client) CreateUser(ctx context.Context, email, displayName, password, roleName string, u *User) error {
	if u == nil {
		u = &User{}
	}
	u.Name = email
	u.Email = email
	u.DisplayName = displayName
	return c.CreateUserWithIdentifier(ctx, u, password, roleName)
}

// UpsertUser creates the user when missing, otherwise only asserts the role
// (technician provisioning flow).
func (c *Client) UpsertUser(ctx context.Context, email, displayName, password, roleName string) error {
	if u, err := c.GetUserByEmail(ctx, email); err != nil {
		return err
	} else if u != nil {
		return c.AddUserToRole(ctx, roleName, u.Name)
	}
	return c.CreateUser(ctx, email, displayName, password, roleName, &User{})
}

// AssignRoleToUser adds a role membership by user UUID (the JWT sub).
func (c *Client) AssignRoleToUser(ctx context.Context, userID, roleName string) error {
	id := userID
	if !strings.Contains(id, "/") {
		u, err := c.GetUserByID(ctx, userID)
		if err != nil {
			return err
		}
		id = c.conf.Organization + "/" + u.Name
	}
	return c.AddUserToRole(ctx, roleName, id)
}

// ── role membership reads ──

// listRoles walks every role page.
func (c *Client) listRoles(ctx context.Context) ([]Role, error) {
	var all []Role
	for p := 1; ; p++ {
		var page []Role
		q := url.Values{
			"owner":    []string{c.conf.Organization},
			"pageSize": []string{"1000"},
			"p":        []string{strconv.Itoa(p)},
		}
		if err := c.apiGet(ctx, "/api/get-roles", q, &page); err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < 1000 {
			return all, nil
		}
	}
}

// ListBusinessRoles returns only business roles (no permission slugs).
func (c *Client) ListBusinessRoles(ctx context.Context) ([]Role, error) {
	roles, err := c.listRoles(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Role, 0, 8)
	for _, r := range roles {
		if IsBusinessRole(r.Name) {
			out = append(out, r)
		}
	}
	return out, nil
}

// GetUserRoles returns every role (business + slugs) the user holds.
func (c *Client) GetUserRoles(ctx context.Context, userID string) ([]Role, error) {
	id := userID
	if !strings.Contains(id, "/") {
		u, err := c.GetUserByID(ctx, userID)
		if err != nil {
			return nil, err
		}
		id = c.conf.Organization + "/" + u.Name
	}
	roles, err := c.listRoles(ctx)
	if err != nil {
		return nil, err
	}
	out := []Role{}
	for _, r := range roles {
		for _, member := range r.Users {
			if member == id {
				out = append(out, r)
				break
			}
		}
	}
	return out, nil
}

// ListUsersByRole resolves every member of a role to a full user.
func (c *Client) ListUsersByRole(ctx context.Context, roleName string) ([]User, error) {
	ids, err := c.RoleUsers(ctx, roleName)
	if err != nil {
		return nil, err
	}
	users := make([]User, 0, len(ids))
	for _, id := range ids {
		_, username, _ := strings.Cut(id, "/")
		u, err := c.GetUser(ctx, username)
		if err != nil || u == nil {
			continue
		}
		users = append(users, *u)
	}
	return users, nil
}

// ── role admin ──

// SetRole writes the full role body (owner/name/users/roles/isEnabled).
// Casdoor's update-role replaces every column — always send a complete body.
func (c *Client) SetRole(ctx context.Context, r *Role) error {
	q := url.Values{"id": []string{r.Owner + "/" + r.Name}}
	return c.apiPost(ctx, "/api/update-role", q, r)
}

// UpsertRole creates the role or updates its display name and description
// (full-body read-modify-write; Casdoor ignores partial updates).
func (c *Client) UpsertRole(ctx context.Context, name, displayName, description string) error {
	r, err := c.GetRole(ctx, name)
	if err != nil || r == nil {
		return c.apiPost(ctx, "/api/add-role", nil, &Role{
			Owner:       c.conf.Organization,
			Name:        name,
			DisplayName: displayName,
			Description: description,
			IsEnabled:   true,
		})
	}
	if r.DisplayName != displayName || r.Description != description {
		r.DisplayName = displayName
		r.Description = description
		return c.SetRole(ctx, r)
	}
	return nil
}

// RoleComposites returns the permission slugs declared on a business role.
func (c *Client) RoleComposites(ctx context.Context, roleName string) ([]Role, error) {
	r, err := c.GetRole(ctx, roleName)
	if err != nil || r == nil {
		return nil, err
	}
	out := make([]Role, 0, len(r.Roles))
	for _, slug := range r.Roles {
		out = append(out, Role{Name: slug})
	}
	return out, nil
}

// SyncRolePermissions declares the permission slugs on the role AND
// materializes them as per-user memberships (add desired, remove
// old-minus-desired) — the flat-model equivalent of composite sync.
func (c *Client) SyncRolePermissions(ctx context.Context, roleName string, slugs []string) error {
	if err := c.EnsureRole(ctx, roleName, roleName); err != nil {
		return err
	}
	r, err := c.GetRole(ctx, roleName)
	if err != nil {
		return err
	}
	if r == nil {
		return fmt.Errorf("casdoor role %q not ensured", roleName)
	}
	desired := append([]string(nil), slugs...)
	sort.Strings(desired)
	old := r.Roles
	r.Roles = desired
	if err := c.SetRole(ctx, r); err != nil {
		return err
	}
	inDesired := make(map[string]bool, len(desired))
	for _, slug := range desired {
		inDesired[slug] = true
	}
	// Materialize in bulk: one read-modify-write per slug for ALL members.
	// The per-member loop made this quadratic (members × slugs HTTP calls).
	for _, slug := range desired {
		if err := c.AddUsersToRoleBulk(ctx, slug, r.Users); err != nil {
			return err
		}
	}
	for _, slug := range old {
		if inDesired[slug] {
			continue
		}
		if err := c.RemoveUsersFromRoleBulk(ctx, slug, r.Users); err != nil {
			return err
		}
	}
	return nil
}

// DeleteRoleWithCleanup removes the materialized slug memberships of every
// member (else former members keep the deleted role's permissions in their
// tokens), refreshes their admin type, then deletes the role.
func (c *Client) DeleteRoleWithCleanup(ctx context.Context, name string) error {
	r, err := c.GetRole(ctx, name)
	if err != nil {
		return err
	}
	if r == nil {
		return nil // already gone — idempotent
	}
	for _, member := range r.Users {
		for _, slug := range r.Roles {
			_ = c.RemoveUserFromRole(ctx, slug, member)
		}
		if IsBusinessRole(name) {
			_ = c.syncUserType(ctx, member)
		}
	}
	return c.DeleteRole(ctx, name)
}

// RevokeUserSessions is best-effort: Casdoor CE does not persist access
// tokens. Stale tokens die at the application TTL (8h).
// shortcut: no hard token revocation until Casdoor gains it — keep TTL short.
func (c *Client) RevokeUserSessions(ctx context.Context, userID string) error {
	id := userID
	if !strings.Contains(id, "/") {
		u, err := c.GetUserByID(ctx, userID)
		if err != nil {
			return err
		}
		id = c.conf.Organization + "/" + u.Name
	}
	owner, _, _ := strings.Cut(id, "/")
	var tokens []struct {
		Owner string `json:"owner"`
		Name  string `json:"name"`
	}
	q := url.Values{
		"owner":    []string{owner},
		"user":     []string{id},
		"pageSize": []string{"100"},
		"p":        []string{"1"},
	}
	if err := c.apiGet(ctx, "/api/get-tokens", q, &tokens); err != nil {
		return err
	}
	for _, t := range tokens {
		dq := url.Values{"id": []string{t.Owner + "/" + t.Name}}
		_ = c.apiPost(ctx, "/api/delete-token", dq, map[string]string{"owner": t.Owner, "name": t.Name})
	}
	return nil
}

// syncUserType recomputes user.Type from the user's business roles: "admin"
// when any administrative business role is held, else "user".
func (c *Client) syncUserType(ctx context.Context, orgName string) error {
	_, username, _ := strings.Cut(orgName, "/")
	u, err := c.GetUser(ctx, username)
	if err != nil || u == nil {
		return err
	}
	id := c.conf.Organization + "/" + username
	roles, err := c.listRoles(ctx)
	if err != nil {
		return err
	}
	want := UserTypeUser
	for _, r := range roles {
		if !IsBusinessRole(r.Name) {
			continue
		}
		for _, member := range r.Users {
			if member == id && isAdminBusinessRole(r.Name) {
				want = UserTypeAdmin
				break
			}
		}
	}
	if u.Type == want {
		return nil
	}
	u.Type = want
	return c.UpdateUser(ctx, u)
}
