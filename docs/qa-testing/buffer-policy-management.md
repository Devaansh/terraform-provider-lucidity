# Live QA test log — Buffer policy management

**Section:** Buffer policy management (v0.2.0): the `lucidity_scaling_policy`
and `lucidity_scaling_policy_attachment` resources and the
`lucidity_scaling_policies` and `lucidity_scaling_policy` data sources, on
the revamped Autoscaler APIs (`/autoscaler/v1/scaling-policies`, with
`capacity` and `performance` settings, and `POST /autoscaler/v1/instances`
to check which policy an instance has). Authentication is covered in
[authentication-management.md](authentication-management.md). See
[README.md](README.md) for the full list of provider sections.

**Status legend:** `Not run` / `Pass` / `Fail` / `Blocked` (needs something
before it can run, noted in Notes).

**Prerequisites:**
- Terraform CLI and a released `v0.2.0-tN` pre-release from the Devaansh
  registry, pinned exactly. Record the build in Notes.
- The dev deployment (`https://www.web.lucidity.dev/dashboard`) and a user
  refresh token. A few cases are repeated with a service account.
- An onboarded AWS tenant with **at least two instances managed by
  Lucidity** (agent installed). Instance 1 starts with no policy; instance 2
  starts with a policy created in the dashboard.
- Optional: an Azure VM and a GCP instance managed by Lucidity (B2.12);
  an instance under a cloud account that belongs to a different Lucidity
  account (B2.10).

**Execution order:** policies (B1.1–B1.11) → attachments (B2.1–B2.14) →
data sources (B3.x) → the destroy cases (B1.12–B1.15), which need the
attachments still in place.

## B1. Scaling policy

| ID | Test case | Expected result | Status | Date | Notes / evidence |
|---|---|---|---|---|---|
| B1.1 | Create a policy with every `capacity` and `performance` setting (README example), including `provisioned_iops` and `provisioned_throughput_mbps` | Created; `id` set; every setting matches the dashboard | Not run | | |
| B1.2 | `plan` right after B1.1 | "No changes" | Not run | | |
| B1.3 | Create with only `name` and `capacity.desired_utilization_percent` | Created; `max_buffer_size_gib` reads 250 (Lucidity's default); other settings null; no `performance` in state; next plan clean | Not run | | Answers the mandatory-fields review for this module |
| B1.4 | Relations: min buffer above max; DiskPool ≤ min buffer or < max buffer; min disk above max; an empty `performance = {}` | All fail at plan, before any API call | Not run | | |
| B1.5 | Account limits: `min_buffer_size_gib = 10`, `max_buffer_size_gib = 100`, `max_disk_size_gib = 70000` | Lucidity rejects each with a readable 400 naming the limit (the provider doesn't check these) | Not run | | |
| B1.6 | Change one setting, e.g. `max_buffer_size_gib` | In place; no other setting changes in the dashboard | Not run | | |
| B1.7 | Remove `max_buffer_size_gib` from the config; remove the `performance` block | Plan shows max buffer as known after apply → 250; performance settings cleared in the dashboard | Not run | | PUT clears what's left out |
| B1.8 | Rename; then create or rename to a name already in use | Rename in place; duplicate gets "name already in use" with the existing ID and import command | Not run | | |
| B1.9 | Change a setting in the dashboard (capacity and performance), then `plan` | Plan shows them changing back, in place | Not run | | |
| B1.10 | Import a policy created in the dashboard; also `abc`, a non-existent ID, and `0` | Import works, next plan matches config; `abc` → numeric ID error; non-existent → "Cannot import non-existent remote object"; `0` → the Default-policy explanation | Not run | | |
| B1.11 | Provisioned performance edge cases: IOPS or throughput alone; values beyond what the disk size allows | Record what Lucidity accepts and rejects | Not run | | The doc only says > 0 |
| B1.12 | Delete a policy in the dashboard, then `plan` | Warning that it's gone; plan creates it again | Not run | | |
| B1.13 | Destroy a policy that isn't attached anywhere | Deleted in Lucidity | Not run | | |
| B1.14 | Destroy a policy that's still attached to an instance outside this configuration | Record the API's behaviour (rejects, or deletes and returns the instance to Default) and whether the error is readable | Not run | | |
| B1.15 | Destroy a policy used by a temporary buffer (if one can be set up) | 409 shown as "in use by a temporary buffer" with what to do | Not run | | Optional |

## B2. Scaling policy attachment

| ID | Test case | Expected result | Status | Date | Notes / evidence |
|---|---|---|---|---|---|
| B2.1 | Attach the B1.1 policy to instance 1 (`instance_identifier = { ... }`, AWS) | Dashboard shows the policy on the instance; after refresh, the policy's `attached_instance_count` is 1 | Not run | | |
| B2.2 | `plan` right after B2.1 | "No changes" on both the attachment and the policy (the count changing must not show as a diff) | Not run | | |
| B2.3 | Attach the policy to instance 2, which already has another policy | Record the API's behaviour: replaces it, rejects it, or ignores it. If it ignores it, the next refresh drops the attachment and re-plans it forever | Not run | | Not in the API docs; decides whether the provider needs a guard |
| B2.4 | Detach the policy from instance 1 in the dashboard, then `plan` | Warning "no longer attached"; plan attaches it again | Not run | | |
| B2.5 | Move instance 1 to another policy in the dashboard, then `plan` | Warning "instance has a different scaling policy"; plan attaches this one again | Not run | | |
| B2.6 | Change `policy_id` in config to the second policy | Plan shows replace; after apply the instance has the second policy only | Not run | | Destroy-then-create order: detach, then attach |
| B2.7 | Destroy the attachment | Instance has no policy in the dashboard | Not run | | |
| B2.8 | Attach to an instance ID that Lucidity doesn't manage, or with a typo | Clear "policy, instance or account not found" error naming the instance | Not run | | |
| B2.9 | AWS `cloud_provider_account_id` with 11 digits; Azure without `resource_group`; GCP with `resource_group`; `policy_id = "0"` | All four fail at plan, before any API call (`0`: the Default-policy explanation) | Not run | | |
| B2.10 | Instance in a cloud account owned by a different Lucidity account | Readable 403 on attach and on refresh, naming the account | Not run | | Optional; needs a second Lucidity account |
| B2.11 | `instance_identifier` built from another resource's output (unknown until apply), e.g. a `terraform_data` output or an `aws_instance` ID | `plan` succeeds; apply attaches | Not run | | New attribute form in this release |
| B2.12 | Attach on Azure (with `resource_group`) and on GCP | Same as B2.1 | Not run | | Blocked until an Azure VM and a GCP instance are available |
| B2.13 | Import an attachment by `<policy_id>/AWS/<account>/<instance_id>`; then import one where the instance has a different policy | First works, next plan clean; second fails as non-existent | Not run | | |
| B2.14 | Ten or more attachments in one apply (`for_each` over instances) | All attached; no rate-limit or concurrency errors (`max_parallel_requests` default 10) | Not run | | Use as many managed instances as are available |

## B3. Data source and docs

| ID | Test case | Expected result | Status | Date | Notes / evidence |
|---|---|---|---|---|---|
| B3.1 | `lucidity_scaling_policies` | Lists every policy, the Default policy (id 0) first, including ones created in the dashboard; values match | Not run | | |
| B3.3 | `lucidity_scaling_policy` with `id = "0"` | Default policy's settings; `attached_instances` = the running instances with no custom policy | Not run | | |
| B3.4 | `lucidity_scaling_policy` for a custom policy; stop one attached instance and read again | Lists its running instances; the stopped one disappears from the list and the count | Not run | | |
| B3.5 | The data-source example: `for_each` over the Default policy's instances into attachments | Every listed AWS instance gets the custom policy; the Default list empties | Not run | | |
| B3.2 | Copy the Registry examples for all three objects as a new customer would | `terraform validate` passes unchanged; apply works once the IDs are filled in | Not run | | |
