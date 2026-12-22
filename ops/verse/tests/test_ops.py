import io
import json
import os
import sys
import tempfile
import time
import unittest
from email.message import Message
from pathlib import Path
from unittest.mock import Mock, patch

ROOT = Path(__file__).resolve().parents[1]
sys.path[:0] = [str(ROOT / "trigger"), str(ROOT / "sync")]
os.environ["VERSE_ORIGIN"] = "https://gateway.example.invalid"
import handler
import catalog_guard
import sync_openrouter_newapi as sync
from tts import catalog
from sync_cerebras_prices import derive
from sync_openrouter_newapi import extract_image_only_pricing, http_json, parse_float


def reply(**data):
    return json.dumps({"success": True, "data": data}), "application/json"


class Authorization(unittest.TestCase):
    def setUp(self):
        self.headers = Message()
        self.headers["Authorization"] = "Bearer fixture"
        self.headers["New-Api-User"] = "1"
        self.headers["Origin"] = handler.ORIGIN
        self.headers["Content-Type"] = "Application/JSON; charset=UTF-8"
        self.headers["X-Verse-Sync"] = "1"
        self.actions = dict.fromkeys(["read", "operate", "write"], True)
        self.profile = dict(
            id=23, role=10, status=1, permissions={"admin_permissions": {"channel": self.actions}}
        )

    @patch.object(handler, "upstream")
    def test_only_profile_identity_after_session_validation(self, upstream):
        upstream.side_effect = [reply(), reply(**self.profile)]
        self.assertEqual(handler.actor(self.headers), 23)
        self.assertEqual(
            [c.args for c in upstream.call_args_list],
            [
                (path, {"Authorization": "Bearer fixture"})
                for path in ["/api/user/sessions", "/api/user/self"]
            ],
        )

    @patch.object(handler, "upstream")
    def test_both_success_and_all_permissions_required(self, upstream):
        denied = (b'{"success":false}', "application/json")
        for pair in [
            [denied],
            [reply(), denied],
            [reply(), reply(**{**self.profile, "role": 1})],
            [reply(), reply(**{**self.profile, "status": 2})],
        ]:
            upstream.side_effect = pair
            self.assertIsNone(handler.actor(self.headers))
        for name in self.actions:
            with patch.dict(self.actions, {name: False}):
                upstream.side_effect = [reply(), reply(**self.profile)]
                self.assertIsNone(handler.actor(self.headers))

    @patch.object(handler, "upstream")
    def test_reject_ambiguous_post_before_auth(self, upstream):
        for k, v in [
            ("Authorization", "Bearer second"),
            ("Origin", handler.ORIGIN),
            ("Transfer-Encoding", "chunked"),
            ("Content-Length", "1"),
            ("Sec-Fetch-Site", "cross-site"),
            ("X-Verse-Sync", "1"),
        ]:
            self.headers[k] = v
            try:
                self.assertIsNone(handler.actor(self.headers))
            except ValueError:
                pass
            self.setUp()
        for value in ["Bearer x\ny", "Basic test", "Bearer a, Bearer b", "Bearer  a"]:
            self.headers.replace_header("Authorization", value)
            self.assertIsNone(handler.actor(self.headers))
        upstream.assert_not_called()


class Trigger(unittest.TestCase):
    def run_job(self, *, seconds=900, ready=True, running=False, result="success"):
        job = next(iter(handler.JOBS.values()))
        with tempfile.TemporaryDirectory() as tmp:

            def state(unit, keys=None):
                if unit.endswith(".timer"):
                    due = time.strftime(
                        "%a %Y-%m-%d %H:%M:%S UTC", time.localtime(time.time() + seconds)
                    )
                    return dict(
                        ActiveState="active" if ready else "inactive", NextElapseUSecRealtime=due
                    )
                if unit.endswith(".path"):
                    return dict(SubState="waiting")
                done = (Path(tmp) / (job + ".request")).exists()
                return dict(
                    ActiveState="active" if running else "inactive",
                    ExecMainStartTimestampMonotonic=str(int(done)),
                    ExecMainExitTimestampMonotonic="0",
                    ExecMainStatus="0",
                    Result=result,
                )

            with (
                patch.object(handler, "show", state),
                patch.object(handler, "Path", return_value=Path(tmp)),
                patch.object(handler.time, "sleep"),
            ):
                status = handler.start(job)[0]
            return status, len(list(Path(tmp).iterdir()))

    def test_never_start_in_unsafe_window(self):
        self.assertEqual(self.run_job(seconds=30), (409, 0))
        self.assertEqual(self.run_job(seconds=-10), (409, 0))
        self.assertEqual(self.run_job(ready=False), (503, 0))
        self.assertEqual(self.run_job(running=True), (409, 0))

    def test_job_must_finish_successfully(self):
        self.assertEqual(self.run_job(), (200, 1))
        self.assertEqual(self.run_job(result="timeout"), (504, 1))
        self.assertEqual(self.run_job(result="exit-code"), (502, 1))


class Catalog(unittest.TestCase):
    @patch.object(sync, "MIN_CHAT_MODELS", 1)
    @patch.object(sync, "MIN_IMAGE_MODELS", 1)
    @patch.object(sync, "http_json")
    def test_conflicting_image_endpoints_are_not_priced_from_first(self, http):
        fixed = dict(billable="output_image", unit="image", cost_usd="0.08")
        http.side_effect = [
            dict(data=[dict(id="m/chat")]),
            dict(data=[dict(id="m/pic", endpoints="/api/image")]),
            dict(endpoints=[dict(pricing=[fixed]), dict(pricing=[dict(fixed, cost_usd="0.09")])]),
        ]
        _, _, rates = sync.fetch_openrouter_catalog("http://fixture.invalid")
        self.assertEqual(rates, {"m/pic": []})

    @patch.object(catalog_guard, "_sql")
    def test_group_routes_require_exact_enabled_set(self, sql):
        channel = dict(models="v/a,v/b", group="one,two", status=1)
        rows = [[g, m, True] for g in ("one", "two") for m in ("v/a", "v/b")]
        for bad in [
            [],
            rows[1:],
            rows + [["other", "v/b", True]],
            rows[1:] + [["one", "v/a", False]],
        ]:
            sql.return_value = json.dumps(bad)
            with self.assertRaisesRegex(RuntimeError, "routing readback"):
                catalog_guard.verify_routes(1, channel)
        sql.return_value = json.dumps(rows[::-1])
        catalog_guard.verify_routes(1, channel)
        channel["status"] = 2
        with self.assertRaisesRegex(RuntimeError, "routing readback"):
            catalog_guard.verify_routes(1, channel)
        sql.return_value = json.dumps([[g, m, False] for g, m, _ in rows])
        catalog_guard.verify_routes(1, channel)

    @patch("urllib.request.build_opener")
    def test_json_prices_do_not_round_to_free_or_change_billing_rule(self, opener):
        def price(raw):
            opener.return_value.open.return_value = io.BytesIO(b'{"prompt":' + raw + b"}")
            return http_json("https://fixture.invalid/")["prompt"]

        for value in [b"1e-400", b"1e400", b"1.0000000000000001", b"NaN", b"Infinity"]:
            with self.subTest(value=value), self.assertRaises(ValueError):
                price(value)
        self.assertEqual(price(b"0.0"), 0)
        self.assertEqual(price(b"1e-9"), 1e-9)
        self.assertEqual(price(b'"1e-400"'), "1e-400")

    def test_only_complete_image_tariffs(self):
        prompt = dict(billable="input_text", unit="token", cost_usd="0.000004")
        output = dict(billable="output_image", unit="token", cost_usd="0.000008")
        fixed = dict(output, unit="image", cost_usd="0.08")
        for rows in (
            [prompt],
            [output],
            [prompt, fixed],
            [prompt, output, fixed],
            [prompt, output, dict(output, cost_usd="1")],
            [dict(fixed, unit="megapixel")],
            [dict(fixed, variant="high")],
            [dict(prompt, cost_usd=0), output],
        ):
            with self.subTest(rows=rows):
                self.assertEqual(extract_image_only_pricing(rows), ("skip", {}))
        self.assertEqual(extract_image_only_pricing([fixed]), ("price", {"model_price": 0.08}))
        self.assertEqual(
            extract_image_only_pricing([prompt, output, dict(prompt, billable="input_image")]),
            ("token", dict(model_ratio=2, completion_ratio=2, image_ratio=1)),
        )
        self.assertEqual(
            extract_image_only_pricing([dict(prompt, cost_usd=0), dict(output, cost_usd="0")]),
            ("token", {"model_ratio": 0}),
        )

    def test_malformed_prices_cannot_publish_free(self):
        self.assertIsNone(parse_float("1e-400"))
        self.assertIsNone(parse_float(False))
        inputs = [dict(billable="input_text", unit="token", cost_usd="0")]
        for cost in ["NaN", None, "-1", "1e-400"]:
            rows = inputs + [dict(billable="output_image", unit="token", cost_usd=cost)]
            self.assertEqual(extract_image_only_pricing(rows), ("skip", {}))
        self.assertEqual(extract_image_only_pricing(inputs), ("skip", {}))

    def test_cerebras_preserves_unpriced_and_fixed(self):
        ids = ["cerebras-direct/" + x for x in ["a", "b", "c"]]
        data = [
            {"id": x, "pricing": {"prompt": "0.000002", "completion": "0.000004"}}
            for x in ["a", "b", "c"]
        ]
        data[1]["pricing"]["prompt"] = "NaN"
        updates, skipped = derive(ids, data, {ids[2]: 2})
        self.assertEqual(updates, {ids[0]: dict(ModelRatio=1, CompletionRatio=2, CacheRatio=1)})
        self.assertEqual(set(skipped), set(ids[1:]))

    def test_bad_pair_does_not_replace_and_valid_sync_repairs_corruption(self):
        models = [
            dict(id="studio/" + str(i), output_modalities=[dict(type="speech")]) for i in range(10)
        ]
        prices = [dict(id=x["id"], pricing=dict(prompt="1", completion="0")) for x in models]

        def read():
            return catalog.read(
                Mock(side_effect=[dict(data=models), dict(data=prices)]), "", set()
            )[0]

        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "speech.json"
            path.write_text("{")
            catalog.publish(read(), path)
            before = path.read_bytes()
            for key, value in [
                ("canonical_slug", False),
                ("canonical_slug", 0),
                ("canonical_slug", []),
                ("canonical_slug", {}),
                ("links", []),
            ]:
                with patch.dict(prices[0], {key: value}), self.assertRaises(ValueError):
                    catalog.publish(read(), path)
                self.assertEqual(path.read_bytes(), before)
            for tail in [False, 1, {"type": False}, {"type": "speech", "Type": 0}]:
                with patch.dict(models[0], output_modalities=[{"type": "speech"}, tail]):
                    with self.assertRaises(ValueError):
                        catalog.publish(read(), path)
                self.assertEqual(path.read_bytes(), before)
            for key in ("speech", "prices"):
                doc = read()
                doc[key]["total_count"] = 10.0
                with self.assertRaises(ValueError):
                    catalog.publish(doc, path)
                self.assertEqual(path.read_bytes(), before)
            for invalid in ["-1", "NaN", "Infinity", "1e1000", "0.01 ", None]:
                prices[0]["pricing"]["prompt"] = invalid
                with self.assertRaises(Exception):
                    catalog.publish(read(), path)
                self.assertEqual(path.read_bytes(), before)
            prices.pop()
            with self.assertRaises(ValueError):
                read()

    @patch.object(catalog_guard, "_sql")
    def test_ambiguous_or_stale_grant_fails_closed(self, sql):
        sql.return_value = ""
        with self.assertRaises(RuntimeError), catalog_guard.scheduled_change(1, "a", "b"):
            self.fail("must not run")
        sql.side_effect = ["1", "1"]
        with self.assertRaises(RuntimeError), catalog_guard.scheduled_change(1, "a", "b"):
            pass
