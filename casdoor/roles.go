package casdoor

import (
	"context"
	"fmt"
	"net/url"
)

// Role mirrors Casdoor's flat role. Membership lives HERE, not on the user:
// Users is the list of "org/name" ids assigned to the role. user.roles is a
// computed display field and is ignored on write. Roles holds DECLARED
// sub-roles (the role's permission slugs) — Casdoor does not expand them into
// tokens, so memberships must also be materialized per user (see
// keycloak_compat.go SyncCompositeRolesRealmMulti).
type Role struct {
	Owner       string   `json:"owner"`
	Name        string   `json:"name"`
	DisplayName string   `json:"displayName,omitempty"`
	Description string   `json:"description,omitempty"`
	Users       []string `json:"users"`
	Roles       []string `json:"roles"`
	IsEnabled   bool     `json:"isEnabled"`
}

// GetRole fetches one role of the configured organization by name.
func (c *Client) GetRole(ctx context.Context, name string) (*Role, error) {
	var r Role
	q := url.Values{"id": []string{c.conf.Organization + "/" + name}}
	if err := c.apiGet(ctx, "/api/get-role", q, &r); err != nil {
		return nil, err
	}
	if r.Name == "" {
		return nil, nil // not found — callers check nil
	}
	return &r, nil
}

// EnsureRole creates the role when missing. Idempotent — the seeder and
// SyncPermissions call it for every business role and permission slug.
func (c *Client) EnsureRole(ctx context.Context, name, displayName string) error {
	if r, err := c.GetRole(ctx, name); err == nil && r != nil {
		return nil
	}
	return c.apiPost(ctx, "/api/add-role", nil, &Role{
		Owner:       c.conf.Organization,
		Name:        name,
		DisplayName: displayName,
		IsEnabled:   true,
	})
}

// SetRoleUsers replaces the full membership of a role (readers that already
// hold the role keep it; everyone else listed is removed). Casdoor's
// update-role writes all columns, so the body carries owner/name explicitly.
// Business-role changes also refresh user.Type so list filters stay correct.
func (c *Client) SetRoleUsers(ctx context.Context, name string, users []string) error {
	business := IsBusinessRole(name)
	var old, declared []string
	if business {
		if r, err := c.GetRole(ctx, name); err == nil && r != nil {
			old, declared = r.Users, r.Roles
		}
	}
	q := url.Values{"id": []string{c.conf.Organization + "/" + name}}
	body := &Role{
		Owner:     c.conf.Organization,
		Name:      name,
		Users:     users,
		Roles:     declared,
		IsEnabled: true,
	}
	if err := c.apiPost(ctx, "/api/update-role", q, body); err != nil {
		return err
	}
	if business {
		// Only members whose membership CHANGED need a user.Type refresh;
		// syncing every member made each membership write O(N) API calls
		// (a 500-member role = 500+ sequential GetUser/listRoles round
		// trips per single add), which callers observed as a hang.
		oldSet := make(map[string]bool, len(old))
		for _, u := range old {
			oldSet[u] = true
		}
		newSet := make(map[string]bool, len(users))
		for _, u := range users {
			newSet[u] = true
		}
		seen := map[string]bool{}
		for _, u := range users {
			if oldSet[u] || seen[u] {
				continue
			}
			seen[u] = true
			_ = c.syncUserType(ctx, u)
		}
		for _, u := range old {
			if newSet[u] || seen[u] {
				continue
			}
			seen[u] = true
			_ = c.syncUserType(ctx, u)
		}
	}
	return nil
}

// AddUsersToRoleBulk appends members to a role in ONE read-modify-write —
// for bulk provisioning (import). Skips the per-member type sync: callers
// creating the users must set User.Type themselves at add time.
func (c *Client) AddUsersToRoleBulk(ctx context.Context, name string, users []string) error {
	r, err := c.GetRole(ctx, name)
	if err != nil {
		return err
	}
	if r == nil {
		return fmt.Errorf("casdoor role %q not found", name)
	}
	seen := make(map[string]bool, len(r.Users)+len(users))
	for _, u := range r.Users {
		seen[u] = true
	}
	added := false
	for _, u := range users {
		if !seen[u] {
			seen[u] = true
			r.Users = append(r.Users, u)
			added = true
		}
	}
	if !added {
		return nil
	}
	q := url.Values{"id": []string{c.conf.Organization + "/" + name}}
	return c.apiPost(ctx, "/api/update-role", q, r)
}

// RemoveUsersFromRoleBulk removes members from a role in ONE
// read-modify-write (bulk counterpart of AddUsersToRoleBulk).
func (c *Client) RemoveUsersFromRoleBulk(ctx context.Context, name string, users []string) error {
	r, err := c.GetRole(ctx, name)
	if err != nil {
		return err
	}
	if r == nil {
		return nil
	}
	drop := make(map[string]bool, len(users))
	for _, u := range users {
		drop[u] = true
	}
	kept := r.Users[:0]
	for _, u := range r.Users {
		if !drop[u] {
			kept = append(kept, u)
		}
	}
	r.Users = kept
	q := url.Values{"id": []string{c.conf.Organization + "/" + name}}
	return c.apiPost(ctx, "/api/update-role", q, r)
}

// RoleUsers returns the current membership of a role.
func (c *Client) RoleUsers(ctx context.Context, name string) ([]string, error) {
	r, err := c.GetRole(ctx, name)
	if err != nil || r == nil {
		return nil, err
	}
	return r.Users, nil
}

// DeleteRole removes the role. Casdoor delete endpoints require both the
// ?id= query param and a JSON body identifying the object.
func (c *Client) DeleteRole(ctx context.Context, name string) error {
	q := url.Values{"id": []string{c.conf.Organization + "/" + name}}
	return c.apiPost(ctx, "/api/delete-role", q, map[string]string{"owner": c.conf.Organization, "name": name})
}

// AddUserToRole adds one user (bare username or "org/name") to a role via
// read-modify-write of role.users. Serialize concurrent mutations of the same
// role in the caller — Casdoor has no atomic add/remove endpoint.
func (c *Client) AddUserToRole(ctx context.Context, roleName, userName string) error {
	users, err := c.RoleUsers(ctx, roleName)
	if err != nil {
		return err
	}
	id := c.userID(userName)
	for _, u := range users {
		if u == id {
			return nil
		}
	}
	if err := c.SetRoleUsers(ctx, roleName, append(users, id)); err != nil {
		return err
	}
	if IsBusinessRole(roleName) {
		_ = c.syncUserType(ctx, id)
	}
	return nil
}

// RemoveUserFromRole drops one user from a role.
func (c *Client) RemoveUserFromRole(ctx context.Context, roleName, userName string) error {
	users, err := c.RoleUsers(ctx, roleName)
	if err != nil {
		return err
	}
	id := c.userID(userName)
	kept := users[:0]
	found := false
	for _, u := range users {
		if u == id {
			found = true
			continue
		}
		kept = append(kept, u)
	}
	if !found {
		return nil
	}
	if err := c.SetRoleUsers(ctx, roleName, kept); err != nil {
		return err
	}
	if IsBusinessRole(roleName) {
		_ = c.syncUserType(ctx, id)
	}
	return nil
}
