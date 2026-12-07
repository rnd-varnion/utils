package casdoor

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const testOrg = "prosky"

// fakeCasdoor is an in-memory Casdoor good enough to exercise the client:
// password grant, JWKS verification, and the user/role admin endpoints.
type fakeCasdoor struct {
	srv   *httptest.Server
	key   *rsa.PrivateKey
	users map[string]*User // key "org/name"
	roles map[string]*Role // key "org/name"
	pass  map[string]string
}

func newFake(t *testing.T) *fakeCasdoor {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeCasdoor{
		key:   key,
		users: map[string]*User{},
		roles: map[string]*Role{},
		pass:  map[string]string{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/jwks", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"keys": []any{map[string]any{
			"kty": "RSA", "kid": "cert-test", "alg": "RS256", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString([]byte("\x01\x00\x01")),
		}}})
	})
	mux.HandleFunc("POST /api/login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		id := testOrg + "/" + r.FormValue("username")
		if r.FormValue("grant_type") == "password" && f.pass[id] != r.FormValue("password") {
			writeJSON(w, map[string]any{"error": "invalid_grant", "error_description": "bad credentials"})
			return
		}
		writeJSON(w, map[string]any{
			"access_token":  f.sign(id),
			"refresh_token": "refresh-" + id,
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	})
	mux.HandleFunc("GET /api/get-user", func(w http.ResponseWriter, r *http.Request) {
		u := f.users[r.URL.Query().Get("id")]
		if u == nil {
			writeJSON(w, map[string]any{"status": "error", "msg": "user not found"})
			return
		}
		writeJSON(w, map[string]any{"status": "ok", "data": hidePass(u)})
	})
	mux.HandleFunc("GET /api/get-users", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var list []*User
		for _, u := range f.users {
			if u.Owner != q.Get("owner") {
				continue
			}
			if q.Get("field") == "email" && u.Email != q.Get("value") {
				continue
			}
			list = append(list, u)
		}
		writeJSON(w, map[string]any{"status": "ok", "data": list})
	})
	mux.HandleFunc("GET /api/get-user-count", func(w http.ResponseWriter, r *http.Request) {
		n := 0
		for _, u := range f.users {
			if u.Owner == r.URL.Query().Get("owner") {
				n++
			}
		}
		writeJSON(w, map[string]any{"status": "ok", "data": n})
	})
	mux.HandleFunc("POST /api/add-user", func(w http.ResponseWriter, r *http.Request) {
		var u User
		_ = json.NewDecoder(r.Body).Decode(&u)
		if u.Owner == "" || u.Name == "" || u.Password == "" {
			writeJSON(w, map[string]any{"status": "error", "msg": "missing fields"})
			return
		}
		id := u.Owner + "/" + u.Name
		f.users[id] = &u
		f.pass[id] = u.Password
		writeJSON(w, map[string]any{"status": "ok", "data": "Affected"})
	})
	mux.HandleFunc("POST /api/update-user", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		cur := f.users[id]
		if cur == nil {
			writeJSON(w, map[string]any{"status": "error", "msg": "user not found"})
			return
		}
		var in User
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Password != "" {
			f.pass[id] = in.Password
		}
		in.Id, in.Owner, in.Name, in.Password = cur.Id, cur.Owner, cur.Name, ""
		f.users[id] = &in
		writeJSON(w, map[string]any{"status": "ok", "data": "Affected"})
	})
	mux.HandleFunc("POST /api/delete-user", func(w http.ResponseWriter, r *http.Request) {
		delete(f.users, r.URL.Query().Get("id"))
		writeJSON(w, map[string]any{"status": "ok", "data": "Affected"})
	})
	mux.HandleFunc("GET /api/get-role", func(w http.ResponseWriter, r *http.Request) {
		role := f.roles[r.URL.Query().Get("id")]
		if role == nil {
			writeJSON(w, map[string]any{"status": "error", "msg": "role not found"})
			return
		}
		writeJSON(w, map[string]any{"status": "ok", "data": role})
	})
	mux.HandleFunc("POST /api/add-role", func(w http.ResponseWriter, r *http.Request) {
		var role Role
		_ = json.NewDecoder(r.Body).Decode(&role)
		f.roles[role.Owner+"/"+role.Name] = &role
		writeJSON(w, map[string]any{"status": "ok", "data": "Affected"})
	})
	mux.HandleFunc("POST /api/update-role", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		if f.roles[id] == nil {
			writeJSON(w, map[string]any{"status": "error", "msg": "role not found"})
			return
		}
		var in Role
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.roles[id] = &in
		writeJSON(w, map[string]any{"status": "ok", "data": "Affected"})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeCasdoor) sign(userID string) string {
	u := f.users[userID]
	if u == nil {
		u = &User{Id: "unknown", Name: userID} // refresh grant may name an unseeded user
	}
	roles := []any{}
	for _, role := range f.roles {
		for _, member := range role.Users {
			if member == userID && role.Owner == testOrg {
				roles = append(roles, map[string]any{"name": role.Name})
			}
		}
	}
	claims := jwt.MapClaims{
		"iss": f.srv.URL, "sub": u.Id, "name": u.Name, "email": u.Email,
		"aud": []string{"test-client"}, "proskyRoles": roles,
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = "cert-test"
	s, err := tok.SignedString(f.key)
	if err != nil {
		panic(err)
	}
	return s
}

func hidePass(u *User) *User { u.Password = ""; return u }

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func fakeClient(t *testing.T, f *fakeCasdoor) *Client {
	return New(AccountConfig{
		Endpoint: f.srv.URL, ClientID: "test-client", ClientSecret: "test-secret",
		Organization: testOrg,
	})
}

func seedUser(t *testing.T, c *Client) {
	t.Helper()
	err := c.AddUser(context.Background(), &User{
		Name: "budi01", DisplayName: "Budi", Email: "budi01@x.id",
		Password: "Test123456!", Id: "uuid-budi01",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"super_admin", "users.read"} {
		if err := c.EnsureRole(context.Background(), role, role); err != nil {
			t.Fatal(err)
		}
		if err := c.AddUserToRole(context.Background(), role, "budi01"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPasswordGrantAndVerify(t *testing.T) {
	f := newFake(t)
	c := fakeClient(t, f)
	seedUser(t, c)
	ctx := context.Background()

	tok, err := c.PasswordGrant(ctx, "budi01", "Test123456!")
	if err != nil {
		t.Fatal(err)
	}
	claims, err := c.VerifyAccessToken(ctx, tok.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if claims.Subject != "uuid-budi01" || claims.Name != "budi01" || claims.Email != "budi01@x.id" {
		t.Fatalf("claims = %+v", claims)
	}
	sort.Strings(claims.Roles)
	if strings.Join(claims.Roles, ",") != "super_admin,users.read" {
		t.Fatalf("roles = %v", claims.Roles)
	}
	if !claims.IsSuperAdmin() || !claims.HasRole("users.read") {
		t.Fatalf("role helpers failed: %v", claims.Roles)
	}

	if _, err := c.PasswordGrant(ctx, "budi01", "wrong"); err == nil {
		t.Fatal("expected error for bad password")
	} else if te, ok := err.(*TokenError); !ok || te.Transient() {
		t.Fatalf("bad password should be permanent, got %#v", err)
	}

	if _, err := c.VerifyAccessToken(ctx, tok.AccessToken+"x"); err == nil {
		t.Fatal("expected tampered token to fail")
	}
}

func TestRefresh(t *testing.T) {
	f := newFake(t)
	c := fakeClient(t, f)
	seedUser(t, c)
	tok, err := c.Refresh(context.Background(), "whatever")
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken == "" {
		t.Fatal("no access token")
	}
}

func TestUserLifecycle(t *testing.T) {
	f := newFake(t)
	c := fakeClient(t, f)
	seedUser(t, c)
	ctx := context.Background()

	if _, err := c.CountUsers(ctx); err != nil {
		t.Fatal(err)
	}
	users, err := c.ListUsers(ctx, 100, 1)
	if err != nil || len(users) != 1 {
		t.Fatalf("ListUsers = %v, %v", users, err)
	}
	if _, err := c.GetUserByEmail(ctx, "budi01@x.id"); err != nil {
		t.Fatal(err)
	}
	if missing, _ := c.GetUserByEmail(ctx, "nope@x.id"); missing != nil {
		t.Fatal("expected (nil, nil) for missing email")
	}

	u, err := c.GetUser(ctx, "budi01")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetUser(ctx, "ghost"); err == nil {
		t.Fatal("expected not-found")
	}

	if err := c.SetPassword(ctx, "budi01", "NewPass123!"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PasswordGrant(ctx, "budi01", "NewPass123!"); err != nil {
		t.Fatalf("new password rejected: %v", err)
	}
	if err := c.SetUserEnabled(ctx, "budi01", false); err != nil {
		t.Fatal(err)
	}
	if u, _ = c.GetUser(ctx, "budi01"); !u.IsForbidden {
		t.Fatal("user should be forbidden")
	}
}

func TestRoleMembership(t *testing.T) {
	f := newFake(t)
	c := fakeClient(t, f)
	seedUser(t, c)
	ctx := context.Background()

	if err := c.EnsureRole(ctx, "super_admin", "Super Admin"); err != nil {
		t.Fatal(err) // already exists — must stay idempotent
	}
	if err := c.EnsureRole(ctx, "videos.create", "perm"); err != nil {
		t.Fatal(err)
	}
	if err := c.AddUserToRole(ctx, "videos.create", "budi01"); err != nil {
		t.Fatal(err)
	}
	if err := c.AddUserToRole(ctx, "videos.create", "budi01"); err != nil {
		t.Fatal("double add should be a no-op:", err)
	}
	users, err := c.RoleUsers(ctx, "videos.create")
	if err != nil || len(users) != 1 || users[0] != "prosky/budi01" {
		t.Fatalf("role users = %v, %v", users, err)
	}
	if err := c.RemoveUserFromRole(ctx, "videos.create", "budi01"); err != nil {
		t.Fatal(err)
	}
	if users, _ = c.RoleUsers(ctx, "videos.create"); len(users) != 0 {
		t.Fatalf("role should be empty, got %v", users)
	}
}

func TestRoleNamesClaimShapes(t *testing.T) {
	cases := []struct {
		in  any
		out string
	}{
		{nil, ""},
		{[]any{"a", "b"}, "a,b"},
		{[]any{map[string]any{"name": "super_admin"}, map[string]any{"name": "users.read"}}, "super_admin,users.read"},
		{[]any{map[string]any{"owner": "x"}, "plain"}, "plain"},
	}
	for _, tc := range cases {
		if got := strings.Join(roleNames(tc.in), ","); got != tc.out {
			t.Errorf("roleNames(%v) = %q, want %q", tc.in, got, tc.out)
		}
	}
}

// TestLive runs against a real Casdoor when CASDOOR_TEST_ENDPOINT is set
// (e.g. http://localhost:8000). Skipped otherwise.
func TestLive(t *testing.T) {
	endpoint := os.Getenv("CASDOOR_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("CASDOOR_TEST_ENDPOINT not set")
	}
	c := New(AccountConfig{
		Endpoint:     endpoint,
		ClientID:     envOr("CASDOOR_TEST_CLIENT_ID", "prosky-admin-client"),
		ClientSecret: envOr("CASDOOR_TEST_CLIENT_SECRET", "prosky-admin-secret-2026"),
		Organization: envOr("CASDOOR_TEST_ORG", "prosky"),
	})
	ctx := context.Background()

	tok, err := c.PasswordGrant(ctx, envOr("CASDOOR_TEST_USERNAME", "budi01"), envOr("CASDOOR_TEST_PASSWORD", "Test123456!"))
	if err != nil {
		t.Fatal(err)
	}
	claims, err := c.VerifyAccessToken(ctx, tok.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("live claims: sub=%s name=%s email=%s roles=%v", claims.Subject, claims.Name, claims.Email, claims.Roles)

	role := fmt.Sprintf("live_%d", time.Now().UnixNano()%1000000)
	user := fmt.Sprintf("liveuser%d", time.Now().UnixNano()%1000000)
	if err := c.EnsureRole(ctx, role, role); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.RemoveUserFromRole(ctx, role, user); _ = c.DeleteRole(ctx, role) }()
	if err := c.AddUser(ctx, &User{Name: user, DisplayName: "Live Test", Email: user + "@x.id", Password: "Test123456!"}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.DeleteUser(ctx, user) }()
	if err := c.AddUserToRole(ctx, role, user); err != nil {
		t.Fatal(err)
	}
	users, err := c.RoleUsers(ctx, role)
	if err != nil || len(users) != 1 {
		t.Fatalf("live role users = %v, %v", users, err)
	}
	if n, err := c.CountUsers(ctx); err != nil {
		t.Fatal(err)
	} else {
		t.Logf("live user count: %d", n)
	}
}

// TestLiveBootstrap validates EnsureOrganization/EnsureApplication against a
// real Casdoor. Requires CASDOOR_TEST_ENDPOINT, CASDOOR_TEST_ADMIN_USER,
// CASDOOR_TEST_ADMIN_PASSWORD.
func TestLiveBootstrap(t *testing.T) {
	endpoint := os.Getenv("CASDOOR_TEST_ENDPOINT")
	admin := envOr("CASDOOR_TEST_ADMIN_USER", "admin")
	pass := envOr("CASDOOR_TEST_ADMIN_PASSWORD", "")
	if endpoint == "" || pass == "" {
		t.Skip("CASDOOR_TEST_ENDPOINT / CASDOOR_TEST_ADMIN_PASSWORD not set")
	}
	org := envOr("CASDOOR_TEST_ORG", "prosky")
	c := New(AccountConfig{
		Endpoint: endpoint, ClientID: "prosky-admin-client", ClientSecret: "prosky-admin-secret-2026",
		Organization: org, AdminUsername: admin, AdminPassword: pass,
	})
	ctx := context.Background()
	if err := c.EnsureOrganization(ctx, org, "Prosky"); err != nil {
		t.Fatal(err)
	}
	app := ApplicationConfig{
		Name: "app-prosky-admin", ClientID: "prosky-admin-client",
		ClientSecret: "prosky-admin-secret-2026", Organization: org,
		ExpireHours: 8, RefreshExpireHours: 168,
	}
	if err := c.EnsureApplication(ctx, app); err != nil {
		t.Fatal(err)
	}
	// Second run must be idempotent (update path).
	if err := c.EnsureApplication(ctx, app); err != nil {
		t.Fatal("idempotent ensure failed:", err)
	}
	// The repaired app must still accept password grants.
	tok, err := c.PasswordGrant(ctx, "budi01", "Test123456!")
	if err != nil {
		t.Fatal("password grant after ensure failed:", err)
	}
	if _, err := c.VerifyAccessToken(ctx, tok.AccessToken); err != nil {
		t.Fatal(err)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// TestNewDisablesHTTP2 guards the transport hardening: stale HTTP/2
// connections to Casdoor could wedge requests indefinitely, so the client
// must pin HTTP/1.1 (empty TLSNextProto) and set response-header timeouts.
func TestNewDisablesHTTP2(t *testing.T) {
	c := New(AccountConfig{Endpoint: "https://door.example", ClientID: "id", ClientSecret: "secret", Organization: "org"})
	tr, ok := c.httpClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport is %T, want *http.Transport", c.httpClient.Transport)
	}
	if len(tr.TLSNextProto) != 0 {
		t.Fatalf("TLSNextProto = %v, want empty (HTTP/2 disabled)", tr.TLSNextProto)
	}
	if tr.ForceAttemptHTTP2 {
		t.Fatal("ForceAttemptHTTP2 = true, want false")
	}
	if tr.ResponseHeaderTimeout <= 0 {
		t.Fatal("ResponseHeaderTimeout not set")
	}
}
