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

// mockOnboardingServer stands in for the Onboarding and Instances APIs.
// Each GET of a job moves it one step along its script; reaching COMPLETED
// marks its mount points onboarded on the instance.
type mockOnboardingServer struct {
	mu        sync.Mutex
	managed   map[string]string // mount point -> status (onboarded)
	unmanaged map[string]string // mount point -> status (not onboarded)
	reboot    map[string]bool
	hidden    int // GetInstances calls that report no partitions (agent starting)
	script    []string
	failMsg   string
	conflict  bool
	jobs      map[string]*client.Onboarding
	steps     map[string]int
	next      int
	posts     []string // bodies
	keys      []string // Idempotency-Key headers
	calls     []string
}

func newMockOnboardingServer(t *testing.T) (*client.Client, *mockOnboardingServer) {
	t.Helper()
	m := &mockOnboardingServer{
		managed: map[string]string{}, unmanaged: map[string]string{"/data": "Ready to Onboard", "/logs": "Ready to Onboard", "/": "Ready to Onboard"},
		reboot: map[string]bool{}, script: []string{"IN_PROGRESS", "COMPLETED"},
		jobs: map[string]*client.Onboarding{}, steps: map[string]int{}, next: 48212,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "mock-access-token"})
	})
	mux.HandleFunc("/autoscaler/v1/instances", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.calls = append(m.calls, "POST /autoscaler/v1/instances")
		var body struct {
			Instances []client.PolicyInstanceIdentifier `json:"instances"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		managed, unmanaged := []map[string]any{}, []map[string]any{}
		if m.hidden > 0 {
			m.hidden--
		} else {
			for mp, st := range m.managed {
				managed = append(managed, map[string]any{"mountPoint": mp, "status": st, "customRebootBasedOnboard": false})
			}
			for mp, st := range m.unmanaged {
				unmanaged = append(unmanaged, map[string]any{"mountPoint": mp, "status": st, "customRebootBasedOnboard": m.reboot[mp]})
			}
		}
		writeMockEnvelope(w, http.StatusOK, true, map[string]any{"instances": []map[string]any{{
			"instanceIdentifier": body.Instances[0],
			"managedPartition":   map[string]any{"instanceState": "running", "partitionEntries": managed, "scalingPolicyResponse": nil},
			"unmanagedPartition": map[string]any{"instanceState": "running", "instanceStatus": nil, "partitionEntries": unmanaged},
			"agentVersion":       "3.4.1", "agentHealth": "UP", "lastAgentUpTime": "2026-11-26T07:14:45Z",
		}}}, "", "")
	})
	mux.HandleFunc("/autoscaler/v1/instances/onboardings", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		m.posts = append(m.posts, string(raw))
		m.keys = append(m.keys, r.Header.Get("Idempotency-Key"))
		m.calls = append(m.calls, "POST onboardings")
		if m.conflict {
			writeMockEnvelope(w, http.StatusConflict, false, nil, "CONFLICT", "Instance i-1 is already being onboarded; check onboarding 48190")
			return
		}
		var req struct {
			Instances []client.OnboardingInstance `json:"instances"`
		}
		_ = json.Unmarshal(raw, &req)
		m.next++
		job := &client.Onboarding{ID: fmt.Sprint(m.next)}
		for _, i := range req.Instances {
			i.Status = client.OnboardingScheduled
			job.Instances = append(job.Instances, i)
		}
		m.jobs[job.ID] = job
		writeMockEnvelope(w, http.StatusAccepted, true, job, "", "")
	})
	mux.HandleFunc("/autoscaler/v1/instances/onboardings/", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		id := strings.TrimPrefix(r.URL.Path, "/autoscaler/v1/instances/onboardings/")
		m.calls = append(m.calls, "GET onboarding "+id)
		job, ok := m.jobs[id]
		if !ok {
			writeMockEnvelope(w, http.StatusNotFound, false, nil, "NOT_FOUND", "Onboarding not found: "+id)
			return
		}
		if step := m.steps[id]; step < len(m.script) {
			for i := range job.Instances {
				job.Instances[i].Status = m.script[step]
				if m.script[step] == client.OnboardingFailed {
					job.Instances[i].FailureMessage = m.failMsg
				}
				if m.script[step] == client.OnboardingCompleted {
					for _, mp := range job.Instances[i].MountPoints {
						delete(m.unmanaged, mp)
						m.managed[mp] = client.PartitionOnboarded
					}
				}
			}
			m.steps[id] = step + 1
		}
		writeMockEnvelope(w, http.StatusOK, true, job, "", "")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return client.NewClient(srv.URL, client.Credentials{RefreshToken: "test-token"}, client.WithHTTPClient(srv.Client())), m
}

var onboardingTimeoutsType = tftypes.Object{AttributeTypes: map[string]tftypes.Type{"create": tftypes.String, "update": tftypes.String}}

func onboardingType() tftypes.Object {
	return tftypes.Object{AttributeTypes: map[string]tftypes.Type{
		"id": tftypes.String, "instance_identifier": instanceIdentifierObjType(), "mount_points": tftypes.Set{ElementType: tftypes.String},
		"tenant_id": tftypes.String, "wait_for_ready": tftypes.Bool, "wait_for_completion": tftypes.Bool,
		"onboarding_id": tftypes.String, "status": tftypes.String, "failure_message": tftypes.String,
		"mount_point_status": tftypes.Map{ElementType: tftypes.String}, "idempotency_key": tftypes.String,
		"timeouts": onboardingTimeoutsType,
	}}
}

func mountPointsVal(mps ...string) tftypes.Value {
	vals := []tftypes.Value{}
	for _, mp := range mps {
		vals = append(vals, strVal(mp))
	}
	return tftypes.NewValue(tftypes.Set{ElementType: tftypes.String}, vals)
}

func onboardingValue(overrides map[string]tftypes.Value) tftypes.Value {
	unknown := func(t tftypes.Type) tftypes.Value { return tftypes.NewValue(t, tftypes.UnknownValue) }
	v := map[string]tftypes.Value{
		"id": unknown(tftypes.String),
		"instance_identifier": tftypes.NewValue(instanceIdentifierObjType(), map[string]tftypes.Value{
			"cloud_provider": strVal("AWS"), "cloud_provider_account_id": strVal("123456789012"),
			"resource_group": tftypes.NewValue(tftypes.String, nil), "instance_id": strVal("i-1"),
		}),
		"mount_points": mountPointsVal("/data"), "tenant_id": tftypes.NewValue(tftypes.String, nil),
		"wait_for_ready": tftypes.NewValue(tftypes.Bool, false), "wait_for_completion": tftypes.NewValue(tftypes.Bool, false),
		"onboarding_id": unknown(tftypes.String), "status": unknown(tftypes.String), "failure_message": unknown(tftypes.String),
		"mount_point_status": unknown(tftypes.Map{ElementType: tftypes.String}), "idempotency_key": unknown(tftypes.String),
		"timeouts": tftypes.NewValue(onboardingTimeoutsType, nil),
	}
	for k, o := range overrides {
		v[k] = o
	}
	return tftypes.NewValue(onboardingType(), v)
}

func withTimeout(create string) tftypes.Value {
	return tftypes.NewValue(onboardingTimeoutsType, map[string]tftypes.Value{"create": strVal(create), "update": tftypes.NewValue(tftypes.String, nil)})
}

func createOnboarding(t *testing.T, r *instanceOnboardingResource, plan tftypes.Value) resource.CreateResponse {
	t.Helper()
	sch := schemaOf(t, r)
	var resp resource.CreateResponse
	resp.State = tfsdk.State{Schema: sch}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: plan, Schema: sch}}, &resp)
	return resp
}

func onboardingState(t *testing.T, st tfsdk.State) instanceOnboardingModel {
	t.Helper()
	var m instanceOnboardingModel
	if d := st.Get(context.Background(), &m); d.HasError() {
		t.Fatalf("state: %+v", d)
	}
	return m
}

func readOnboarding(t *testing.T, r *instanceOnboardingResource, st tfsdk.State) resource.ReadResponse {
	t.Helper()
	var resp resource.ReadResponse
	resp.State = st
	r.Read(context.Background(), resource.ReadRequest{State: st}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read: %+v", resp.Diagnostics)
	}
	return resp
}

func fastOnboardingPolling(t *testing.T) {
	t.Helper()
	old := onboardingPollInterval
	onboardingPollInterval = time.Millisecond
	t.Cleanup(func() { onboardingPollInterval = old })
}

// Default: submit, return at SCHEDULED; later refreshes follow progress.
func TestOnboarding_ReturnsWhenScheduled(t *testing.T) {
	c, m := newMockOnboardingServer(t)
	r := &instanceOnboardingResource{client: c}
	created := createOnboarding(t, r, onboardingValue(map[string]tftypes.Value{"mount_points": mountPointsVal("/logs", "/data")}))
	if created.Diagnostics.HasError() {
		t.Fatalf("Create: %+v", created.Diagnostics)
	}
	st := onboardingState(t, created.State)
	if st.ID.ValueString() != "AWS/123456789012/i-1" || st.OnboardingID.ValueString() != "48213" || st.Status.ValueString() != "SCHEDULED" ||
		!strings.HasPrefix(st.IdempotencyKey.ValueString(), "terraform-") || m.keys[0] != st.IdempotencyKey.ValueString() ||
		m.posts[0] != `{"instances":[{"cloudProvider":"AWS","cloudProviderAccountId":"123456789012","instanceId":"i-1","mountPoints":["/data","/logs"]}]}` {
		t.Fatalf("state %+v / posts %v / keys %v", st, m.posts, m.keys)
	}
	if strings.Contains(strings.Join(m.calls, ","), "GET onboarding") {
		t.Fatalf("must not poll by default: %v", m.calls)
	}

	// Refreshes follow the job; mount_point_status follows the instance.
	readOnboarding(t, r, created.State)
	done := onboardingState(t, readOnboarding(t, r, created.State).State)
	statuses := map[string]string{}
	done.MountPointStatus.ElementsAs(context.Background(), &statuses, false)
	if done.Status.ValueString() != "COMPLETED" || statuses["/data"] != "ON_BOARDED" || statuses["/logs"] != "ON_BOARDED" {
		t.Fatalf("after two refreshes: %+v %v", done, statuses)
	}
}

func TestOnboarding_WaitForCompletion(t *testing.T) {
	fastOnboardingPolling(t)
	c, _ := newMockOnboardingServer(t)
	r := &instanceOnboardingResource{client: c}
	created := createOnboarding(t, r, onboardingValue(map[string]tftypes.Value{"wait_for_completion": tftypes.NewValue(tftypes.Bool, true)}))
	if created.Diagnostics.HasError() || len(created.Diagnostics.Warnings()) != 0 || onboardingState(t, created.State).Status.ValueString() != "COMPLETED" {
		t.Fatalf("expected a clean COMPLETED, got %+v / %+v", created.Diagnostics, onboardingState(t, created.State))
	}
}

// A failure while waiting is a warning, not an error: an error would taint
// the resource and re-submit it on the next apply.
func TestOnboarding_FailureIsAWarning(t *testing.T) {
	fastOnboardingPolling(t)
	c, m := newMockOnboardingServer(t)
	m.script = []string{"IN_PROGRESS", "FAILED"}
	m.failMsg = "Failed to onboard /data: Insufficient disk limit, contact support team"
	r := &instanceOnboardingResource{client: c}
	created := createOnboarding(t, r, onboardingValue(map[string]tftypes.Value{"wait_for_completion": tftypes.NewValue(tftypes.Bool, true)}))
	st := onboardingState(t, created.State)
	if created.Diagnostics.HasError() || st.Status.ValueString() != "FAILED" || !strings.Contains(st.FailureMessage.ValueString(), "Insufficient disk limit") ||
		len(created.Diagnostics.Warnings()) != 1 || !strings.Contains(created.Diagnostics.Warnings()[0].Detail(), "-replace") {
		t.Fatalf("got %+v / %+v", created.Diagnostics, st)
	}
	// Refresh keeps warning; nothing is re-submitted.
	again := readOnboarding(t, r, created.State)
	if len(again.Diagnostics.Warnings()) != 1 || len(m.posts) != 1 {
		t.Fatalf("refresh of a failed onboarding: %+v / %d posts", again.Diagnostics, len(m.posts))
	}
}

func TestOnboarding_WaitTimesOutWithWarning(t *testing.T) {
	fastOnboardingPolling(t)
	c, m := newMockOnboardingServer(t)
	m.script = []string{"IN_PROGRESS", "IN_PROGRESS", "IN_PROGRESS", "IN_PROGRESS", "IN_PROGRESS", "IN_PROGRESS"}
	r := &instanceOnboardingResource{client: c}
	created := createOnboarding(t, r, onboardingValue(map[string]tftypes.Value{
		"wait_for_completion": tftypes.NewValue(tftypes.Bool, true), "timeouts": withTimeout("1ms"),
	}))
	st := onboardingState(t, created.State)
	if created.Diagnostics.HasError() || st.OnboardingID.IsNull() || len(created.Diagnostics.Warnings()) != 1 ||
		!strings.Contains(created.Diagnostics.Warnings()[0].Summary(), "still running") {
		t.Fatalf("got %+v / %+v", created.Diagnostics, st)
	}
}

func TestOnboarding_AlreadyOnboardedIsAdopted(t *testing.T) {
	c, m := newMockOnboardingServer(t)
	m.managed["/data"] = client.PartitionOnboarded
	delete(m.unmanaged, "/data")
	r := &instanceOnboardingResource{client: c}
	created := createOnboarding(t, r, onboardingValue(nil))
	st := onboardingState(t, created.State)
	if created.Diagnostics.HasError() || len(m.posts) != 0 || st.Status.ValueString() != "COMPLETED" || !st.OnboardingID.IsNull() {
		t.Fatalf("got %+v / %+v / %d posts", created.Diagnostics, st, len(m.posts))
	}
	// Only the missing one is submitted when some are already onboarded.
	created = createOnboarding(t, r, onboardingValue(map[string]tftypes.Value{"mount_points": mountPointsVal("/data", "/logs")}))
	if created.Diagnostics.HasError() || len(m.posts) != 1 || !strings.Contains(m.posts[0], `"mountPoints":["/logs"]`) {
		t.Fatalf("got %+v / %v", created.Diagnostics, m.posts)
	}
}

func TestOnboarding_WaitForReady(t *testing.T) {
	fastOnboardingPolling(t)
	c, m := newMockOnboardingServer(t)
	m.hidden = 2 // the agent reports nothing for the first two reads
	r := &instanceOnboardingResource{client: c}
	created := createOnboarding(t, r, onboardingValue(map[string]tftypes.Value{"wait_for_ready": tftypes.NewValue(tftypes.Bool, true)}))
	if created.Diagnostics.HasError() || len(m.posts) != 1 {
		t.Fatalf("expected a submit once ready, got %+v / %d posts", created.Diagnostics, len(m.posts))
	}

	// Never ready: a clear error, nothing submitted.
	c, m = newMockOnboardingServer(t)
	m.hidden = 1000
	created = createOnboarding(&testing.T{}, &instanceOnboardingResource{client: c}, onboardingValue(map[string]tftypes.Value{
		"wait_for_ready": tftypes.NewValue(tftypes.Bool, true), "timeouts": withTimeout("5ms"),
	}))
	if !created.Diagnostics.HasError() || len(m.posts) != 0 || !strings.Contains(created.Diagnostics.Errors()[0].Detail(), "Nothing was submitted") {
		t.Fatalf("got %+v / %d posts", created.Diagnostics, len(m.posts))
	}
}

func TestOnboarding_ConflictAndRebootWarning(t *testing.T) {
	c, m := newMockOnboardingServer(t)
	m.conflict = true
	r := &instanceOnboardingResource{client: c}
	created := createOnboarding(t, r, onboardingValue(nil))
	if !created.Diagnostics.HasError() || !strings.Contains(created.Diagnostics.Errors()[0].Detail(), "48190") {
		t.Fatalf("expected the 409 explained, got %+v", created.Diagnostics)
	}
	m.conflict = false
	m.reboot["/data"] = true
	created = createOnboarding(t, r, onboardingValue(nil))
	if created.Diagnostics.HasError() || len(created.Diagnostics.Warnings()) != 1 || !strings.Contains(created.Diagnostics.Warnings()[0].Summary(), "reboot") {
		t.Fatalf("expected a reboot warning, got %+v", created.Diagnostics)
	}
}

func TestOnboarding_ReadDriftAndDelete(t *testing.T) {
	c, m := newMockOnboardingServer(t)
	r := &instanceOnboardingResource{client: c}
	created := createOnboarding(t, r, onboardingValue(nil))
	readOnboarding(t, r, created.State)
	done := readOnboarding(t, r, created.State) // COMPLETED

	// Offboarded outside Terraform: warn, don't re-submit.
	delete(m.managed, "/data")
	m.unmanaged["/data"] = "Ready to Onboard"
	drift := readOnboarding(t, r, done.State)
	if len(drift.Diagnostics.Warnings()) != 1 || !strings.Contains(drift.Diagnostics.Warnings()[0].Detail(), "no longer onboarded") {
		t.Fatalf("expected an offboarded warning, got %+v", drift.Diagnostics)
	}

	// The job record gone: the last known status stays.
	delete(m.jobs, "48213")
	if st := onboardingState(t, readOnboarding(t, r, done.State).State); st.Status.ValueString() != "COMPLETED" {
		t.Fatalf("a purged job must keep the last status, got %q", st.Status.ValueString())
	}

	// Destroy: no API call, a warning that nothing was offboarded.
	m.calls = nil
	var del resource.DeleteResponse
	r.Delete(context.Background(), resource.DeleteRequest{State: done.State}, &del)
	if del.Diagnostics.HasError() || len(m.calls) != 0 || !strings.Contains(del.Diagnostics.Warnings()[0].Detail(), "stay onboarded") {
		t.Fatalf("Delete: %+v / %v", del.Diagnostics, m.calls)
	}
}

func TestOnboarding_UpdateAddsMountPoints(t *testing.T) {
	c, m := newMockOnboardingServer(t)
	r := &instanceOnboardingResource{client: c}
	sch := schemaOf(t, r)
	created := createOnboarding(t, r, onboardingValue(nil))
	st := onboardingState(t, created.State)
	plan := onboardingValue(map[string]tftypes.Value{"id": strVal(st.ID.ValueString()), "mount_points": mountPointsVal("/data", "/logs")})
	var up resource.UpdateResponse
	up.State = tfsdk.State{Schema: sch}
	r.Update(context.Background(), resource.UpdateRequest{Plan: tfsdk.Plan{Raw: plan, Schema: sch}, State: created.State}, &up)
	after := onboardingState(t, up.State)
	if up.Diagnostics.HasError() || len(m.posts) != 2 || !strings.Contains(m.posts[1], `"mountPoints":["/logs"]`) || after.OnboardingID.ValueString() != "48214" ||
		after.IdempotencyKey.Equal(st.IdempotencyKey) {
		t.Fatalf("Update: %+v / %v / %+v", up.Diagnostics, m.posts, after)
	}
}

func TestOnboarding_Import(t *testing.T) {
	c, m := newMockOnboardingServer(t)
	m.managed["/data"] = client.PartitionOnboarded
	delete(m.unmanaged, "/data")
	r := &instanceOnboardingResource{client: c}
	sch := schemaOf(t, r)
	imp := resource.ImportStateResponse{State: tfsdk.State{Schema: sch, Raw: tftypes.NewValue(onboardingType(), nil)}}
	r.ImportState(context.Background(), resource.ImportStateRequest{ID: "AWS/123456789012/i-1"}, &imp)
	if imp.Diagnostics.HasError() {
		t.Fatalf("ImportState: %+v", imp.Diagnostics)
	}
	st := onboardingState(t, readOnboarding(t, r, imp.State).State)
	mps := []string{}
	st.MountPoints.ElementsAs(context.Background(), &mps, false)
	if len(mps) != 1 || mps[0] != "/data" || st.Status.ValueString() != "COMPLETED" {
		t.Fatalf("imported %+v", st)
	}
	// Nothing onboarded: nothing to import.
	delete(m.managed, "/data")
	if got := readOnboarding(t, r, imp.State); !got.State.Raw.IsNull() {
		t.Fatal("an instance with nothing onboarded must not import")
	}
	// Bad ID.
	bad := resource.ImportStateResponse{State: tfsdk.State{Schema: sch, Raw: tftypes.NewValue(onboardingType(), nil)}}
	r.ImportState(context.Background(), resource.ImportStateRequest{ID: "AWS/i-1"}, &bad)
	if !bad.Diagnostics.HasError() {
		t.Fatal("expected an error for a malformed import ID")
	}
}

func planOnboarding(t *testing.T, prior, cfg tftypes.Value) *tfprotov6.PlanResourceChangeResponse {
	t.Helper()
	priorDV, err := tfprotov6.NewDynamicValue(onboardingType(), prior)
	if err != nil {
		t.Fatal(err)
	}
	cfgDV, err := tfprotov6.NewDynamicValue(onboardingType(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := newTestProviderServer(t).PlanResourceChange(context.Background(), &tfprotov6.PlanResourceChangeRequest{
		TypeName: "lucidity_instance_onboarding", PriorState: &priorDV, ProposedNewState: &cfgDV, Config: &cfgDV,
	})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestOnboardingRPC_PlanRules(t *testing.T) {
	null := tftypes.NewValue(onboardingType(), nil)
	known := func(mps ...string) tftypes.Value {
		return onboardingValue(map[string]tftypes.Value{
			"id": strVal("AWS/123456789012/i-1"), "mount_points": mountPointsVal(mps...), "onboarding_id": strVal("1"), "status": strVal("COMPLETED"),
			"failure_message": tftypes.NewValue(tftypes.String, nil), "idempotency_key": strVal("k"),
			"mount_point_status": tftypes.NewValue(tftypes.Map{ElementType: tftypes.String}, nil),
		})
	}
	config := func(mps ...string) tftypes.Value {
		return onboardingValue(map[string]tftypes.Value{"mount_points": mountPointsVal(mps...)})
	}
	if resp := planOnboarding(t, null, config("/", "/data")); !hasErrorDiagnostic(resp.Diagnostics) {
		t.Fatal("a create mixing root and data must fail at plan")
	}
	if resp := planOnboarding(t, known("/data", "/logs"), config("/data")); !hasErrorDiagnostic(resp.Diagnostics) {
		t.Fatal("removing a mount point must fail at plan")
	}
	if resp := planOnboarding(t, known("/data"), config("/data", "/")); hasErrorDiagnostic(resp.Diagnostics) {
		t.Fatalf("adding only the root partition later must be allowed: %+v", resp.Diagnostics)
	}
	if resp := planOnboarding(t, known("/data"), config("/data", "/logs", "/")); !hasErrorDiagnostic(resp.Diagnostics) {
		t.Fatal("adding root and data together must fail at plan")
	}
	if resp := planOnboarding(t, known("/data"), config("/data", "/logs")); hasErrorDiagnostic(resp.Diagnostics) {
		t.Fatalf("adding a data mount point must be allowed: %+v", resp.Diagnostics)
	}
}

func TestInstanceDataSource(t *testing.T) {
	c, m := newMockOnboardingServer(t)
	m.managed["/data"] = client.PartitionOnboarded
	delete(m.unmanaged, "/data")
	m.reboot["/logs"] = true
	var got instanceDataSourceModel
	readDataSource(t, &instanceDataSource{client: c}, map[string]tftypes.Value{
		"cloud_provider": strVal("AWS"), "cloud_provider_account_id": strVal("123456789012"), "instance_id": strVal("i-1"),
	}).Get(context.Background(), &got)
	if !got.Known.ValueBool() || got.AgentHealth.ValueString() != "UP" || len(got.MountPoints) != 3 {
		t.Fatalf("got %+v", got)
	}
	byMP := map[string]instanceMountPointModel{}
	for _, mp := range got.MountPoints {
		byMP[mp.MountPoint.ValueString()] = mp
	}
	if !byMP["/data"].Onboarded.ValueBool() || byMP["/logs"].Onboarded.ValueBool() || !byMP["/logs"].RebootBasedOnboard.ValueBool() || byMP["/logs"].Status.ValueString() != "Ready to Onboard" {
		t.Fatalf("mount points: %+v", byMP)
	}
}
