# GPU lease API

**Status: implemented, 2026-12-10.** The gateway serves this API. A node
serves leases once its daemon runs a build with the `lease_v1` capability;
`GET /api/capacity` reports it as `leases_supported`.
[LEASE-DESIGN.md](LEASE-DESIGN.md) explains how GPUardian serves it, and lists
the decisions still open.

A lease is a reservation of `gpu_count` GPUs on one node. GPUardian picks the
GPUs. The lease lives while its caller renews it, and it carries the
authorizations of the containers that may use its GPUs. When the lease ends,
those authorizations end, and the node daemon stops any lease workload process
that still holds memory on a GPU.

The API is served by the web gateway under `/api/leases` and `/api/capacity`.
Only service accounts call it.

## Authentication and scopes

Send the service account's access token as `Authorization: Bearer ga_…`.

| Scope | Allows |
| --- | --- |
| `leases:write` | `POST /api/leases`, `POST /api/leases/{lease_id}/renew`, `DELETE /api/leases/{lease_id}`, `POST /api/leases/{lease_id}/workloads` |
| `leases:read` | `GET /api/leases`, `GET /api/leases/{lease_id}` |
| `nodes:read` | `GET /api/capacity` |

A service account sees and changes only its own leases, and creates, renews,
and adds workloads only on the nodes in its `allowed_nodes`. It can still read
and end a lease on a node that has left `allowed_nodes`. See
[Service accounts](#service-accounts).

## Conventions

- Request and response bodies are JSON. A request body with an unknown field
  is rejected with `400 invalid_request`.
- Times are RFC 3339 in UTC at whole seconds, rounded down, for example
  `2026-12-10T08:15:00Z`.
- A node is named by its gateway server ID, `srv_…`. Every response that
  concerns a node carries both `node` (the ID) and `node_name`.
- IDs: a lease is `lse_…`, a workload is `auth_…`.
- An error response has this shape. Some codes add fields, listed in
  [Errors](#errors).

```json
{"error": "only 2 of 4 requested GPUs are free on gpu-rd-ric1-mi350x8-1", "code": "insufficient_gpus", "requested": 4, "free": 2, "next_free_at": null}
```

## The lease object

| Field | Type | Meaning |
| --- | --- | --- |
| `lease_id` | string | `lse_…`, assigned by the gateway |
| `node` | string | Server ID of the node |
| `node_name` | string | Node name as the gateway lists it |
| `state` | string | `pending`, `active`, `released`, `expired`, or `revoked`. See [Lease states](#lease-states) |
| `idempotency_key` | string | The key the lease was created with |
| `gpu_count` | integer | Number of GPUs requested |
| `gpu_model` | string or null | The model filter from the request |
| `gpus` | array | The leased GPUs, ordered by `index`. Empty while `pending` |
| `gpus[].index` | integer | GPU index on the node, as GPUardian and `amd-smi` or `nvidia-smi` number it |
| `gpus[].uuid` | string or null | GPU UUID, or null when the vendor tool does not report one |
| `gpus[].pci_bus_id` | string or null | PCI address, for example `0000:75:00.0` |
| `gpus[].render_node` | string or null | `/dev/dri/renderD…` of the GPU, or null when the node has none for it |
| `gpus[].numa_node` | integer or null | NUMA node of the GPU, or null when the kernel reports none |
| `gpus[].vendor` | string | `AMD` or `NVIDIA` |
| `gpus[].model` | string | Model string as GPUardian reports it |
| `workloads` | array | Workload objects. See [Add a workload](#add-a-workload) |
| `purpose` | string | From the request |
| `ref_url` | string or null | From the request |
| `created_at` | time | When the gateway accepted the request |
| `expires_at` | time or null | When the lease ends unless renewed. Null while `pending` |
| `next_reservation_at` | time or null | Start of the earliest later reservation on any of the lease's GPUs. Renewal cannot extend `expires_at` past it |
| `ended_at` | time or null | When the lease left `active` |
| `end_reason` | string or null | `released`, `expired`, `revoked`, or `create_failed` |

## Lease states

| State | Meaning | Next states |
| --- | --- | --- |
| `pending` | The gateway accepted the request and has not yet confirmed the GPUs with the node | `active`, `released`, `expired`, `revoked` |
| `active` | The node holds the GPUs for this lease | `released`, `expired`, `revoked` |
| `released` | The caller ended the lease with `DELETE` | none |
| `expired` | `expires_at` passed without a renewal, or a `pending` lease was never confirmed | none |
| `revoked` | A GPUardian admin ended the lease, or deleted the service account while the node could be reached | none |

Only `active` holds GPUs. `released`, `expired`, and `revoked` are final, and
the gateway keeps such leases for 30 days after `ended_at`.

## Create a lease

`POST /api/leases`

| Field | Type | Required | Rules |
| --- | --- | --- | --- |
| `node` | string | yes | A server ID in the account's `allowed_nodes` |
| `gpu_count` | integer | yes | At least 1, at most the number of GPUs on the node |
| `gpu_model` | string | no | Exact match on the `model` that `GET /api/capacity` reports. Omit it to take any model |
| `ttl_seconds` | integer | yes | 60 to 3600 |
| `purpose` | string | yes | 1 to 4096 bytes. Shown to people in the GPUardian UI |
| `ref_url` | string | no | Absolute `https` URL, at most 2048 bytes |
| `idempotency_key` | string | yes | 1 to 128 characters from `A-Z a-z 0-9 . _ : -`. Unique per service account |
| `workloads` | array | no | At most 4 items, each `{"runtime": "docker" or "podman", "container": "<name>"}`. Names only. A rootless Podman container is added later with [Add a workload](#add-a-workload) |

```json
{
	"node": "srv_fd459363be8f623d",
	"gpu_count": 2,
	"ttl_seconds": 600,
	"purpose": "InferenceNX run run_01JF…",
	"ref_url": "https://inferencenx.example/runs/run_01JF…",
	"idempotency_key": "att_123:2",
	"workloads": [{"runtime": "docker", "container": "inx-att_123-2"}]
}
```

A `workloads` item authorizes the container with that exact name, now or
later. The container does not have to exist yet. A `podman` item here means
rootful Podman.

### How GPUardian picks the GPUs

The node daemon picks the GPUs and records the lease in one step, under the
same lock and against the same process sample that enforcement uses. Two
requests can never get the same GPU.

A GPU is free when all of these hold:

- No reservation or lease of any holder overlaps the window from now to
  `now + ttl_seconds`.
- No claim or soft claim covers it.
- No process holds memory on it, other than a process an admin bypass covers.
- Its latest sample has a live memory or utilization reading.
- Its `model` equals `gpu_model`, when `gpu_model` is given.

Among the free GPUs, the daemon picks in this order:

1. If one NUMA node has at least `gpu_count` free GPUs, it uses the NUMA node
   with the fewest free GPUs that still fit the request.
2. Otherwise it spans the fewest NUMA nodes, taking NUMA nodes with more free
   GPUs first.
3. Within a NUMA node, it takes the lowest indexes first.

### Responses

| Status | When | Body |
| --- | --- | --- |
| `201 Created` | A new lease was created | The lease object, state `active` |
| `200 OK` | A lease with this `idempotency_key` and the same request body exists | That lease object, in whatever state it is now |
| `202 Accepted` | The node did not confirm within the gateway's time limit | The lease object, state `pending`. Repeat the same request to learn the outcome |

Two requests with the same `idempotency_key` and the same body never create
two leases, whether they run one after another or at the same time. The one
narrow exception is a node create that races the gateway giving up on it; see
"Known limits" in `LEASE-DESIGN.md`. A replayed request compares all fields of
the body, including `workloads`.

The gateway looks the key up before it checks the node:

- A replay of a lease that is no longer `pending` is answered `200` from the
  gateway's records, even when the node is unreachable or no longer in
  `allowed_nodes`.
- A replay of a `pending` lease asks the node again, even if the node has
  since left `allowed_nodes`. Identical requests that arrive together share
  one call to the node.
- A key is free to use again only after the node refused the request (`409`
  `insufficient_gpus` and the other node refusals), or after a first attempt
  that the node refused before any lease logic ran or that could not reach the
  node (`503 node_unavailable`). A `503` on a repeated request, for example
  because the node was removed from GPUardian, leaves the lease `pending`.
- After any other failure the lease stays `pending` and the answer is `202`,
  or `500 internal_error` when the gateway itself fails.

## Renew a lease

`POST /api/leases/{lease_id}/renew`

```json
{"ttl_seconds": 600}
```

`ttl_seconds` follows the same rules as on create. The new `expires_at` is
the earlier of `now + ttl_seconds` and `next_reservation_at`. A renewal never
shortens a lease: if both are earlier than the current `expires_at`, the
current `expires_at` stays.

| Status | When | Body |
| --- | --- | --- |
| `200 OK` | The lease is `active` | The lease object with the new `expires_at` |
| `403 Forbidden` | The node is no longer in the account's `allowed_nodes` | Error `node_not_allowed` |
| `409 Conflict` | The lease is `pending` | Error `lease_pending` |
| `410 Gone` | The lease is `released`, `expired`, or `revoked` | Error `lease_ended`, with `state` and `end_reason` |

If the node cannot be reached, the gateway answers `503 node_unavailable` and
the lease keeps its current `expires_at`.

## End a lease

`DELETE /api/leases/{lease_id}`

| Status | When |
| --- | --- |
| `204 No Content` | The lease is now `released`, or it was already `released`, `expired`, or `revoked` |
| `404 Not Found` | The service account has no lease with this ID |
| `503 Service Unavailable` | The node cannot be reached. The lease stays `active` until a repeated `DELETE` reaches the node or the lease expires |

Ending a lease ends the authorizations of all its workloads. On its next
enforcement pass, the node daemon stops every process of those workloads that
still holds memory on a GPU. The containers themselves keep running. Removing
them is the caller's job.

## Add a workload

`POST /api/leases/{lease_id}/workloads`

| Field | Type | Required | Rules |
| --- | --- | --- | --- |
| `runtime` | string | yes | `docker` or `podman` |
| `container` | string | yes | For a rootless Podman container, its ID or name. Otherwise, the container name |
| `owner` | string | for rootless Podman | Linux user that owns the rootless Podman container. Omit it for Docker and rootful Podman |

For rootless Podman, the container must exist: create it, add it to the
lease, then start it. GPUardian resolves the name or ID to the full container
ID when you add it, and from then on it matches the container's processes by
their cgroup owner and that ID.

A workload object has these fields: `workload_id`, `runtime`, `container`,
`container_id` (rootless Podman only, otherwise null), `owner` (rootless
Podman only, otherwise null), and `created_at`.

| Status | When | Body |
| --- | --- | --- |
| `201 Created` | The workload was added | The workload object |
| `200 OK` | The lease already has a workload with the same `runtime`, `owner`, and resolved container | That workload object |
| `403 Forbidden` | The node is no longer in the account's `allowed_nodes` | Error `node_not_allowed` |
| `409 Conflict` | The lease already has 4 workloads | Error `workload_limit` |
| `409 Conflict` | The lease is `pending` | Error `lease_pending` |
| `410 Gone` | The lease has ended | Error `lease_ended` |
| `422 Unprocessable Entity` | No rootless Podman container with that name or ID exists for `owner` | Error `container_not_found` |
| `503 Service Unavailable` | Another lookup for the same `owner` is running on the node | Error `lookup_busy`, with a `Retry-After` header in seconds |

## Read leases

`GET /api/leases/{lease_id}` returns the lease object, or `404 lease_not_found`.

`GET /api/leases` returns the service account's leases, newest first:

| Query parameter | Default | Meaning |
| --- | --- | --- |
| `state` | `pending,active` | Comma-separated states to include |
| `node` | all allowed nodes | One server ID |
| `idempotency_key` | none | Exact key |
| `limit` | 100 | 1 to 500 |
| `cursor` | none | `next_cursor` from the previous page |

```json
{"leases": [], "next_cursor": null}
```

## Read capacity

`GET /api/capacity` returns one entry per node in the account's
`allowed_nodes`. `?node=srv_…` limits it to one node.

```json
{
	"nodes": [
		{
			"node": "srv_fd459363be8f623d",
			"node_name": "gpu-rd-ric1-mi350x8-1",
			"online": true,
			"enforcing": true,
			"leases_supported": true,
			"snapshot_at": "2026-12-10T08:15:02Z",
			"models": [
				{"vendor": "AMD", "model": "AMD Instinct MI350X VF", "total": 8, "healthy": 8, "free": 5, "next_reservation_at": "2026-12-10T12:00:00Z"}
			]
		}
	]
}
```

| Field | Meaning |
| --- | --- |
| `online` | The gateway reached the node's daemon on its last fetch |
| `enforcing` | The daemon stops unauthorized processes. `false` means it runs with `--dry-run` and only reports them |
| `leases_supported` | The daemon advertises the `lease_v1` capability. `POST /api/leases` on a node without it fails with `422 node_unsupported` |
| `snapshot_at` | Time of the snapshot the counts come from |
| `models[].total` | GPUs of this model on the node |
| `models[].healthy` | GPUs whose latest sample has a live reading |
| `models[].free` | GPUs free by the rule in [How GPUardian picks the GPUs](#how-gpuardian-picks-the-gpus), for a 60-second lease that starts now |
| `models[].next_reservation_at` | Earliest start of a later reservation on any GPU counted in `free`, or null |

The counts come from the gateway's latest fleet snapshot, which can be a few
seconds old. Only `POST /api/leases` decides whether GPUs are free.

## What the node daemon enforces

These rules hold on a node whose `enforcing` is `true`. With `--dry-run`, the
daemon reports the same processes and stops none.

A process holds memory on a GPU when the vendor tool reports more than 0 bytes
of GPU memory for it on that GPU, or reports it on that GPU with an unknown
amount. A process with a GPU context and 0 bytes does not count. Rootless
Podman processes and host processes can show a 0-byte entry on every GPU, so a
context alone says nothing about which GPU a process uses. This is the rule
that `usesGPUResources` in `internal/enforce/enforce.go` applies today, and
it is the meaning of "holds memory" everywhere on this page.

- While a lease is `active`, only its workloads may hold memory on its GPUs.
  The daemon stops any other process there, unless an admin bypass covers it.
- A lease workload may use only its own lease's GPUs. The daemon stops a lease
  workload process that holds memory on any other GPU. Two leases of the same
  service account on one node therefore stay apart.
- A lease workload never claims a GPU and never holds a soft claim.
- When a lease ends, its workloads' authorizations end with it. The daemon
  stops every process of those workloads that still holds memory on a GPU.
  It keeps doing so for 24 hours after the end, so a container that restarts
  is stopped again. A new lease that names the same container is not
  affected on its own GPUs.
- The daemon matches Docker and rootful Podman workloads by container name.
  For 24 hours after a lease ends, any container with one of its workload
  names is stopped on any GPU, whoever started it, unless a key authorizes it.
- A container that someone's key authorizes is handled by that key's rules,
  not by the lease's. Naming it in a lease does not stop it outside the
  lease's GPUs or after the lease ends. On the GPUs of an active lease that
  does not name it, the first rule still stops it.
- If the node cannot tell whether a key authorizes a container, for example
  because a Kubernetes lookup fails, the key's rules decide for that pass:
  the container is still stopped on a reserved or leased GPU, and on a free
  GPU it is left until a pass that can tell.
- A node keeps at most 4096 authorizations. When it runs out of room, it
  drops the workloads of the longest-ended leases first, so their containers
  are no longer stopped before the 24 hours are up.

## Service accounts

A GPUardian admin creates a service account on the **Users** page.

| Property | Meaning |
| --- | --- |
| `role` | `service` |
| `allowed_nodes` | Server IDs the account may lease on and read capacity for |
| `gpu_quota` | Most GPUs the account may hold at once, summed over its `pending` and `active` leases on all nodes |

A service account:

- has no password and cannot sign in to the web UI;
- gets access tokens only from an admin, with scopes limited to
  `leases:read`, `leases:write`, and `nodes:read`;
- may hold a token with no expiry;
- cannot use the endpoints for reservations by index, authorizations, keys,
  or history.

Deleting a node from GPUardian removes it from every service account's
`allowed_nodes`. Deleting a service account revokes its open leases. A lease
on a node that cannot be reached at that moment ends `expired` at its
`expires_at` instead, or `create_failed` if it was still `pending`.

To rotate a token, an admin creates a second token for the account, the
operator puts it in place of the old one, and the admin revokes the old token
with `DELETE /api/access-tokens/{id}`. Both tokens work until the old one is
revoked.

## Errors

| Status | `code` | Extra fields | When |
| --- | --- | --- | --- |
| 400 | `invalid_request` | `field` | A field is missing, has the wrong type, or breaks a rule |
| 401 | `unauthenticated` | | The token is missing, unknown, expired, or revoked |
| 403 | `forbidden` | | The token lacks the scope, or the account is not a service account |
| 403 | `node_not_allowed` | | The node is not in the account's `allowed_nodes` |
| 404 | `lease_not_found` | | The account has no lease with this ID |
| 409 | `insufficient_gpus` | `requested`, `free`, `next_free_at` | Fewer than `gpu_count` GPUs are free. `next_free_at` is the earliest `expires_at` among the reservations and leases that hold the other GPUs, or null when no holder has an end time |
| 409 | `quota_exceeded` | `quota`, `in_use` | The lease would take the account past `gpu_quota` |
| 409 | `lease_pending` | | The lease is not confirmed by the node yet |
| 409 | `workload_limit` | | The lease already has 4 workloads |
| 410 | `lease_ended` | `state`, `end_reason` | The lease is `released`, `expired`, or `revoked` |
| 422 | `idempotency_key_reused` | `lease_id` | The key belongs to a lease created with a different request body |
| 422 | `node_unsupported` | | The node's daemon lacks the `lease_v1` capability |
| 422 | `container_not_found` | | The rootless Podman container does not exist for `owner` |
| 429 | `rate_limited` | | Too many requests. Wait for the `Retry-After` header's seconds |
| 500 | `internal_error` | | The gateway failed. The message says nothing more |
| 503 | `node_unavailable` | | The gateway cannot reach the node, or the node is archived |
| 503 | `lookup_busy` | | A rootless Podman lookup for the same `owner` is running. Wait for `Retry-After` |
