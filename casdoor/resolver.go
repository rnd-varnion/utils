package casdoor

import (
	"context"
	"time"
)

// CacheStore is the minimal cache surface UserResolver needs. Service cache
// implementations satisfy it structurally via GetJSON/SetJSON.
type CacheStore interface {
	GetJSON(ctx context.Context, key string, dst interface{}) (bool, error)
	SetJSON(ctx context.Context, key string, value interface{}, ttl time.Duration) (bool, error)
}

// UserInfo is the resolved identity of one user id.
type UserInfo struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
}

// UserResolver batch-resolves user ids to {name, email} via the admin API.
// Uses the cache (5 min TTL) to avoid repeated lookups for the same user.
// Errors for individual users are silently skipped (returns empty UserInfo).
type UserResolver struct {
	KC    *Client
	Cache CacheStore
}

func NewUserResolver(kc *Client, ch CacheStore) *UserResolver {
	return &UserResolver{KC: kc, Cache: ch}
}

func (r *UserResolver) ResolveUsers(ctx context.Context, userIDs []string) map[string]UserInfo {
	result := make(map[string]UserInfo, len(userIDs))
	seen := map[string]bool{}

	var missing []string
	for _, id := range userIDs {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true

		var info UserInfo
		if ok, _ := r.Cache.GetJSON(ctx, "userinfo:"+id, &info); ok && info.ID != "" {
			result[id] = info
			continue
		}
		missing = append(missing, id)
	}

	for _, id := range missing {
		u, err := r.KC.GetUserByID(ctx, id)
		if err != nil || u == nil {
			result[id] = UserInfo{ID: id}
			continue
		}
		info := UserInfo{ID: id, Email: u.Email, Name: u.DisplayName}
		if info.Name == "" {
			info.Name = u.Name
		}
		result[id] = info
		_, _ = r.Cache.SetJSON(ctx, "userinfo:"+id, info, 5*time.Minute)
	}
	return result
}

// ResolveOne returns the info of a single user id.
func (r *UserResolver) ResolveOne(ctx context.Context, userID string) UserInfo {
	return r.ResolveUsers(ctx, []string{userID})[userID]
}
