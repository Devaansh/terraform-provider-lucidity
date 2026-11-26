package client

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
)

// Autoscaler Onboarding API (v1). Onboarding is asynchronous: POST puts the
// instances into one scheduled job that starts about six minutes later and
// can run for minutes to days; GET reads its status. There is no API to
// offboard or cancel.
const onboardingsPath = "/autoscaler/v1/instances/onboardings"

// MaxOnboardingInstances is the API's batch limit per request.
const MaxOnboardingInstances = 100

// Onboarding statuses, per instance, rolled up from its partitions.
const (
	OnboardingScheduled  = "SCHEDULED"
	OnboardingInProgress = "IN_PROGRESS"
	OnboardingCompleted  = "COMPLETED"
	OnboardingFailed     = "FAILED"
	OnboardingCancelled  = "CANCELLED"
	OnboardingUnknown    = "UNKNOWN"
)

// IsOnboardingFinished reports whether every partition has finished.
func IsOnboardingFinished(status string) bool {
	return status == OnboardingCompleted || status == OnboardingFailed || status == OnboardingCancelled
}

// PartitionOnboarded is the Instances API's status for an onboarded
// (managed) partition.
const PartitionOnboarded = "ON_BOARDED"

// OnboardingInstance is one instance in an onboarding: the request shape,
// plus Status and FailureMessage (per mount point) in responses.
type OnboardingInstance struct {
	PolicyInstanceIdentifier
	MountPoints    []string `json:"mountPoints"`
	Status         string   `json:"status,omitempty"`
	FailureMessage string   `json:"failureMessage,omitempty"`
}

// Onboarding is one onboarding job.
type Onboarding struct {
	ID        string               `json:"id"`
	Instances []OnboardingInstance `json:"instances"`
}

type onboardingRequest struct {
	Instances []OnboardingInstance `json:"instances"`
}

// CreateOnboarding schedules onboarding for 1 to 100 instances. The
// idempotency key (required here, up to 240 characters) makes a resend
// return the original job instead of scheduling a second one, which is
// what makes retrying a 5xx or a lost response safe. Reusing the key with
// different input is a 409.
func (c *Client) CreateOnboarding(ctx context.Context, idempotencyKey string, instances []OnboardingInstance) (*Onboarding, error) {
	if len(instances) == 0 || len(instances) > MaxOnboardingInstances {
		return nil, fmt.Errorf("lucidity: CreateOnboarding takes 1 to %d instances, got %d", MaxOnboardingInstances, len(instances))
	}
	if idempotencyKey == "" || len(idempotencyKey) > 240 {
		return nil, fmt.Errorf("lucidity: CreateOnboarding needs an idempotency key of 1 to 240 characters")
	}
	var out Onboarding
	if err := c.Do(withIdempotencyKey(ctx, idempotencyKey), http.MethodPost, onboardingsPath, onboardingRequest{Instances: instances}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetOnboarding reads an onboarding job, including ones scheduled from the
// dashboard. 404: unknown, another account's, or not an onboarding job.
func (c *Client) GetOnboarding(ctx context.Context, id string) (*Onboarding, error) {
	var out Onboarding
	if err := c.Do(ctx, http.MethodGet, onboardingsPath+"/"+url.PathEscape(id), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// headerIdempotencyKey is sent only on calls made with withIdempotencyKey.
const headerIdempotencyKey = "Idempotency-Key"

type idempotencyKeyKey struct{}

func withIdempotencyKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, idempotencyKeyKey{}, key)
}

func idempotencyKeyFor(ctx context.Context) string {
	k, _ := ctx.Value(idempotencyKeyKey{}).(string)
	return k
}
