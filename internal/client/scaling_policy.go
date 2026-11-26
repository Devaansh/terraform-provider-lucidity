package client

import (
	"context"
	"net/http"
	"strconv"
)

// scalingPoliciesPath is the Autoscaler Scaling Policies API base path
// (revamped; replaces /public/v1/scaling-policies).
const scalingPoliciesPath = "/autoscaler/v1/scaling-policies"

// DefaultScalingPolicyID is the account's Default policy: set by Lucidity,
// applied to every managed VM without another policy. It can be read but
// not changed, deleted, attached or detached.
const DefaultScalingPolicyID int64 = 0

// ScalingPolicyCapacity is policy.capacity. Only the desired utilisation is
// required; every other field is optional and unset (null) when nil.
// MaxBufferSizeGiB defaults to 250 when omitted (an account-level limit).
type ScalingPolicyCapacity struct {
	DesiredUtilisationPercentage int64  `json:"desiredUtilisationPercentage"`
	MaxDiskPoolSizeGiB           *int64 `json:"maxDiskPoolSizeGiB,omitempty"`
	MinBufferSizeGiB             *int64 `json:"minBufferSizeGiB,omitempty"`
	MaxBufferSizeGiB             *int64 `json:"maxBufferSizeGiB,omitempty"`
}

// ScalingPolicyPerformance is policy.performance: disk size (SKU) bounds and
// provisioned performance. All optional.
type ScalingPolicyPerformance struct {
	MinDiskSizeGiB        *int64 `json:"minDiskSizeGiB,omitempty"`
	MaxDiskSizeGiB        *int64 `json:"maxDiskSizeGiB,omitempty"`
	ProvisionedIops       *int64 `json:"provisionedIops,omitempty"`
	ProvisionedThroughput *int64 `json:"provisionedThroughput,omitempty"` // MB/s
}

// IsEmpty reports whether no performance field is set.
func (p *ScalingPolicyPerformance) IsEmpty() bool {
	return p == nil || (p.MinDiskSizeGiB == nil && p.MaxDiskSizeGiB == nil && p.ProvisionedIops == nil && p.ProvisionedThroughput == nil)
}

// ScalingPolicyConfig is the policy object.
type ScalingPolicyConfig struct {
	Capacity    ScalingPolicyCapacity     `json:"capacity"`
	Performance *ScalingPolicyPerformance `json:"performance,omitempty"`
}

// ScalingPolicySettings is the body of create and update. PUT replaces the
// whole policy: an optional field left out is cleared (and
// maxBufferSizeGiB goes back to 250), so callers send every set field.
type ScalingPolicySettings struct {
	Name   string              `json:"name"`
	Policy ScalingPolicyConfig `json:"policy"`
}

// ScalingPolicy is a policy as the API returns it.
type ScalingPolicy struct {
	ID int64 `json:"id"`
	ScalingPolicySettings
	// AttachedInstanceCount counts running instances on the policy.
	AttachedInstanceCount int64 `json:"attachedInstanceCount"`
	// AttachedInstances is returned by GET /{id} only. It leaves out
	// stopped instances (also from the count) and some it can't identify
	// (Azure scale sets, instances without a resource group or a matching
	// tenant), so it can be shorter than the count.
	AttachedInstances []PolicyInstanceIdentifier `json:"attachedInstances,omitempty"`
}

// PolicyInstanceIdentifier identifies an instance to attach or detach.
// CloudProvider is AWS, AZURE or GCP (case-sensitive); ResourceGroup is
// required for AZURE only.
type PolicyInstanceIdentifier struct {
	CloudProvider          string `json:"cloudProvider"`
	CloudProviderAccountID string `json:"cloudProviderAccountId"`
	ResourceGroup          string `json:"resourceGroup,omitempty"`
	InstanceID             string `json:"instanceId"`
}

type policyInstancesRequest struct {
	InstanceIdentifiers []PolicyInstanceIdentifier `json:"instanceIdentifiers"`
}

func scalingPolicyPath(id int64) string {
	return scalingPoliciesPath + "/" + strconv.FormatInt(id, 10)
}

// ListScalingPolicies returns every scaling policy in the caller's account.
func (c *Client) ListScalingPolicies(ctx context.Context) ([]ScalingPolicy, error) {
	var out []ScalingPolicy
	if err := c.Do(ctx, http.MethodGet, scalingPoliciesPath, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// CreateScalingPolicy creates a policy.
//
// DoNoRetry5xx: a 5xx doesn't prove the policy wasn't created, and a blind
// retry would then fail with a misleading name CONFLICT. The caller looks
// the policy up by name instead (names are unique per account).
func (c *Client) CreateScalingPolicy(ctx context.Context, settings ScalingPolicySettings) (*ScalingPolicy, error) {
	var out ScalingPolicy
	if err := c.DoNoRetry5xx(ctx, http.MethodPost, scalingPoliciesPath, settings, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetScalingPolicy fetches one policy. 404 means no such policy in the
// caller's account (another account's policy also returns 404).
func (c *Client) GetScalingPolicy(ctx context.Context, id int64) (*ScalingPolicy, error) {
	var out ScalingPolicy
	if err := c.Do(ctx, http.MethodGet, scalingPolicyPath(id), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateScalingPolicy replaces the whole policy (see ScalingPolicySettings).
func (c *Client) UpdateScalingPolicy(ctx context.Context, id int64, settings ScalingPolicySettings) (*ScalingPolicy, error) {
	var out ScalingPolicy
	if err := c.Do(ctx, http.MethodPut, scalingPolicyPath(id), settings, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteScalingPolicy deletes a policy.
func (c *Client) DeleteScalingPolicy(ctx context.Context, id int64) error {
	return c.Do(ctx, http.MethodDelete, scalingPolicyPath(id), nil, nil)
}

// AttachScalingPolicy attaches a policy to instances.
func (c *Client) AttachScalingPolicy(ctx context.Context, id int64, instances []PolicyInstanceIdentifier) error {
	return c.Do(ctx, http.MethodPost, scalingPolicyPath(id)+"/attach", policyInstancesRequest{InstanceIdentifiers: instances}, nil)
}

// DetachScalingPolicy detaches a policy from instances.
func (c *Client) DetachScalingPolicy(ctx context.Context, id int64, instances []PolicyInstanceIdentifier) error {
	return c.Do(ctx, http.MethodPost, scalingPolicyPath(id)+"/detach", policyInstancesRequest{InstanceIdentifiers: instances}, nil)
}

// FindScalingPolicyByName returns the policy with this name, if any.
func FindScalingPolicyByName(policies []ScalingPolicy, name string) (ScalingPolicy, bool) {
	for _, p := range policies {
		if p.Name == name {
			return p, true
		}
	}
	return ScalingPolicy{}, false
}
