# About GPU leases

**Status: implemented, 2026-12-10.** The contract itself is in
[LEASE-API.md](LEASE-API.md). This page explains why GPUardian needs a new
object for it, what each component changes, and which decisions are still
open.

The first caller is InferenceNX. Its control plane books GPUs for hosted
inference runs through the gateway with a service account. Its workers hold
no GPUardian credential and run no `gpuardian` command. Its spec is
`docs/superpowers/specs/2026-11-27-gpu-reservation-design.md`, under review in
[onenexus-team/InferenceNX#780](https://github.com/onenexus-team/InferenceNX/pull/780).

## Why reservations by index are not enough

A gateway reservation today (`POST /api/servers/{id}/reservations`) falls
short of a lease in six ways. File references are to this repository at
commit `c49a41e`.

- **The caller picks the GPUs.** The request names indexes
  (`protocol.RegisterArgs.GPUs`), and nothing chooses by count. A caller that
  picks from the fleet snapshot races every other holder.
- **The node knows no NUMA node or render node.** `GPUSnapshot` carries
  `uuid` on a best-effort basis, and no PCI address, render node, or NUMA node.
- **A reservation cannot be extended.** `ExpiresAt` is set at creation, and
  no renew path exists in the gateway, the daemon, or the store.
- **Authorizations belong to the account, not to a reservation.** An
  authorization record has no GPU or group field, and a managed authorization
  never expires (`daemon/server.go`, `ExpiresAt` zeroed). It covers every GPU
  the account reserved, and through `enforceSoft` it also claims free GPUs.
  Two bookings of one account on one node cannot be kept apart.
- **Ending a reservation leaves the workload running.** After a managed
  reservation ends, its workload stays entitled, and the GPU falls back to a
  claim (`TestManagedKeyUsesReservedEntitlementAndClaimsFreeGPU`). The process
  dies only when someone else reserves that GPU.
- **Retries are not safe.** No write endpoint takes an idempotency key, and
  every `allow` creates a new `auth_…`.

Reservations by index keep working as they do. A lease is a separate path
that only service accounts use.

## What changes in the node daemon

The daemon advertises a new capability, `lease_v1`, in `/api/v1/info`. The
gateway sends lease requests only to daemons that advertise it, the same way
it gates `reservation_external_session_id` today.

- **GPU facts.** The daemon reads each GPU's PCI address from the vendor tool,
  then its render node from `/sys/bus/pci/devices/<address>/drm/renderD*` and
  its NUMA node from `/sys/bus/pci/devices/<address>/numa_node` (`-1` becomes
  null). The values go into `GPUSnapshot` and into lease answers.
- **Create by count.** One request carries `lease_id`, `gpu_count`,
  `gpu_model`, and the window. Under `enforceMu`, against one process sample,
  the daemon applies the free rule and the NUMA order from the contract,
  writes one reservation group tagged with `lease_id`, and adds the name-based
  workloads. A second request with the same `lease_id` returns the existing
  group, so the gateway can retry after a timeout without taking GPUs twice.
- **Renew.** A new request moves the group's `ExpiresAt` forward, capped at
  the next reservation on any of its GPUs.
- **Scoped authorizations.** An authorization gets an optional `lease_id`.
  When it is set, the authorization matches only processes on that lease's
  GPUs, never takes part in claims or soft claims, does not count toward the
  64-per-key limit, and ends when the lease group ends.
- **Stop on end.** When a lease group is revoked or expires, the daemon keeps
  the ended scoped authorizations as tombstones. On each pass it stops any
  process that matches a tombstone and holds memory on a GPU. It keeps a
  tombstone for as long as it keeps the ended lease, 24 hours, so a
  container that a restart policy brings back is stopped again. Two things
  outrank a tombstone. A process that matches a workload of an active lease
  is allowed on that lease's GPUs, so a new lease can reuse a container
  name. A process that some key authorizes is handled by the key-based
  rules, so a lease that names another tenant's container cannot stop it.
- **Name.** The code already has a legacy `model.Lease` with its own
  `leases` snapshot field and "legacy lease" errors. New daemon code uses a
  `LeaseID` field on the existing reservation and authorization records and
  does not reuse that type.

## What changes in the gateway

- **A lease table** in `history.db`, next to the history tables: lease ID,
  account, node, idempotency key, a hash of the request body, state, the
  leased GPUs, workloads, purpose, `ref_url`, and the times in the contract.
  `modernc.org/sqlite` stays the driver.
- **Create flow.** The gateway writes the row as `pending` with a new
  `lse_…`, checks the quota, and then calls the daemon with that ID. If the
  daemon answers within 8 seconds, the row becomes `active` and the answer is
  `201`. If not, the answer is `202` with the `pending` row. A repeated request
  with the same key calls the daemon again with the same `lease_id`, which is
  safe because the daemon deduplicates on it. The 8-second limit leaves room
  inside InferenceNX's 10-second client timeout.
- **Reconciliation.** A loop compares `pending` and `active` rows with the
  node's snapshot. A `pending` row the node does not know after 2 minutes
  becomes `expired` with `end_reason` `create_failed`. An `active` row whose
  group the node no longer holds becomes `expired` or `revoked`.
- **Service accounts.** A third role, `service`, beside `admin` and `user`,
  with `allowed_nodes` and `gpu_quota` on the account. An admin creates its
  tokens, which may have no expiry. Today a token can only be created by its
  own account in a browser session, and `expiry_days` must be 1 to 365. The
  role is refused on every endpoint outside the lease API and the capacity
  read.
- **Capacity.** `GET /api/capacity` is computed on the gateway from the fleet
  snapshot. It needs the per-GPU process presence that the snapshot strips for
  non-admins, so the gateway counts it server side and returns only counts.
- **History and UI.** A lease shows in the schedule and in history like a
  reservation, with its `purpose` and a link to `ref_url`. An admin can revoke
  a lease from the UI, which sets `revoked`.
- **SDK.** The Python SDK gets `create_lease`, `renew_lease`, `end_lease`,
  `add_lease_workload`, `list_leases`, and `capacity`.

## Before a node can host leases

- **Upgrade the daemon** to a build with `lease_v1`. Restarting a daemon kills
  the running `gpuardian run` jobs, whose output pipes into it, so upgrade a
  node while it is idle.
- **Keep enforcement on.** `gpu-rd-ric1-mi350x8-0` and `gpu-rd-ric1-mi350x8-1`
  were installed with dry-run on 2026-12-04, and both enforce as of
  2026-12-10. A dry-run daemon stops nothing, so a lease on it keeps no one
  off its GPUs and leaves ended workloads running. `GET /api/capacity` shows
  this as `"enforcing": false`, and InferenceNX should not host on such a node.
- **Expect no UUID on the ric1 nodes for now.** Their 16 GPUs report the model
  `AMD Instinct MI350X VF` and no UUID in today's snapshot, so `uuid` in a lease
  would be null there. The daemon could read it from sysfs instead, for
  example `/sys/bus/pci/devices/<address>/unique_id`, if the kernel exposes
  it for these virtual functions.

## Rolling the gateway back

The lease build moves `history.db` to schema version 12, and an older gateway
refuses a database with a newer schema. To roll back, restore `history.db`
from the backup taken before the upgrade, and remove the service accounts from
`users.json` first. An older gateway reads `role: service` as an ordinary
user: it would give the account a `gk_` key, and the account's tokens would
work on the endpoints for people.

## Known limits

- **Lease churn shortens stop-on-end.** A node keeps at most 4096
  authorizations, and an ended lease's workloads stay in that count for 24
  hours. When a new authorization would not fit, the node drops the workloads
  of the longest-ended leases first, so `gpuardian allow` keeps working. One
  service account that ends about a thousand leases of four workloads each on
  one node can reach this quickly, within its quota and the rate limit. The
  dropped leases' containers are then no longer stopped if they restart.
- **Lease workloads produce no job events.** Job telemetry follows key
  authorizations, and a lease has no key. A lease shows in history through
  its reservations.
- **A late node create can outlive a refusal.** The gateway can time out on
  a create that the daemon is still running. The daemon checks, just before
  it commits, whether the caller is still waiting, which leaves only a narrow
  window. If a replay of the same key gets a definite refusal inside that
  window, the gateway frees the key, and the earlier create can still finish
  on the node. That lease is in no gateway record, so nothing
  renews it, and it ends at its TTL, at most an hour later.

## Decisions taken in this draft

Each one has a default in the contract. Each can change before the build.

- **A renewal stops at the next reservation.** People can still book a later
  window on a leased GPU, and a renewal cannot run into it. The other choice
  is for a lease to block later bookings while it is renewed. That keeps a run
  alive longer, but a client could then keep GPUs from people for as long as
  it keeps renewing.
- **The quota counts GPUs over all nodes**, not per node. Per-node limits can
  follow if one node needs a cap.
- **The TTL is 60 to 3600 seconds.** A lease is meant to be renewed, so a
  short ceiling bounds how long GPUs stay held after a control plane dies.
- **Best fit within one NUMA node.** Taking the NUMA node with the fewest free
  GPUs that still fits keeps larger blocks free for larger leases.
- **Four workloads per lease** and name-only workloads in the create request.
  Rootless Podman needs the container ID, which exists only after
  `podman create`, so it always goes through `POST /api/leases/{id}/workloads`.
- **Thirty days of history** for ended leases in `GET /api/leases`.

## Not in this draft

- Leases that span several nodes.
- Workloads by Linux user or by Kubernetes namespace. A lease covers named
  containers only.
- Changing `gpu_count` of a live lease.
- A signed webhook when a lease ends or the daemon stops a lease workload.
  InferenceNX learns about it at the next renewal, at most 60 seconds later.
- An `exclude` field on `POST /api/leases`: PCI addresses the daemon must not
  pick. InferenceNX would list the GPUs its own inventory marks unhealthy.
  GPUardian counts a GPU as healthy when its latest sample has a live
  reading, and it picks the lowest indexes first. A GPU that answers but is
  broken can therefore land in a lease, and every later lease on that node
  gets the same GPU and fails the same way. Until this field exists,
  InferenceNX does not host on a node that has an unhealthy GPU of the model
  it needs.
- A protected window ahead of an active lease. InferenceNX asked whether
  people should be refused a new reservation that starts within a short time
  after an active lease's `expires_at`, for example 1 hour, so that
  `next_reservation_at` does not cut a long run short. This draft does not do
  it. Deciding it is for Vũ. If yes, the length of the window and whether it
  slides forward with each renewal are the next two questions.

## A note for callers on device indexes

This needs a check on an AMD node before InferenceNX relies on it. A container
that receives only the leased render nodes and `/dev/kfd` should see only
those GPUs, numbered from 0, because ROCm skips GPUs whose render node it
cannot open. If so, setting `HIP_VISIBLE_DEVICES` to the host indexes from the
lease hides the GPUs inside the container. Use `0` to `gpu_count - 1`, or
leave the variable unset.
