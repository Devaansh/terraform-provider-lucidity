package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/Devaansh/terraform-provider-lucidity/internal/client"
)

// This file drives tenantResource's actual Create/Read/Update/Delete Go
// methods directly against a stateful local mock server — not a live
// Lucidity account, and not the tfprotov6 RPC layer (lucidity_dashboard_url
// is a closed set of real deployment URLs with no override, so a mock
// server can never be reached through the normal Configure() path; this
// bypasses Configure() and wires the client directly instead). It closes
// the gap the schema/validator RPC tests above don't: the actual business
// logic in Create/Read/Update/Delete — the ACTIVE/INACTIVE pre-check,
// CONFLICT message parsing, and the three-tier destroy safety — had zero
// direct test coverage before this file existed.

// mockTenant is one record in the fake Lucidity backend below.
type mockTenant struct {
	TenantID               string
	CloudProvider          string
	CloudProviderAccountID string
	DisplayName            string
	Status                 string
	AWSIAMRoleName         string
	AWSIAMPolicyName       string
	ExternalID             *string // nil = reported as JSON null by List
}

// mockLucidityServer is a minimal, stateful stand-in for the real Public
// Tenant API: enough of onboard/list/update/deboard to exercise every
// branch tenantResource's CRUD methods take, including CONFLICT variants.
type mockLucidityServer struct {
	mu      sync.Mutex
	tenants map[string]*mockTenant // keyed by cloudProviderAccountID

	// omitExternalID makes List leave the externalId key out entirely,
	// simulating an older backend.
	omitExternalID bool
	// onboardFault injects a failure into the onboard POST: "" = none;
	// "500-created" = create then answer 500; "500-created-other" = create
	// with someone else's display name / external ID, then answer 500;
	// "500-inactive" = create as INACTIVE then answer 500; "500-lost" =
	// answer 500 without creating; "500-permission-check" = the same, with
	// the message Lucidity sends when its check of the IAM role fails;
	// "409-elsewhere" = the account belongs to another Lucidity account, so
	// List never shows it; "drop-created" = create then close the connection
	// without a response.
	onboardFault string
	onboardCalls int
	getByIDCalls int
	// noGetByID answers 404 on GET /v1/tenants/{id}, as a host without
	// the route would.
	noGetByID  bool
	patchCalls []client.UpdateTenantRequest
}

func newMockLucidityServer(t *testing.T) (*httptest.Server, *mockLucidityServer) {
	t.Helper()
	m := &mockLucidityServer{tenants: map[string]*mockTenant{}}
	mux := http.NewServeMux()

	mux.HandleFunc("/v1/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "mock-access-token"})
	})

	mux.HandleFunc("/v1/tenants/aws/onboard", func(w http.ResponseWriter, r *http.Request) {
		var req client.OnboardTenantRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.CloudEntityInformation.CloudProvider != "" {
			t.Errorf("revamped onboard body must not carry cloudProvider (it's in the path), got %q", req.CloudEntityInformation.CloudProvider)
		}
		req.CloudEntityInformation.CloudProvider = "AWS"
		accountID := req.CloudEntityInformation.CloudProviderAccountID

		m.mu.Lock()
		defer m.mu.Unlock()
		if existing, ok := m.tenants[accountID]; ok {
			var msg string
			if existing.Status == client.TenantStatusActive {
				msg = "A tenant already exists for cloudProviderAccountId '" + accountID + "'."
			} else {
				msg = "An already deboarded tenant exists for cloudProviderAccountId '" + accountID + "'."
			}
			writeMockEnvelope(w, http.StatusConflict, false, nil, "CONFLICT", msg)
			return
		}
		m.onboardCalls++
		fault := m.onboardFault
		if fault == "500-lost" {
			writeMockEnvelope(w, http.StatusInternalServerError, false, nil, "INTERNAL_ERROR", "boom")
			return
		}
		if fault == "500-permission-check" {
			writeMockEnvelope(w, http.StatusInternalServerError, false, nil, "INTERNAL_ERROR", "Tenant PermissionCheck Failed")
			return
		}
		if fault == "409-elsewhere" {
			writeMockEnvelope(w, http.StatusConflict, false, nil, "CONFLICT", "A tenant already exists for cloudProviderAccountId '"+accountID+"'.")
			return
		}
		var extID *string
		if v := req.CloudEntityInformation.ExternalID; v != "" {
			extID = &v
		}
		if fault == "500-created-other" {
			other := "99999999-9999-4999-8999-999999999999"
			extID = &other
			req.DisplayName = "someone-elses-name"
		}
		t := &mockTenant{
			ExternalID:             extID,
			TenantID:               "mock_" + accountID,
			CloudProvider:          req.CloudEntityInformation.CloudProvider,
			CloudProviderAccountID: accountID,
			DisplayName:            req.DisplayName,
			Status:                 client.TenantStatusActive,
			AWSIAMRoleName:         req.CloudEntityInformation.AWSIAMRoleName,
			AWSIAMPolicyName:       req.CloudEntityInformation.AWSIAMPolicyName,
		}
		m.tenants[accountID] = t
		if fault == "500-inactive" {
			t.Status = client.TenantStatusInactive
		}
		switch fault {
		case "500-created", "500-created-other", "500-inactive":
			writeMockEnvelope(w, http.StatusInternalServerError, false, nil, "INTERNAL_ERROR", "boom")
			return
		case "drop-created":
			conn, _, _ := w.(http.Hijacker).Hijack()
			_ = conn.Close()
			return
		}
		writeMockEnvelope(w, http.StatusCreated, true, client.OnboardedTenant{
			TenantID:               t.TenantID,
			CloudProvider:          t.CloudProvider,
			CloudProviderAccountID: t.CloudProviderAccountID,
			DisplayName:            t.DisplayName,
			Status:                 t.Status,
			Products:               req.ProductList,
		}, "", "")
	})

	mux.HandleFunc("/v1/tenants", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		{
			items := make([]map[string]any, 0, len(m.tenants))
			for _, t := range m.tenants {
				item := map[string]any{
					"tenantId":               t.TenantID,
					"cloudProvider":          t.CloudProvider,
					"cloudProviderAccountId": t.CloudProviderAccountID,
					"cloudEntityName":        "mock-entity-" + t.CloudProviderAccountID,
					"displayName":            t.DisplayName,
					"status":                 t.Status,
				}
				if !m.omitExternalID {
					item["externalId"] = t.ExternalID // nil marshals to null
				}
				items = append(items, item)
			}
			writeMockEnvelope(w, http.StatusOK, true, map[string]any{
				"tenants": items,
				"meta":    map[string]any{"totalCount": len(items)},
			}, "", "")
		}
	})

	// GET /v1/tenants/{tenantId}: same fields as a list item; 404 when no
	// tenant has that ID.
	mux.HandleFunc("/v1/tenants/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/v1/tenants/")
		m.mu.Lock()
		defer m.mu.Unlock()
		m.getByIDCalls++
		if m.noGetByID {
			http.NotFound(w, r)
			return
		}
		for _, t := range m.tenants {
			if t.TenantID != id {
				continue
			}
			item := map[string]any{
				"tenantId":               t.TenantID,
				"cloudProvider":          t.CloudProvider,
				"cloudProviderAccountId": t.CloudProviderAccountID,
				"cloudEntityName":        "mock-entity-" + t.CloudProviderAccountID,
				"displayName":            t.DisplayName,
				"status":                 t.Status,
			}
			if !m.omitExternalID {
				item["externalId"] = t.ExternalID
			}
			writeMockEnvelope(w, http.StatusOK, true, item, "", "")
			return
		}
		writeMockEnvelope(w, http.StatusNotFound, false, nil, "NOT_FOUND", "Tenant not found.")
	})

	mux.HandleFunc("/v1/tenants/aws", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		switch r.Method {
		case http.MethodPatch:
			var req client.UpdateTenantRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			m.patchCalls = append(m.patchCalls, req)
			accountID := req.CloudEntityInformation.CloudProviderAccountID
			existing, ok := m.tenants[accountID]
			if !ok {
				writeMockEnvelope(w, http.StatusNotFound, false, nil, "NOT_FOUND", "No tenant exists for cloudProviderAccountId '"+accountID+"'.")
				return
			}
			if existing.Status != client.TenantStatusActive {
				writeMockEnvelope(w, http.StatusConflict, false, nil, "CONFLICT", "Tenant for cloudProviderAccountId '"+accountID+"' is not ACTIVE; cannot update.")
				return
			}
			if req.DisplayName != "" {
				existing.DisplayName = req.DisplayName
			}
			if v := req.CloudEntityInformation.ExternalID; v != "" {
				existing.ExternalID = &v
			}
			if req.CloudEntityInformation.AWSIAMRoleName != "" {
				existing.AWSIAMRoleName = req.CloudEntityInformation.AWSIAMRoleName
			}
			if req.CloudEntityInformation.AWSIAMPolicyName != "" {
				existing.AWSIAMPolicyName = req.CloudEntityInformation.AWSIAMPolicyName
			}
			writeMockEnvelope(w, http.StatusOK, true, client.UpdatedTenant{
				TenantID:               existing.TenantID,
				CloudProvider:          existing.CloudProvider,
				CloudProviderAccountID: existing.CloudProviderAccountID,
				DisplayName:            existing.DisplayName,
				Status:                 existing.Status,
			}, "", "")
		default:
			http.NotFound(w, r)
		}
	})

	mux.HandleFunc("/v1/tenants/aws/deboard", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			CloudProviderAccountID string `json:"cloudProviderAccountId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		accountID := req.CloudProviderAccountID

		m.mu.Lock()
		defer m.mu.Unlock()
		existing, ok := m.tenants[accountID]
		if !ok {
			writeMockEnvelope(w, http.StatusNotFound, false, nil, "NOT_FOUND", "No tenant exists for cloudProviderAccountId '"+accountID+"'; nothing to deboard.")
			return
		}
		status, msg := client.DeboardStatusDeBoarded, "cloudProviderAccountId '"+accountID+"' has been marked INACTIVE."
		if existing.Status != client.TenantStatusActive {
			status, msg = client.DeboardStatusAlreadyDeBoarded, "cloudProviderAccountId '"+accountID+"' is already deboarded."
		}
		existing.Status = client.TenantStatusInactive
		writeMockEnvelope(w, http.StatusOK, true, client.DeboardResult{
			CloudProviderAccountID: accountID,
			Status:                 status,
			Message:                msg,
		}, "", "")
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, m
}

func writeMockEnvelope(w http.ResponseWriter, status int, success bool, data any, errCode, errMsg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	env := map[string]any{"success": success, "requestId": "mock-request-id"}
	if data != nil {
		env["data"] = data
	} else {
		env["data"] = nil
	}
	if errCode != "" {
		env["error"] = map[string]string{"code": errCode, "message": errMsg}
	} else {
		env["error"] = nil
	}
	_ = json.NewEncoder(w).Encode(env)
}

// tenantSchema returns the resource's real schema, for building tfsdk.Plan/
// State values by hand in the tests below.
func tenantSchema(t *testing.T) schema.Schema {
	t.Helper()
	r := &tenantResource{}
	var resp resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &resp)
	return resp.Schema
}

// lifecycleValue builds a full object value for the resource, reusing the
// same field set as tenantFullValue (resource_tenant_test.go) so both files
// stay in sync with the schema automatically. Computed attributes are given
// concrete placeholder values rather than left unknown — Create/Update/Read
// never branch on their *incoming* value (they always overwrite them from
// the mock server's response), so this simplification doesn't change what's
// being tested, only how the fixture is built.
func lifecycleValue(overrides map[string]tftypes.Value, ceiOverrides map[string]tftypes.Value) tftypes.Value {
	return tenantFullValue(overrides, ceiOverrides)
}

// TestLifecycle_OnboardReadUpdateDestroySafety drives one AWS account
// through onboard -> no-op read -> update -> protected-destroy (blocked) ->
// forget-destroy (removed from state, stays ACTIVE) -> re-onboard (still
// ACTIVE, so CONFLICT) -> deboard -> re-onboard (INACTIVE, so CONFLICT).
func TestLifecycle_OnboardReadUpdateDestroySafety(t *testing.T) {
	srv, _ := newMockLucidityServer(t)
	c := client.NewClient(srv.URL, client.Credentials{RefreshToken: "test-token"}, client.WithHTTPClient(srv.Client()))
	r := &tenantResource{client: c}
	sch := tenantSchema(t)
	ctx := context.Background()
	objType := tenantConfigType()

	const accountID = "111111111111"
	baseCEI := map[string]tftypes.Value{
		"cloud_provider":            strVal("AWS"),
		"cloud_provider_account_id": strVal(accountID),
	}

	// --- Create ---
	createPlan := lifecycleValue(map[string]tftypes.Value{
		"lucidity_dashboard_display_name": strVal("lifecycle-test"),
	}, baseCEI)
	var createResp resource.CreateResponse
	createResp.State = tfsdk.State{Schema: sch}
	r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Raw: createPlan, Schema: sch}}, &createResp)
	if createResp.Diagnostics.HasError() {
		t.Fatalf("Create: %+v", createResp.Diagnostics)
	}
	var state tenantResourceModel
	createResp.State.Get(ctx, &state)
	if state.Status.ValueString() != client.TenantStatusActive {
		t.Fatalf("got status %q after create, want ACTIVE", state.Status.ValueString())
	}
	if state.TenantID.IsNull() || state.TenantID.ValueString() == "" {
		t.Fatal("expected tenant_id to be populated after create")
	}

	// --- Read (no-op) ---
	var readResp resource.ReadResponse
	readResp.State = tfsdk.State{Schema: sch}
	r.Read(ctx, resource.ReadRequest{State: tfsdk.State{Raw: createResp.State.Raw, Schema: sch}}, &readResp)
	if readResp.Diagnostics.HasError() {
		t.Fatalf("Read: %+v", readResp.Diagnostics)
	}
	var afterRead tenantResourceModel
	readResp.State.Get(ctx, &afterRead)
	if afterRead.Status.ValueString() != client.TenantStatusActive {
		t.Fatalf("got status %q after no-op read, want ACTIVE", afterRead.Status.ValueString())
	}

	// --- Update: display name ---
	updatePlan := lifecycleValue(map[string]tftypes.Value{
		"lucidity_dashboard_display_name": strVal("lifecycle-test-renamed"),
	}, baseCEI)
	var updateResp resource.UpdateResponse
	updateResp.State = tfsdk.State{Schema: sch}
	r.Update(ctx, resource.UpdateRequest{
		Plan:  tfsdk.Plan{Raw: updatePlan, Schema: sch},
		State: tfsdk.State{Raw: createResp.State.Raw, Schema: sch},
	}, &updateResp)
	if updateResp.Diagnostics.HasError() {
		t.Fatalf("Update (display name): %+v", updateResp.Diagnostics)
	}
	var afterUpdate tenantResourceModel
	updateResp.State.Get(ctx, &afterUpdate)
	if afterUpdate.DisplayName.ValueString() != "lifecycle-test-renamed" {
		t.Fatalf("got display name %q after update, want lifecycle-test-renamed", afterUpdate.DisplayName.ValueString())
	}

	// --- Destroy blocked by account_delete_protection=true (schema default) ---
	protectedState := lifecycleValue(map[string]tftypes.Value{
		"lucidity_dashboard_display_name":              strVal("lifecycle-test-renamed"),
		"lucidity_dashboard_account_delete_protection": boolVal(true),
	}, baseCEI)
	var blockedResp resource.DeleteResponse
	blockedResp.State = tfsdk.State{Schema: sch}
	r.Delete(ctx, resource.DeleteRequest{State: tfsdk.State{Raw: protectedState, Schema: sch}}, &blockedResp)
	if !blockedResp.Diagnostics.HasError() {
		t.Fatal("expected Delete to be blocked by account_delete_protection, got no error")
	}
	if got, _ := client.FindTenant(mustList(t, c, ctx), "AWS", accountID); got.Status != client.TenantStatusActive {
		t.Fatalf("tenant should be untouched (still ACTIVE) after a blocked destroy, got status %q", got.Status)
	}

	// --- Destroy with protection off, forget (default behavior) ---
	forgetState := lifecycleValue(map[string]tftypes.Value{
		"lucidity_dashboard_display_name":              strVal("lifecycle-test-renamed"),
		"lucidity_dashboard_account_delete_protection": boolVal(false),
		"lucidity_account_destroy_behavior":            strVal("forget"),
	}, baseCEI)
	var forgetResp resource.DeleteResponse
	forgetResp.State = tfsdk.State{Schema: sch}
	r.Delete(ctx, resource.DeleteRequest{State: tfsdk.State{Raw: forgetState, Schema: sch}}, &forgetResp)
	if forgetResp.Diagnostics.HasError() {
		t.Fatalf("Delete (forget): %+v", forgetResp.Diagnostics)
	}
	if got, ok := client.FindTenant(mustList(t, c, ctx), "AWS", accountID); !ok || got.Status != client.TenantStatusActive {
		t.Fatalf("forget-destroy should leave the tenant ACTIVE on the backend, got found=%v status=%q", ok, got.Status)
	}

	// --- Re-onboard while still ACTIVE -> CONFLICT (active variant) ---
	var reCreateResp resource.CreateResponse
	reCreateResp.State = tfsdk.State{Schema: sch}
	r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Raw: createPlan, Schema: sch}}, &reCreateResp)
	if !reCreateResp.Diagnostics.HasError() {
		t.Fatal("expected re-onboarding a still-ACTIVE account to fail via the pre-check, got no error")
	}

	// --- Deboard for real ---
	deboardState := lifecycleValue(map[string]tftypes.Value{
		"lucidity_dashboard_display_name":              strVal("lifecycle-test-renamed"),
		"lucidity_dashboard_account_delete_protection": boolVal(false),
		"lucidity_account_destroy_behavior":            strVal("deboard"),
	}, baseCEI)
	var deboardResp resource.DeleteResponse
	deboardResp.State = tfsdk.State{Schema: sch}
	r.Delete(ctx, resource.DeleteRequest{State: tfsdk.State{Raw: deboardState, Schema: sch}}, &deboardResp)
	if deboardResp.Diagnostics.HasError() {
		t.Fatalf("Delete (deboard): %+v", deboardResp.Diagnostics)
	}
	if got, ok := client.FindTenant(mustList(t, c, ctx), "AWS", accountID); !ok || got.Status != client.TenantStatusInactive {
		t.Fatalf("expected the tenant to be INACTIVE after a real deboard, got found=%v status=%q", ok, got.Status)
	}

	// --- Re-onboard after deboard -> CONFLICT (inactive variant) ---
	var reCreateResp2 resource.CreateResponse
	reCreateResp2.State = tfsdk.State{Schema: sch}
	r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Raw: createPlan, Schema: sch}}, &reCreateResp2)
	if !reCreateResp2.Diagnostics.HasError() {
		t.Fatal("expected re-onboarding a deboarded (INACTIVE) account to fail via the pre-check, got no error")
	}

	_ = objType
}

func mustList(t *testing.T, c *client.Client, ctx context.Context) []client.TenantListItem {
	t.Helper()
	tenants, err := c.ListTenants(ctx)
	if err != nil {
		t.Fatalf("ListTenants: %v", err)
	}
	return tenants
}

// TestLifecycle_ReadDetectsOutOfBandDeboard confirms Read() — not just
// Delete() — correctly surfaces a tenant that went INACTIVE some other way
// (e.g. deboarded directly via the API, outside Terraform entirely): kept
// in state with its real status, plus an error diagnostic, per the
// resource's INACTIVE handling design.
func TestLifecycle_ReadDetectsOutOfBandDeboard(t *testing.T) {
	srv, mock := newMockLucidityServer(t)
	c := client.NewClient(srv.URL, client.Credentials{RefreshToken: "test-token"}, client.WithHTTPClient(srv.Client()))
	r := &tenantResource{client: c}
	sch := tenantSchema(t)
	ctx := context.Background()

	const accountID = "222222222222"
	baseCEI := map[string]tftypes.Value{
		"cloud_provider":            strVal("AWS"),
		"cloud_provider_account_id": strVal(accountID),
	}
	plan := lifecycleValue(map[string]tftypes.Value{"lucidity_dashboard_display_name": strVal("drift-test")}, baseCEI)

	var createResp resource.CreateResponse
	createResp.State = tfsdk.State{Schema: sch}
	r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Raw: plan, Schema: sch}}, &createResp)
	if createResp.Diagnostics.HasError() {
		t.Fatalf("Create: %+v", createResp.Diagnostics)
	}

	// Simulate an out-of-band deboard: mutate the backend directly, bypassing
	// this provider entirely (no Delete() call happens here).
	mock.mu.Lock()
	mock.tenants[accountID].Status = client.TenantStatusInactive
	mock.mu.Unlock()

	var readResp resource.ReadResponse
	readResp.State = tfsdk.State{Schema: sch}
	r.Read(ctx, resource.ReadRequest{State: tfsdk.State{Raw: createResp.State.Raw, Schema: sch}}, &readResp)
	if !readResp.Diagnostics.HasError() {
		t.Fatal("expected an error diagnostic for a tenant that went INACTIVE out-of-band, got none")
	}
	if readResp.State.Raw.IsNull() {
		t.Fatal("expected the resource to stay in state (not removed) for an INACTIVE tenant")
	}
	var afterRead tenantResourceModel
	readResp.State.Get(ctx, &afterRead)
	if afterRead.Status.ValueString() != client.TenantStatusInactive {
		t.Fatalf("got status %q, want INACTIVE", afterRead.Status.ValueString())
	}
}

// TestLifecycle_ReadRemovesTenantThatNoLongerExists confirms Read() removes
// the resource from state (rather than erroring) when the backend has no
// matching tenant at all.
func TestLifecycle_ReadRemovesTenantThatNoLongerExists(t *testing.T) {
	srv, mock := newMockLucidityServer(t)
	c := client.NewClient(srv.URL, client.Credentials{RefreshToken: "test-token"}, client.WithHTTPClient(srv.Client()))
	r := &tenantResource{client: c}
	sch := tenantSchema(t)
	ctx := context.Background()

	const accountID = "333333333333"
	baseCEI := map[string]tftypes.Value{
		"cloud_provider":            strVal("AWS"),
		"cloud_provider_account_id": strVal(accountID),
	}
	plan := lifecycleValue(map[string]tftypes.Value{"lucidity_dashboard_display_name": strVal("vanished-test")}, baseCEI)

	var createResp resource.CreateResponse
	createResp.State = tfsdk.State{Schema: sch}
	r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Raw: plan, Schema: sch}}, &createResp)
	if createResp.Diagnostics.HasError() {
		t.Fatalf("Create: %+v", createResp.Diagnostics)
	}

	mock.mu.Lock()
	delete(mock.tenants, accountID)
	mock.mu.Unlock()

	var readResp resource.ReadResponse
	readResp.State = tfsdk.State{Schema: sch}
	r.Read(ctx, resource.ReadRequest{State: tfsdk.State{Raw: createResp.State.Raw, Schema: sch}}, &readResp)
	if readResp.Diagnostics.HasError() {
		t.Fatalf("expected only a warning for a vanished tenant, got error diagnostics: %+v", readResp.Diagnostics)
	}
	if !readResp.State.Raw.IsNull() {
		t.Fatal("expected the resource to be removed from state when the backend has no matching tenant")
	}
}

// TestLifecycle_OnboardCloudAccountValidationFailure confirms the 401
// distinguishing logic (client.go's cloudAccountValidationError) surfaces
// correctly all the way up through Create()'s own error handling, rather
// than being masked behind AuthError's generic message.
func TestLifecycle_OnboardCloudAccountValidationFailure(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "mock-access-token"})
	})
	mux.HandleFunc("/v1/tenants/aws/onboard", func(w http.ResponseWriter, r *http.Request) {
		writeMockEnvelope(w, http.StatusUnauthorized, false, nil, "UNAUTHORIZED", "Authentication failed: the cloud account could not be validated.")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := client.NewClient(srv.URL, client.Credentials{RefreshToken: "test-token"}, client.WithHTTPClient(srv.Client()))
	r := &tenantResource{client: c}
	sch := tenantSchema(t)
	ctx := context.Background()

	// This account has no prior state, and ListTenants (hit by Create's
	// pre-check) isn't stubbed here — point Create straight at the failing
	// onboard call by using a mux that 404s list, which surfaces as a
	// generic list error instead. To isolate the onboard-error path
	// specifically, stub list to return an empty result.
	mux.HandleFunc("/v1/tenants", func(w http.ResponseWriter, r *http.Request) {
		writeMockEnvelope(w, http.StatusOK, true, map[string]any{"tenants": []client.TenantListItem{}, "meta": map[string]any{"totalCount": 0}}, "", "")
	})

	plan := lifecycleValue(map[string]tftypes.Value{"lucidity_dashboard_display_name": strVal("validation-fail-test")}, map[string]tftypes.Value{
		"cloud_provider":            strVal("AWS"),
		"cloud_provider_account_id": strVal("444444444444"),
	})
	var createResp resource.CreateResponse
	createResp.State = tfsdk.State{Schema: sch}
	r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Raw: plan, Schema: sch}}, &createResp)
	if !createResp.Diagnostics.HasError() {
		t.Fatal("expected an error diagnostic for a cloud-account-validation failure, got none")
	}
	found := false
	for _, d := range createResp.Diagnostics {
		if d.Summary() == "Cloud account could not be validated" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected the distinct 'Cloud account could not be validated' diagnostic, got: %+v", createResp.Diagnostics)
	}
}

// TestLifecycle_ImportState confirms the import-ID parsing logic directly:
// well-formed IDs populate cloud_provider/cloud_provider_account_id and
// force account_delete_protection=true; malformed ones error clearly.
func TestLifecycle_ImportState(t *testing.T) {
	sch := tenantSchema(t)
	ctx := context.Background()
	r := &tenantResource{}

	t.Run("well-formed", func(t *testing.T) {
		resp := &resource.ImportStateResponse{State: tfsdk.State{Schema: sch, Raw: tftypes.NewValue(sch.Type().TerraformType(ctx), nil)}}
		r.ImportState(ctx, resource.ImportStateRequest{ID: "AWS/123456789012"}, resp)
		if resp.Diagnostics.HasError() {
			t.Fatalf("unexpected error diagnostics: %+v", resp.Diagnostics)
		}
		var model tenantResourceModel
		resp.State.Get(ctx, &model)
		if model.CloudEntityInformation.CloudProvider.ValueString() != "AWS" {
			t.Fatalf("got cloud_provider %q, want AWS", model.CloudEntityInformation.CloudProvider.ValueString())
		}
		if model.CloudEntityInformation.CloudProviderAccountID.ValueString() != "123456789012" {
			t.Fatalf("got cloud_provider_account_id %q, want 123456789012", model.CloudEntityInformation.CloudProviderAccountID.ValueString())
		}
		if !model.AccountDeleteProtection.ValueBool() {
			t.Fatal("expected account_delete_protection to be forced true on import")
		}
	})

	t.Run("malformed", func(t *testing.T) {
		resp := &resource.ImportStateResponse{State: tfsdk.State{Schema: sch, Raw: tftypes.NewValue(sch.Type().TerraformType(ctx), nil)}}
		r.ImportState(ctx, resource.ImportStateRequest{ID: "not-a-valid-id"}, resp)
		if !resp.Diagnostics.HasError() {
			t.Fatal("expected an error diagnostic for a malformed import ID, got none")
		}
	})

	// v0.1.x compatibility: Azure/GCP tenants enter Terraform by import.
	t.Run("AZURE", func(t *testing.T) {
		resp := &resource.ImportStateResponse{State: tfsdk.State{Schema: sch, Raw: tftypes.NewValue(sch.Type().TerraformType(ctx), nil)}}
		r.ImportState(ctx, resource.ImportStateRequest{ID: "AZURE/sub-1"}, resp)
		if resp.Diagnostics.HasError() {
			t.Fatalf("an AZURE import ID must be accepted, got %+v", resp.Diagnostics)
		}
		var cp types.String
		resp.Diagnostics.Append(resp.State.GetAttribute(ctx, path.Root("cloud_entity_information").AtName("cloud_provider"), &cp)...)
		if cp.ValueString() != "AZURE" {
			t.Fatalf("cloud_provider = %q, want AZURE", cp.ValueString())
		}
	})

	t.Run("unknown cloud", func(t *testing.T) {
		resp := &resource.ImportStateResponse{State: tfsdk.State{Schema: sch, Raw: tftypes.NewValue(sch.Type().TerraformType(ctx), nil)}}
		r.ImportState(ctx, resource.ImportStateRequest{ID: "OCI/x"}, resp)
		if !resp.Diagnostics.HasError() {
			t.Fatal("expected an error diagnostic for an unknown cloud in the import ID, got none")
		}
	})
}

// --- external ID read/update + import ------------------------------------

const (
	extIDA = "8f14e45f-ceea-4331-9f5e-111111111111" // matches tenantFullValue's default
	extIDB = "00000000-0000-4000-8000-000000000000"
)

func ptr(s string) *string { return &s }

// fastPolling shrinks refreshFromList's retry window so the not-found /
// stale paths finish instantly.
func fastPolling(t *testing.T) {
	t.Helper()
	oldN, oldD := refreshFromListRetries, refreshFromListDelay
	refreshFromListRetries, refreshFromListDelay = 3, time.Millisecond
	t.Cleanup(func() { refreshFromListRetries, refreshFromListDelay = oldN, oldD })
}

func newLifecycleResource(t *testing.T) (*tenantResource, *mockLucidityServer, *client.Client) {
	t.Helper()
	srv, mock := newMockLucidityServer(t)
	c := client.NewClient(srv.URL, client.Credentials{RefreshToken: "test-token"}, client.WithHTTPClient(srv.Client()))
	return &tenantResource{client: c}, mock, c
}

func runRead(t *testing.T, r *tenantResource, prior tftypes.Value) (*resource.ReadResponse, tenantResourceModel) {
	t.Helper()
	sch := tenantSchema(t)
	ctx := context.Background()
	resp := &resource.ReadResponse{State: tfsdk.State{Schema: sch}}
	r.Read(ctx, resource.ReadRequest{State: tfsdk.State{Raw: prior, Schema: sch}}, resp)
	var m tenantResourceModel
	if !resp.State.Raw.IsNull() {
		resp.State.Get(ctx, &m)
	}
	return resp, m
}

// TestLifecycle_ImportThenReadRecoversExternalID is the headline behavior:
// import seeds only provider/account, and the very next Read pulls the
// external ID from List.
func TestLifecycle_ImportThenReadRecoversExternalID(t *testing.T) {
	r, mock, _ := newLifecycleResource(t)
	sch := tenantSchema(t)
	ctx := context.Background()
	mock.tenants["555555555555"] = &mockTenant{
		TenantID: "t5", CloudProvider: "AWS", CloudProviderAccountID: "555555555555",
		DisplayName: "imported", Status: client.TenantStatusActive, ExternalID: ptr(extIDA),
	}

	imp := &resource.ImportStateResponse{State: tfsdk.State{Schema: sch, Raw: tftypes.NewValue(sch.Type().TerraformType(ctx), nil)}}
	r.ImportState(ctx, resource.ImportStateRequest{ID: "AWS/555555555555"}, imp)
	if imp.Diagnostics.HasError() {
		t.Fatalf("ImportState: %+v", imp.Diagnostics)
	}

	readResp, m := runRead(t, r, imp.State.Raw)
	if readResp.Diagnostics.HasError() {
		t.Fatalf("Read after import: %+v", readResp.Diagnostics)
	}
	if got := m.CloudEntityInformation.ExternalID.ValueString(); got != extIDA {
		t.Fatalf("import must recover aws_iam_external_id from List, got %q", got)
	}
	if m.DisplayName.ValueString() != "imported" || m.Status.ValueString() != client.TenantStatusActive {
		t.Fatalf("unexpected imported state: %+v", m)
	}
	if !m.AccountDeleteProtection.ValueBool() {
		t.Fatal("imported resource must keep delete protection on")
	}
}

func TestLifecycle_ReadExternalIDDriftAndBackcompat(t *testing.T) {
	const acct = "123456789012"
	prior := func() tftypes.Value {
		return lifecycleValue(nil, map[string]tftypes.Value{"cloud_provider_account_id": strVal(acct)})
	}
	seed := func(mock *mockLucidityServer, ext *string) {
		// TenantID matches the fixture's tenant_id, as it always does for real
		// (tenant_id comes from Lucidity), so Read's get-by-ID finds it.
		mock.tenants[acct] = &mockTenant{TenantID: "acme_123456789012", CloudProvider: "AWS", CloudProviderAccountID: acct,
			DisplayName: "non-prod", Status: client.TenantStatusActive, ExternalID: ext}
	}

	t.Run("remote differs: drift surfaces in state", func(t *testing.T) {
		r, mock, _ := newLifecycleResource(t)
		seed(mock, ptr(extIDB))
		_, m := runRead(t, r, prior())
		if got := m.CloudEntityInformation.ExternalID.ValueString(); got != extIDB {
			t.Fatalf("want drifted remote value %q in state, got %q", extIDB, got)
		}
	})
	t.Run("remote differs only by case: keep configured casing", func(t *testing.T) {
		r, mock, _ := newLifecycleResource(t)
		seed(mock, ptr(strings.ToUpper(extIDA)))
		_, m := runRead(t, r, prior())
		if got := m.CloudEntityInformation.ExternalID.ValueString(); got != extIDA {
			t.Fatalf("case-only difference must not be reported as drift, got %q", got)
		}
	})
	t.Run("remote null: state untouched", func(t *testing.T) {
		r, mock, _ := newLifecycleResource(t)
		seed(mock, nil)
		_, m := runRead(t, r, prior())
		if got := m.CloudEntityInformation.ExternalID.ValueString(); got != extIDA {
			t.Fatalf("null remote externalId must not wipe state, got %q", got)
		}
	})
	t.Run("older backend omits the key: state untouched", func(t *testing.T) {
		r, mock, _ := newLifecycleResource(t)
		mock.omitExternalID = true
		seed(mock, nil)
		_, m := runRead(t, r, prior())
		if got := m.CloudEntityInformation.ExternalID.ValueString(); got != extIDA {
			t.Fatalf("absent externalId key must not wipe state, got %q", got)
		}
	})
}

func runUpdate(t *testing.T, r *tenantResource, prior, plan tftypes.Value) (*resource.UpdateResponse, tenantResourceModel) {
	t.Helper()
	sch := tenantSchema(t)
	ctx := context.Background()
	resp := &resource.UpdateResponse{State: tfsdk.State{Schema: sch}}
	r.Update(ctx, resource.UpdateRequest{
		Plan:  tfsdk.Plan{Raw: plan, Schema: sch},
		State: tfsdk.State{Raw: prior, Schema: sch},
	}, resp)
	var m tenantResourceModel
	if !resp.Diagnostics.HasError() {
		resp.State.Get(ctx, &m)
	}
	return resp, m
}

func TestLifecycle_UpdateRotatesExternalIDInPlace(t *testing.T) {
	fastPolling(t)
	r, mock, _ := newLifecycleResource(t)
	const acct = "123456789012"
	mock.tenants[acct] = &mockTenant{TenantID: "t", CloudProvider: "AWS", CloudProviderAccountID: acct,
		DisplayName: "non-prod", Status: client.TenantStatusActive, ExternalID: ptr(extIDA)}
	cei := map[string]tftypes.Value{"cloud_provider_account_id": strVal(acct)}
	prior := lifecycleValue(nil, cei)
	plan := lifecycleValue(nil, map[string]tftypes.Value{"cloud_provider_account_id": strVal(acct), "aws_iam_external_id": strVal(extIDB)})

	resp, m := runUpdate(t, r, prior, plan)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Update: %+v", resp.Diagnostics)
	}
	if len(mock.patchCalls) != 1 || mock.patchCalls[0].CloudEntityInformation.ExternalID != extIDB {
		t.Fatalf("expected exactly one PATCH carrying the new external ID, got %+v", mock.patchCalls)
	}
	if *mock.tenants[acct].ExternalID != extIDB || m.CloudEntityInformation.ExternalID.ValueString() != extIDB {
		t.Fatalf("remote and state must both hold the new external ID: remote=%v state=%q", *mock.tenants[acct].ExternalID, m.CloudEntityInformation.ExternalID.ValueString())
	}
}

// A display-name-only update must not send the external ID, and must not be
// held up by a tenant whose remote externalId is null (onboarded before
// Lucidity stored it).
func TestLifecycle_UpdateDisplayNameDoesNotTouchExternalID(t *testing.T) {
	fastPolling(t)
	r, mock, _ := newLifecycleResource(t)
	const acct = "123456789012"
	mock.tenants[acct] = &mockTenant{TenantID: "t", CloudProvider: "AWS", CloudProviderAccountID: acct,
		DisplayName: "non-prod", Status: client.TenantStatusActive, ExternalID: nil}
	cei := map[string]tftypes.Value{"cloud_provider_account_id": strVal(acct)}
	prior := lifecycleValue(nil, cei)
	plan := lifecycleValue(map[string]tftypes.Value{"lucidity_dashboard_display_name": strVal("renamed")}, cei)

	resp, _ := runUpdate(t, r, prior, plan)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Update: %+v", resp.Diagnostics)
	}
	if len(mock.patchCalls) != 1 || mock.patchCalls[0].CloudEntityInformation.ExternalID != "" {
		t.Fatalf("PATCH must carry only the display name, got %+v", mock.patchCalls)
	}
}

func TestLifecycle_ImportedTenantWithNullRemoteExternalIDIsBackfilledByUpdate(t *testing.T) {
	fastPolling(t)
	r, mock, _ := newLifecycleResource(t)
	const acct = "123456789012"
	mock.tenants[acct] = &mockTenant{TenantID: "t", CloudProvider: "AWS", CloudProviderAccountID: acct,
		DisplayName: "non-prod", Status: client.TenantStatusActive, ExternalID: nil}
	cei := map[string]tftypes.Value{"cloud_provider_account_id": strVal(acct)}
	// State right after import + Read against a null remote: no external ID.
	imported := lifecycleValue(nil, map[string]tftypes.Value{"cloud_provider_account_id": strVal(acct), "aws_iam_external_id": tftypes.NewValue(tftypes.String, nil)})
	plan := lifecycleValue(nil, cei)

	resp, _ := runUpdate(t, r, imported, plan)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Update: %+v", resp.Diagnostics)
	}
	if mock.tenants[acct].ExternalID == nil || *mock.tenants[acct].ExternalID != extIDA {
		t.Fatalf("update should have written the configured external ID to Lucidity, remote=%v", mock.tenants[acct].ExternalID)
	}
}

func TestHandleUpdateError_Ambiguous401(t *testing.T) {
	var d diag.Diagnostics
	handleUpdateError(&d, client.AuthError{}, "123456789012", true)
	if len(d) != 1 || d[0].Summary() != "Lucidity rejected the update (401)" {
		t.Fatalf("expected the 401 checklist diagnostic, got %+v", d)
	}
	for _, want := range []string{"refresh token", "does not exist", "trust policy", "sts:ExternalId", "permissions boundary", "propagated"} {
		if !strings.Contains(d[0].Detail(), want) {
			t.Errorf("401 checklist missing %q: %s", want, d[0].Detail())
		}
	}
	var d2 diag.Diagnostics
	handleUpdateError(&d2, client.AuthError{}, "123456789012", false)
	if len(d2) != 1 || d2[0].Summary() != "Unable to update Lucidity tenant" {
		t.Fatalf("a 401 on a display-name-only update stays a plain auth error, got %+v", d2)
	}
}

// --- onboard 5xx / timeout: re-list instead of retry ---------------------

func onboardPlan(accountID string) tftypes.Value {
	return lifecycleValue(map[string]tftypes.Value{"lucidity_dashboard_display_name": strVal("onboard-fault")},
		map[string]tftypes.Value{"cloud_provider_account_id": strVal(accountID)})
}

func runCreate(t *testing.T, r *tenantResource, plan tftypes.Value) (*resource.CreateResponse, tenantResourceModel) {
	t.Helper()
	sch := tenantSchema(t)
	resp := &resource.CreateResponse{State: tfsdk.State{Schema: sch}}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: plan, Schema: sch}}, resp)
	var m tenantResourceModel
	if !resp.State.Raw.IsNull() {
		resp.State.Get(context.Background(), &m)
	}
	return resp, m
}

func hasDiag(d diag.Diagnostics, summary string) bool {
	for _, x := range d {
		if x.Summary() == summary {
			return true
		}
	}
	return false
}

func TestLifecycle_OnboardUnknownOutcome_AdoptsActiveTenant(t *testing.T) {
	for _, fault := range []string{"500-created", "drop-created"} {
		t.Run(fault, func(t *testing.T) {
			fastPolling(t)
			r, mock, _ := newLifecycleResource(t)
			mock.onboardFault = fault

			resp, m := runCreate(t, r, onboardPlan("666666666666"))
			if resp.Diagnostics.HasError() {
				t.Fatalf("Create should adopt the tenant, got: %+v", resp.Diagnostics)
			}
			if mock.onboardCalls != 1 {
				t.Fatalf("the onboard POST must not be re-sent, got %d calls", mock.onboardCalls)
			}
			if !hasDiag(resp.Diagnostics, "Onboard call failed but the tenant exists — adopted and synced") {
				t.Fatalf("expected the adoption warning, got: %+v", resp.Diagnostics)
			}
			if m.Status.ValueString() != client.TenantStatusActive || m.TenantID.ValueString() != "mock_666666666666" {
				t.Fatalf("state must reflect the adopted tenant, got %+v", m)
			}
			if len(mock.patchCalls) != 0 {
				t.Fatalf("nothing differed, so no sync PATCH expected, got %+v", mock.patchCalls)
			}
		})
	}
}

func TestLifecycle_OnboardUnknownOutcome_SyncsMismatchedFields(t *testing.T) {
	fastPolling(t)
	r, mock, _ := newLifecycleResource(t)
	mock.onboardFault = "500-created-other"

	resp, m := runCreate(t, r, onboardPlan("777777777777"))
	if resp.Diagnostics.HasError() {
		t.Fatalf("Create: %+v", resp.Diagnostics)
	}
	if len(mock.patchCalls) != 1 {
		t.Fatalf("expected exactly one sync PATCH, got %+v", mock.patchCalls)
	}
	p := mock.patchCalls[0]
	if p.DisplayName != "onboard-fault" || p.CloudEntityInformation.ExternalID != extIDA {
		t.Fatalf("sync PATCH must carry the configured display name and external ID, got %+v", p)
	}
	got := mock.tenants["777777777777"]
	if got.DisplayName != "onboard-fault" || *got.ExternalID != extIDA {
		t.Fatalf("remote not brought in line with config: %+v", got)
	}
	if m.DisplayName.ValueString() != "onboard-fault" || m.CloudEntityInformation.ExternalID.ValueString() != extIDA {
		t.Fatalf("state must hold config values, got %+v", m)
	}
}

func TestLifecycle_OnboardUnknownOutcome_InactiveIsAnError(t *testing.T) {
	fastPolling(t)
	r, mock, _ := newLifecycleResource(t)
	mock.onboardFault = "500-inactive"

	resp, _ := runCreate(t, r, onboardPlan("888888888888"))
	if !hasDiag(resp.Diagnostics, "Account already exists and is in inactive state") {
		t.Fatalf("expected the inactive-account error, got: %+v", resp.Diagnostics)
	}
	if !resp.State.Raw.IsNull() {
		t.Fatal("no state may be saved for an INACTIVE tenant")
	}
	for _, d := range resp.Diagnostics {
		if strings.Contains(d.Detail(), "support@lucidity.cloud") {
			return
		}
	}
	t.Fatal("error must tell the user to contact support@lucidity.cloud")
}

func TestLifecycle_OnboardUnknownOutcome_NotFoundRecommendsActions(t *testing.T) {
	fastPolling(t)
	r, mock, _ := newLifecycleResource(t)
	mock.onboardFault = "500-lost"

	resp, _ := runCreate(t, r, onboardPlan("999999999999"))
	if !hasDiag(resp.Diagnostics, "Onboard outcome unknown: tenant not found after re-listing") {
		t.Fatalf("expected the outcome-unknown error, got: %+v", resp.Diagnostics)
	}
	if mock.onboardCalls != 1 {
		t.Fatalf("the POST must never be auto-retried, got %d calls", mock.onboardCalls)
	}
	detail := resp.Diagnostics[len(resp.Diagnostics)-1].Detail()
	for _, want := range []string{"Recommended actions", "terraform import", "support@lucidity.cloud", "requestId=mock-request-id"} {
		if !strings.Contains(detail, want) {
			t.Errorf("diagnostic missing %q: %s", want, detail)
		}
	}
	if !resp.State.Raw.IsNull() {
		t.Fatal("no state may be saved when the tenant was not found")
	}
}

// Lucidity answers 500 "Tenant PermissionCheck Failed" when it can't assume
// the role or the role lacks permissions. Nothing is created, so Create
// fails at once instead of re-listing for minutes.
func TestLifecycle_OnboardPermissionCheckFailedIsDefinite(t *testing.T) {
	r, mock, _ := newLifecycleResource(t)
	mock.onboardFault = "500-permission-check"

	start := time.Now() // no fastPolling: polling would take minutes
	resp, _ := runCreate(t, r, onboardPlan("121212121212"))
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("Create took %s: it must not poll List", took)
	}
	if !hasDiag(resp.Diagnostics, "Lucidity's check of the IAM role failed") {
		t.Fatalf("expected the role-check error, got: %+v", resp.Diagnostics)
	}
	detail := resp.Diagnostics[0].Detail()
	for _, want := range []string{"No tenant was created", "aws_iam_external_id", "aws_iam_role_name", "permissions", "requestId=mock-request-id"} {
		if !strings.Contains(detail, want) {
			t.Errorf("diagnostic missing %q: %s", want, detail)
		}
	}
	if mock.onboardCalls != 1 || !resp.State.Raw.IsNull() {
		t.Fatalf("want one onboard call and no state, got %d calls", mock.onboardCalls)
	}
}

// A 409 for an account this Lucidity account doesn't list: it is linked to
// another Lucidity account, where import can't reach it.
func TestLifecycle_OnboardConflictElsewhere(t *testing.T) {
	r, mock, _ := newLifecycleResource(t)
	mock.onboardFault = "409-elsewhere"

	resp, _ := runCreate(t, r, onboardPlan("131313131313"))
	if !hasDiag(resp.Diagnostics, "Tenant already exists") {
		t.Fatalf("expected the conflict error, got: %+v", resp.Diagnostics)
	}
	detail := resp.Diagnostics[0].Detail()
	for _, want := range []string{"another Lucidity account", "Two resources", "terraform import", "requestId=mock-request-id"} {
		if !strings.Contains(detail, want) {
			t.Errorf("diagnostic missing %q: %s", want, detail)
		}
	}
}

// An update Lucidity re-validates against AWS answers a bare 500 when it
// can't assume the role; a rename has no such cause.
func TestHandleUpdateError_500OnRoleChange(t *testing.T) {
	err := &client.APIError{HTTPStatus: 500, Code: "INTERNAL_ERROR", Message: "Internal Server Error", RequestID: "r-1"}
	var d diag.Diagnostics
	handleUpdateError(&d, err, "123456789012", true)
	if len(d) != 1 || !strings.Contains(d[0].Detail(), "trust policy") || !strings.Contains(d[0].Detail(), "apply` again") || !strings.Contains(d[0].Detail(), "r-1") {
		t.Fatalf("expected the role hint and requestId, got %+v", d)
	}
	var d2 diag.Diagnostics
	handleUpdateError(&d2, err, "123456789012", false)
	if len(d2) != 1 || strings.Contains(d2[0].Detail(), "trust policy") {
		t.Fatalf("a rename must not get the role hint, got %+v", d2)
	}
}

func TestLifecycle_ActiveDuplicateErrorPointsAtImport(t *testing.T) {
	r, mock, _ := newLifecycleResource(t)
	mock.tenants["211125699795"] = &mockTenant{TenantID: "t", CloudProvider: "AWS", CloudProviderAccountID: "211125699795",
		DisplayName: "x", Status: client.TenantStatusActive}

	resp, _ := runCreate(t, r, onboardPlan("211125699795"))
	if !hasDiag(resp.Diagnostics, "Tenant already exists") {
		t.Fatalf("expected the duplicate error, got: %+v", resp.Diagnostics)
	}
	if !strings.Contains(resp.Diagnostics[0].Detail(), "terraform import lucidity_tenant.<name> AWS/211125699795") {
		t.Fatalf("duplicate error should give the import command, got: %s", resp.Diagnostics[0].Detail())
	}
}

// The revamped onboard reports missing IAM permissions as a 400
// INVALID_REQUEST; it should become an actionable error.
func TestLifecycle_OnboardMissingCloudPermissions(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "mock-access-token"})
	})
	mux.HandleFunc("/v1/tenants", func(w http.ResponseWriter, r *http.Request) {
		writeMockEnvelope(w, http.StatusOK, true, map[string]any{"tenants": []client.TenantListItem{}, "meta": map[string]any{"totalCount": 0}}, "", "")
	})
	mux.HandleFunc("/v1/tenants/aws/onboard", func(w http.ResponseWriter, r *http.Request) {
		writeMockEnvelope(w, http.StatusBadRequest, false, nil, "INVALID_REQUEST", "Onboard failed due to missing cloud permissions: ec2:DescribeVolumes")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	r := &tenantResource{client: client.NewClient(srv.URL, client.Credentials{RefreshToken: "test-token"}, client.WithHTTPClient(srv.Client()))}
	sch := tenantSchema(t)
	plan := lifecycleValue(map[string]tftypes.Value{"lucidity_dashboard_display_name": strVal("perm-test")}, map[string]tftypes.Value{
		"cloud_provider":            strVal("AWS"),
		"cloud_provider_account_id": strVal("555555555555"),
	})
	var resp resource.CreateResponse
	resp.State = tfsdk.State{Schema: sch}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: plan, Schema: sch}}, &resp)
	if !resp.Diagnostics.HasError() || resp.Diagnostics.Errors()[0].Summary() != "IAM role is missing permissions Lucidity needs" ||
		!strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "ec2:DescribeVolumes") {
		t.Fatalf("expected the missing-permissions error naming the permission, got: %+v", resp.Diagnostics)
	}
}

// Read uses GET /v1/tenants/{tenantId} when state has a tenant_id. A 404
// there removes the resource from state only when the list agrees.
func TestLifecycle_ReadUsesGetByID(t *testing.T) {
	r, mock, _ := newLifecycleResource(t)
	mock.tenants["123456789012"] = &mockTenant{TenantID: "acme_123456789012", CloudProvider: "AWS", CloudProviderAccountID: "123456789012",
		DisplayName: "by-id", Status: client.TenantStatusActive}
	prior := lifecycleValue(nil, map[string]tftypes.Value{"cloud_provider_account_id": strVal("123456789012")})

	_, m := runRead(t, r, prior)
	if mock.getByIDCalls != 1 || m.DisplayName.ValueString() != "by-id" {
		t.Fatalf("got %d get-by-ID calls and display name %q; want 1 call and by-id", mock.getByIDCalls, m.DisplayName.ValueString())
	}

	delete(mock.tenants, "123456789012")
	readResp, _ := runRead(t, r, prior)
	if readResp.Diagnostics.HasError() || !readResp.State.Raw.IsNull() {
		t.Fatalf("a 404 from get-by-ID must remove the resource from state, got %+v", readResp.Diagnostics)
	}
}

// If a deployment answers 404 for get-by-ID while the tenant exists, Read must keep the tenant (found via the list),
// never drop it from state.
func TestLifecycle_ReadKeepsTenantWhenGetByIDRouteMissing(t *testing.T) {
	r, mock, _ := newLifecycleResource(t)
	mock.noGetByID = true
	mock.tenants["123456789012"] = &mockTenant{TenantID: "acme_123456789012", CloudProvider: "AWS", CloudProviderAccountID: "123456789012",
		DisplayName: "from-list", Status: client.TenantStatusActive}
	prior := lifecycleValue(nil, map[string]tftypes.Value{"cloud_provider_account_id": strVal("123456789012")})

	readResp, m := runRead(t, r, prior)
	if readResp.Diagnostics.HasError() || readResp.State.Raw.IsNull() || m.DisplayName.ValueString() != "from-list" {
		t.Fatalf("tenant must be kept and read from the list, got display name %q, diags %+v", m.DisplayName.ValueString(), readResp.Diagnostics)
	}
}
