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
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/Devaansh/terraform-provider-lucidity/internal/client"
)

// mockUserServer is a stateful stand-in for the Users API, following the
// User Lifecycle doc: PATCH rules, deactivate-before-delete, and a deleted
// email never invitable again. Role names come back capitalised.
type mockUserServer struct {
	mu          sync.Mutex
	users       map[string]*client.User
	deleted     map[string]bool // emails, lower-cased
	accounts    []string        // cloud accounts top-level roles expand to
	next        int
	calls       []string
	failCreate  int  // status returned after a successful create (0 = none)
	conflictDel int  // DELETEs answered 409 even when inactive
	noIDOnPost  bool // POST response without userId
}

func newMockUserServer(t *testing.T) (*client.Client, *mockUserServer) {
	t.Helper()
	m := &mockUserServer{users: map[string]*client.User{}, deleted: map[string]bool{}, accounts: []string{"111111111111", "222222222222"}}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "mock-access-token"})
	})
	mux.HandleFunc("/v1/users", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		body := m.record(r)
		switch r.Method {
		case http.MethodGet:
			q := strings.ToLower(r.URL.Query().Get("email"))
			list := []client.User{}
			for _, u := range m.users {
				if strings.Contains(strings.ToLower(u.Email), q) {
					list = append(list, *u)
				}
			}
			writeMockEnvelope(w, http.StatusOK, true, map[string]any{"users": list, "meta": map[string]any{"totalCount": len(list), "pagination": map[string]any{"totalPage": 1}}}, "", "")
		case http.MethodPost:
			var in client.UserInvite
			_ = json.Unmarshal(body, &in)
			if m.deleted[strings.ToLower(in.Email)] {
				writeMockEnvelope(w, http.StatusConflict, false, nil, "CONFLICT", "User already exists")
				return
			}
			for _, u := range m.users {
				if strings.EqualFold(u.Email, in.Email) {
					writeMockEnvelope(w, http.StatusConflict, false, nil, "CONFLICT", "User already exists")
					return
				}
			}
			m.next++
			u := &client.User{UserID: fmt.Sprintf("00000000-0000-4000-8000-%012d", m.next), Email: in.Email, Name: in.Name, Status: "ACTIVE", IsAccountAdmin: in.IsAccountAdmin}
			m.setRoles(u, in.Roles, in.RoleAssignments)
			m.users[u.UserID] = u
			if m.failCreate != 0 {
				writeMockEnvelope(w, m.failCreate, false, nil, "INTERNAL_ERROR", "boom")
				return
			}
			out := *u
			if m.noIDOnPost {
				out.UserID = ""
			}
			writeMockEnvelope(w, http.StatusCreated, true, out, "", "")
		}
	})
	mux.HandleFunc("/v1/users/", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		body := m.record(r)
		u, ok := m.users[strings.TrimPrefix(r.URL.Path, "/v1/users/")]
		if !ok {
			writeMockEnvelope(w, http.StatusNotFound, false, nil, "NOT_FOUND", "User not found")
			return
		}
		switch r.Method {
		case http.MethodGet:
			writeMockEnvelope(w, http.StatusOK, true, u, "", "")
		case http.MethodPatch:
			var raw map[string]json.RawMessage
			_ = json.Unmarshal(body, &raw)
			var p struct {
				Roles           []string
				RoleAssignments *[]client.RoleAssignment
				IsAccountAdmin  *bool
				Status          string
			}
			_ = json.Unmarshal(body, &p)
			bad := func(msg string) { writeMockEnvelope(w, http.StatusBadRequest, false, nil, "INVALID_REQUEST", msg) }
			switch {
			case u.Status != "ACTIVE":
				bad("User is deactivated and cannot be changed")
			case raw["name"] != nil || raw["userId"] != nil:
				bad("userId and name cannot be changed")
			case p.IsAccountAdmin != nil && !*p.IsAccountAdmin:
				bad("isAccountAdmin: false is not allowed")
			case p.Roles != nil && p.RoleAssignments != nil:
				bad("Send roles or roleAssignments, not both")
			case p.Status != "" && len(raw) > 1:
				bad("status must be sent on its own")
			default:
				if p.Status != "" {
					u.Status = p.Status
				}
				if p.IsAccountAdmin != nil {
					u.IsAccountAdmin = true
					u.RoleAssignments = nil
				}
				if p.Roles != nil || p.RoleAssignments != nil {
					var ra []client.RoleAssignment
					if p.RoleAssignments != nil {
						ra = *p.RoleAssignments
					}
					m.setRoles(u, p.Roles, ra)
				}
				writeMockEnvelope(w, http.StatusOK, true, u, "", "")
			}
		case http.MethodDelete:
			if u.Status == "ACTIVE" || m.conflictDel > 0 {
				if m.conflictDel > 0 {
					m.conflictDel--
				}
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

func (m *mockUserServer) setRoles(u *client.User, top []string, per []client.RoleAssignment) {
	u.RoleAssignments = nil
	canon := func(rs []string) []string {
		out := make([]string, len(rs))
		for i, r := range rs {
			out[i] = canonicalRole(r)
		}
		return out
	}
	if top != nil {
		for _, a := range m.accounts {
			u.RoleAssignments = append(u.RoleAssignments, client.RoleAssignment{CloudProviderAccountID: a, DisplayName: "acct " + a, Roles: canon(top)})
		}
		return
	}
	for _, a := range per {
		u.RoleAssignments = append(u.RoleAssignments, client.RoleAssignment{CloudProviderAccountID: a.CloudProviderAccountID, DisplayName: "acct", Roles: canon(a.Roles)})
	}
}

func (m *mockUserServer) record(r *http.Request) []byte {
	var raw json.RawMessage
	_ = json.NewDecoder(r.Body).Decode(&raw)
	m.calls = append(m.calls, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+string(raw)))
	return raw
}

func (m *mockUserServer) sawCall(prefix string) bool {
	for _, c := range m.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

var userAssignmentObjType = tftypes.Object{AttributeTypes: map[string]tftypes.Type{
	"cloud_provider_account_id": tftypes.String, "roles": saRolesType,
}}
var userAssignmentsType = tftypes.Set{ElementType: userAssignmentObjType}

func userType() tftypes.Object {
	return tftypes.Object{AttributeTypes: map[string]tftypes.Type{
		"id": tftypes.String, "email": tftypes.String, "name": tftypes.String, "roles": saRolesType,
		"role_assignments": userAssignmentsType, "is_account_admin": tftypes.Bool, "status": tftypes.String,
	}}
}

func rolesVal(roles ...string) tftypes.Value {
	if roles == nil {
		return tftypes.NewValue(saRolesType, nil)
	}
	vals := []tftypes.Value{}
	for _, r := range roles {
		vals = append(vals, strVal(r))
	}
	return tftypes.NewValue(saRolesType, vals)
}

func assignmentsVal(a map[string][]string) tftypes.Value {
	if a == nil {
		return tftypes.NewValue(userAssignmentsType, nil)
	}
	vals := []tftypes.Value{}
	for acct, roles := range a {
		vals = append(vals, tftypes.NewValue(userAssignmentObjType, map[string]tftypes.Value{
			"cloud_provider_account_id": strVal(acct), "roles": rolesVal(roles...),
		}))
	}
	return tftypes.NewValue(userAssignmentsType, vals)
}

func userValue(overrides map[string]tftypes.Value) tftypes.Value {
	unknown := tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	v := map[string]tftypes.Value{
		"id": unknown, "email": strVal("jane@acme.com"), "name": strVal("Jane Doe"), "roles": rolesVal(),
		"role_assignments": assignmentsVal(nil), "is_account_admin": tftypes.NewValue(tftypes.Bool, false), "status": unknown,
	}
	for k, o := range overrides {
		v[k] = o
	}
	return tftypes.NewValue(userType(), v)
}

func createUser(t *testing.T, r *userResource, plan tftypes.Value) resource.CreateResponse {
	t.Helper()
	sch := schemaOf(t, r)
	var resp resource.CreateResponse
	resp.State = tfsdk.State{Schema: sch}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: plan, Schema: sch}}, &resp)
	return resp
}

func readUser(t *testing.T, r *userResource, st tfsdk.State) resource.ReadResponse {
	t.Helper()
	var resp resource.ReadResponse
	resp.State = st
	r.Read(context.Background(), resource.ReadRequest{State: st}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read: %+v", resp.Diagnostics)
	}
	return resp
}

func updateUser(t *testing.T, r *userResource, prior tfsdk.State, plan tftypes.Value) resource.UpdateResponse {
	t.Helper()
	sch := schemaOf(t, r)
	var resp resource.UpdateResponse
	resp.State = tfsdk.State{Schema: sch}
	r.Update(context.Background(), resource.UpdateRequest{Plan: tfsdk.Plan{Raw: plan, Schema: sch}, State: prior}, &resp)
	return resp
}

func userState(t *testing.T, st tfsdk.State) userResourceModel {
	t.Helper()
	var m userResourceModel
	if d := st.Get(context.Background(), &m); d.HasError() {
		t.Fatalf("state: %+v", d)
	}
	return m
}

func TestUserLifecycle(t *testing.T) {
	c, m := newMockUserServer(t)
	r := &userResource{client: c}
	ctx := context.Background()

	// Invite with per-account roles in lower case.
	created := createUser(t, r, userValue(map[string]tftypes.Value{
		"role_assignments": assignmentsVal(map[string][]string{"111111111111": {"viewer"}}),
	}))
	if created.Diagnostics.HasError() {
		t.Fatalf("Create: %+v", created.Diagnostics)
	}
	st := userState(t, created.State)
	id := st.ID.ValueString()
	if id == "" || st.Status.ValueString() != "ACTIVE" ||
		!m.sawCall(`POST /v1/users {"email":"jane@acme.com","name":"Jane Doe","roleAssignments":[{"cloudProviderAccountId":"111111111111","roles":["viewer"]}]}`) {
		t.Fatalf("Create state %+v / calls %v", st, m.calls)
	}

	// Read: "Viewer" back from the API keeps the configured "viewer".
	read := readUser(t, r, created.State)
	if rs := userState(t, read.State); !rs.RoleAssignments.Equal(st.RoleAssignments) {
		t.Fatalf("case-only difference must not show as drift: %v vs %v", rs.RoleAssignments, st.RoleAssignments)
	}

	// Switch to top-level roles: one PATCH with roles.
	m.calls = nil
	topPlan := userValue(map[string]tftypes.Value{"id": strVal(id), "status": strVal("ACTIVE"), "roles": rolesVal("Editor")})
	updated := updateUser(t, r, read.State, topPlan)
	if updated.Diagnostics.HasError() || len(m.calls) != 1 || m.calls[0] != `PATCH /v1/users/`+id+` {"roles":["Editor"]}` {
		t.Fatalf("Update to roles: %+v / calls %v", updated.Diagnostics, m.calls)
	}

	// Read: every account has exactly Editor, so the roles form is kept.
	read = readUser(t, r, updated.State)
	rs := userState(t, read.State)
	if rs.Roles.IsNull() || !rs.RoleAssignments.IsNull() {
		t.Fatalf("uniform per-account roles must read back as roles: %+v", rs)
	}

	// Drift: one account changed in the dashboard. The real assignments
	// show, so the plan re-sends the configured roles.
	m.users[id].RoleAssignments[1].Roles = []string{"Viewer"}
	drift := userState(t, readUser(t, r, read.State).State)
	if !drift.Roles.IsNull() || len(drift.RoleAssignments.Elements()) != 2 {
		t.Fatalf("expected drift to surface as role_assignments, got %+v", drift)
	}

	// Remove every role: an explicit empty roleAssignments.
	m.calls = nil
	none := updateUser(t, r, read.State, userValue(map[string]tftypes.Value{"id": strVal(id), "status": strVal("ACTIVE")}))
	if none.Diagnostics.HasError() || !m.sawCall(`PATCH /v1/users/`+id+` {"roleAssignments":[]}`) || len(m.users[id].RoleAssignments) != 0 {
		t.Fatalf("remove roles: %+v / calls %v", none.Diagnostics, m.calls)
	}

	// Promote to admin.
	m.calls = nil
	admin := updateUser(t, r, none.State, userValue(map[string]tftypes.Value{"id": strVal(id), "status": strVal("ACTIVE"), "is_account_admin": tftypes.NewValue(tftypes.Bool, true)}))
	if admin.Diagnostics.HasError() || !m.users[id].IsAccountAdmin || len(m.calls) != 1 || m.calls[0] != `PATCH /v1/users/`+id+` {"isAccountAdmin":true}` {
		t.Fatalf("promote: %+v / calls %v", admin.Diagnostics, m.calls)
	}
	if as := userState(t, readUser(t, r, admin.State).State); !as.IsAccountAdmin.ValueBool() || !as.RoleAssignments.IsNull() {
		t.Fatalf("admin read: %+v", as)
	}

	// Delete: deactivate on its own, then delete. The email is blocked after.
	m.calls = nil
	var del resource.DeleteResponse
	r.Delete(ctx, resource.DeleteRequest{State: admin.State}, &del)
	if del.Diagnostics.HasError() || len(m.users) != 0 || !m.sawCall(`PATCH /v1/users/`+id+` {"status":"INACTIVE"}`) || !m.sawCall("DELETE /v1/users/"+id) {
		t.Fatalf("Delete: %+v / calls %v", del.Diagnostics, m.calls)
	}
	gone := readUser(t, r, admin.State)
	if !gone.State.Raw.IsNull() || len(gone.Diagnostics.Warnings()) != 1 || !strings.Contains(gone.Diagnostics.Warnings()[0].Detail(), "can't be invited again") {
		t.Fatalf("expected removal with a re-invite warning, got %+v", gone.Diagnostics)
	}
	again := createUser(t, r, userValue(nil))
	if !again.Diagnostics.HasError() || !strings.Contains(again.Diagnostics.Errors()[0].Detail(), "never lets a deleted email be invited again") {
		t.Fatalf("re-inviting a deleted email must explain the API's 409, got %+v", again.Diagnostics)
	}
}

func TestUserCreate_ExistingEmail(t *testing.T) {
	c, m := newMockUserServer(t)
	m.users["u-9"] = &client.User{UserID: "u-9", Email: "Jane@Acme.com", Status: "ACTIVE"}
	resp := createUser(t, &userResource{client: c}, userValue(nil))
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "terraform import lucidity_user.<name> u-9") || m.sawCall("POST") {
		t.Fatalf("expected an import hint and no POST, got %+v / %v", resp.Diagnostics, m.calls)
	}

	m.users["u-9"].Status = "INACTIVE"
	resp = createUser(t, &userResource{client: c}, userValue(nil))
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "can't invite it again") {
		t.Fatalf("expected the deactivated-email error, got %+v", resp.Diagnostics)
	}
}

func TestUserCreate_5xxButCreatedIsAdopted(t *testing.T) {
	c, m := newMockUserServer(t)
	m.failCreate = http.StatusInternalServerError
	resp := createUser(t, &userResource{client: c}, userValue(map[string]tftypes.Value{"name": tftypes.NewValue(tftypes.String, tftypes.UnknownValue)}))
	st := userState(t, resp.State)
	if resp.Diagnostics.HasError() || len(resp.Diagnostics.Warnings()) != 1 || st.ID.ValueString() == "" || strings.Count(strings.Join(m.calls, "\n"), "POST") != 1 {
		t.Fatalf("expected adoption after one POST, got %+v / %+v / %v", resp.Diagnostics, st, m.calls)
	}
}

func TestUserCreate_NoIDOnPostIsLookedUp(t *testing.T) {
	c, m := newMockUserServer(t)
	m.noIDOnPost = true
	resp := createUser(t, &userResource{client: c}, userValue(nil))
	if resp.Diagnostics.HasError() || userState(t, resp.State).ID.ValueString() == "" {
		t.Fatalf("expected the ID from a lookup, got %+v", resp.Diagnostics)
	}
}

func TestUserDeactivatedOutsideTerraform(t *testing.T) {
	c, m := newMockUserServer(t)
	r := &userResource{client: c}
	created := createUser(t, r, userValue(nil))
	id := userState(t, created.State).ID.ValueString()
	m.users[id].Status = "INACTIVE"

	read := readUser(t, r, created.State)
	if userState(t, read.State).Status.ValueString() != "INACTIVE" || len(read.Diagnostics.Warnings()) != 1 {
		t.Fatalf("expected INACTIVE with a warning, got %+v", read.Diagnostics)
	}
	up := updateUser(t, r, read.State, userValue(map[string]tftypes.Value{"id": strVal(id), "status": strVal("INACTIVE"), "roles": rolesVal("Viewer")}))
	if !up.Diagnostics.HasError() || !strings.Contains(up.Diagnostics.Errors()[0].Detail(), "deactivated") {
		t.Fatalf("expected an update on a deactivated user to fail clearly, got %+v", up.Diagnostics)
	}

	// Destroy skips the deactivate step and deletes.
	m.calls = nil
	var del resource.DeleteResponse
	r.Delete(context.Background(), resource.DeleteRequest{State: read.State}, &del)
	if del.Diagnostics.HasError() || m.sawCall("PATCH") || len(m.users) != 0 {
		t.Fatalf("Delete of an inactive user: %+v / %v", del.Diagnostics, m.calls)
	}
}

func TestUserDelete_RetriesConflict(t *testing.T) {
	c, m := newMockUserServer(t)
	r := &userResource{client: c}
	defer func(d time.Duration) { userDeleteRetryDelay = d }(userDeleteRetryDelay)
	userDeleteRetryDelay = 0
	created := createUser(t, r, userValue(nil))
	m.conflictDel = 1
	var del resource.DeleteResponse
	r.Delete(context.Background(), resource.DeleteRequest{State: created.State}, &del)
	if del.Diagnostics.HasError() || len(m.users) != 0 {
		t.Fatalf("expected a retried delete to succeed, got %+v", del.Diagnostics)
	}
}

func TestUserImport(t *testing.T) {
	c, m := newMockUserServer(t)
	r := &userResource{client: c}
	m.users["174d829a-e7ec-11f1-90cb-fe5fdbfbd2c9"] = &client.User{UserID: "174d829a-e7ec-11f1-90cb-fe5fdbfbd2c9", Email: "jane@acme.com", Name: "Jane Doe", Status: "ACTIVE",
		RoleAssignments: []client.RoleAssignment{{CloudProviderAccountID: "111111111111", Roles: []string{"Viewer"}}}}
	sch := schemaOf(t, r)
	for _, importID := range []string{"174d829a-e7ec-11f1-90cb-fe5fdbfbd2c9", "JANE@acme.com"} {
		resp := resource.ImportStateResponse{State: tfsdk.State{Schema: sch, Raw: tftypes.NewValue(userType(), nil)}}
		r.ImportState(context.Background(), resource.ImportStateRequest{ID: importID}, &resp)
		if resp.Diagnostics.HasError() {
			t.Fatalf("import %q: %+v", importID, resp.Diagnostics)
		}
		st := userState(t, readUser(t, r, resp.State).State)
		if st.ID.ValueString() != "174d829a-e7ec-11f1-90cb-fe5fdbfbd2c9" || st.Email.ValueString() != "jane@acme.com" || st.Name.ValueString() != "Jane Doe" || len(st.RoleAssignments.Elements()) != 1 {
			t.Fatalf("import %q read: %+v", importID, st)
		}
	}
	resp := resource.ImportStateResponse{State: tfsdk.State{Schema: sch, Raw: tftypes.NewValue(userType(), nil)}}
	r.ImportState(context.Background(), resource.ImportStateRequest{ID: "nobody@acme.com"}, &resp)
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected an error for an unknown email")
	}
}

// planUser drives PlanResourceChange through the provider server.
func planUser(t *testing.T, prior, cfg tftypes.Value) *tfprotov6.PlanResourceChangeResponse {
	t.Helper()
	srv := newTestProviderServer(t)
	priorDV, err := tfprotov6.NewDynamicValue(userType(), prior)
	if err != nil {
		t.Fatal(err)
	}
	cfgDV, err := tfprotov6.NewDynamicValue(userType(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := srv.PlanResourceChange(context.Background(), &tfprotov6.PlanResourceChangeRequest{
		TypeName: "lucidity_user", PriorState: &priorDV, ProposedNewState: &cfgDV, Config: &cfgDV,
	})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestUserRPC_PlanRules(t *testing.T) {
	prior := userValue(map[string]tftypes.Value{"id": strVal("u-1"), "status": strVal("ACTIVE")})

	// Name change: plan-time error.
	resp := planUser(t, prior, userValue(map[string]tftypes.Value{"id": strVal("u-1"), "status": strVal("ACTIVE"), "name": strVal("Janet Doe")}))
	if !hasErrorDiagnostic(resp.Diagnostics) {
		t.Fatal("expected a plan error for a name change")
	}

	// Admin revoke: plan-time error.
	adminPrior := userValue(map[string]tftypes.Value{"id": strVal("u-1"), "status": strVal("ACTIVE"), "is_account_admin": tftypes.NewValue(tftypes.Bool, true)})
	resp = planUser(t, adminPrior, userValue(map[string]tftypes.Value{"id": strVal("u-1"), "status": strVal("ACTIVE"), "is_account_admin": tftypes.NewValue(tftypes.Bool, false)}))
	if !hasErrorDiagnostic(resp.Diagnostics) {
		t.Fatal("expected a plan error for revoking admin")
	}

	// Email case-only change: no replace. A real change: replace.
	resp = planUser(t, prior, userValue(map[string]tftypes.Value{"id": strVal("u-1"), "status": strVal("ACTIVE"), "email": strVal("Jane@Acme.com")}))
	if hasErrorDiagnostic(resp.Diagnostics) || len(resp.RequiresReplace) != 0 {
		t.Fatalf("case-only email change must not replace: %+v / %+v", resp.Diagnostics, resp.RequiresReplace)
	}
	resp = planUser(t, prior, userValue(map[string]tftypes.Value{"id": strVal("u-1"), "status": strVal("ACTIVE"), "email": strVal("janet@acme.com")}))
	if !requiresReplaceOf(resp, "email") {
		t.Fatalf("a new email must replace: %+v", resp.RequiresReplace)
	}
}

func TestUserRPC_ValidateConfig(t *testing.T) {
	srv := newTestProviderServer(t)
	validate := func(cfg tftypes.Value) []*tfprotov6.Diagnostic {
		dv, err := tfprotov6.NewDynamicValue(userType(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := srv.ValidateResourceConfig(context.Background(), &tfprotov6.ValidateResourceConfigRequest{TypeName: "lucidity_user", Config: &dv})
		if err != nil {
			t.Fatal(err)
		}
		return resp.Diagnostics
	}
	null := tftypes.NewValue(tftypes.String, nil)
	base := map[string]tftypes.Value{"id": null, "status": null}
	with := func(extra map[string]tftypes.Value) tftypes.Value {
		v := map[string]tftypes.Value{}
		for k, o := range base {
			v[k] = o
		}
		for k, o := range extra {
			v[k] = o
		}
		return userValue(v)
	}
	if d := validate(with(map[string]tftypes.Value{"roles": rolesVal("Viewer")})); hasErrorDiagnostic(d) {
		t.Fatalf("roles alone must be valid: %+v", d)
	}
	if d := validate(with(map[string]tftypes.Value{"roles": rolesVal("Viewer"), "role_assignments": assignmentsVal(map[string][]string{"111111111111": {"Viewer"}})})); !hasErrorDiagnostic(d) {
		t.Fatal("roles and role_assignments together must be rejected")
	}
	if d := validate(with(map[string]tftypes.Value{"roles": rolesVal("Viewer"), "is_account_admin": tftypes.NewValue(tftypes.Bool, true)})); !hasErrorDiagnostic(d) {
		t.Fatal("roles on an admin must be rejected")
	}
	if d := validate(with(map[string]tftypes.Value{"name": null})); hasErrorDiagnostic(d) {
		t.Fatalf("name is optional: %+v", d)
	}
}
