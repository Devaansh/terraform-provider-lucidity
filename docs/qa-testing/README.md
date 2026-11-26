# Live QA test logs — index

The provider is organized into functional **sections**, matching Lucidity's
own feature areas rather than Terraform's resource/data-source boundaries.
Each section that has shipped gets its own live QA test log here, tracking
execution of its test matrix against real accounts (AWS + a real Lucidity
account) — separate from [CHANGELOG.md](../../CHANGELOG.md) (what shipped).
A section's log is a pure run log: once a test resolves an open question or
uncovers new behavior, that finding gets folded into the relevant section's
notes; the log here just tracks whether/when/how each case was run.

**Status legend** (used by every section's log): `Not run` / `Pass` / `Fail`
/ `Blocked` (needs something before it can run, noted in that row's Notes).

## Sections

| Section | Status | Log |
|---|---|---|
| Authentication management | Shipped (Phase 1); revamped in v0.2.0 | [authentication-management.md](authentication-management.md) |
| Account management | Shipped (Phase 2); revamped in v0.2.0 | [account-management.md](account-management.md) |
| User management | v0.2.0: users/roles data sources and service accounts; the `lucidity_user` resource waits for the API | [user-management.md](user-management.md) |
| Permission validation (cloud IAM vs. Lucidity requirements) | Not yet implemented | — |
| Agent install and status validation | Not yet implemented | — |
| Buffer policy management | v0.2.0 (scaling policies) | [buffer-policy-management.md](buffer-policy-management.md) |
| Temporary buffer management | Not yet implemented | — |
| Onboarding and Disk management | v0.2.0 (VM onboarding) | [onboarding-disk-management.md](onboarding-disk-management.md) |

When a new section ships, add its log here as `docs/qa-testing/<section-slug>.md`
following the same conventions as the existing logs (status legend,
prerequisites, execution order, numbered test-case tables with ID/test
case/status/date/notes columns), and add its row above with a link.

From v0.2.0, the tables also have an **Expected result** column, so a run
can be judged Pass or Fail without re-deriving what should happen. A
release that changes a shipped section adds a new part to that section's
log (e.g. "v0.2.0 run (revamped APIs)") rather than overwriting the
earlier results.

From v0.2.0 the runs use released pre-releases (`v0.2.0-t1`, `-t2`, ...)
from the Devaansh registry, pinned exactly in the test configuration, on a
new Lucidity account (dev deployment) and AWS accounts from DevOps. Each
case's Notes record the build it ran on. What Terraform can't do (agent
install, VM onboarding, dashboard-side drift) is done by hand or via the API.
