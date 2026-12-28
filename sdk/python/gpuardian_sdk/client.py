"""Token-authenticated client for the GPUardian web gateway API."""

from __future__ import annotations

from dataclasses import dataclass
from typing import Any, Iterable
from urllib.parse import quote

import httpx


class GpuardianError(Exception):
    """Raised when the gateway returns an error response.

    ``status_code`` and ``detail`` carry the HTTP status and the gateway's
    ``error`` message when the failure came from an HTTP response. ``code`` is
    the machine-readable ``code`` of the error body (for example
    ``insufficient_gpus``), ``fields`` holds the code's extra body fields (for
    example ``requested``, ``free`` and ``next_free_at``), and ``retry_after``
    is the ``Retry-After`` header in seconds, or None when absent.
    """

    def __init__(
        self,
        message: str,
        *,
        status_code: int | None = None,
        detail: str | None = None,
        code: str | None = None,
        fields: dict[str, Any] | None = None,
        retry_after: float | None = None,
    ) -> None:
        super().__init__(message)
        self.status_code = status_code
        self.detail = detail
        self.code = code
        self.fields = fields or {}
        self.retry_after = retry_after


@dataclass(frozen=True)
class LeaseCreateResult:
    """Outcome of ``create_lease``.

    ``status`` is the HTTP status: 201 for a new lease, 200 for an idempotent
    replay of an existing one, 202 when the node has not confirmed yet (the
    lease is ``pending``; repeat the same request to learn the outcome).
    ``lease`` is the decoded lease object.
    """

    status: int
    lease: dict[str, Any]

    @property
    def created(self) -> bool:
        return self.status == 201

    @property
    def replayed(self) -> bool:
        return self.status == 200

    @property
    def pending(self) -> bool:
        return self.status == 202


class GpuardianClient:
    """Thin HTTP client over the Gpuardian web gateway /api/* endpoints."""

    def __init__(
        self,
        base_url: str,
        access_token: str,
        *,
        timeout: float = 30.0,
        verify_tls: bool = True,
    ) -> None:
        self._base_url = base_url.rstrip("/")
        access_token = access_token.strip()
        if not access_token:
            raise ValueError("access_token is required")
        self._client = httpx.Client(
            base_url=self._base_url,
            timeout=timeout,
            verify=verify_tls,
            follow_redirects=False,
            headers={
                "Accept": "application/json",
                "Authorization": f"Bearer {access_token}",
            },
        )

    # ------------------------------------------------------------------
    # Auth
    # ------------------------------------------------------------------

    def validate_auth(self) -> None:
        """Fail fast when the configured credential is invalid or expired."""
        resp = self._client.get("/api/session")
        # The gateway refuses a service account's token on every endpoint
        # outside the lease API with 403 forbidden, so that answer proves the
        # token authenticated.
        if resp.status_code == 403 and _error_body(resp).get("code") == "forbidden":
            return
        if resp.status_code != 200:
            raise GpuardianError(f"credential validation failed: HTTP {resp.status_code}")
        body = resp.json()
        if not body.get("authenticated"):
            raise GpuardianError("access token is invalid, expired, or revoked")

    def close(self) -> None:
        self._client.close()

    # ------------------------------------------------------------------
    # Internal request helper
    # ------------------------------------------------------------------

    def _request(
        self,
        method: str,
        path: str,
        *,
        params: dict[str, Any] | None = None,
        json_body: dict[str, Any] | None = None,
    ) -> Any:
        return self._send(method, path, params=params, json_body=json_body)[1]

    def _send(
        self,
        method: str,
        path: str,
        *,
        params: dict[str, Any] | None = None,
        json_body: dict[str, Any] | None = None,
    ) -> tuple[int, Any]:
        resp = self._client.request(
            method,
            path,
            params=_drop_none(params) if params else None,
            json=json_body,
        )
        code, fields = _error_code_and_fields(resp)
        retry_after = _retry_after(resp)
        if resp.status_code == 401:
            raise GpuardianError(
                "access token is invalid, expired, or revoked",
                status_code=401,
                code=code,
                fields=fields,
            )
        if resp.status_code == 429:
            retry = resp.headers.get("Retry-After")
            raise GpuardianError(
                f"rate-limited ({path}), retry after {retry}s" if retry else f"rate-limited ({path})",
                status_code=429,
                code=code,
                fields=fields,
                retry_after=retry_after,
            )
        if resp.status_code >= 400:
            detail = _error_detail(resp)
            raise GpuardianError(
                f"HTTP {resp.status_code} {method} {path}: {detail}",
                status_code=resp.status_code,
                detail=detail,
                code=code,
                fields=fields,
                retry_after=retry_after,
            )
        if resp.status_code == 204 or not resp.content:
            return resp.status_code, None
        return resp.status_code, resp.json()

    # ------------------------------------------------------------------
    # Servers / fleet
    # ------------------------------------------------------------------

    def list_servers(self) -> list[dict[str, Any]]:
        """GET /api/servers — list registered nodes (no root key)."""
        return self._request("GET", "/api/servers")

    def fleet_snapshot(self, *, compact: bool = False) -> dict[str, Any]:
        """GET /api/fleet/snapshot — aggregate snapshot of all nodes.

        ``compact=True`` asks the gateway to omit per-node tokens, soft claims,
        leases, bypasses, and ps rows (GPUs with their processes, reservations,
        and authorizations are kept).
        """
        return self._request(
            "GET",
            "/api/fleet/snapshot",
            params={"compact": "1"} if compact else None,
        )

    # ------------------------------------------------------------------
    # Reservations
    # ------------------------------------------------------------------

    def create_reservation(
        self,
        server_id: str,
        *,
        gpus: list[int] | None = None,
        purpose: str | None = None,
        ttl: str | None = None,
        starts_at: str | None = None,
        expires_at: str | None = None,
        mode: str | None = None,
        evict_holders: list[str] | None = None,
    ) -> dict[str, Any]:
        """POST /api/servers/{id}/reservations — create a GPU reservation.

        A reservation that starts now fails with "gpu N is busy: claimed by X"
        while X's claimed job runs there. Pass ``evict_holders=["X"]`` to stop
        that job and take the GPU.
        """
        body: dict[str, Any] = {"ttl": ttl or "1h"}
        if gpus is not None:
            body["gpus"] = gpus
        if purpose is not None:
            body["purpose"] = purpose
        if starts_at is not None:
            body["starts_at"] = starts_at
        if expires_at is not None:
            body["expires_at"] = expires_at
        if mode is not None:
            body["mode"] = mode
        if evict_holders:
            body["evict_holders"] = evict_holders
        return self._request(
            "POST",
            f"/api/servers/{quote(server_id, safe='')}/reservations",
            json_body=body,
        )

    def revoke(self, server_id: str, id: str) -> dict[str, Any]:
        """POST /api/servers/{id}/revoke — revoke a reservation/token/auth."""
        return self._request(
            "POST",
            f"/api/servers/{quote(server_id, safe='')}/revoke",
            json_body={"id": id},
        )

    # ------------------------------------------------------------------
    # Leases
    # ------------------------------------------------------------------

    def create_lease(
        self,
        node: str,
        gpu_count: int,
        ttl_seconds: int,
        purpose: str,
        idempotency_key: str,
        gpu_model: str | None = None,
        ref_url: str | None = None,
        workloads: list[dict[str, str]] | None = None,
    ) -> LeaseCreateResult:
        """POST /api/leases — lease ``gpu_count`` GPUs on ``node``.

        Never retried by the SDK; the caller owns ``idempotency_key`` and
        repeats the same request itself, for example after a 202.
        """
        body: dict[str, Any] = {
            "node": node,
            "gpu_count": gpu_count,
            "ttl_seconds": ttl_seconds,
            "purpose": purpose,
            "idempotency_key": idempotency_key,
        }
        if gpu_model is not None:
            body["gpu_model"] = gpu_model
        if ref_url is not None:
            body["ref_url"] = ref_url
        if workloads is not None:
            body["workloads"] = workloads
        status, lease = self._send("POST", "/api/leases", json_body=body)
        return LeaseCreateResult(status=status, lease=lease)

    def renew_lease(self, lease_id: str, ttl_seconds: int) -> dict[str, Any]:
        """POST /api/leases/{id}/renew — extend an active lease."""
        return self._request(
            "POST",
            f"/api/leases/{quote(lease_id, safe='')}/renew",
            json_body={"ttl_seconds": ttl_seconds},
        )

    def end_lease(self, lease_id: str) -> None:
        """DELETE /api/leases/{id} — end a lease (204, also when already ended)."""
        self._request("DELETE", f"/api/leases/{quote(lease_id, safe='')}")

    def add_lease_workload(
        self,
        lease_id: str,
        runtime: str,
        container: str,
        owner: str | None = None,
    ) -> dict[str, Any]:
        """POST /api/leases/{id}/workloads — authorize a container on a lease."""
        body: dict[str, Any] = {"runtime": runtime, "container": container}
        if owner is not None:
            body["owner"] = owner
        return self._request(
            "POST",
            f"/api/leases/{quote(lease_id, safe='')}/workloads",
            json_body=body,
        )

    def get_lease(self, lease_id: str) -> dict[str, Any]:
        """GET /api/leases/{id} — read one lease."""
        return self._request("GET", f"/api/leases/{quote(lease_id, safe='')}")

    def list_leases(
        self,
        state: str | Iterable[str] | None = None,
        node: str | None = None,
        idempotency_key: str | None = None,
        limit: int | None = None,
        cursor: str | None = None,
    ) -> dict[str, Any]:
        """GET /api/leases — the account's leases, newest first.

        ``state`` is one state or several (sent comma-separated); omit it for
        the gateway default, ``pending,active``.
        """
        if state is not None and not isinstance(state, str):
            state = ",".join(state)
        return self._request(
            "GET",
            "/api/leases",
            params={
                "state": state,
                "node": node,
                "idempotency_key": idempotency_key,
                "limit": limit,
                "cursor": cursor,
            },
        )

    def capacity(self, node: str | None = None) -> dict[str, Any]:
        """GET /api/capacity — free GPUs per node and model."""
        return self._request("GET", "/api/capacity", params={"node": node})

    # ------------------------------------------------------------------
    # Keys
    # ------------------------------------------------------------------

    def list_keys(self, *, include_node_sync: bool = True) -> list[dict[str, Any]]:
        """GET /api/keys — list fixed user keys (admin: all, user: own).

        Per-key ``node_sync`` status is requested explicitly so the result keeps
        it on gateways that omit it by default; pass ``include_node_sync=False``
        to skip it.
        """
        return self._request(
            "GET",
            "/api/keys",
            params={"include": "node_sync"} if include_node_sync else None,
        )

    def reveal_key(self, username: str) -> dict[str, Any]:
        """POST /api/keys/{username}/reveal — decrypt and return the key secret."""
        return self._request(
            "POST",
            f"/api/keys/{quote(username, safe='')}/reveal",
        )

    def regenerate_key(self, username: str) -> dict[str, Any]:
        """POST /api/keys/{username}/regenerate — rotate the fixed key."""
        return self._request(
            "POST",
            f"/api/keys/{quote(username, safe='')}/regenerate",
        )

    # ------------------------------------------------------------------
    # History & telemetry
    # ------------------------------------------------------------------

    def history_summary(
        self,
        *,
        server_id: str | None = None,
        owner: str | None = None,
        status: str | None = None,
        from_: str | None = None,
        to: str | None = None,
        limit: int | None = None,
        cursor: str | None = None,
    ) -> dict[str, Any]:
        """GET /api/history/summary — dashboard summary."""
        return self._request(
            "GET",
            "/api/history/summary",
            params={
                "server_id": server_id,
                "owner": owner,
                "status": status,
                "from": from_,
                "to": to,
                "limit": limit,
                "cursor": cursor,
            },
        )

    def history_search(
        self,
        *,
        filter_groups: list[dict[str, Any]] | None = None,
        sort_field: str | None = None,
        sort_direction: str | None = None,
        limit: int | None = None,
        cursor: str | None = None,
        include_summary: bool | None = None,
    ) -> dict[str, Any]:
        """POST /api/history/search — search reservation sessions.

        The gateway includes the dashboard ``summary`` unless
        ``include_summary=False``. The summary depends only on the filter, so
        callers fetching further ``cursor`` pages can skip recomputing it.
        """
        body: dict[str, Any] = {}
        if filter_groups is not None:
            body["filter"] = {"groups": filter_groups}
        if sort_field is not None or sort_direction is not None:
            body["sort"] = {
                "field": sort_field or "starts_at",
                "direction": sort_direction or "desc",
            }
        if limit is not None:
            body["limit"] = limit
        if cursor is not None:
            body["cursor"] = cursor
        if include_summary is not None:
            body["include_summary"] = include_summary
        return self._request("POST", "/api/history/search", json_body=body)

    def history_session(
        self,
        session_id: str,
        *,
        timeline_limit: int | None = None,
    ) -> dict[str, Any]:
        """GET /api/history/sessions/{id} — full session record.

        ``timeline_limit`` keeps only the most recent N timeline rows.
        """
        return self._request(
            "GET",
            f"/api/history/sessions/{quote(session_id, safe='')}",
            params={"timeline_limit": timeline_limit},
        )

    def history_session_jobs(
        self,
        session_id: str,
        *,
        limit: int | None = None,
        cursor: str | None = None,
    ) -> dict[str, Any]:
        """GET /api/history/sessions/{id}/jobs — paginated jobs."""
        return self._request(
            "GET",
            f"/api/history/sessions/{quote(session_id, safe='')}/jobs",
            params={"limit": limit, "cursor": cursor},
        )

    # ------------------------------------------------------------------
    # Authorization
    # ------------------------------------------------------------------

    def allow(
        self,
        server_id: str,
        *,
        mode: str,
        run_name: str,
        container: str | None = None,
        namespace: str | None = None,
        user: str | None = None,
        owner: str | None = None,
    ) -> dict[str, Any]:
        """POST /api/servers/{id}/allow — grant an authorization scope.

        ``owner`` names the Linux user whose Podman store holds a ``podman``
        container: ``root`` for rootful Podman, otherwise that user's rootless
        store.
        """
        body: dict[str, Any] = {"mode": mode, "run_name": run_name}
        if container is not None:
            body["container"] = container
        if namespace is not None:
            body["namespace"] = namespace
        if user is not None:
            body["user"] = user
        if owner is not None:
            body["owner"] = owner
        return self._request(
            "POST",
            f"/api/servers/{quote(server_id, safe='')}/allow",
            json_body=body,
        )


# ----------------------------------------------------------------------
# Helpers
# ----------------------------------------------------------------------


def _drop_none(params: dict[str, Any]) -> dict[str, Any]:
    return {k: v for k, v in params.items() if v is not None}


def _error_detail(resp: httpx.Response) -> str:
    try:
        body = resp.json()
        if isinstance(body, dict) and "error" in body:
            return str(body["error"])
        return str(body)
    except Exception:
        return resp.text[:200] if resp.text else ""


def _error_body(resp: httpx.Response) -> dict[str, Any]:
    try:
        body = resp.json()
    except Exception:
        return {}
    return body if isinstance(body, dict) else {}


def _error_code_and_fields(resp: httpx.Response) -> tuple[str | None, dict[str, Any]]:
    if resp.status_code < 400:
        return None, {}
    body = _error_body(resp)
    code = body.get("code")
    fields = {k: v for k, v in body.items() if k not in ("error", "code")}
    return (code if isinstance(code, str) else None), fields


def _retry_after(resp: httpx.Response) -> float | None:
    value = resp.headers.get("Retry-After")
    if value is None:
        return None
    try:
        seconds = float(value.strip())
    except ValueError:
        return None
    return seconds if seconds >= 0 else None
