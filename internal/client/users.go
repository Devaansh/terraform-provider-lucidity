package client

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// User Management API (revamped): list and invite users, list roles, and
// (User Lifecycle API) get, update and delete one user by its userId, a
// UUID assigned at creation that never changes.
const (
	usersPath = "/v1/users"
	rolesPath = "/v1/roles"

	// usersPageSize is the largest page the API allows (1-100).
	usersPageSize = 100
)

// RoleAssignment is the roles a user holds on one cloud account.
type RoleAssignment struct {
	CloudProviderAccountID string `json:"cloudProviderAccountId"`
	// DisplayName is the account's dashboard name; returned for
	// readability only.
	DisplayName string   `json:"displayName,omitempty"`
	Roles       []string `json:"roles"`
}

// User is a user as the Users API returns it.
type User struct {
	// UserID is the user's UUID: stable across role changes and
	// deactivation, and the path key of /v1/users/{userId}.
	UserID string `json:"userId"`
	Email  string `json:"email"`
	Name   string `json:"name"`
	Status string `json:"status"`
	// IsAccountAdmin users hold every permission, so RoleAssignments comes
	// back empty for them.
	IsAccountAdmin  bool             `json:"isAccountAdmin"`
	RoleAssignments []RoleAssignment `json:"roleAssignments"`
}

// UserFilter narrows ListUsers. Empty fields aren't sent. Email is a
// case-insensitive substring match; Role matches a role held on any cloud
// account. Without Status, removed users are included as DISABLED.
type UserFilter struct {
	Email  string
	Role   string
	Status string
}

type usersPage struct {
	Users []User `json:"users"`
	Meta  struct {
		TotalCount int `json:"totalCount"`
		Pagination struct {
			TotalPage int `json:"totalPage"`
		} `json:"pagination"`
	} `json:"meta"`
}

// ListUsers returns every user matching the filter, following all pages.
func (c *Client) ListUsers(ctx context.Context, filter UserFilter) ([]User, error) {
	q := url.Values{}
	for k, v := range map[string]string{"email": filter.Email, "role": filter.Role, "status": filter.Status} {
		if v != "" {
			q.Set(k, v)
		}
	}
	q.Set("pageSize", strconv.Itoa(usersPageSize))

	var users []User
	for page := 0; ; page++ {
		q.Set("page", strconv.Itoa(page))
		var out usersPage
		if err := c.Do(ctx, http.MethodGet, usersPath+"?"+q.Encode(), nil, &out); err != nil {
			return nil, err
		}
		users = append(users, out.Users...)
		// Stop on the last page, or on an empty page so a wrong totalPage
		// can't loop forever.
		if len(out.Users) == 0 || page+1 >= out.Meta.Pagination.TotalPage {
			break
		}
	}
	return users, nil
}

// Permission is one action a role allows on one resource type.
type Permission struct {
	Resource string `json:"resource"`
	Action   string `json:"action"`
}

// Role is a role users can be granted. Name is the identifier; there is no
// role ID.
type Role struct {
	Name           string       `json:"name"`
	Permissions    []Permission `json:"permissions"`
	NewUserDefault bool         `json:"newUserDefault"`
}

type rolesResponse struct {
	Roles []Role `json:"roles"`
}

// ListRoles returns every role on the account.
func (c *Client) ListRoles(ctx context.Context) ([]Role, error) {
	var out rolesResponse
	if err := c.Do(ctx, http.MethodGet, rolesPath, nil, &out); err != nil {
		return nil, err
	}
	return out.Roles, nil
}

// Status values of a user. GET /v1/users/{userId} returns INACTIVE for a
// deactivated user; deleted users are not found.
const (
	UserStatusActive   = "ACTIVE"
	UserStatusInactive = "INACTIVE"
)

// UserInvite is the body of POST /v1/users. Send Roles (every cloud
// account) or RoleAssignments (per cloud account), not both; neither
// creates a user with no roles.
type UserInvite struct {
	Email           string           `json:"email"`
	Name            string           `json:"name,omitempty"`
	Roles           []string         `json:"roles,omitempty"`
	RoleAssignments []RoleAssignment `json:"roleAssignments,omitempty"`
	IsAccountAdmin  bool             `json:"isAccountAdmin,omitempty"`
}

// InviteUser creates a user (account admin only). A 5xx is not retried: the
// user may exist anyway, and a blind retry would answer 409 and hide that.
// Callers check by email instead (FindUserByEmail).
func (c *Client) InviteUser(ctx context.Context, in UserInvite) (*User, error) {
	var out User
	if err := c.DoNoRetry5xx(ctx, http.MethodPost, usersPath, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetUser reads one user. A deleted user is a 404.
func (c *Client) GetUser(ctx context.Context, userID string) (*User, error) {
	var out User
	if err := c.Do(ctx, http.MethodGet, usersPath+"/"+url.PathEscape(userID), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UserUpdate is the body of PATCH /v1/users/{userId}. Only set fields are
// sent. Roles and RoleAssignments replace the current assignments; send
// one or the other. RoleAssignments is a pointer so an empty list (remove
// every role) can be sent. IsAccountAdmin can only be true (admin can't be
// revoked). Status INACTIVE deactivates and must be sent on its own.
type UserUpdate struct {
	Roles           []string          `json:"roles,omitempty"`
	RoleAssignments *[]RoleAssignment `json:"roleAssignments,omitempty"`
	IsAccountAdmin  *bool             `json:"isAccountAdmin,omitempty"`
	Status          string            `json:"status,omitempty"`
}

// UpdateUser changes a user (account admin only; not the caller's own
// user) and returns the updated user.
func (c *Client) UpdateUser(ctx context.Context, userID string, u UserUpdate) (*User, error) {
	var out User
	if err := c.Do(ctx, http.MethodPatch, usersPath+"/"+url.PathEscape(userID), u, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteUser deletes a deactivated user (409 while still active). The
// email can't be invited again afterwards.
func (c *Client) DeleteUser(ctx context.Context, userID string) error {
	return c.Do(ctx, http.MethodDelete, usersPath+"/"+url.PathEscape(userID), nil, nil)
}

// FindUserByEmail looks a user up by exact email, ignoring case. The list
// filter is a substring match, so the result is narrowed here. Deactivated
// users are included.
func (c *Client) FindUserByEmail(ctx context.Context, email string) (*User, bool, error) {
	users, err := c.ListUsers(ctx, UserFilter{Email: email})
	if err != nil {
		return nil, false, err
	}
	for i := range users {
		if strings.EqualFold(users[i].Email, email) {
			return &users[i], true, nil
		}
	}
	return nil, false, nil
}
