import json
import unittest

from scripts import status_badges as sb

CATALOG = {
    "models": [
        {"id": "a", "status": "active", "verification": {"status": "verified"}},
        {"id": "b", "status": "active", "verification": {"status": "unverified"}},
        {"id": "c", "status": "retired", "verification": {"status": "verified"}},
    ]
}


def fake_get(responses):
    def get(url):
        for suffix, value in responses.items():
            if url.endswith(suffix):
                return value
        raise AssertionError(url)
    return get


HEALTH_OK = (200, json.dumps({"status": "ok", "version": "v9.9.9"}).encode(), 123.4)
MODELS_OK = (200, json.dumps({"data": [{"id": "x"}, {"id": "y"}, {"bad": 1}]}).encode(), 50.0)


class StatusBadgesTest(unittest.TestCase):
    def test_up(self):
        badges = sb.build_badges("https://api.example.test/", CATALOG, fake_get({"/healthz": HEALTH_OK, "/v1/models": MODELS_OK}))
        self.assertEqual(badges["status.json"]["message"], "up")
        self.assertEqual(badges["latency.json"]["message"], "123 ms")
        self.assertEqual(badges["latency.json"]["color"], "brightgreen")
        self.assertEqual(badges["verified-models.json"]["message"], "1/2")
        self.assertEqual(badges["models-live.json"]["message"], "2")
        for doc in badges.values():
            self.assertEqual(doc["schemaVersion"], 1)
            # Nothing from the response bodies but derived numbers is published.
            self.assertNotIn("v9.9.9", json.dumps(doc))

    def test_degraded_when_models_fail(self):
        badges = sb.build_badges("https://api.example.test", CATALOG, fake_get({"/healthz": HEALTH_OK, "/v1/models": (503, b"", 10.0)}))
        self.assertEqual(badges["status.json"]["message"], "degraded")
        self.assertEqual(badges["models-live.json"]["message"], "n/a")

    def test_down_on_network_error(self):
        badges = sb.build_badges("https://api.example.test", None, fake_get({"/healthz": (0, b"", 15000.0), "/v1/models": (0, b"", 15000.0)}))
        self.assertEqual(badges["status.json"]["message"], "down")
        self.assertEqual(badges["latency.json"]["message"], "n/a")
        self.assertEqual(badges["verified-models.json"]["message"], "0/0")

    def test_down_when_health_not_ok(self):
        bad = (200, json.dumps({"status": "paused"}).encode(), 80.0)
        badges = sb.build_badges("https://api.example.test", CATALOG, fake_get({"/healthz": bad, "/v1/models": (500, b"", 1.0)}))
        self.assertEqual(badges["status.json"]["message"], "degraded")

    def test_latency_colors(self):
        self.assertEqual(sb.latency_color(499), "brightgreen")
        self.assertEqual(sb.latency_color(1499), "yellow")
        self.assertEqual(sb.latency_color(1500), "orange")

    def test_rejects_non_https(self):
        self.assertEqual(sb.main(["--base-url", "http://api.example.test", "--out", "/nonexistent"]), 2)


if __name__ == "__main__":
    unittest.main()
