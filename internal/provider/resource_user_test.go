package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/Devaansh/terraform-provider-lucidity/internal/client"
)

// mockUserServer is a stateful stand-in for the Users API, following the
// User Lifecycle doc: PATCH rules, deactivate-before-delete, and a deleted
// email never invitable again. Role names come back capitalised.
type mockUserServer struct {
	mu      sync.Mutex
	users   map[string]*client.User
	deleted map[string]bool // emails, lower-cased
	next    int
	calls   []string

	inviteStatus int    // answer invites with this status (0 = normal)
	inviteDrops  bool   // cut the connection instead of answering invites
	inviteUndone bool   // with either of the above: the user isn't created
	inviteGrants string // the role invites really set (default: the one sent)
	noIDOnPost   bool   // POST response without userId
	listFails    bool   // GET /v1/users answers 403 once a user was invited
	patchStatus  int    // answer the next PATCH with this status after applying it
	rejectPatch  bool   // answer PATCH 400 without applying it
	conflictDel  int    // DELETEs answered 409 even when inactive
	notAdmin     bool   // everything answers 403, as it does for a non-admin's token
}

func newMockUserServer(t *testing.T) (*client.Client, *mockUserServer) {
	t.Helper()
	m := &mockUserServer{users: map[string]*client.User{}, deleted: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "mock-access-token"})
	})
	refused := func(w http.ResponseWriter) bool {
		if m.notAdmin {
			writeMockEnvelope(w, http.StatusForbidden, false, nil, "FORBIDDEN", "The user is not authorized to access this resource")
		}
		return m.notAdmin
	}
	for _, p := range []string{"/v1/roles", "/v1/service-accounts"} {
		mux.HandleFunc(p, func(w http.ResponseWriter, _ *http.Request) { refused(w) })
	}
	mux.HandleFunc("/v1/users", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		body := m.record(r)
		if refused(w) {
			return
		}
		switch r.Method {
		case http.MethodGet:
			m.list(w, r)
		case http.MethodPost:
			m.invite(w, body)
		}
	})
	mux.HandleFunc("/v1/users/", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		body := m.record(r)
		if refused(w) {
			return
		}
		u, ok := m.users[strings.TrimPrefix(r.URL.Path, "/v1/users/")]
		if !ok {
			writeMockEnvelope(w, http.StatusNotFound, false, nil, "NOT_FOUND", "User not found")
			return
		}
		switch r.Method {
		case http.MethodGet:
			writeMockEnvelope(w, http.StatusOK, true, u, "", "")
		case http.MethodPatch:
			m.patch(w, u, body)
		case http.MethodDelete:
			if u.Status == "ACTIVE" || m.conflictDel > 0 {
				m.conflictDel--
				writeMockEnvelope(w, http.StatusConflict, false, nil, "CONFLICT", "The user is still active")
				return
			}
			delete(m.users, u.UserID)
			m.deleted[strings.ToLower(u.Email)] = true
			writeMockEnvelope(w, http.StatusOK, true, nil, "", "")
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return client.NewClient(srv.URL, client.Credentials{RefreshToken: "test-token"}, client.WithHTTPClient(srv.Client())), m
}

func (m *mockUserServer) list(w http.ResponseWriter, r *http.Request) {
	if m.listFails && m.sawCall("POST /v1/users") {
		writeMockEnvelope(w, http.StatusForbidden, false, nil, "FORBIDDEN", "no")
		return
	}
	q := strings.ToLower(r.URL.Query().Get("email"))
	list := []client.User{}
	for _, u := range m.users {
		if strings.Contains(strings.ToLower(u.Email), q) {
			list = append(list, *u)
		}
	}
	writeMockEnvelope(w, http.StatusOK, true, map[string]any{"users": list, "meta": map[string]any{"totalCount": len(list)}}, "", "")
}

func (m *mockUserServer) invite(w http.ResponseWriter, body []byte) {
	var in client.UserInvite
	_ = json.Unmarshal(body, &in)
	if strings.TrimSpace(in.Name) == "" { // live: refused, admins included
		writeMockEnvelope(w, http.StatusBadRequest, false, nil, "VALIDATION_ERROR", "name must not be blank")
		return
	}
	taken := m.deleted[strings.ToLower(in.Email)]
	for _, u := range m.users {
		taken = taken || strings.EqualFold(u.Email, in.Email)
	}
	if taken {
		writeMockEnvelope(w, http.StatusConflict, false, nil, "CONFLICT", "User already exists")
		return
	}
	u := &client.User{Email: in.Email, Name: in.Name, Status: "ACTIVE", IsAccountAdmin: in.IsAccountAdmin, RoleAssignments: canonAssignments(in.RoleAssignments)}
	if m.inviteGrants != "" {
		for i := range u.RoleAssignments {
			u.RoleAssignments[i].Roles = []string{m.inviteGrants}
		}
	}
	if !m.inviteUndone {
		m.add(u)
	}
	switch {
	case m.inviteDrops:
		panic(http.ErrAbortHandler)
	case m.inviteStatus != 0:
		writeMockEnvelope(w, m.inviteStatus, false, nil, "INTERNAL_ERROR", "boom")
	default:
		out := *u
		if m.noIDOnPost {
			out.UserID = ""
		}
		writeMockEnvelope(w, http.StatusCreated, true, out, "", "")
	}
}

func (m *mockUserServer) patch(w http.ResponseWriter, u *client.User, body []byte) {
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(body, &raw)
	var p struct {
		RoleAssignments *[]client.RoleAssignment
		IsAccountAdmin  *bool
		Status          string
	}
	_ = json.Unmarshal(body, &p)
	bad := func(msg string) { writeMockEnvelope(w, http.StatusBadRequest, false, nil, "INVALID_REQUEST", msg) }
	switch {
	case m.rejectPatch:
		bad("rejected")
		return
	case u.Status != "ACTIVE":
		bad("User is deactivated and cannot be changed")
		return
	case raw["name"] != nil || raw["userId"] != nil:
		bad("userId and name cannot be changed")
		return
	case p.IsAccountAdmin != nil && !*p.IsAccountAdmin:
		bad("isAccountAdmin: false is not allowed")
		return
	case p.Status != "" && len(raw) > 1:
		bad("status must be sent on its own")
		return
	}
	if p.Status != "" {
		u.Status = p.Status
	}
	if p.IsAccountAdmin != nil {
		u.IsAccountAdmin, u.RoleAssignments = true, nil
	}
	if p.RoleAssignments != nil {
		u.RoleAssignments = canonAssignments(*p.RoleAssignments)
	}
	if s := m.patchStatus; s != 0 {
		m.patchStatus = 0
		writeMockEnvelope(w, s, false, nil, "INTERNAL_ERROR", "boom")
		return
	}
	writeMockEnvelope(w, http.StatusOK, true, u, "", "")
}

func (m *mockUserServer) add(u *client.User) *client.User {
	m.next++
	u.UserID = fmt.Sprintf("00000000-0000-4000-8000-%012d", m.next)
	m.users[u.UserID] = u
	return u
}

func canonAssignments(in []client.RoleAssignment) []client.RoleAssignment {
	out := []client.RoleAssignment{}
	for _, a := range in {
		roles := make([]string, len(a.Roles))
		for i, r := range a.Roles {
			roles[i] = canonicalRole(r)
		}
		out = append(out, client.RoleAssignment{CloudProviderAccountID: a.CloudProviderAccountID, DisplayName: "acct", Roles: roles})
	}
	return out
}

func (m *mockUserServer) record(r *http.Request) []byte {
	var raw json.RawMessage
	_ = json.NewDecoder(r.Body).Decode(&raw)
	m.calls = append(m.calls, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+string(raw)))
	return raw
}

func (m *mockUserServer) sawCall(prefix string) bool {
	return m.countCalls(prefix) > 0
}

func (m *mockUserServer) countCalls(prefix string) int {
	n := 0
	for _, c := range m.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// set changes the mock between terraform commands.
func (m *mockUserServer) set(f func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f()
}

// only returns the single user on the mock.
func (m *mockUserServer) only(t *testing.T) *client.User {
	t.Helper()
	if len(m.users) != 1 {
		t.Fatalf("got %d users on the mock, want 1", len(m.users))
	}
	for _, u := range m.users {
		return u
	}
	return nil
}

const janeViewer = `
resource "lucidity_user" "jane" {
  email            = "jane@acme.com"
  name             = "Jane Doe"
  role_assignments = [{ cloud_provider_account_id = "111111111111", role = "Viewer" }]
}
`

// janeWith is Jane with the given body, which has everything but the name.
func janeWith(body string) string {
	return "resource \"lucidity_user\" \"jane\" {\nname = \"Jane Doe\"\n" + body + "\n}\n"
}

const noChanges = "No changes."

// Invite, change roles both ways, promote, delete, and what the API gets.
func TestUserCLI_Lifecycle(t *testing.T) {
	c, m := newMockUserServer(t)
	tf := newTFCLI(t, c, &m.mu)

	// Lower-case role: the API returns "Viewer", which isn't a difference.
	tf.config(strings.ReplaceAll(janeViewer, "Viewer", "viewer"))
	rejectOutput(t, tf.apply(), "Warning")
	if !m.sawCall(`POST /v1/users {"email":"jane@acme.com","name":"Jane Doe","roleAssignments":[{"cloudProviderAccountId":"111111111111","roles":["viewer"]}]}`) {
		t.Fatalf("calls: %v", m.calls)
	}
	wantOutput(t, tf.plan(), noChanges)
	id := m.only(t).UserID

	tf.config(janeWith(`
  email = "jane@acme.com"
  role_assignments = [
    { cloud_provider_account_id = "111111111111", role = "Editor" },
    { cloud_provider_account_id = "222222222222", role = "Viewer" },
  ]`))
	wantOutput(t, tf.apply(), "0 added, 1 changed, 0 destroyed")
	if !m.sawCall("PATCH /v1/users/" + id + ` {"roleAssignments":[{"cloudProviderAccountId":"111111111111","roles":["Editor"]},{"cloudProviderAccountId":"222222222222","roles":["Viewer"]}]}`) {
		t.Fatalf("calls: %v", m.calls)
	}
	wantOutput(t, tf.plan(), noChanges)

	tf.config(janeWith("email = \"jane@acme.com\"\nis_account_admin = true"))
	wantOutput(t, tf.apply(), "0 added, 1 changed, 0 destroyed")
	if !m.only(t).IsAccountAdmin || !m.sawCall("PATCH /v1/users/"+id+` {"isAccountAdmin":true}`) {
		t.Fatalf("calls: %v", m.calls)
	}
	wantOutput(t, tf.plan(), noChanges)
	tf.config(janeWith("email = \"jane@acme.com\"\nis_account_admin = true\nrole_assignments = []"))
	tf.apply()
	wantOutput(t, tf.plan(), noChanges)

	out := tf.run(true, "destroy", "-auto-approve")
	wantOutput(t, out, "Lucidity user will be deleted", "jane@acme.com will be permanently deleted", "can never be invited again", "1 destroyed")
	if len(m.users) != 0 || !m.sawCall("PATCH /v1/users/"+id+` {"status":"INACTIVE"}`) || !m.sawCall("DELETE /v1/users/"+id) {
		t.Fatalf("calls: %v", m.calls)
	}

	tf.config(janeViewer)
	wantOutput(t, tf.run(false, "apply", "-auto-approve"), "Email can't be invited", "never lets a deleted email be invited again")
}

func TestUserCLI_PlanWarnsAboutDeletion(t *testing.T) {
	c, m := newMockUserServer(t)
	tf := newTFCLI(t, c, &m.mu)
	tf.config(janeViewer)
	tf.apply()

	// Removed from the configuration: a warning in the plan, one apply.
	tf.config("")
	wantOutput(t, tf.plan(), "Warning: Lucidity user will be deleted", "jane@acme.com will be permanently deleted", "1 to destroy")

	// A new email replaces the user, with the same warning.
	tf.config(janeWith(`
  email            = "janet@acme.com"
  role_assignments = [{ cloud_provider_account_id = "111111111111", role = "Viewer" }]`))
	wantOutput(t, tf.plan(), "Warning: Lucidity user will be deleted", "Changing the email replaces the user: jane@acme.com", "1 to add, 0 to change, 1 to destroy")
	wantOutput(t, tf.apply(), "1 added, 0 changed, 1 destroyed")
	if u := m.only(t); u.Email != "janet@acme.com" || u.Name != "Jane Doe" || !m.deleted["jane@acme.com"] {
		t.Fatalf("got %+v, deleted %v", u, m.deleted)
	}

	// Only the case differs: the same user.
	tf.config(janeWith(`
  email            = "Janet@Acme.com"
  role_assignments = [{ cloud_provider_account_id = "111111111111", role = "Viewer" }]`))
	out := tf.apply()
	wantOutput(t, out, "0 added, 1 changed, 0 destroyed")
	rejectOutput(t, out, "Warning")
	wantOutput(t, tf.plan(), noChanges)
}

// Access changed in the dashboard shows in the plan, and apply restores it.
func TestUserCLI_RoleDriftIsRestored(t *testing.T) {
	c, m := newMockUserServer(t)
	tf := newTFCLI(t, c, &m.mu)
	tf.config(janeViewer)
	tf.apply()
	viewer := []client.RoleAssignment{{CloudProviderAccountID: "111111111111", Roles: []string{"Viewer"}}}
	for name, drift := range map[string][]client.RoleAssignment{
		"all access removed": nil,
		"role changed":       {{CloudProviderAccountID: "111111111111", Roles: []string{"Editor"}}},
		"role added":         {{CloudProviderAccountID: "111111111111", Roles: []string{"Viewer", "Editor"}}},
		"account added":      append(viewer[:1:1], client.RoleAssignment{CloudProviderAccountID: "222222222222", Roles: []string{"Viewer"}}),
	} {
		t.Run(name, func(t *testing.T) {
			m.set(func() { m.only(t).RoleAssignments = drift })
			wantOutput(t, tf.plan(), "0 to add, 1 to change, 0 to destroy")
			tf.apply()
			if got := m.only(t).RoleAssignments; !sameAssignments(got, viewer) {
				t.Fatalf("got %+v after apply", got)
			}
			wantOutput(t, tf.plan(), noChanges)
		})
	}
}

// A name that differs from Lucidity's is a warning, whoever changed it,
// never a planned change, and doesn't get in the way of other changes.
func TestUserCLI_NameDiffersIsAWarning(t *testing.T) {
	c, m := newMockUserServer(t)
	tf := newTFCLI(t, c, &m.mu)
	tf.config(janeViewer)
	tf.apply()

	m.set(func() { m.only(t).Name = "Jane Smith" })
	out := tf.plan()
	wantOutput(t, out, noChanges, "Warning: User's name differs from Lucidity", `Set name = "Jane Smith" in the configuration.`)

	tf.config(strings.ReplaceAll(janeViewer, "Viewer", "Editor"))
	out = tf.apply()
	wantOutput(t, out, "User's name differs from Lucidity", "0 added, 1 changed, 0 destroyed")
	if u := m.only(t); u.RoleAssignments[0].Roles[0] != "Editor" || u.Name != "Jane Smith" {
		t.Fatalf("got %+v", u)
	}

	tf.config(strings.ReplaceAll(janeViewer, "Jane Doe", "Jane Smith"))
	rejectOutput(t, tf.plan(), "Warning")
	tf.apply()
	if m.sawCall(`PATCH /v1/users/` + m.only(t).UserID + ` {"name"`) {
		t.Fatalf("a name was sent: %v", m.calls)
	}
}

func TestUserCLI_UnexpectedAdminStopsThePlan(t *testing.T) {
	c, m := newMockUserServer(t)
	tf := newTFCLI(t, c, &m.mu)
	tf.config(janeViewer)
	tf.apply()
	m.set(func() { u := m.only(t); u.IsAccountAdmin, u.RoleAssignments = true, nil })

	wantOutput(t, tf.run(false, "plan"), "Error: Account admin can't be revoked", "Set is_account_admin = true and remove role_assignments, or delete the user")

	// Both ways out work.
	tf.config("")
	wantOutput(t, tf.plan(), "1 to destroy")
	tf.config(janeWith("email = \"jane@acme.com\"\nis_account_admin = true"))
	wantOutput(t, tf.plan(), noChanges)
}

func TestUserCLI_InvalidConfig(t *testing.T) {
	c, m := newMockUserServer(t)
	tf := newTFCLI(t, c, &m.mu)
	const one = `{ cloud_provider_account_id = "111111111111", role = "Viewer" }`
	for name, tc := range map[string]struct{ body, want string }{
		"no access":           {``, "A user needs a role on at least one cloud account"},
		"empty assignments":   {`role_assignments = []`, "A user needs a role on at least one cloud account"},
		"filter matches none": {`role_assignments = [for a in [] : { cloud_provider_account_id = a, role = "Viewer" }]`, "A user needs a role on at least one cloud account"},
		"admin with roles":    {"is_account_admin = true\nrole_assignments = [" + one + "]", "An account admin can't have roles"},
		"account twice":       {`role_assignments = [` + one + `, { cloud_provider_account_id = "111111111111", role = "Editor" }]`, "more than one entry for cloud account 111111111111"},
	} {
		t.Run(name, func(t *testing.T) {
			tf.config(janeWith("email = \"jane@acme.com\"\n" + tc.body))
			wantOutput(t, tf.run(false, "plan"), tc.want)
		})
	}

	// Lucidity refuses an invite without a name, so the plan does.
	for name, tc := range map[string]struct{ line, want string }{
		"no name":    {"", `The argument "name" is required`},
		"blank name": {`name = " "`, "must not be blank"},
	} {
		t.Run(name, func(t *testing.T) {
			tf.config(strings.ReplaceAll(janeViewer, `name             = "Jane Doe"`, tc.line))
			wantOutput(t, tf.run(false, "plan"), tc.want)
		})
	}

	// Only known after apply: checked then, before anything is invited.
	tf.config(`
resource "terraform_data" "accounts" {
  input = []
}
` + janeWith(`
  email            = "jane@acme.com"
  role_assignments = [for a in terraform_data.accounts.output : { cloud_provider_account_id = a, role = "Viewer" }]`))
	wantOutput(t, tf.run(false, "apply", "-auto-approve"), "A user needs a role on at least one cloud account")
	if m.sawCall("POST") {
		t.Fatalf("calls: %v", m.calls)
	}
}

// The documented way to give a user every active cloud account.
func TestUserCLI_EveryAccountFromAList(t *testing.T) {
	c, m := newMockUserServer(t)
	tf := newTFCLI(t, c, &m.mu)
	cfg := func(accounts string) string {
		return janeWith(`
  email            = "jane@acme.com"
  role_assignments = [for a in ` + accounts + ` : { cloud_provider_account_id = a, role = "Viewer" }]`)
	}
	tf.config(cfg(`["111111111111", "222222222222"]`))
	tf.apply()
	tf.config(cfg(`["222222222222", "333333333333", "111111111111"]`))
	wantOutput(t, tf.apply(), "0 added, 1 changed, 0 destroyed")
	if len(m.only(t).RoleAssignments) != 3 {
		t.Fatalf("got %+v", m.only(t))
	}
	wantOutput(t, tf.plan(), noChanges)
}

// The invite's answer was lost but the user exists: it's kept, with a
// warning, and the next applies never replace it.
func TestUserCLI_LostInviteResponseIsAdopted(t *testing.T) {
	for name, lose := range map[string]func(m *mockUserServer){
		"500":                func(m *mockUserServer) { m.inviteStatus = http.StatusInternalServerError },
		"connection dropped": func(m *mockUserServer) { m.inviteDrops = true },
	} {
		t.Run(name, func(t *testing.T) {
			c, m := newMockUserServer(t)
			lose(m)
			tf := newTFCLI(t, c, &m.mu)
			tf.config(janeViewer)
			out := tf.apply()
			wantOutput(t, out, "Warning: Lucidity user created despite an error", "1 added")
			rejectOutput(t, out, "differs from the configuration")
			wantOutput(t, tf.plan(), noChanges)
			if m.countCalls("POST /v1/users") != 1 || m.sawCall("DELETE") {
				t.Fatalf("calls: %v", m.calls)
			}
		})
	}
}

func TestUserCLI_AdoptedWithOtherRolesIsCorrectedInPlace(t *testing.T) {
	c, m := newMockUserServer(t)
	m.inviteStatus, m.inviteGrants = http.StatusInternalServerError, "Editor"
	tf := newTFCLI(t, c, &m.mu)
	tf.config(janeViewer)
	wantOutput(t, tf.apply(), "Its access in Lucidity differs from the configuration: run `terraform apply` again")
	wantOutput(t, tf.plan(), "0 to add, 1 to change, 0 to destroy")
	tf.apply()
	if got := m.only(t).RoleAssignments[0].Roles; len(got) != 1 || got[0] != "Viewer" || m.sawCall("DELETE") {
		t.Fatalf("got %v, calls %v", got, m.calls)
	}
}

// The outcome of the invite can't be confirmed: the error says so, and the
// next apply sorts it out without deleting or inviting twice.
func TestUserCLI_UncertainInvite(t *testing.T) {
	c, m := newMockUserServer(t)
	m.inviteStatus, m.listFails = http.StatusInternalServerError, true
	tf := newTFCLI(t, c, &m.mu)
	tf.config(janeViewer)
	out := tf.run(false, "apply", "-auto-approve")
	wantOutput(t, out, "It isn't certain whether the user was created")
	rejectOutput(t, out, "nothing was created")
	m.set(func() { m.inviteStatus, m.listFails = 0, false })
	wantOutput(t, tf.run(false, "apply", "-auto-approve"), "User already exists", "terraform import lucidity_user.<name> "+m.only(t).UserID)
	tf.run(true, "import", "lucidity_user.jane", m.only(t).UserID)
	wantOutput(t, tf.plan(), noChanges)

	// The API undid the create: the same apply simply works next time.
	c, m = newMockUserServer(t)
	m.inviteStatus, m.inviteUndone = http.StatusInternalServerError, true
	tf = newTFCLI(t, c, &m.mu)
	tf.config(janeViewer)
	wantOutput(t, tf.run(false, "apply", "-auto-approve"), "It isn't certain whether the user was created")
	m.set(func() { m.inviteStatus, m.inviteUndone = 0, false })
	wantOutput(t, tf.apply(), "1 added")
}

// Whatever fails around a create, Terraform must never delete or recreate
// the user: the email would be lost for good.
func TestUserCLI_FailuresNeverReplaceTheUser(t *testing.T) {
	c, m := newMockUserServer(t)
	m.noIDOnPost, m.listFails = true, true
	tf := newTFCLI(t, c, &m.mu)
	tf.config(janeViewer)
	wantOutput(t, tf.run(false, "apply", "-auto-approve"), "Lucidity returned no user ID", "terraform import lucidity_user.<name> jane@acme.com")
	m.set(func() { m.noIDOnPost, m.listFails = false, false })
	id := m.only(t).UserID
	tf.run(true, "import", "lucidity_user.jane", "jane@acme.com")

	tf.config(strings.ReplaceAll(janeViewer, "Viewer", "Editor"))
	m.set(func() { m.rejectPatch = true })
	wantOutput(t, tf.run(false, "apply", "-auto-approve"), "Unable to update the Lucidity user's roles")
	wantOutput(t, tf.plan(), "0 to add, 1 to change, 0 to destroy")
	m.set(func() { m.rejectPatch = false })
	tf.apply()
	wantOutput(t, tf.plan(), noChanges)
	if m.only(t).UserID != id || m.sawCall("DELETE") || m.countCalls("POST /v1/users") != 1 {
		t.Fatalf("calls: %v", m.calls)
	}
}

// Deactivated in the dashboard: a warning, but no change that always fails,
// even though the API no longer reports the roles.
func TestUserCLI_DeactivatedOutsideTerraform(t *testing.T) {
	c, m := newMockUserServer(t)
	tf := newTFCLI(t, c, &m.mu)
	tf.config(janeViewer)
	tf.apply()
	m.set(func() { u := m.only(t); u.Status, u.RoleAssignments = "INACTIVE", nil })

	rejectOutput(t, tf.plan(), "to change")
	wantOutput(t, tf.apply(), "Lucidity user is deactivated", "0 added, 0 changed, 0 destroyed")

	tf.config(strings.ReplaceAll(janeViewer, "Viewer", "Editor"))
	wantOutput(t, tf.run(false, "plan"), "Error: Lucidity user is deactivated", "Undo the change")

	m.set(func() { m.calls = nil })
	tf.config("")
	wantOutput(t, tf.apply(), "1 destroyed")
	if m.sawCall("PATCH") || len(m.users) != 0 {
		t.Fatalf("calls: %v", m.calls)
	}
}

func TestUserCLI_RemovedOutsideTerraform(t *testing.T) {
	c, m := newMockUserServer(t)
	tf := newTFCLI(t, c, &m.mu)
	tf.config(janeViewer)
	tf.apply()
	m.set(func() { m.users = map[string]*client.User{}; m.deleted["jane@acme.com"] = true })
	wantOutput(t, tf.plan(), "Lucidity user no longer found", "can't be invited again", "1 to add")
}

func TestUserCLI_ImportByIDAndEmail(t *testing.T) {
	for _, by := range []string{"id", "email"} {
		t.Run(by, func(t *testing.T) {
			c, m := newMockUserServer(t)
			u := m.add(&client.User{Email: "jane@acme.com", Name: "Jane Doe", Status: "ACTIVE",
				RoleAssignments: []client.RoleAssignment{{CloudProviderAccountID: "111111111111", Roles: []string{"Viewer"}}}})
			importID := u.UserID
			if by == "email" {
				importID = "JANE@acme.com"
			}
			tf := newTFCLI(t, c, &m.mu)
			tf.config(janeViewer)
			wantOutput(t, tf.run(false, "apply", "-auto-approve"), "User already exists", "terraform import lucidity_user.<name> "+u.UserID)
			rejectOutput(t, tf.run(true, "import", "lucidity_user.jane", importID), "Warning")
			wantOutput(t, tf.plan(), noChanges)
			if m.sawCall("POST") {
				t.Fatalf("calls: %v", m.calls)
			}
		})
	}
	c, m := newMockUserServer(t)
	m.add(&client.User{Email: "jane@acme.com", Status: "INACTIVE"})
	tf := newTFCLI(t, c, &m.mu)
	tf.config(janeViewer)
	wantOutput(t, tf.run(false, "import", "lucidity_user.jane", "nobody@acme.com"), "No user with email nobody@acme.com")
	wantOutput(t, tf.run(false, "apply", "-auto-approve"), "Email belongs to a deactivated user")
	tf.run(true, "import", "lucidity_user.jane", m.only(t).UserID)
	wantOutput(t, tf.run(true, "state", "show", "lucidity_user.jane"), "is_account_admin = false", `status = "INACTIVE"`)
}

func userType() tftypes.Object {
	return tftypes.Object{AttributeTypes: map[string]tftypes.Type{
		"id": tftypes.String, "email": tftypes.String, "name": tftypes.String, "is_account_admin": tftypes.Bool, "status": tftypes.String,
		"role_assignments": tftypes.Set{ElementType: tftypes.Object{AttributeTypes: map[string]tftypes.Type{
			"cloud_provider_account_id": tftypes.String, "role": tftypes.String,
		}}},
	}}
}

// deleteUser runs Delete for a user already on the mock.
func deleteUser(t *testing.T, c *client.Client, u *client.User) resource.DeleteResponse {
	t.Helper()
	defer func(d time.Duration) { userDeleteRetryDelay = d }(userDeleteRetryDelay)
	userDeleteRetryDelay = 0
	r := &userResource{client: c}
	raw := tftypes.NewValue(userType(), map[string]tftypes.Value{
		"id": strVal(u.UserID), "email": strVal(u.Email), "name": strVal(u.Name), "status": strVal("ACTIVE"),
		"is_account_admin": tftypes.NewValue(tftypes.Bool, true),
		"role_assignments": tftypes.NewValue(userType().AttributeTypes["role_assignments"], nil),
	})
	var resp resource.DeleteResponse
	r.Delete(context.Background(), resource.DeleteRequest{State: tfsdk.State{Raw: raw, Schema: schemaOf(t, r)}}, &resp)
	return resp
}

func TestUserDelete_Retries(t *testing.T) {
	// Still counted as active right after the deactivation.
	c, m := newMockUserServer(t)
	m.conflictDel = 1
	if resp := deleteUser(t, c, m.add(&client.User{Email: "jane@acme.com", Status: "ACTIVE"})); resp.Diagnostics.HasError() || len(m.users) != 0 {
		t.Fatalf("got %+v", resp.Diagnostics)
	}

	// Never deletable: gives up and says what's left to do.
	c, m = newMockUserServer(t)
	m.conflictDel = 100
	resp := deleteUser(t, c, m.add(&client.User{Email: "jane@acme.com", Status: "ACTIVE"}))
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "deactivated but not deleted") || m.countCalls("DELETE") != userDeleteRetries {
		t.Fatalf("got %+v / %v", resp.Diagnostics, m.calls)
	}

	// The deactivation worked but its answer was lost: the client's retry
	// is refused with a 400, and the delete carries on.
	c, m = newMockUserServer(t)
	m.patchStatus = http.StatusInternalServerError
	if resp := deleteUser(t, c, m.add(&client.User{Email: "jane@acme.com", Status: "ACTIVE"})); resp.Diagnostics.HasError() || len(m.users) != 0 || m.countCalls("PATCH") != 2 {
		t.Fatalf("got %+v / %v", resp.Diagnostics, m.calls)
	}
}

func TestUserCreate_403ExplainsAdminToken(t *testing.T) {
	c, m := newMockUserServer(t)
	m.inviteStatus, m.inviteUndone = http.StatusForbidden, true
	tf := newTFCLI(t, c, &m.mu)
	tf.config(janeViewer)
	wantOutput(t, tf.run(false, "apply", "-auto-approve"), "Unable to invite Lucidity user", "account admin's refresh token")
}

// Live: a non-admin can't even list users, roles or service accounts, or
// read a user. The plan fails, says whose token to use, and loses nothing.
func TestUserCLI_NonAdminTokenCanOnlyFail(t *testing.T) {
	c, m := newMockUserServer(t)
	tf := newTFCLI(t, c, &m.mu)
	tf.config(janeViewer)
	tf.apply()
	m.set(func() { m.notAdmin = true })
	const hint = "account admin's refresh token"
	wantOutput(t, tf.run(false, "plan"), "Unable to read Lucidity user", hint)
	wantOutput(t, tf.run(false, "destroy", "-auto-approve"), "Unable to read Lucidity user", hint)
	m.set(func() { m.notAdmin = false })
	wantOutput(t, tf.plan(), noChanges)

	m.set(func() { m.notAdmin = true })
	for ds, want := range map[string]string{
		"lucidity_users":            "Unable to list Lucidity users",
		"lucidity_roles":            "Unable to list Lucidity roles",
		"lucidity_service_accounts": "Unable to list Lucidity service accounts",
	} {
		tf.config(`data "` + ds + `" "x" {}`)
		wantOutput(t, tf.run(false, "plan", "-refresh=false"), want, hint)
	}
}

// Terraform re-validates at apply, so this is a backstop: Create and Update
// never send a user without access, whatever they're handed.
func TestUserWrites_RefuseNoAccess(t *testing.T) {
	c, m := newMockUserServer(t)
	r := &userResource{client: c}
	sch := schemaOf(t, r)
	raw := func(roles tftypes.Value) tftypes.Value {
		return tftypes.NewValue(userType(), map[string]tftypes.Value{
			"id": strVal("u-1"), "email": strVal("jane@acme.com"), "name": strVal(""), "status": strVal("ACTIVE"),
			"is_account_admin": tftypes.NewValue(tftypes.Bool, false), "role_assignments": roles,
		})
	}
	setType := userType().AttributeTypes["role_assignments"].(tftypes.Set)
	none := raw(tftypes.NewValue(setType, []tftypes.Value{}))
	viewer := raw(tftypes.NewValue(setType, []tftypes.Value{tftypes.NewValue(setType.ElementType, map[string]tftypes.Value{
		"cloud_provider_account_id": strVal("111111111111"), "role": strVal("Viewer"),
	})}))

	var created resource.CreateResponse
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: none, Schema: sch}}, &created)
	var updated resource.UpdateResponse
	r.Update(context.Background(), resource.UpdateRequest{Plan: tfsdk.Plan{Raw: none, Schema: sch}, State: tfsdk.State{Raw: viewer, Schema: sch}}, &updated)
	if !created.Diagnostics.HasError() || !updated.Diagnostics.HasError() || len(m.calls) != 0 {
		t.Fatalf("got %+v / %+v / %v", created.Diagnostics, updated.Diagnostics, m.calls)
	}
}
