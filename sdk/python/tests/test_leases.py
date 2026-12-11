import unittest
from unittest.mock import patch

import httpx

from gpuardian_sdk.client import GpuardianClient, GpuardianError, LeaseCreateResult

LEASE = {"lease_id": "lse_1", "state": "active"}


class FakeHTTPClient:
    def __init__(self, **kwargs):
        self.headers = kwargs.get("headers", {})
        self.requests = []
        self.next_response = httpx.Response(200, json={})

    def request(self, method, path, params=None, json=None):
        self.requests.append((method, path, params, json))
        return self.next_response

    def close(self):
        pass


class LeaseClientTestCase(unittest.TestCase):
    def setUp(self):
        patcher = patch("gpuardian_sdk.client.httpx.Client", FakeHTTPClient)
        patcher.start()
        self.addCleanup(patcher.stop)
        self.client = GpuardianClient("https://gateway.example", "ga_secret")
        self.http = self.client._client

    def respond(self, status, body=None, headers=None):
        self.http.next_response = httpx.Response(status, json=body, headers=headers)


class LeaseRequestTests(LeaseClientTestCase):
    def test_create_sends_required_fields_only_by_default(self):
        self.respond(201, LEASE)
        self.client.create_lease("srv_a", 2, 600, "run", "att_1:1")
        self.assertEqual(
            self.http.requests[-1],
            (
                "POST",
                "/api/leases",
                None,
                {
                    "node": "srv_a",
                    "gpu_count": 2,
                    "ttl_seconds": 600,
                    "purpose": "run",
                    "idempotency_key": "att_1:1",
                },
            ),
        )

    def test_create_sends_optional_fields(self):
        self.respond(201, LEASE)
        workloads = [{"runtime": "docker", "container": "inx-1"}]
        self.client.create_lease(
            "srv_a",
            1,
            60,
            "run",
            "k",
            gpu_model="MI350X",
            ref_url="https://x.example/r",
            workloads=workloads,
        )
        body = self.http.requests[-1][3]
        self.assertEqual(body["gpu_model"], "MI350X")
        self.assertEqual(body["ref_url"], "https://x.example/r")
        self.assertEqual(body["workloads"], workloads)

    def test_renew(self):
        self.respond(200, LEASE)
        self.assertEqual(self.client.renew_lease("lse_1", 300), LEASE)
        self.assertEqual(
            self.http.requests[-1], ("POST", "/api/leases/lse_1/renew", None, {"ttl_seconds": 300})
        )

    def test_end_returns_none_on_204(self):
        self.http.next_response = httpx.Response(204)
        self.assertIsNone(self.client.end_lease("lse_1"))
        self.assertEqual(self.http.requests[-1], ("DELETE", "/api/leases/lse_1", None, None))

    def test_add_workload_sends_owner_only_when_given(self):
        self.respond(201, {"workload_id": "auth_1"})
        self.client.add_lease_workload("lse_1", "docker", "c1")
        self.client.add_lease_workload("lse_1", "podman", "c2", owner="alice")
        first, second = self.http.requests
        self.assertEqual(first, ("POST", "/api/leases/lse_1/workloads", None, {"runtime": "docker", "container": "c1"}))
        self.assertEqual(second[3], {"runtime": "podman", "container": "c2", "owner": "alice"})

    def test_get(self):
        self.respond(200, LEASE)
        self.assertEqual(self.client.get_lease("lse_1"), LEASE)
        self.assertEqual(self.http.requests[-1], ("GET", "/api/leases/lse_1", None, None))

    def test_lease_id_is_path_escaped(self):
        self.respond(200, LEASE)
        self.client.get_lease("a/b")
        self.assertEqual(self.http.requests[-1][1], "/api/leases/a%2Fb")

    def test_list_query_drops_unset_and_joins_states(self):
        self.respond(200, {"leases": [], "next_cursor": None})
        self.client.list_leases()
        self.client.list_leases(
            state=["active", "released"], node="srv_a", idempotency_key="k", limit=10, cursor="c"
        )
        self.client.list_leases(state="pending")
        bare, full, single = self.http.requests
        self.assertEqual(bare[0:2], ("GET", "/api/leases"))
        self.assertFalse(bare[2])
        self.assertEqual(
            full[2],
            {"state": "active,released", "node": "srv_a", "idempotency_key": "k", "limit": 10, "cursor": "c"},
        )
        self.assertEqual(single[2]["state"], "pending")

    def test_capacity(self):
        self.respond(200, {"nodes": []})
        self.client.capacity()
        self.client.capacity(node="srv_a")
        bare, filtered = self.http.requests
        self.assertEqual(bare[0:2], ("GET", "/api/capacity"))
        self.assertFalse(bare[2])
        self.assertEqual(filtered[2], {"node": "srv_a"})


class CreateStatusTests(LeaseClientTestCase):
    def test_status_distinguishes_created_replayed_and_pending(self):
        cases = ((201, "created"), (200, "replayed"), (202, "pending"))
        for status, flag in cases:
            with self.subTest(status=status):
                self.respond(status, {**LEASE, "state": "pending" if status == 202 else "active"})
                result = self.client.create_lease("srv_a", 1, 60, "p", "k")
                self.assertIsInstance(result, LeaseCreateResult)
                self.assertEqual(result.status, status)
                self.assertEqual(result.lease["lease_id"], "lse_1")
                self.assertEqual(
                    {"created": result.created, "replayed": result.replayed, "pending": result.pending},
                    {name: name == flag for name in ("created", "replayed", "pending")},
                )

    def test_create_is_sent_once_even_on_failure(self):
        self.respond(503, {"error": "down", "code": "node_unavailable"})
        with self.assertRaises(GpuardianError):
            self.client.create_lease("srv_a", 1, 60, "p", "k")
        self.assertEqual(len(self.http.requests), 1)


class LeaseErrorTests(LeaseClientTestCase):
    def test_code_and_extra_fields(self):
        self.respond(
            409,
            {
                "error": "only 2 of 4 requested GPUs are free",
                "code": "insufficient_gpus",
                "requested": 4,
                "free": 2,
                "next_free_at": None,
            },
        )
        with self.assertRaises(GpuardianError) as caught:
            self.client.create_lease("srv_a", 4, 60, "p", "k")
        error = caught.exception
        self.assertEqual(error.status_code, 409)
        self.assertEqual(error.code, "insufficient_gpus")
        self.assertEqual(error.fields, {"requested": 4, "free": 2, "next_free_at": None})
        self.assertEqual(error.detail, "only 2 of 4 requested GPUs are free")
        self.assertIsNone(error.retry_after)

    def test_lease_ended_fields(self):
        self.respond(410, {"error": "gone", "code": "lease_ended", "state": "expired", "end_reason": "expired"})
        with self.assertRaises(GpuardianError) as caught:
            self.client.renew_lease("lse_1", 60)
        self.assertEqual(caught.exception.code, "lease_ended")
        self.assertEqual(caught.exception.fields, {"state": "expired", "end_reason": "expired"})

    def test_retry_after_on_429(self):
        self.respond(429, {"error": "slow down", "code": "rate_limited"}, {"Retry-After": "7"})
        with self.assertRaises(GpuardianError) as caught:
            self.client.get_lease("lse_1")
        error = caught.exception
        self.assertEqual(error.status_code, 429)
        self.assertEqual(error.code, "rate_limited")
        self.assertEqual(error.retry_after, 7)
        self.assertIn("retry after 7s", str(error))

    def test_retry_after_on_lookup_busy(self):
        self.respond(503, {"error": "busy", "code": "lookup_busy"}, {"Retry-After": "3"})
        with self.assertRaises(GpuardianError) as caught:
            self.client.add_lease_workload("lse_1", "podman", "c", owner="alice")
        self.assertEqual(caught.exception.code, "lookup_busy")
        self.assertEqual(caught.exception.retry_after, 3)

    def test_unparseable_retry_after_is_none(self):
        self.respond(429, {"error": "x"}, {"Retry-After": "Wed, 21 Oct 2026 07:28:00 GMT"})
        with self.assertRaises(GpuardianError) as caught:
            self.client.capacity()
        self.assertIsNone(caught.exception.retry_after)

    def test_non_json_error_body_has_no_code(self):
        self.http.next_response = httpx.Response(502, text="bad gateway")
        with self.assertRaises(GpuardianError) as caught:
            self.client.capacity()
        self.assertIsNone(caught.exception.code)
        self.assertEqual(caught.exception.fields, {})
        self.assertEqual(caught.exception.status_code, 502)

    def test_existing_error_construction_still_works(self):
        error = GpuardianError("boom", status_code=500, detail="d")
        self.assertEqual((error.code, error.fields, error.retry_after), (None, {}, None))


if __name__ == "__main__":
    unittest.main()
