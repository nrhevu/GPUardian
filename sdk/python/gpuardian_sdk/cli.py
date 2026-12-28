"""Command-line interface for the GPUardian gateway SDK."""

from __future__ import annotations

import argparse
import json
import os
import re
import sys
from typing import Any, Callable, Sequence

import httpx

from .client import GpuardianClient, GpuardianError

# Node IDs the gateway generates ("srv_" + 8 random bytes in hex).
_GENERATED_NODE_ID = re.compile(r"srv_[0-9a-f]{16}")


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="gpuardian-sdk",
        description="Manage GPUardian through the web gateway API.",
    )
    parser.add_argument(
        "--url",
        default=os.environ.get("GPUARDIAN_URL", ""),
        help="Gateway URL (or set GPUARDIAN_URL).",
    )
    parser.add_argument("--timeout", type=float, default=30.0, help="Request timeout in seconds.")
    parser.add_argument("--insecure", action="store_true", help="Disable gateway TLS verification.")

    commands = parser.add_subparsers(dest="command", required=True)

    auth = commands.add_parser("auth", help="Validate the configured access token.")
    auth.set_defaults(handler=_auth)

    nodes = commands.add_parser("nodes", help="List registered GPU nodes.")
    nodes.set_defaults(handler=_nodes)

    fleet = commands.add_parser("fleet", help="Get the current fleet snapshot.")
    fleet.add_argument(
        "--compact",
        action="store_true",
        help="Omit per-node tokens, soft claims, leases, bypasses, and ps rows.",
    )
    fleet.set_defaults(handler=_fleet)

    reserve = commands.add_parser("reserve", help="Create a reservation on a node.")
    _add_node_argument(reserve)
    reserve.add_argument("--gpus", type=_gpu_list, help="Comma-separated GPU indexes, for example 0,1.")
    reserve.add_argument("--purpose", help="Reservation purpose or label.")
    reserve.add_argument("--ttl", help="Duration such as 2h; defaults to 1h.")
    reserve.add_argument("--starts-at", help="RFC3339 start time.")
    reserve.add_argument("--expires-at", help="RFC3339 end time.")
    reserve.add_argument("--mode", help="Optional reservation mode supported by the node.")
    reserve.add_argument(
        "--evict-holder",
        action="append",
        metavar="USER",
        help="Stop this user's claimed jobs on the GPUs when the reservation starts now. Repeatable.",
    )
    reserve.set_defaults(handler=_reserve)

    revoke = commands.add_parser("revoke", help="Revoke a reservation or authorization.")
    _add_node_argument(revoke)
    revoke.add_argument("--id", required=True, help="Reservation, group, or authorization ID.")
    revoke.set_defaults(handler=_revoke)

    allow = commands.add_parser("allow", help="Authorize a workload scope on a node.")
    allow_modes = allow.add_subparsers(dest="allow_mode", required=True)
    allow_specs = (
        ("docker", (("--container", "Container name, ID, or supported pattern."),)),
        (
            "podman",
            (
                ("--container", "Container name, ID, or supported pattern."),
                ("--owner", "Linux user whose Podman store holds the container; root for rootful Podman."),
            ),
        ),
        ("k8s", (("--namespace", "Kubernetes namespace."),)),
        ("user", (("--user", "Linux username."),)),
    )
    for mode, options in allow_specs:
        child = allow_modes.add_parser(mode)
        _add_node_argument(child)
        for option, help_text in options:
            child.add_argument(option, required=True, help=help_text)
        child.add_argument("--run-name", default="Claimed run", help="Activity label.")
        child.set_defaults(handler=_allow)

    keys = commands.add_parser("keys", help="Inspect or rotate fixed user keys.")
    key_commands = keys.add_subparsers(dest="keys_command", required=True)
    key_list = key_commands.add_parser("list")
    key_list.set_defaults(handler=_keys_list)
    key_reveal = key_commands.add_parser("reveal")
    key_reveal.add_argument("--user", required=True)
    key_reveal.set_defaults(handler=_keys_reveal)
    key_rotate = key_commands.add_parser("rotate")
    key_rotate.add_argument("--user", required=True)
    key_rotate.set_defaults(handler=_keys_rotate)

    history = commands.add_parser("history", help="Read reservation and workload history.")
    history_commands = history.add_subparsers(dest="history_command", required=True)
    summary = history_commands.add_parser("summary")
    summary.add_argument("--node", dest="server_id", help="Node ID filter.")
    summary.add_argument("--owner")
    summary.add_argument("--status")
    summary.add_argument("--from", dest="from_")
    summary.add_argument("--to")
    _add_page_arguments(summary)
    summary.set_defaults(handler=_history_summary)
    search = history_commands.add_parser("search")
    search.add_argument("--filters-json", type=_filter_groups, help="JSON array of history filter groups.")
    search.add_argument("--sort-field")
    search.add_argument("--sort-direction", choices=("asc", "desc"))
    search.add_argument(
        "--no-summary",
        dest="include_summary",
        action="store_false",
        default=None,
        help="Skip the dashboard summary (useful when fetching further --cursor pages).",
    )
    _add_page_arguments(search)
    search.set_defaults(handler=_history_search)
    session = history_commands.add_parser("session")
    session.add_argument("--id", required=True, dest="session_id")
    session.add_argument("--timeline-limit", type=int, help="Keep only the most recent N timeline rows.")
    session.set_defaults(handler=_history_session)
    jobs = history_commands.add_parser("jobs")
    jobs.add_argument("--id", required=True, dest="session_id")
    _add_page_arguments(jobs)
    jobs.set_defaults(handler=_history_jobs)

    lease = commands.add_parser("lease", help="Lease GPUs on a node (service accounts).")
    lease_commands = lease.add_subparsers(dest="lease_command", required=True)
    lease_create = lease_commands.add_parser("create", help="Create a lease; GPUardian picks the GPUs.")
    lease_create.add_argument("--node", required=True, help="Node server ID (srv_...).")
    lease_create.add_argument("--gpu-count", required=True, type=int)
    lease_create.add_argument("--ttl-seconds", required=True, type=int, help="60 to 3600.")
    lease_create.add_argument("--purpose", required=True)
    lease_create.add_argument("--idempotency-key", required=True)
    lease_create.add_argument("--gpu-model", help="Exact model string from `capacity`.")
    lease_create.add_argument("--ref-url", help="Absolute https URL shown in the UI.")
    lease_create.add_argument(
        "--workload",
        action="append",
        type=_workload_spec,
        help="RUNTIME:CONTAINER to authorize, for example docker:trainer. Repeat for several.",
    )
    lease_create.set_defaults(handler=_lease_create)
    lease_renew = lease_commands.add_parser("renew", help="Extend an active lease.")
    lease_renew.add_argument("--id", required=True, dest="lease_id")
    lease_renew.add_argument("--ttl-seconds", required=True, type=int)
    lease_renew.set_defaults(handler=_lease_renew)
    lease_end = lease_commands.add_parser("end", help="End a lease.")
    lease_end.add_argument("--id", required=True, dest="lease_id")
    lease_end.set_defaults(handler=_lease_end)
    lease_add = lease_commands.add_parser("add-workload", help="Authorize a container on a lease.")
    lease_add.add_argument("--id", required=True, dest="lease_id")
    lease_add.add_argument("--runtime", required=True, choices=("docker", "podman"))
    lease_add.add_argument("--container", required=True, help="Container name; ID or name for rootless Podman.")
    lease_add.add_argument("--owner", help="Linux user owning a rootless Podman container.")
    lease_add.set_defaults(handler=_lease_add_workload)
    lease_get = lease_commands.add_parser("get", help="Read one lease.")
    lease_get.add_argument("--id", required=True, dest="lease_id")
    lease_get.set_defaults(handler=_lease_get)
    lease_list = lease_commands.add_parser("list", help="List leases, newest first.")
    lease_list.add_argument("--state", help="Comma-separated states; default pending,active.")
    lease_list.add_argument("--node", help="Node server ID filter.")
    lease_list.add_argument("--idempotency-key")
    _add_page_arguments(lease_list)
    lease_list.set_defaults(handler=_lease_list)

    capacity = commands.add_parser("capacity", help="Show free GPUs per node and model.")
    capacity.add_argument("--node", help="Node server ID filter.")
    capacity.set_defaults(handler=_capacity)

    return parser


def main(argv: Sequence[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    token = os.environ.get("GPUARDIAN_ACCESS_TOKEN", "").strip()
    if not args.url:
        print("error: gateway URL is required; use --url or GPUARDIAN_URL", file=sys.stderr)
        return 2
    if not token:
        print("error: GPUARDIAN_ACCESS_TOKEN is required", file=sys.stderr)
        return 2
    if args.timeout <= 0:
        print("error: --timeout must be greater than zero", file=sys.stderr)
        return 2

    client = None
    try:
        client = GpuardianClient(
            args.url,
            token,
            timeout=args.timeout,
            verify_tls=not args.insecure,
        )
        result = args.handler(client, args)
        _print_json(result)
        return 0
    except (GpuardianError, httpx.HTTPError, ValueError) as error:
        print(f"error: {error}", file=sys.stderr)
        return 1
    finally:
        if client is not None:
            client.close()


def _add_node_argument(parser: argparse.ArgumentParser) -> None:
    parser.add_argument("--node", required=True, help="Exact node ID or name.")


def _add_page_arguments(parser: argparse.ArgumentParser) -> None:
    parser.add_argument("--limit", type=int)
    parser.add_argument("--cursor")


def _gpu_list(value: str) -> list[int]:
    try:
        gpus = [int(item.strip()) for item in value.split(",") if item.strip()]
    except ValueError as error:
        raise argparse.ArgumentTypeError("GPU indexes must be integers") from error
    if not gpus or any(gpu < 0 for gpu in gpus) or len(gpus) != len(set(gpus)):
        raise argparse.ArgumentTypeError("GPU indexes must be unique non-negative integers")
    return gpus


def _workload_spec(value: str) -> dict[str, str]:
    runtime, _, container = value.partition(":")
    if runtime not in ("docker", "podman") or not container:
        raise argparse.ArgumentTypeError("workload must be docker:NAME or podman:NAME")
    return {"runtime": runtime, "container": container}


def _filter_groups(value: str) -> list[dict[str, Any]]:
    try:
        groups = json.loads(value)
    except json.JSONDecodeError as error:
        raise argparse.ArgumentTypeError(f"invalid JSON: {error.msg}") from error
    if not isinstance(groups, list) or any(not isinstance(group, dict) for group in groups):
        raise argparse.ArgumentTypeError("filters must be a JSON array of objects")
    return groups


def _call_on_node(client: GpuardianClient, reference: str, action: Callable[[str], Any]) -> Any:
    """Run ``action(node_id)`` for a ``--node`` reference (exact ID or name).

    A reference shaped like a gateway-generated node ID is tried directly,
    saving the ``GET /api/servers`` round trip. The gateway looks the node up
    before any side effect and answers 404 "server not found" for an unknown
    ID; only then is the reference resolved through the node list (it may be a
    node *named* like an ID), so the result matches resolving up front.
    """
    if _GENERATED_NODE_ID.fullmatch(reference):
        try:
            return action(reference)
        except GpuardianError as error:
            if error.status_code != 404 or error.detail != "server not found":
                raise
    return action(_resolve_node(client, reference))


def _resolve_node(client: GpuardianClient, reference: str) -> str:
    servers = client.list_servers()
    for server in servers:
        if server.get("id") == reference:
            return reference
    matches = [server for server in servers if server.get("name") == reference]
    if len(matches) == 1 and matches[0].get("id"):
        return str(matches[0]["id"])
    if len(matches) > 1:
        raise ValueError(f"node name is ambiguous: {reference}")
    raise ValueError(f"node not found: {reference}")


def _auth(client: GpuardianClient, _args: argparse.Namespace) -> dict[str, bool]:
    client.validate_auth()
    return {"authenticated": True}


def _nodes(client: GpuardianClient, _args: argparse.Namespace) -> Any:
    return client.list_servers()


def _fleet(client: GpuardianClient, args: argparse.Namespace) -> Any:
    return client.fleet_snapshot(compact=args.compact)


def _reserve(client: GpuardianClient, args: argparse.Namespace) -> Any:
    return _call_on_node(
        client,
        args.node,
        lambda node_id: client.create_reservation(
            node_id,
            gpus=args.gpus,
            purpose=args.purpose,
            ttl=args.ttl,
            starts_at=args.starts_at,
            expires_at=args.expires_at,
            mode=args.mode,
            evict_holders=args.evict_holder,
        ),
    )


def _revoke(client: GpuardianClient, args: argparse.Namespace) -> Any:
    return _call_on_node(client, args.node, lambda node_id: client.revoke(node_id, args.id))


def _allow(client: GpuardianClient, args: argparse.Namespace) -> Any:
    return _call_on_node(
        client,
        args.node,
        lambda node_id: client.allow(
            node_id,
            mode=args.allow_mode,
            run_name=args.run_name,
            container=getattr(args, "container", None),
            namespace=getattr(args, "namespace", None),
            user=getattr(args, "user", None),
            owner=getattr(args, "owner", None),
        ),
    )


def _keys_list(client: GpuardianClient, _args: argparse.Namespace) -> Any:
    return client.list_keys()


def _keys_reveal(client: GpuardianClient, args: argparse.Namespace) -> Any:
    return client.reveal_key(args.user)


def _keys_rotate(client: GpuardianClient, args: argparse.Namespace) -> Any:
    return client.regenerate_key(args.user)


def _history_summary(client: GpuardianClient, args: argparse.Namespace) -> Any:
    return client.history_summary(
        server_id=args.server_id,
        owner=args.owner,
        status=args.status,
        from_=args.from_,
        to=args.to,
        limit=args.limit,
        cursor=args.cursor,
    )


def _history_search(client: GpuardianClient, args: argparse.Namespace) -> Any:
    return client.history_search(
        filter_groups=args.filters_json,
        sort_field=args.sort_field,
        sort_direction=args.sort_direction,
        limit=args.limit,
        cursor=args.cursor,
        include_summary=args.include_summary,
    )


def _history_session(client: GpuardianClient, args: argparse.Namespace) -> Any:
    return client.history_session(args.session_id, timeline_limit=args.timeline_limit)


def _history_jobs(client: GpuardianClient, args: argparse.Namespace) -> Any:
    return client.history_session_jobs(args.session_id, limit=args.limit, cursor=args.cursor)


def _lease_create(client: GpuardianClient, args: argparse.Namespace) -> Any:
    result = client.create_lease(
        args.node,
        args.gpu_count,
        args.ttl_seconds,
        args.purpose,
        args.idempotency_key,
        gpu_model=args.gpu_model,
        ref_url=args.ref_url,
        workloads=args.workload,
    )
    print(f"http status: {result.status}", file=sys.stderr)
    return result.lease


def _lease_renew(client: GpuardianClient, args: argparse.Namespace) -> Any:
    return client.renew_lease(args.lease_id, args.ttl_seconds)


def _lease_end(client: GpuardianClient, args: argparse.Namespace) -> Any:
    client.end_lease(args.lease_id)
    return {"lease_id": args.lease_id, "ended": True}


def _lease_add_workload(client: GpuardianClient, args: argparse.Namespace) -> Any:
    return client.add_lease_workload(args.lease_id, args.runtime, args.container, owner=args.owner)


def _lease_get(client: GpuardianClient, args: argparse.Namespace) -> Any:
    return client.get_lease(args.lease_id)


def _lease_list(client: GpuardianClient, args: argparse.Namespace) -> Any:
    return client.list_leases(
        state=args.state,
        node=args.node,
        idempotency_key=args.idempotency_key,
        limit=args.limit,
        cursor=args.cursor,
    )


def _capacity(client: GpuardianClient, args: argparse.Namespace) -> Any:
    return client.capacity(node=args.node)


def _print_json(value: Any) -> None:
    json.dump(value, sys.stdout, ensure_ascii=False, indent=2, sort_keys=True)
    sys.stdout.write("\n")


if __name__ == "__main__":
    raise SystemExit(main())
