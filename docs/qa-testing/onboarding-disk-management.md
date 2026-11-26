# Live QA test log — Onboarding and Disk management

**Section:** VM onboarding (v0.2.0): the `lucidity_instance_onboarding`
resource and the `lucidity_instance` data source, on the Autoscaler
Onboarding API (`/autoscaler/v1/instances/onboardings`) and the Instances
API (`POST /autoscaler/v1/instances`). See [README.md](README.md) for the
full list of provider sections. The caveats and open questions behind
these cases are on the caveats page shared with delivery and engineering.

**Status legend:** `Not run` / `Pass` / `Fail` / `Blocked` (needs something
before it can run, noted in Notes).

**Prerequisites:**
- A released `v0.2.0-tN` pre-release from the Devaansh registry, pinned
  exactly. Record the build in Notes.
- Account A onboarded (`lucidity_tenant`), with EC2 instances running the
  Lucidity agent: at least three with a spare data volume each (one is kept
  un-onboarded for later cases). One with two data mount points.
- Onboarding can't be undone through the API: every onboarded mount point
  stays onboarded until support offboards it. Plan the instances so the
  destructive cases don't run out of fresh mount points.
- Record each onboarding's real duration in Notes (open question C1).

**Execution order:** data source (O1) → onboarding (O2) → change and drift
(O3) → import and destroy (O4).

## O1. Instance data source

| ID | Test case | Expected result | Status | Date | Notes / evidence |
|---|---|---|---|---|---|
| O1.1 | `lucidity_instance` for an instance with the agent running | `known = true`, agent health and version, every mount point with its status; `reboot_based_onboard` per mount point | Not run | | Record the status values seen (C8, C14) |
| O1.2 | For an instance without the agent, and for a made-up instance ID | `known = false`, no mount points; record whether the API errors instead | Not run | | |

## O2. Onboarding

| ID | Test case | Expected result | Status | Date | Notes / evidence |
|---|---|---|---|---|---|
| O2.1 | Onboard one data mount point, defaults | Apply returns in seconds; `status = SCHEDULED`; `onboarding_id` matches the dashboard's jobs page; the job starts about six minutes later | Not run | | |
| O2.2 | `plan` / refresh while it runs, and after it finishes | `status` moves SCHEDULED → IN_PROGRESS → COMPLETED; `mount_point_status` becomes ON_BOARDED; plans show no changes | Not run | | Record how long it took |
| O2.3 | Onboard two mount points with `wait_for_completion = true` | Apply waits and ends COMPLETED; or, past `timeouts.create`, ends with the “still running” warning and later refreshes finish it | Not run | | |
| O2.4 | A mount point that fails (e.g. one Lucidity rejects at runtime) | Status FAILED with `failure_message`; a warning, not an error; the next apply doesn't re-submit; `-replace` does | Not run | | Depends on finding a reproducible failure |
| O2.5 | A VM created in the same apply (agent installed by user data) with `wait_for_ready = true` | Waits for the agent, then submits. Without `wait_for_ready`: a 400 with the guidance message | Not run | | C8 |
| O2.6 | Mount points spelled differently from the instance (`/data/`, `d`, `D:`) | Record what the API accepts (C21) | Not run | | |
| O2.7 | `mount_points = ["/", "/data"]` in a new resource | Fails at plan, nothing submitted | Not run | | |
| O2.8 | Root partition alone, on a tenant without root onboarding enabled | Readable 400 | Not run | | C11 |
| O2.9 | An instance limited to one mount point at a time, with two listed | Readable 400 | Not run | | C12; needs such an instance |
| O2.10 | A mount point onboarded in the dashboard first, then the same in Terraform | No job submitted; warning; `status = COMPLETED` | Not run | | C15 |
| O2.11 | A mount point being onboarded from the dashboard right now | 409 with the job ID in the message and the guidance | Not run | | C15 |
| O2.12 | A mount point whose onboarding reboots the VM (if one exists) | Warning before submitting | Not run | | C4 |
| O2.13 | A service account with and without `tenant_id`; an instance in a cloud account not onboarded | Record whether `X-tenant` is needed; 403 explained for the unmapped account | Not run | | C9 |

## O3. Change and drift

| ID | Test case | Expected result | Status | Date | Notes / evidence |
|---|---|---|---|---|---|
| O3.1 | Add a mount point to an onboarded instance | In place; one new job for just that mount point; new `onboarding_id` and `idempotency_key` | Not run | | |
| O3.2 | Remove a mount point from `mount_points` | Fails at plan, nothing changes | Not run | | |
| O3.3 | Change only `wait_for_completion` or `timeouts` | Plan shows only that change; apply makes no API call | Not run | | |
| O3.4 | Have support offboard a mount point, then refresh | Warning “no longer onboarded”; no re-submit | Not run | | C17; needs support |
| O3.5 | Attach a scaling policy while onboarding is still running, then after | First: the attach fails (instance not onboarded). After completion: works | Not run | | C10 |
| O3.6 | Stop or terminate the instance after onboarding, then refresh | Record what the Instances API reports; terminated → “unknown to Lucidity” warning | Not run | | C18 |

## O4. Import and destroy

| ID | Test case | Expected result | Status | Date | Notes / evidence |
|---|---|---|---|---|---|
| O4.1 | Import an instance onboarded in the dashboard | `mount_points` = the onboarded ones; next plan clean if the config matches | Not run | | |
| O4.2 | Import an instance with nothing onboarded; a malformed ID | “Cannot import non-existent remote object”; format error | Not run | | |
| O4.3 | Destroy an onboarded instance | Removed from state with the “not offboarded” warning; still onboarded in the dashboard | Not run | | |
| O4.4 | Destroy within six minutes of applying | Warning that the scheduled job carries on; the job does run | Not run | | C6 |
