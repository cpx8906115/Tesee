package accountadmin

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/store"
)

// User management (admin-only routes): create/list/edit/
// delete accounts. Guards: cannot delete yourself, cannot delete
// or demote the last administrator (enforced race-free in store).

type userDTO struct {
	ID        int64     `json:"id"`
	Username  string    `json:"username"`
	IsAdmin   bool      `json:"is_admin"`
	CreatedAt time.Time `json:"created_at"`
}

func toUserDTO(u store.User) userDTO {
	return userDTO{ID: u.ID, Username: u.Username, IsAdmin: u.IsAdmin, CreatedAt: u.CreatedAt}
}

func validUsername(name string) bool {
	return name != "" && len([]rune(name)) <= 64
}

func (d Deps) listUsers(w http.ResponseWriter, r *http.Request) {
	users, err := d.Store.ListUsers(r.Context())
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	out := make([]userDTO, 0, len(users))
	for _, u := range users {
		out = append(out, toUserDTO(u))
	}
	httpx.WriteJSON(w, 200, out)
}

func (d Deps) createUser(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
		IsAdmin  bool   `json:"is_admin"`
	}
	if !httpx.DecodeJSON(w, r, &body) {
		return
	}
	body.Username = strings.TrimSpace(body.Username)
	if !validUsername(body.Username) {
		httpx.WriteJSON(w, 400, map[string]string{"error": "用户名必填（最多 64 个字符）"})
		return
	}
	if len(body.Password) < 8 {
		httpx.WriteJSON(w, 400, map[string]string{"error": "密码至少 8 位"})
		return
	}
	hash, err := auth.HashPassword(body.Password)
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	u, err := d.Store.CreateUserWithRole(r.Context(), body.Username, hash, body.IsAdmin)
	if errors.Is(err, store.ErrUsernameTaken) {
		httpx.WriteJSON(w, 409, map[string]string{"error": "用户名已被占用"})
		return
	}
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	httpx.WriteJSON(w, 201, toUserDTO(*u))
}

// updateUser edits username / password / role; omitted fields and
// an empty password mean "unchanged". A password reset revokes the
// target's other sessions (all of them when resetting someone else).
func (d Deps) updateUser(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var body struct {
		Username *string `json:"username"`
		Password *string `json:"password"`
		IsAdmin  *bool   `json:"is_admin"`
	}
	if !httpx.DecodeJSON(w, r, &body) {
		return
	}
	var upd store.UserUpdate
	if body.Username != nil {
		name := strings.TrimSpace(*body.Username)
		if !validUsername(name) {
			httpx.WriteJSON(w, 400, map[string]string{"error": "用户名必填（最多 64 个字符）"})
			return
		}
		upd.Username = &name
	}
	passwordChanged := false
	if body.Password != nil && *body.Password != "" {
		if len(*body.Password) < 8 {
			httpx.WriteJSON(w, 400, map[string]string{"error": "密码至少 8 位"})
			return
		}
		hash, err := auth.HashPassword(*body.Password)
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		upd.PasswordHash = &hash
		passwordChanged = true
	}
	upd.IsAdmin = body.IsAdmin
	u, err := d.Store.UpdateUser(r.Context(), id, upd)
	switch {
	case errors.Is(err, store.ErrNotFound):
		httpx.WriteJSON(w, 404, map[string]string{"error": "用户不存在"})
		return
	case errors.Is(err, store.ErrUsernameTaken):
		httpx.WriteJSON(w, 409, map[string]string{"error": "用户名已被占用"})
		return
	case errors.Is(err, store.ErrLastAdmin):
		httpx.WriteJSON(w, 409, map[string]string{"error": "不能降级最后一位管理员"})
		return
	case err != nil:
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return
	}
	if passwordChanged {
		// Revoke failures surface (A3): reporting success
		// while old sessions stay valid defeats the reset.
		var revokeErr error
		if id == uid(r) {
			keep := ""
			if c, err := r.Cookie(auth.CookieName); err == nil {
				keep = c.Value
			}
			revokeErr = d.Store.DeleteOtherSessions(r.Context(), id, keep)
		} else {
			revokeErr = d.Store.DeleteUserSessions(r.Context(), id)
		}
		if revokeErr != nil {
			httpx.WriteJSON(w, 500, map[string]string{
				"error": "密码已修改，但吊销其他登录会话失败，旧会话可能仍有效，请重试"})
			return
		}
	}
	httpx.WriteJSON(w, 200, toUserDTO(*u))
}

func (d Deps) deleteUser(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	err := d.Store.DeleteUser(r.Context(), id, uid(r))
	switch {
	case errors.Is(err, store.ErrDeleteSelf):
		httpx.WriteJSON(w, 400, map[string]string{"error": "不能删除自己"})
	case errors.Is(err, store.ErrLastAdmin):
		httpx.WriteJSON(w, 409, map[string]string{"error": "不能删除最后一位管理员"})
	case errors.Is(err, store.ErrNotFound):
		httpx.WriteJSON(w, 404, map[string]string{"error": "用户不存在"})
	case err != nil:
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
	default:
		httpx.WriteJSON(w, 200, map[string]any{"ok": true})
	}
}
