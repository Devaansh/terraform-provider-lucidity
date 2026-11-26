package client

import "context"

// headerTenant carries the Lucidity tenant a call acts on. Service accounts
// hold roles per tenant, and Lucidity's docs say to call APIs with the
// Bearer token "and X-tenant". The value is a tenantId as GET /v1/tenants
// returns it: one per onboarded AWS account (Azure: subscription), formed
// "<Lucidity account name>_<cloud account ID>", e.g.
// "lucidity-e2e_123456789012". Engineering: matched exactly.
//
// There's deliberately no client-wide default: one workspace can act on
// several tenants, so each resource or data source names its own.
const headerTenant = "X-tenant"

type tenantKey struct{}

// WithTenant returns a context whose calls send this tenant as X-tenant.
// An empty tenantID leaves ctx unchanged (no header is sent).
func WithTenant(ctx context.Context, tenantID string) context.Context {
	if tenantID == "" {
		return ctx
	}
	return context.WithValue(ctx, tenantKey{}, tenantID)
}

// tenantFor returns the X-tenant value for a call, or "" (header not sent).
func tenantFor(ctx context.Context) string {
	t, _ := ctx.Value(tenantKey{}).(string)
	return t
}
