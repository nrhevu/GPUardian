# GPUardian Python SDK

The Python SDK is a thin client over the GPUardian gateway API. It uses a
scoped access token (`ga_...`) and does not store or submit an account
password.

## Install

```bash
cd sdk/python
python3 -m venv .venv
.venv/bin/pip install -e .
```

## Create a client

Create a token under **Account → Access tokens**, then pass it directly or
load it from your application's secret store:

```python
import os

from gpuardian_sdk import GpuardianClient

client = GpuardianClient(
    "https://gpuardian.example.com:8443",
    os.environ["GPUARDIAN_ACCESS_TOKEN"],
)
client.validate_auth()

nodes = client.list_servers()
reservation = client.create_reservation(
    nodes[0]["id"],
    gpus=[0, 1],
    purpose="training",
    ttl="2h",
)
client.close()
```

A reservation that starts now fails with `gpu N is busy: claimed by <user>`
while that user's claimed job runs there. Pass `evict_holders=["<user>"]` to
stop the job and take the GPU.

Grant only the scopes the application needs. The plaintext token is shown
once, stored only as a hash by the gateway, expires automatically, and can be
revoked without changing the account password.

## Available methods

- `list_servers()` and `fleet_snapshot()`
- `create_reservation()` and `revoke()`
- `allow()`
- `list_keys()`, `reveal_key()`, and `regenerate_key()`
- `history_summary()`, `history_search()`, `history_session()`, and
  `history_session_jobs()`

- Leases, for service accounts (see `docs/LEASE-API.md`): `create_lease()`,
  `renew_lease()`, `end_lease()`, `add_lease_workload()`, `get_lease()`,
  `list_leases()`, and `capacity()`

The gateway enforces the token scopes and the account's role. SDK requests do
not gain broader access than the same account has in the web UI.

## Command-line interface

Installing the package also installs `gpuardian-sdk`. Configure the gateway
and scoped access token through environment variables so the token does not
appear in shell history:

```bash
export GPUARDIAN_URL=https://gpuardian.example.com:8443
export GPUARDIAN_ACCESS_TOKEN=ga_xxx

gpuardian-sdk auth
gpuardian-sdk nodes
gpuardian-sdk fleet
```

Create a reservation on any registered node by exact node name or ID:

```bash
gpuardian-sdk reserve --node node-a --gpus 0,1 --purpose training --ttl 2h
gpuardian-sdk reserve --node node-a --gpus 0,1 \
  --starts-at 2026-09-16T01:00:00Z --expires-at 2026-09-16T03:00:00Z
gpuardian-sdk revoke --node node-a --id grp_xxx
```

Authorize an external workload scope:

```bash
gpuardian-sdk allow docker --node node-a --container trainer --run-name training
gpuardian-sdk allow podman --node node-a --container trainer --owner alice --run-name training
gpuardian-sdk allow k8s --node node-a --namespace training --run-name training
gpuardian-sdk allow user --node node-a --user alice --run-name training
```

Key and history commands mirror the remaining SDK methods:

```bash
gpuardian-sdk keys list
gpuardian-sdk keys reveal --user alice
gpuardian-sdk keys rotate --user alice
gpuardian-sdk history summary --node srv_xxx --limit 20
gpuardian-sdk history search --limit 50
gpuardian-sdk history search --limit 50 --cursor <next_cursor> --no-summary
gpuardian-sdk history session --id sess_xxx --timeline-limit 180
gpuardian-sdk history jobs --id sess_xxx --limit 100
gpuardian-sdk fleet --compact
```

`history search` returns the dashboard summary on every page unless
`--no-summary` is given; it depends only on the filter, so skip it when
fetching further `--cursor` pages. `fleet --compact` omits per-node tokens,
soft claims, leases, bypasses, and ps rows. A `--node` value that is a
gateway-generated node ID (`srv_` + 16 hex characters) is used directly
without first listing nodes.

Lease commands take the node's server ID (`srv_...`), not its name:

```bash
gpuardian-sdk capacity
gpuardian-sdk lease create --node srv_xxx --gpu-count 2 --ttl-seconds 600 \
  --purpose "run 42" --idempotency-key run42:1 --workload docker:trainer
gpuardian-sdk lease add-workload --id lse_xxx --runtime podman --container c --owner alice
gpuardian-sdk lease renew --id lse_xxx --ttl-seconds 600
gpuardian-sdk lease get --id lse_xxx
gpuardian-sdk lease list --state active
gpuardian-sdk lease end --id lse_xxx
```

`create_lease()` returns a `LeaseCreateResult` with `status` (201 created, 200
idempotent replay, 202 pending) and `lease`. The SDK never retries it: repeat
the same request with the same `idempotency_key` yourself. `lease create`
prints the lease and writes the HTTP status to stderr. A `GpuardianError`
carries `code`, `fields` (the code's extra body fields), and `retry_after`
(seconds, from the `Retry-After` header on 429 and `lookup_busy`).

All successful commands write formatted JSON to stdout. Errors go to stderr
and return a non-zero exit status. Use `--insecure` only for a trusted test
gateway whose certificate cannot be verified.
