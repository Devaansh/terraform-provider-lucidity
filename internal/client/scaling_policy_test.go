package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
)

func TestListScalingPolicies(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc(scalingPoliciesPath, func(w http.ResponseWriter, r *http.Request) {
		writeEnvelope(w, http.StatusOK, true, []map[string]any{
			{"id": 0, "name": "Default", "attachedInstanceCount": 22, "policy": map[string]any{
				"capacity":    map[string]any{"desiredUtilisationPercentage": 75, "maxDiskPoolSizeGiB": nil, "minBufferSizeGiB": 20, "maxBufferSizeGiB": 250},
				"performance": map[string]any{"minDiskSizeGiB": nil, "maxDiskSizeGiB": nil, "provisionedIops": nil, "provisionedThroughput": nil},
			}},
			{"id": 33, "name": "prod-db-volumes", "attachedInstanceCount": 4, "policy": map[string]any{
				"capacity":    map[string]any{"desiredUtilisationPercentage": 80, "maxDiskPoolSizeGiB": 2000, "minBufferSizeGiB": 30, "maxBufferSizeGiB": 300},
				"performance": map[string]any{"minDiskSizeGiB": 8, "maxDiskSizeGiB": 64, "provisionedIops": 3000, "provisionedThroughput": nil},
			}},
		}, nil, "r")
	})
	c, _ := newTenantTestClient(t, mux)

	got, err := c.ListScalingPolicies(context.Background())
	if err != nil || len(got) != 2 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if d := got[0]; d.ID != DefaultScalingPolicyID || d.Policy.Capacity.MaxDiskPoolSizeGiB != nil || !d.Policy.Performance.IsEmpty() {
		t.Fatalf("Default policy: nulls must decode as unset, got %+v", d)
	}
	p := got[1]
	if p.ID != 33 || *p.Policy.Capacity.MaxBufferSizeGiB != 300 || *p.Policy.Performance.MaxDiskSizeGiB != 64 ||
		*p.Policy.Performance.ProvisionedIops != 3000 || p.Policy.Performance.ProvisionedThroughput != nil || p.AttachedInstanceCount != 4 {
		t.Fatalf("got %+v", p)
	}
	if p, ok := FindScalingPolicyByName(got, "prod-db-volumes"); !ok || p.ID != 33 {
		t.Fatalf("FindScalingPolicyByName: %+v %v", p, ok)
	}
}

// Unset settings are left out of the body (PUT clears them; the API applies
// its default for maxBufferSizeGiB), and an empty performance is omitted.
func TestUpdateScalingPolicy_SendsOnlySetFields(t *testing.T) {
	var body string
	mux := http.NewServeMux()
	mux.HandleFunc(scalingPoliciesPath+"/33", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			t.Fatalf("got method %s, want PUT", r.Method)
		}
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		body = string(raw)
		writeEnvelope(w, http.StatusOK, true, map[string]any{"id": 33, "name": "n"}, nil, "r")
	})
	c, _ := newTenantTestClient(t, mux)
	min := int64(30)
	if _, err := c.UpdateScalingPolicy(context.Background(), 33, ScalingPolicySettings{Name: "n", Policy: ScalingPolicyConfig{
		Capacity: ScalingPolicyCapacity{DesiredUtilisationPercentage: 80, MinBufferSizeGiB: &min},
	}}); err != nil {
		t.Fatalf("UpdateScalingPolicy: %v", err)
	}
	if want := `{"name":"n","policy":{"capacity":{"desiredUtilisationPercentage":80,"minBufferSizeGiB":30}}}`; body != want {
		t.Fatalf("got body %s, want %s", body, want)
	}
}

func TestGetScalingPolicy_AttachedInstances(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc(scalingPoliciesPath+"/0", func(w http.ResponseWriter, r *http.Request) {
		writeEnvelope(w, http.StatusOK, true, map[string]any{"id": 0, "name": "Default", "attachedInstanceCount": 3,
			"policy": map[string]any{"capacity": map[string]any{"desiredUtilisationPercentage": 75}},
			"attachedInstances": []map[string]any{
				{"cloudProvider": "AWS", "cloudProviderAccountId": "123456789012", "instanceId": "i-1"},
				{"cloudProvider": "AZURE", "cloudProviderAccountId": "sub", "resourceGroup": "rg", "instanceId": "vm"},
			}}, nil, "r")
	})
	c, _ := newTenantTestClient(t, mux)
	p, err := c.GetScalingPolicy(context.Background(), DefaultScalingPolicyID)
	if err != nil || len(p.AttachedInstances) != 2 || p.AttachedInstances[1].ResourceGroup != "rg" || p.AttachedInstanceCount != 3 {
		t.Fatalf("got %+v, %v", p, err)
	}
}

func TestAttachDetachScalingPolicy(t *testing.T) {
	var seen []string
	mux := http.NewServeMux()
	for _, action := range []string{"attach", "detach"} {
		action := action
		mux.HandleFunc(scalingPoliciesPath+"/33/"+action, func(w http.ResponseWriter, r *http.Request) {
			var body policyInstancesRequest
			_ = json.NewDecoder(r.Body).Decode(&body)
			if r.Method != http.MethodPost || len(body.InstanceIdentifiers) != 1 || body.InstanceIdentifiers[0].ResourceGroup != "prod-rg" {
				t.Fatalf("%s: got %s %+v", action, r.Method, body)
			}
			seen = append(seen, action)
			writeEnvelope(w, http.StatusOK, true, nil, nil, "r")
		})
	}
	c, _ := newTenantTestClient(t, mux)
	inst := []PolicyInstanceIdentifier{{CloudProvider: "AZURE", CloudProviderAccountID: "sub", ResourceGroup: "prod-rg", InstanceID: "vm-db-01"}}
	if err := c.AttachScalingPolicy(context.Background(), 33, inst); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if err := c.DetachScalingPolicy(context.Background(), 33, inst); err != nil {
		t.Fatalf("detach: %v", err)
	}
	if len(seen) != 2 {
		t.Fatalf("got %v", seen)
	}
}

func TestGetScalingPolicy_NotFound(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc(scalingPoliciesPath+"/90404", func(w http.ResponseWriter, r *http.Request) {
		writeEnvelope(w, http.StatusNotFound, false, nil, &envelopeError{Code: "NOT_FOUND", Message: "Scaling policy not found: 90404"}, "r")
	})
	c, _ := newTenantTestClient(t, mux)
	_, err := c.GetScalingPolicy(context.Background(), 90404)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "NOT_FOUND" {
		t.Fatalf("got %v", err)
	}
}

// Create isn't retried on 5xx (the caller looks the policy up by name).
func TestCreateScalingPolicy_DoesNotRetry5xx(t *testing.T) {
	var posts int
	mux := http.NewServeMux()
	mux.HandleFunc(scalingPoliciesPath, func(w http.ResponseWriter, r *http.Request) {
		posts++
		writeEnvelope(w, http.StatusInternalServerError, false, nil, &envelopeError{Code: "INTERNAL_ERROR", Message: "boom"}, "r")
	})
	c, _ := newTenantTestClient(t, mux)
	if _, err := c.CreateScalingPolicy(context.Background(), ScalingPolicySettings{Name: "n"}); err == nil || posts != 1 {
		t.Fatalf("got err %v after %d POSTs, want an error after exactly 1", err, posts)
	}
}

func TestGetInstances(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc(instancesPath, func(w http.ResponseWriter, r *http.Request) {
		var body instancesRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.Method != http.MethodPost || len(body.Instances) != 2 {
			t.Fatalf("got %s %+v", r.Method, body)
		}
		writeEnvelope(w, http.StatusOK, true, map[string]any{"instances": []map[string]any{
			{"instanceIdentifier": map[string]any{"cloudProvider": "AWS", "instanceId": "i-1", "tenantId": "tenant-1"},
				"managedPartition": map[string]any{"scalingPolicyResponse": map[string]any{"scalingPolicyId": 42, "scalingPolicyName": "default-policy"}}},
			{"instanceIdentifier": map[string]any{"cloudProvider": "AZURE", "instanceId": "vm", "resourceGroup": "rg"},
				"managedPartition": map[string]any{"scalingPolicyResponse": nil}, "agentVersion": nil},
		}}, nil, "r")
	})
	c, _ := newTenantTestClient(t, mux)

	got, err := c.GetInstances(context.Background(), []PolicyInstanceIdentifier{{CloudProvider: "AWS", InstanceID: "i-1"}, {CloudProvider: "AZURE", InstanceID: "vm", ResourceGroup: "rg"}})
	if err != nil {
		t.Fatalf("GetInstances: %v", err)
	}
	if p := got[0].ManagedPartition.ScalingPolicy; p == nil || p.ScalingPolicyID != 42 || got[0].InstanceIdentifier.TenantID != "tenant-1" {
		t.Fatalf("first entry: %+v", got[0])
	}
	if got[1].ManagedPartition.ScalingPolicy != nil || got[1].InstanceIdentifier.ResourceGroup != "rg" {
		t.Fatalf("second entry: %+v", got[1])
	}
	if _, err := c.GetInstances(context.Background(), nil); err == nil {
		t.Fatal("an empty list must be rejected before calling the API")
	}
}
