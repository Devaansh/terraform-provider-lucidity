package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/Devaansh/terraform-provider-lucidity/internal/client"
)

// mockPolicyServer is a stateful stand-in for the Scaling Policies API: PUT
// replaces the whole policy, an unset maxBufferSizeGiB becomes 250, and the
// Default policy (id 0) can be read but not changed.
type mockPolicyServer struct {
	mu             sync.Mutex
	conflictDelete bool // DELETE answers 409 (a temporary buffer holds the policy)
	bodies         []string
	policies       map[int64]*client.ScalingPolicy
	nextID         int64
	attached       map[string]bool  // "<policyID>/<instanceID>"
	policyOf       map[string]int64 // instanceID -> attached policy, as the instances API reports it
	detaches       int
}

func newMockPolicyServer(t *testing.T) (*client.Client, *mockPolicyServer) {
	t.Helper()
	m := &mockPolicyServer{policies: map[int64]*client.ScalingPolicy{}, nextID: 33, attached: map[string]bool{}, policyOf: map[string]int64{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "mock-access-token"})
	})
	mux.HandleFunc("/autoscaler/v1/scaling-policies", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			list := []client.ScalingPolicy{m.defaultPolicy()}
			for _, p := range m.policies {
				list = append(list, *p)
			}
			writeMockEnvelope(w, http.StatusOK, true, list, "", "")
		case http.MethodPost:
			s := m.decodeSettings(r)
			for _, p := range m.policies {
				if p.Name == s.Name {
					writeMockEnvelope(w, http.StatusConflict, false, nil, "CONFLICT", "A scaling policy with this name already exists")
					return
				}
			}
			p := &client.ScalingPolicy{ID: m.nextID, ScalingPolicySettings: s}
			m.policies[p.ID] = p
			m.nextID++
			writeMockEnvelope(w, http.StatusCreated, true, p, "", "")
		}
	})
	mux.HandleFunc("/autoscaler/v1/scaling-policies/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/autoscaler/v1/scaling-policies/")
		idStr, action, _ := strings.Cut(rest, "/")
		id, _ := strconv.ParseInt(idStr, 10, 64)
		m.mu.Lock()
		defer m.mu.Unlock()
		if id == 0 {
			if action == "" && r.Method == http.MethodGet {
				writeMockEnvelope(w, http.StatusOK, true, m.defaultPolicy(), "", "")
				return
			}
			writeMockEnvelope(w, http.StatusBadRequest, false, nil, "INVALID_REQUEST", "Default policy can't be modified")
			return
		}
		p, ok := m.policies[id]
		if !ok {
			writeMockEnvelope(w, http.StatusNotFound, false, nil, "NOT_FOUND", "Scaling policy not found: "+idStr)
			return
		}
		switch {
		case action == "" && r.Method == http.MethodGet:
			writeMockEnvelope(w, http.StatusOK, true, p, "", "")
		case action == "" && r.Method == http.MethodPut:
			p.ScalingPolicySettings = m.decodeSettings(r)
			writeMockEnvelope(w, http.StatusOK, true, p, "", "")
		case action == "" && r.Method == http.MethodDelete && m.conflictDelete:
			writeMockEnvelope(w, http.StatusConflict, false, nil, "CONFLICT", "A live temporary buffer restores this policy")
		case action == "" && r.Method == http.MethodDelete:
			delete(m.policies, id)
			writeMockEnvelope(w, http.StatusOK, true, nil, "", "")
		case action == "attach" || action == "detach":
			var body struct {
				InstanceIdentifiers []client.PolicyInstanceIdentifier `json:"instanceIdentifiers"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			for _, i := range body.InstanceIdentifiers {
				key := idStr + "/" + i.InstanceID
				if action == "attach" {
					m.attached[key] = true
					m.policyOf[i.InstanceID] = id
					p.AttachedInstanceCount++
				} else {
					delete(m.attached, key)
					delete(m.policyOf, i.InstanceID)
					p.AttachedInstanceCount--
					m.detaches++
				}
			}
			writeMockEnvelope(w, http.StatusOK, true, nil, "", "")
		}
	})
	mux.HandleFunc("/autoscaler/v1/instances", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Instances []client.PolicyInstanceIdentifier `json:"instances"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.mu.Lock()
		defer m.mu.Unlock()
		out := []map[string]any{}
		for _, i := range body.Instances {
			var policy any
			if pid, ok := m.policyOf[i.InstanceID]; ok {
				if p, ok := m.policies[pid]; ok {
					policy = map[string]any{"scalingPolicyId": p.ID, "scalingPolicyName": p.Name}
				}
			}
			out = append(out, map[string]any{
				"instanceIdentifier": i,
				"managedPartition":   map[string]any{"instanceState": "running", "partitionEntries": []any{}, "scalingPolicyResponse": policy},
				"unmanagedPartition": map[string]any{"instanceState": nil, "instanceStatus": nil, "partitionEntries": []any{}},
			})
		}
		writeMockEnvelope(w, http.StatusOK, true, map[string]any{"instances": out}, "", "")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return client.NewClient(srv.URL, client.Credentials{RefreshToken: "test-token"}, client.WithHTTPClient(srv.Client())), m
}

// decodeSettings reads a create/update body as the API does: unset is null,
// and maxBufferSizeGiB defaults to 250.
func (m *mockPolicyServer) decodeSettings(r *http.Request) client.ScalingPolicySettings {
	var raw json.RawMessage
	_ = json.NewDecoder(r.Body).Decode(&raw)
	m.bodies = append(m.bodies, string(raw))
	var s client.ScalingPolicySettings
	_ = json.Unmarshal(raw, &s)
	if s.Policy.Capacity.MaxBufferSizeGiB == nil {
		v := int64(250)
		s.Policy.Capacity.MaxBufferSizeGiB = &v
	}
	if s.Policy.Performance == nil {
		s.Policy.Performance = &client.ScalingPolicyPerformance{}
	}
	return s
}

func (m *mockPolicyServer) defaultPolicy() client.ScalingPolicy {
	minB, maxB := int64(20), int64(250)
	return client.ScalingPolicy{ID: 0, AttachedInstanceCount: 1,
		ScalingPolicySettings: client.ScalingPolicySettings{Name: "Default", Policy: client.ScalingPolicyConfig{
			Capacity:    client.ScalingPolicyCapacity{DesiredUtilisationPercentage: 75, MinBufferSizeGiB: &minB, MaxBufferSizeGiB: &maxB},
			Performance: &client.ScalingPolicyPerformance{},
		}},
		AttachedInstances: []client.PolicyInstanceIdentifier{{CloudProvider: "AWS", CloudProviderAccountID: "123456789012", InstanceID: "i-default"}},
	}
}

var policyCapacityType = tftypes.Object{AttributeTypes: map[string]tftypes.Type{
	"desired_utilization_percent": tftypes.Number, "max_disk_pool_size_gib": tftypes.Number,
	"min_buffer_size_gib": tftypes.Number, "max_buffer_size_gib": tftypes.Number,
}}

var policyPerformanceType = tftypes.Object{AttributeTypes: map[string]tftypes.Type{
	"min_disk_size_gib": tftypes.Number, "max_disk_size_gib": tftypes.Number,
	"provisioned_iops": tftypes.Number, "provisioned_throughput_mbps": tftypes.Number,
}}

var nullNum = tftypes.NewValue(tftypes.Number, nil)

// capacityVal builds capacity; nil entries are null.
func capacityVal(desired, pool, minB, maxB any) tftypes.Value {
	n := func(v any) tftypes.Value {
		switch x := v.(type) {
		case nil:
			return nullNum
		case tftypes.Value:
			return x
		default:
			return numVal(int64(x.(int)))
		}
	}
	return tftypes.NewValue(policyCapacityType, map[string]tftypes.Value{
		"desired_utilization_percent": n(desired), "max_disk_pool_size_gib": n(pool), "min_buffer_size_gib": n(minB), "max_buffer_size_gib": n(maxB),
	})
}

func performanceVal(minD, maxD, iops, tput any) tftypes.Value {
	n := func(v any) tftypes.Value {
		if v == nil {
			return nullNum
		}
		return numVal(int64(v.(int)))
	}
	return tftypes.NewValue(policyPerformanceType, map[string]tftypes.Value{
		"min_disk_size_gib": n(minD), "max_disk_size_gib": n(maxD), "provisioned_iops": n(iops), "provisioned_throughput_mbps": n(tput),
	})
}

func policyType() tftypes.Object {
	return tftypes.Object{AttributeTypes: map[string]tftypes.Type{
		"id": tftypes.String, "name": tftypes.String, "capacity": policyCapacityType, "performance": policyPerformanceType,
		"attached_instance_count": tftypes.Number, "tenant_id": tftypes.String,
	}}
}

func policyValue(overrides map[string]tftypes.Value) tftypes.Value {
	v := map[string]tftypes.Value{
		"id": tftypes.NewValue(tftypes.String, nil), "name": strVal("prod-db-volumes"),
		"capacity":                capacityVal(80, 2000, 30, 300),
		"performance":             performanceVal(8, 64, nil, nil),
		"attached_instance_count": tftypes.NewValue(tftypes.Number, nil),
		"tenant_id":               tftypes.NewValue(tftypes.String, nil),
	}
	for k, o := range overrides {
		v[k] = o
	}
	return tftypes.NewValue(policyType(), v)
}

func schemaOf(t *testing.T, r resource.Resource) schema.Schema {
	t.Helper()
	var resp resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &resp)
	return resp.Schema
}

func policyState(t *testing.T, st tfsdk.State) (scalingPolicyResourceModel, policyCapacityModel, policyPerformanceModel) {
	t.Helper()
	ctx := context.Background()
	var m scalingPolicyResourceModel
	st.Get(ctx, &m)
	c, _, _ := capacityOf(ctx, m.Capacity)
	p, _, _ := performanceOf(ctx, m.Performance)
	return m, c, p
}

func createPolicy(t *testing.T, r *scalingPolicyResource, plan tftypes.Value) resource.CreateResponse {
	t.Helper()
	sch := schemaOf(t, r)
	var resp resource.CreateResponse
	resp.State = tfsdk.State{Schema: sch}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: plan, Schema: sch}}, &resp)
	return resp
}

func TestScalingPolicyLifecycle(t *testing.T) {
	c, m := newMockPolicyServer(t)
	r := &scalingPolicyResource{client: c}
	sch := schemaOf(t, r)
	ctx := context.Background()

	created := createPolicy(t, r, policyValue(nil))
	if created.Diagnostics.HasError() {
		t.Fatalf("Create: %+v", created.Diagnostics)
	}
	st, capa, perf := policyState(t, created.State)
	if st.ID.ValueString() != "33" || capa.MaxBufferSizeGiB.ValueInt64() != 300 || perf.MaxDiskSizeGiB.ValueInt64() != 64 || !perf.ProvisionedIops.IsNull() ||
		m.bodies[0] != `{"name":"prod-db-volumes","policy":{"capacity":{"desiredUtilisationPercentage":80,"maxDiskPoolSizeGiB":2000,"minBufferSizeGiB":30,"maxBufferSizeGiB":300},"performance":{"minDiskSizeGiB":8,"maxDiskSizeGiB":64}}}` {
		t.Fatalf("Create: state %+v %+v %+v / body %s", st, capa, perf, m.bodies[0])
	}

	// Read picks up drift made outside Terraform, in both sections.
	v, iops := int64(999), int64(3000)
	m.policies[33].Policy.Capacity.MaxBufferSizeGiB = &v
	m.policies[33].Policy.Performance.ProvisionedIops = &iops
	var read resource.ReadResponse
	read.State = tfsdk.State{Schema: sch}
	r.Read(ctx, resource.ReadRequest{State: created.State}, &read)
	if _, capa, perf = policyState(t, read.State); capa.MaxBufferSizeGiB.ValueInt64() != 999 || perf.ProvisionedIops.ValueInt64() != 3000 {
		t.Fatalf("drift not detected: %+v %+v", capa, perf)
	}

	// Update in place: rename, new buffer, provisioned throughput.
	var updated resource.UpdateResponse
	updated.State = tfsdk.State{Schema: sch}
	plan := policyValue(map[string]tftypes.Value{"id": strVal("33"), "name": strVal("prod-db-volumes-v2"),
		"capacity": capacityVal(80, 2000, 30, 400), "performance": performanceVal(8, 64, nil, 250)})
	r.Update(ctx, resource.UpdateRequest{Plan: tfsdk.Plan{Raw: plan, Schema: sch}, State: read.State}, &updated)
	got := m.policies[33]
	if updated.Diagnostics.HasError() || got.Name != "prod-db-volumes-v2" || *got.Policy.Capacity.MaxBufferSizeGiB != 400 ||
		*got.Policy.Performance.ProvisionedThroughput != 250 || got.Policy.Performance.ProvisionedIops != nil {
		t.Fatalf("Update: %+v / %+v", updated.Diagnostics, got)
	}

	// Same name again: conflict names the existing policy's ID.
	dup := createPolicy(t, r, policyValue(map[string]tftypes.Value{"name": strVal("prod-db-volumes-v2")}))
	if !dup.Diagnostics.HasError() || !strings.Contains(dup.Diagnostics.Errors()[0].Detail(), "import lucidity_scaling_policy.<name> 33") {
		t.Fatalf("expected a name conflict pointing at policy 33, got %+v", dup.Diagnostics)
	}

	// A temporary buffer in the way: a readable error, policy kept.
	m.conflictDelete = true
	var blocked resource.DeleteResponse
	r.Delete(ctx, resource.DeleteRequest{State: updated.State}, &blocked)
	if !blocked.Diagnostics.HasError() || !strings.Contains(blocked.Diagnostics.Errors()[0].Detail(), "temporary buffer") {
		t.Fatalf("expected the temporary-buffer error, got %+v", blocked.Diagnostics)
	}
	m.conflictDelete = false

	// Delete, then Read removes it from state.
	var del resource.DeleteResponse
	r.Delete(ctx, resource.DeleteRequest{State: updated.State}, &del)
	if del.Diagnostics.HasError() || len(m.policies) != 0 {
		t.Fatalf("Delete: %+v", del.Diagnostics)
	}
	var gone resource.ReadResponse
	gone.State = updated.State
	r.Read(ctx, resource.ReadRequest{State: updated.State}, &gone)
	if gone.Diagnostics.HasError() || !gone.State.Raw.IsNull() {
		t.Fatalf("expected removal from state, got %+v", gone.Diagnostics)
	}
}

// Only the required settings: the rest is left out of the body, Lucidity's
// default max buffer lands in state, and no performance reads back as null
// (no diff against an unset block).
func TestScalingPolicy_MinimalConfig(t *testing.T) {
	c, m := newMockPolicyServer(t)
	r := &scalingPolicyResource{client: c}
	unknown := tftypes.NewValue(tftypes.Number, tftypes.UnknownValue)
	created := createPolicy(t, r, policyValue(map[string]tftypes.Value{
		"capacity":    capacityVal(75, nil, nil, unknown),
		"performance": tftypes.NewValue(policyPerformanceType, nil),
	}))
	if created.Diagnostics.HasError() {
		t.Fatalf("Create: %+v", created.Diagnostics)
	}
	st, capa, _ := policyState(t, created.State)
	if m.bodies[0] != `{"name":"prod-db-volumes","policy":{"capacity":{"desiredUtilisationPercentage":75}}}` ||
		capa.MaxBufferSizeGiB.ValueInt64() != 250 || !capa.MinBufferSizeGiB.IsNull() || !st.Performance.IsNull() {
		t.Fatalf("body %s / state %+v %+v", m.bodies[0], st, capa)
	}
}

func TestScalingPolicy_DefaultPolicyRejected(t *testing.T) {
	r := &scalingPolicyResource{}
	sch := schemaOf(t, r)
	var resp resource.ImportStateResponse
	resp.State = tfsdk.State{Schema: sch, Raw: tftypes.NewValue(policyType(), nil)}
	r.ImportState(context.Background(), resource.ImportStateRequest{ID: "0"}, &resp)
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "Default policy") {
		t.Fatalf("importing policy 0 must explain the Default policy, got %+v", resp.Diagnostics)
	}
	if d := validateResource(t, "lucidity_scaling_policy_attachment", attachmentType(), attachmentValue("0", nil)); !hasErrorDiagnostic(d) || !strings.Contains(d[0].Detail, "Default policy") {
		t.Fatalf("attaching policy 0 must be rejected with an explanation, got %+v", d)
	}
}

func attachmentType() tftypes.Object {
	return tftypes.Object{AttributeTypes: map[string]tftypes.Type{
		"id": tftypes.String, "policy_id": tftypes.String, "instance_identifier": instanceIdentifierObjType(), "tenant_id": tftypes.String,
	}}
}

func instanceIdentifierObjType() tftypes.Object {
	return tftypes.Object{AttributeTypes: map[string]tftypes.Type{
		"cloud_provider": tftypes.String, "cloud_provider_account_id": tftypes.String, "resource_group": tftypes.String, "instance_id": tftypes.String,
	}}
}

func attachmentValue(policyID string, inst map[string]tftypes.Value) tftypes.Value {
	i := map[string]tftypes.Value{
		"cloud_provider": strVal("AWS"), "cloud_provider_account_id": strVal("123456789012"),
		"resource_group": tftypes.NewValue(tftypes.String, nil), "instance_id": strVal("i-0abc123def4567890"),
	}
	for k, v := range inst {
		i[k] = v
	}
	return tftypes.NewValue(attachmentType(), map[string]tftypes.Value{
		"id": tftypes.NewValue(tftypes.String, nil), "policy_id": strVal(policyID),
		"instance_identifier": tftypes.NewValue(instanceIdentifierObjType(), i), "tenant_id": tftypes.NewValue(tftypes.String, nil),
	})
}

func TestScalingPolicyAttachmentLifecycle(t *testing.T) {
	c, m := newMockPolicyServer(t)
	m.policies[33] = &client.ScalingPolicy{ID: 33, ScalingPolicySettings: client.ScalingPolicySettings{Name: "p"}}
	r := &scalingPolicyAttachmentResource{client: c}
	sch := schemaOf(t, r)
	ctx := context.Background()

	var created resource.CreateResponse
	created.State = tfsdk.State{Schema: sch}
	r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Raw: attachmentValue("33", nil), Schema: sch}}, &created)
	var st scalingPolicyAttachmentModel
	created.State.Get(ctx, &st)
	if created.Diagnostics.HasError() || !m.attached["33/i-0abc123def4567890"] || st.ID.ValueString() != "33/AWS/123456789012/i-0abc123def4567890" {
		t.Fatalf("Create: %+v, id %q", created.Diagnostics, st.ID.ValueString())
	}

	var del resource.DeleteResponse
	r.Delete(ctx, resource.DeleteRequest{State: created.State}, &del)
	if del.Diagnostics.HasError() || m.attached["33/i-0abc123def4567890"] {
		t.Fatalf("Delete: %+v", del.Diagnostics)
	}

	// Policy gone: Read drops the attachment; Delete is a no-op.
	delete(m.policies, 33)
	var read resource.ReadResponse
	read.State = created.State
	r.Read(ctx, resource.ReadRequest{State: created.State}, &read)
	if read.Diagnostics.HasError() || !read.State.Raw.IsNull() {
		t.Fatalf("expected removal when the policy is gone, got %+v", read.Diagnostics)
	}
	var del2 resource.DeleteResponse
	r.Delete(ctx, resource.DeleteRequest{State: created.State}, &del2)
	if del2.Diagnostics.HasError() {
		t.Fatalf("detach of a deleted policy must not error: %+v", del2.Diagnostics)
	}
}

func TestScalingPolicyAttachment_ImportAzureID(t *testing.T) {
	r := &scalingPolicyAttachmentResource{}
	sch := schemaOf(t, r)
	var resp resource.ImportStateResponse
	resp.State = tfsdk.State{Schema: sch, Raw: tftypes.NewValue(attachmentType(), nil)}
	r.ImportState(context.Background(), resource.ImportStateRequest{ID: "33/AZURE/sub-1/prod-rg/vm-db-01"}, &resp)
	var st scalingPolicyAttachmentModel
	resp.State.Get(context.Background(), &st)
	if resp.Diagnostics.HasError() || st.InstanceIdentifier.ResourceGroup.ValueString() != "prod-rg" || st.InstanceIdentifier.InstanceID.ValueString() != "vm-db-01" {
		t.Fatalf("got %+v / %+v", resp.Diagnostics, st.InstanceIdentifier)
	}
}

func validateResource(t *testing.T, typeName string, objType tftypes.Object, v tftypes.Value) []*tfprotov6.Diagnostic {
	t.Helper()
	dv, err := tfprotov6.NewDynamicValue(objType, v)
	if err != nil {
		t.Fatalf("NewDynamicValue: %v", err)
	}
	resp, err := newTestProviderServer(t).ValidateResourceConfig(context.Background(), &tfprotov6.ValidateResourceConfigRequest{TypeName: typeName, Config: &dv})
	if err != nil {
		t.Fatalf("ValidateResourceConfig: %v", err)
	}
	return resp.Diagnostics
}

func TestScalingPolicyRPC_Validation(t *testing.T) {
	if d := validateResource(t, "lucidity_scaling_policy", policyType(), policyValue(nil)); hasErrorDiagnostic(d) {
		t.Fatalf("valid policy rejected: %+v", d)
	}
	if d := validateResource(t, "lucidity_scaling_policy", policyType(), policyValue(map[string]tftypes.Value{"capacity": capacityVal(0, nil, nil, nil)})); !hasErrorDiagnostic(d) {
		t.Fatal("desired_utilization_percent 0 must be rejected")
	}
	if d := validateResource(t, "lucidity_scaling_policy", policyType(), policyValue(map[string]tftypes.Value{"capacity": capacityVal(80, nil, nil, nil), "performance": tftypes.NewValue(policyPerformanceType, nil)})); hasErrorDiagnostic(d) {
		t.Fatalf("only the required settings must be valid: %+v", d)
	}
	if d := validateResource(t, "lucidity_scaling_policy_attachment", attachmentType(), attachmentValue("33", nil)); hasErrorDiagnostic(d) {
		t.Fatalf("valid attachment rejected: %+v", d)
	}
	if d := validateResource(t, "lucidity_scaling_policy_attachment", attachmentType(), attachmentValue("33", map[string]tftypes.Value{"cloud_provider": strVal("AZURE")})); !hasErrorDiagnostic(d) {
		t.Fatal("AZURE without resource_group must be rejected")
	}
	if d := validateResource(t, "lucidity_scaling_policy_attachment", attachmentType(), attachmentValue("abc", nil)); !hasErrorDiagnostic(d) {
		t.Fatal("non-numeric policy_id must be rejected")
	}
}

// The documented relations fail at plan time; equal values (where allowed)
// and values not known yet pass.
func TestScalingPolicyRPC_Relations(t *testing.T) {
	unknown := tftypes.NewValue(tftypes.Number, tftypes.UnknownValue)
	cases := []struct {
		name    string
		set     map[string]tftypes.Value
		wantErr string
	}{
		{"buffer min above max", map[string]tftypes.Value{"capacity": capacityVal(80, nil, 500, 300)}, "min_buffer_size_gib is greater than max_buffer_size_gib"},
		{"disk min above max", map[string]tftypes.Value{"performance": performanceVal(128, 64, nil, nil)}, "min_disk_size_gib is greater than max_disk_size_gib"},
		{"pool not above min buffer", map[string]tftypes.Value{"capacity": capacityVal(80, 30, 30, nil)}, "max_disk_pool_size_gib must be greater than min_buffer_size_gib"},
		{"pool below max buffer", map[string]tftypes.Value{"capacity": capacityVal(80, 299, 30, 300)}, "max_disk_pool_size_gib is less than max_buffer_size_gib"},
		{"empty performance", map[string]tftypes.Value{"performance": performanceVal(nil, nil, nil, nil)}, "Empty performance block"},
		{"equal min and max", map[string]tftypes.Value{"capacity": capacityVal(80, 400, 300, 300), "performance": performanceVal(64, 64, nil, nil)}, ""},
		{"pool equal to max buffer", map[string]tftypes.Value{"capacity": capacityVal(80, 300, 200, 300)}, ""},
		{"max unknown", map[string]tftypes.Value{"capacity": capacityVal(80, nil, 500, unknown)}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := validateResource(t, "lucidity_scaling_policy", policyType(), policyValue(tc.set))
			if tc.wantErr == "" {
				if hasErrorDiagnostic(d) {
					t.Fatalf("unexpected error: %+v", d)
				}
				return
			}
			if !hasErrorDiagnostic(d) || !strings.Contains(d[0].Summary, tc.wantErr) {
				t.Fatalf("want %q, got %+v", tc.wantErr, d)
			}
		})
	}
}

// instance_identifier is a nested attribute: a whole object not known until
// apply must not fail validation.
func TestScalingPolicyAttachmentRPC_UnknownInstanceIdentifier(t *testing.T) {
	v := tftypes.NewValue(attachmentType(), map[string]tftypes.Value{
		"id": tftypes.NewValue(tftypes.String, nil), "policy_id": strVal("33"),
		"instance_identifier": tftypes.NewValue(instanceIdentifierObjType(), tftypes.UnknownValue), "tenant_id": tftypes.NewValue(tftypes.String, nil),
	})
	if d := validateResource(t, "lucidity_scaling_policy_attachment", attachmentType(), v); hasErrorDiagnostic(d) {
		t.Fatalf("unknown instance_identifier rejected: %+v", d)
	}
	null := tftypes.NewValue(attachmentType(), map[string]tftypes.Value{
		"id": tftypes.NewValue(tftypes.String, nil), "policy_id": strVal("33"),
		"instance_identifier": tftypes.NewValue(instanceIdentifierObjType(), nil), "tenant_id": tftypes.NewValue(tftypes.String, nil),
	})
	if d := validateResource(t, "lucidity_scaling_policy_attachment", attachmentType(), null); !hasErrorDiagnostic(d) {
		t.Fatal("missing instance_identifier must be rejected")
	}
}

func TestScalingPolicyRPC_RegistersResourcesAndDataSource(t *testing.T) {
	resp, err := newTestProviderServer(t).GetProviderSchema(context.Background(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatalf("GetProviderSchema: %v", err)
	}
	for _, n := range []string{"lucidity_scaling_policy", "lucidity_scaling_policy_attachment"} {
		if _, ok := resp.ResourceSchemas[n]; !ok {
			t.Errorf("resource %s not registered", n)
		}
	}
	for _, n := range []string{"lucidity_scaling_policies", "lucidity_scaling_policy"} {
		if _, ok := resp.DataSourceSchemas[n]; !ok {
			t.Errorf("data source %s not registered", n)
		}
	}
}

func readAttachment(t *testing.T, r *scalingPolicyAttachmentResource, st tfsdk.State) resource.ReadResponse {
	t.Helper()
	var resp resource.ReadResponse
	resp.State = st
	r.Read(context.Background(), resource.ReadRequest{State: st}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read: %+v", resp.Diagnostics)
	}
	return resp
}

// Read verifies the attachment against the instance's actual policy:
// unchanged keeps it; detached or switched elsewhere drops it (so the next
// plan re-attaches).
func TestScalingPolicyAttachment_ReadDetectsDrift(t *testing.T) {
	c, m := newMockPolicyServer(t)
	m.policies[33] = &client.ScalingPolicy{ID: 33, ScalingPolicySettings: client.ScalingPolicySettings{Name: "p"}}
	m.policies[34] = &client.ScalingPolicy{ID: 34, ScalingPolicySettings: client.ScalingPolicySettings{Name: "other"}}
	r := &scalingPolicyAttachmentResource{client: c}
	sch := schemaOf(t, r)
	ctx := context.Background()

	var created resource.CreateResponse
	created.State = tfsdk.State{Schema: sch}
	r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Raw: attachmentValue("33", nil), Schema: sch}}, &created)

	if got := readAttachment(t, r, created.State); got.State.Raw.IsNull() {
		t.Fatal("an attachment that still holds must stay in state")
	}

	m.policyOf["i-0abc123def4567890"] = 34 // switched to another policy outside Terraform
	if got := readAttachment(t, r, created.State); !got.State.Raw.IsNull() || !strings.Contains(got.Diagnostics[0].Detail(), "scaling policy 34") {
		t.Fatalf("a switched policy must drop the attachment and name the new policy, got %+v", got.Diagnostics)
	}

	delete(m.policyOf, "i-0abc123def4567890") // detached outside Terraform
	if got := readAttachment(t, r, created.State); !got.State.Raw.IsNull() {
		t.Fatal("a detached instance must drop the attachment")
	}
}

// An import of an attachment that doesn't exist is caught by the Read that
// follows it.
func TestScalingPolicyAttachment_ImportIsVerified(t *testing.T) {
	c, m := newMockPolicyServer(t)
	m.policies[33] = &client.ScalingPolicy{ID: 33}
	r := &scalingPolicyAttachmentResource{client: c}
	sch := schemaOf(t, r)

	var imp resource.ImportStateResponse
	imp.State = tfsdk.State{Schema: sch, Raw: tftypes.NewValue(attachmentType(), nil)}
	r.ImportState(context.Background(), resource.ImportStateRequest{ID: "33/AWS/123456789012/i-not-attached"}, &imp)
	if imp.Diagnostics.HasError() {
		t.Fatalf("ImportState: %+v", imp.Diagnostics)
	}
	if got := readAttachment(t, r, imp.State); !got.State.Raw.IsNull() {
		t.Fatal("importing an attachment that doesn't exist must end with nothing in state")
	}
}

func TestScalingPolicyDataSources(t *testing.T) {
	c, _ := newMockPolicyServer(t)
	r := &scalingPolicyResource{client: c}
	createPolicy(t, r, policyValue(nil))
	ctx := context.Background()

	// List: the Default policy first, every policy's performance an object.
	var list scalingPoliciesDataSourceModel
	readDataSource(t, &scalingPoliciesDataSource{client: c}, nil).Get(ctx, &list)
	if len(list.Policies) != 2 || list.Policies[0].ID.ValueString() != "0" || list.Policies[0].Performance.IsNull() || list.Policies[1].Name.ValueString() != "prod-db-volumes" {
		t.Fatalf("list: %+v", list.Policies)
	}

	// One policy: id 0 lists the instances on the Default policy.
	var def scalingPolicyDataSourceModel
	readDataSource(t, &scalingPolicyDataSource{client: c}, map[string]tftypes.Value{"id": strVal("0")}).Get(ctx, &def)
	if def.Name.ValueString() != "Default" || len(def.AttachedInstances) != 1 || def.AttachedInstances[0].InstanceID.ValueString() != "i-default" ||
		!def.AttachedInstances[0].ResourceGroup.IsNull() {
		t.Fatalf("default policy: %+v", def)
	}
	capa, _, _ := capacityOf(ctx, def.Capacity)
	if capa.DesiredUtilizationPercent.ValueInt64() != 75 || !capa.MaxDiskPoolSizeGiB.IsNull() {
		t.Fatalf("default capacity: %+v", capa)
	}
}
