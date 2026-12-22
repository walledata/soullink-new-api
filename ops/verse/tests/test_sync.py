"""Run both sync entry points with synthetic catalogs and no external services."""

import io
import json
import os
import sys
import tempfile
import unittest
from contextlib import ExitStack, nullcontext, redirect_stderr, redirect_stdout
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "sync"))
import catalog_guard
import sync_cerebras_prices as cerebras
import sync_openrouter_newapi as sync
from tts import catalog


class Sync(unittest.TestCase):
    def setUp(self):
        ctx = ExitStack()
        self.addCleanup(ctx.close)
        tmp = Path(ctx.enter_context(tempfile.TemporaryDirectory()))
        self.path, self.summary = tmp / "speech.json", tmp / "summary"
        self.speech = [
            dict(id=f"s/{i}", output_modalities=[dict(type="speech")]) for i in range(10)
        ]
        self.prices = [
            dict(id=x["id"], pricing=dict(prompt="1", completion="0")) for x in self.speech
        ]
        self.chat = [dict(id="m/chat", pricing=dict(prompt="0.000002", completion="0.000004"))]
        self.images = {}
        self.channels = {
            1: dict(
                type=20,
                group="a,b",
                status=1,
                base_url="http://caddy:18443/api",
                models="m/chat," + ",".join(x["id"] for x in self.speech),
                settings=json.dumps(
                    dict(
                        upstream_model_update_check_enabled=False,
                        upstream_model_update_auto_sync_enabled=False,
                    )
                ),
            ),
            2: dict(
                type=1,
                group="b",
                status=1,
                name="cerebras-47",
                base_url="http://caddy:18443/cerebras",
                models="cerebras-direct/old",
            ),
        }
        self.options = dict(
            ModelRatio={"m/chat": 1, "cerebras-direct/old": 1.25},
            CompletionRatio={"m/chat": 2, "cerebras-direct/old": 2},
            CacheRatio={"cerebras-direct/old": 1},
            CreateCacheRatio={},
            ImageRatio={},
            ModelPrice={},
        )
        self.cerebras = ["old"]
        self.writes = []
        self.read_count = 0
        self.edit_at = None
        self.supported = True
        self.edit_on_put = None
        self.stale = False
        self.fail_after_put = False
        ctx.enter_context(
            patch.dict(
                os.environ,
                dict(
                    NEWAPI_ACCESS_TOKEN="fixture",
                    NEWAPI_USER_ID="1",
                    NEWAPI_CHANNEL_ID="1",
                    NEWAPI_TEST_MODEL="m/pic",
                    NEWAPI_ENABLE_SELF_USE="false",
                ),
                clear=True,
            )
        )
        ctx.enter_context(redirect_stdout(io.StringIO()))
        ctx.enter_context(redirect_stderr(io.StringIO()))
        publish = catalog.publish
        ctx.enter_context(patch.object(catalog, "publish", lambda doc: publish(doc, self.path)))
        ctx.enter_context(patch.object(sync, "SUMMARY_PATH", self.summary))
        ctx.enter_context(patch.object(sync, "BACKUP_OPTIONS_DIR", tmp))
        ctx.enter_context(patch.object(sync, "load_env_file"))
        ctx.enter_context(patch.object(sync, "docker_container_ip", return_value="fixture"))
        ctx.enter_context(patch.object(sync, "http_json", self.api))
        ctx.enter_context(
            patch.object(
                sync,
                "fetch_openrouter_catalog",
                lambda _: (self.chat, [dict(id=k) for k in self.images], self.images),
            )
        )
        ctx.enter_context(
            patch.object(cerebras.subprocess, "check_output", return_value="inactive")
        )
        ctx.enter_context(
            patch.object(catalog_guard, "scheduled_change", return_value=nullcontext())
        )
        ctx.enter_context(patch.object(catalog_guard, "_sql", self.routes))

    def routes(self, query):
        i = 1 if "c.id = 1 " in query else 2
        ch = self.channels[i]
        rows = [[g, m, True] for g in ch["group"].split(",") for m in ch["models"].split(",")]
        return json.dumps(rows[1:] if self.stale else rows)

    def api(self, url, method="GET", payload=None, **kwargs):
        if method == "PUT":
            self.writes.append(payload.get("key", "channel"))
            if url.endswith("/api/channel/"):
                self.channels[payload["id"]].update(payload)
                self.stale = self.fail_after_put
            else:
                self.assertTrue(url.endswith("/api/option/"))
                self.assertNotIn("value", payload)
                table = self.options[payload["key"]]
                if self.edit_on_put:
                    table[self.edit_on_put] = 2.5
                for mid, value in payload["verse_prices"].items():
                    if value is None:
                        table.pop(mid, None)
                    else:
                        table[mid] = value
            return dict(success=True)
        if url.endswith("/api/option/"):
            self.read_count += 1
            if self.read_count == self.edit_at:
                self.options["ModelRatio"]["cerebras-direct/old"] = 2.5
            data = [dict(key=k, value=json.dumps(v)) for k, v in self.options.items()]
            return dict(success=True, data=data, verse_prices=self.supported)
        elif url.endswith(("/api/channel/1", "/api/channel/2")):
            data = self.channels[int(url[-1])].copy()
        elif url.endswith("/api/channel/fetch_models/2"):
            data = ["cerebras-direct/" + m for m in self.cerebras]
        elif url.endswith("/cerebras/public/v1/models"):
            data = [
                dict(id=m, pricing=dict(prompt="0.0000025", completion="0.000005"))
                for m in self.cerebras
            ]
        elif "/audio/" in url:
            return dict(data=self.speech)
        elif "output_modalities=speech" in url:
            return dict(data=self.prices)
        else:
            self.fail(url)
        return dict(success=True, data=data)

    def run_sync(self):
        self.assertEqual(sync.main(), 0)
        return json.loads(self.summary.read_bytes())

    def test_openrouter_alias_keeps_its_prefix_and_prices(self):
        alias = "~m/chat-latest:free"
        self.chat.append(dict(id=alias, pricing=dict(prompt="0", completion="0")))
        self.chat.append(dict(id="~m/chat", pricing=dict(prompt="0.000004", completion="0.000008")))
        self.run_sync()
        self.assertIn(alias, self.channels[1]["models"].split(","))
        self.assertEqual(self.options["ModelRatio"][alias], 0)
        self.assertEqual(self.options["ModelRatio"]["~m/chat"], 2)
        self.assertEqual(self.options["ModelRatio"]["m/chat"], 1)
        self.assertFalse(self.run_sync()["changed"])

    def test_invalid_alias_rejected_before_writes(self):
        for mid in ["~", "~~m/chat", "m/~chat", "~cerebras-direct/m", "~m/" + "a" * 238]:
            with self.subTest(mid=mid):
                with patch.dict(self.chat[0], id=mid), self.assertRaises(ValueError):
                    self.run_sync()
                self.assertFalse(self.writes)

    def test_speech_only_repricing_and_timestamp(self):
        self.assertTrue(self.run_sync()["updated_speech_catalog"])
        with patch.object(catalog.time, "time", return_value=1):
            summary = self.run_sync()
        self.assertFalse(summary["changed"])
        self.assertFalse(summary["updated_speech_catalog"])
        self.prices[0]["pricing"]["prompt"] = "2"
        summary = self.run_sync()
        self.assertTrue(summary["updated_speech_catalog"])
        self.assertTrue(summary["changed"])
        self.assertFalse(self.writes)
        self.assertEqual(json.loads(self.path.read_bytes())["prices"]["data"], self.prices)

    def test_bad_image_skipped_then_valid_image_kept_on_pricing_error(self):
        prompt = dict(billable="input_text", unit="token", cost_usd="0.000004")
        fixed = dict(billable="output_image", unit="image", cost_usd="0.08")
        for items in [[prompt], [prompt, fixed]]:
            self.images["m/pic"] = items
            self.assertEqual(self.run_sync()["stats"]["skipped_image_pricing"], 1)
            self.assertNotIn("m/pic", self.channels[1]["models"])
            self.assertFalse(self.writes)
        self.images["m/pic"] = [fixed]
        self.run_sync()
        self.assertIn("m/pic", self.channels[1]["models"])
        self.images["m/pic"] = [prompt]
        self.assertFalse(self.run_sync()["changed"])
        self.assertEqual(self.options["ModelPrice"]["m/pic"], 0.08)
        self.assertNotIn("m/pic", self.options["ModelRatio"])

    def test_invalid_zero_and_missing_caches(self):
        self.options["CacheRatio"]["m/chat"] = 0.25
        self.options["CreateCacheRatio"]["m/chat"] = 1.5
        p = self.chat[0]["pricing"]
        p["prompt"] = "0.000004"
        for key in ("input_cache_read", "input_cache_write"):
            for bad in ("NaN", "-1", None, False, "", "1e-400", "1e-30", "0_0"):
                with patch.dict(p, {key: bad}):
                    self.assertEqual(self.run_sync()["stats"]["skipped_chat_invalid_cache"], 1)
                    self.assertFalse(self.writes)
        self.assertEqual(self.options["CacheRatio"]["m/chat"], 0.25)
        self.assertEqual(self.options["CreateCacheRatio"]["m/chat"], 1.5)
        with patch.dict(p, input_cache_read=0, input_cache_write="0"):
            self.run_sync()
            self.assertEqual(self.options["CacheRatio"]["m/chat"], 0)
            self.assertEqual(self.options["CreateCacheRatio"]["m/chat"], 0)
        self.run_sync()
        self.assertNotIn("m/chat", self.options["CacheRatio"])
        self.assertNotIn("m/chat", self.options["CreateCacheRatio"])
        self.assertEqual(self.options["ModelRatio"]["cerebras-direct/old"], 1.25)

    def test_malformed_cache_does_not_enable_unverified_model(self):
        self.chat.append(
            dict(id="m/new", pricing=dict(prompt=0, completion=0, input_cache_write=1))
        )
        self.run_sync()
        self.assertFalse(self.writes)
        self.assertNotIn("m/new", self.channels[1]["models"])
        self.assertNotIn("m/new", self.options["ModelRatio"])

    def test_foreign_edit_stops_first_or_subsequent_put(self):
        self.chat[0]["pricing"]["prompt"] = "0.000004"
        for at, writes in [(2, []), (3, ["ModelRatio"])]:
            self.read_count, self.edit_at = 0, at
            self.options["ModelRatio"]["cerebras-direct/old"] = 1.25
            with self.assertRaisesRegex(RuntimeError, "concurrent"):
                self.run_sync()
            self.assertEqual(self.writes, writes)
            self.assertEqual(self.options["ModelRatio"]["cerebras-direct/old"], 2.5)
            self.assertFalse(self.path.exists())

    def test_edit_during_put_survives_and_stops_activation(self):
        self.edit_on_put = "cerebras-direct/old"
        self.chat[0]["pricing"]["prompt"] = "0.000004"
        with self.assertRaisesRegex(RuntimeError, "concurrent"):
            self.run_sync()
        self.assertEqual(self.options["ModelRatio"][self.edit_on_put], 2.5)
        self.assertEqual(self.writes, ["ModelRatio"])
        self.assertFalse(self.path.exists())

    def test_cerebras_does_not_overwrite_openrouter_during_put(self):
        self.edit_on_put = "m/chat"
        self.cerebras.append("new")
        with self.assertRaisesRegex(RuntimeError, "readback"):
            cerebras.run(apply=True)
        self.assertEqual(self.options["CompletionRatio"][self.edit_on_put], 2.5)
        self.assertEqual(self.writes, ["CompletionRatio"])
        self.assertNotIn("cerebras-direct/new", self.channels[2]["models"])

    def test_old_gateway_never_receives_bulk_fallback(self):
        self.supported = False
        self.chat[0]["pricing"]["prompt"] = "0.000004"
        self.cerebras.append("new")
        for run in (self.run_sync, lambda: cerebras.run(apply=True)):
            with self.assertRaisesRegex(RuntimeError, "gateway lacks"):
                run()
        self.assertFalse(self.writes)

    def check_failed_activation(self, run):
        self.fail_after_put = True
        for _ in range(2):
            with self.assertRaisesRegex(RuntimeError, "routing readback"):
                run()
            self.assertEqual(self.writes.count("channel"), 1)
        self.stale = False
        run()
        self.assertEqual(self.writes.count("channel"), 1)

    def test_openrouter_does_not_report_stale_routes_as_success(self):
        self.channels[1]["models"] = "m/chat"
        self.check_failed_activation(self.run_sync)

    def test_cerebras_does_not_report_stale_routes_as_success(self):
        self.cerebras.append("new")
        self.check_failed_activation(lambda: cerebras.run(apply=True))
