package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// usersServer answers GET /v1/users from n users. reportTotal overrides
// totalCount; totalPage is always wrong, since nothing may rely on it.
func usersServer(t *testing.T, n, reportTotal int, queries *[]url.Values) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc(usersPath, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		*queries = append(*queries, q)
		page, _ := strconv.Atoi(q.Get("page"))
		size, _ := strconv.Atoi(q.Get("pageSize"))
		users := []User{}
		for i := page * size; i < min(n, (page+1)*size); i++ {
			users = append(users, User{UserID: strconv.Itoa(i), Email: fmt.Sprintf("user%d@acme.com", i), Status: UserStatusActive})
		}
		writeEnvelope(w, http.StatusOK, true, map[string]any{
			"users": users,
			"meta":  map[string]any{"totalCount": reportTotal, "pagination": map[string]any{"totalPage": 1}},
		}, nil, "r")
	})
	c, _ := newTenantTestClient(t, mux)
	return c
}

func TestListUsers_ReadsEveryPage(t *testing.T) {
	for _, tc := range []struct{ users, wantCalls int }{{0, 1}, {1, 1}, {99, 1}, {100, 2}, {101, 2}, {250, 3}} {
		t.Run(strconv.Itoa(tc.users), func(t *testing.T) {
			var queries []url.Values
			got, err := usersServer(t, tc.users, tc.users, &queries).ListUsers(context.Background(), UserFilter{})
			if err != nil || len(got) != tc.users || len(queries) != tc.wantCalls {
				t.Fatalf("got %d users, %v after %d calls; want %d users in %d calls", len(got), err, len(queries), tc.users, tc.wantCalls)
			}
		})
	}
}

func TestListUsers_SendsFilters(t *testing.T) {
	var queries []url.Values
	if _, err := usersServer(t, 0, 0, &queries).ListUsers(context.Background(), UserFilter{Email: "jane+test@acme.com", Status: UserStatusActive}); err != nil {
		t.Fatal(err)
	}
	q := queries[0]
	if q.Get("email") != "jane+test@acme.com" || q.Get("status") != "ACTIVE" || q.Get("page") != "0" || q.Get("pageSize") != "100" || q.Has("role") {
		t.Fatalf("got query %v", q)
	}
}

// A list shorter than totalCount is an error, not a short list.
func TestListUsers_IncompleteListIsAnError(t *testing.T) {
	var queries []url.Values
	c := usersServer(t, 3, 5, &queries)
	if got, err := c.ListUsers(context.Background(), UserFilter{}); err == nil || got != nil || !strings.Contains(err.Error(), "reports 5 matching users but returned 3") {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, _, err := c.FindUserByEmail(context.Background(), "jane@acme.com"); err == nil {
		t.Fatal("FindUserByEmail must not report \"not found\" from an incomplete list")
	}
}

func TestListUsers_StopsAServerWithoutALastPage(t *testing.T) {
	calls := 0
	page := make([]User, usersPageSize)
	mux := http.NewServeMux()
	mux.HandleFunc(usersPath, func(w http.ResponseWriter, r *http.Request) {
		calls++
		writeEnvelope(w, http.StatusOK, true, map[string]any{"users": page}, nil, "r")
	})
	c, _ := newTenantTestClient(t, mux)
	if _, err := c.ListUsers(context.Background(), UserFilter{}); err == nil || calls != usersMaxPages {
		t.Fatalf("got %v after %d calls", err, calls)
	}
}

// The email filter is a substring match, so only an exact email (ignoring
// case) counts as found.
func TestFindUserByEmail_ExactIgnoringCase(t *testing.T) {
	var queries []url.Values
	c := usersServer(t, 20, 20, &queries)
	for email, wantID := range map[string]string{"USER1@acme.com": "1", "user1": "", "user1@acme.co": ""} {
		u, found, err := c.FindUserByEmail(context.Background(), email)
		if err != nil || found != (wantID != "") || (found && u.UserID != wantID) {
			t.Errorf("%s: got %+v %v %v, want id %q", email, u, found, err, wantID)
		}
	}
}

// The bodies follow the contract: accounts and roles as roleAssignments,
// status on its own, and nothing sent that isn't set.
func TestUserWrites_Bodies(t *testing.T) {
	var got []string
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+string(b)))
		writeEnvelope(w, http.StatusOK, true, User{UserID: "u-1"}, nil, "r")
	})
	c, _ := newTenantTestClient(t, mux)
	ctx := context.Background()
	ra := []RoleAssignment{{CloudProviderAccountID: "123456789012", Roles: []string{"Viewer"}}}
	_, e1 := c.InviteUser(ctx, UserInvite{Email: "jane@acme.com", RoleAssignments: ra})
	_, e2 := c.InviteUser(ctx, UserInvite{Email: "jo@acme.com", Name: "Jo", IsAccountAdmin: true})
	_, e3 := c.UpdateUser(ctx, "u-1", UserUpdate{RoleAssignments: ra})
	_, e4 := c.UpdateUser(ctx, "u-1", UserUpdate{IsAccountAdmin: true})
	_, e5 := c.UpdateUser(ctx, "u-1", UserUpdate{Status: UserStatusInactive})
	e6 := c.DeleteUser(ctx, "u-1")
	if err := errors.Join(e1, e2, e3, e4, e5, e6); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`POST /v1/users {"email":"jane@acme.com","roleAssignments":[{"cloudProviderAccountId":"123456789012","roles":["Viewer"]}]}`,
		`POST /v1/users {"email":"jo@acme.com","name":"Jo","isAccountAdmin":true}`,
		`PATCH /v1/users/u-1 {"roleAssignments":[{"cloudProviderAccountId":"123456789012","roles":["Viewer"]}]}`,
		`PATCH /v1/users/u-1 {"isAccountAdmin":true}`,
		`PATCH /v1/users/u-1 {"status":"INACTIVE"}`,
		`DELETE /v1/users/u-1`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// An invite is sent once whatever the answer: a second one after a lost
// response would hide the user the first one created.
func TestInviteUser_NeverRepeated(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway} {
		calls := 0
		mux := http.NewServeMux()
		mux.HandleFunc(usersPath, func(w http.ResponseWriter, r *http.Request) {
			calls++
			writeEnvelope(w, status, false, nil, &envelopeError{Code: "X", Message: "x"}, "r")
		})
		c, _ := newTenantTestClient(t, mux)
		if _, err := c.InviteUser(context.Background(), UserInvite{Email: "jane@acme.com"}); err == nil || calls != 1 {
			t.Errorf("%d: got %v after %d calls, want an error after 1", status, err, calls)
		}
	}
}

func TestListRoles(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc(rolesPath, func(w http.ResponseWriter, r *http.Request) {
		writeEnvelope(w, http.StatusOK, true, map[string]any{"roles": []map[string]any{
			{"name": "Viewer", "newUserDefault": true, "permissions": []map[string]any{{"resource": "volume", "action": "READ"}}},
			{"name": "Editor", "newUserDefault": false, "permissions": []map[string]any{{"resource": "volume", "action": "WRITE"}}},
		}}, nil, "r")
	})
	c, _ := newTenantTestClient(t, mux)
	got, err := c.ListRoles(context.Background())
	if err != nil || len(got) != 2 || got[0].Name != "Viewer" || !got[0].NewUserDefault || got[1].Permissions[0].Action != "WRITE" {
		t.Fatalf("got %+v, %v", got, err)
	}
}
