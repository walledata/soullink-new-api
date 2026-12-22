#!/usr/bin/env python3
"""
Periodic sync of OpenRouter models (text/multimodal + dedicated image models)
and latest official OpenRouter pricing into local New API via official admin APIs.
"""
from __future__ import annotations

import concurrent.futures
import datetime
import fcntl
import re
import json
import math
from decimal import Decimal, InvalidOperation
import os
import subprocess
import sys
import urllib.error
import urllib.request

USD_RATIO_UNIT = 500.0  # New API: 1 ratio = $0.002/1K = $2/1M tokens => factor 500_000 per $/token
MIN_CHAT_MODELS = 100
MIN_IMAGE_MODELS = 10
SUMMARY_PATH = "/opt/openrouter-gateway/private/last-sync-summary.json"
BACKUP_OPTIONS_DIR = "/opt/openrouter-gateway/private/sync-backups"


def load_env_file(path: str) -> None:
    if not os.path.exists(path):
        raise RuntimeError(f"Missing env file: {path}")
    with open(path, "r", encoding="utf-8") as f:
        for raw in f:
            line = raw.strip()
            if not line or line.startswith("#") or "=" not in line:
                continue
            k, v = line.split("=", 1)
            os.environ[k.strip()] = v.strip()


def docker_container_ip(name: str) -> str:
    out = subprocess.check_output(
        [
            "docker",
            "inspect",
            "-f",
            "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",
            name,
        ],
        text=True,
    ).strip()
    if not out:
        raise RuntimeError(f"Could not resolve IP for container {name}")
    return out


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def checked_number(raw: str) -> float:
    # A rounded-to-zero prompt would silently change the speech billing rule.
    value = float(raw)
    if not math.isfinite(value) or Decimal(str(value)) != Decimal(raw):
        raise ValueError("non-finite or lossy JSON number")
    return value


def decode_json(body):
    return json.loads(body, parse_float=checked_number, parse_constant=checked_number)


def price_update(key, before, after, managed):
    # Missing overrides are explicit deletions. Never send a stale copy of other models.
    changes = {
        m: after.get(m) for m in before.keys() | after.keys() if before.get(m) != after.get(m)
    }
    if not changes or not changes.keys() <= set(managed):
        raise RuntimeError("unexpected edit outside managed models")
    return {"key": key, "verse_prices": changes}


def http_json(
    url: str,
    method: str = "GET",
    headers: dict | None = None,
    payload: dict | None = None,
    timeout: int = 30,
):
    data = None
    req_headers = {"Accept": "application/json"}
    if headers:
        req_headers.update(headers)
    if payload is not None:
        data = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        req_headers["Content-Type"] = "application/json"
    req = urllib.request.Request(url, data=data, headers=req_headers, method=method)
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect)
    with opener.open(req, timeout=timeout) as resp:
        body = resp.read().decode("utf-8")
        return decode_json(body)


def round_ratio(val: float) -> float:
    if val == 0:
        return 0.0
    result = round(float(val), 6)
    if not math.isfinite(result) or result <= 0:
        raise ValueError("invalid positive price")
    return result


def parse_float(v):
    if v is None or isinstance(v, bool) or (isinstance(v, str) and "_" in v):
        return None
    try:
        f = float(v)
        if not math.isfinite(f) or (f == 0 and Decimal(str(v)) != 0):
            return None
        return f
    except (TypeError, ValueError, InvalidOperation, OverflowError):
        return None


def relative_ratio(cost, prompt):
    result = cost / prompt
    if cost and not result:
        raise ValueError("price ratio underflow")
    return round_ratio(result)


def extract_image_only_pricing(pricing_items: list[dict]) -> tuple[str, dict]:
    """A single price per image or a complete, unambiguous set of token prices."""
    if not isinstance(pricing_items, list):
        return "skip", {}
    prices = {}
    for item in pricing_items:
        if not isinstance(item, dict):
            return "skip", {}
        name, unit = item.get("billable"), item.get("unit")
        cost = parse_float(item.get("cost_usd"))
        if (
            name not in ("input_text", "input_image", "output_image")
            or item.get("variant") not in (None, "")
            or cost is None
            or cost < 0
        ):
            return "skip", {}
        if name == "output_image" and unit == "image" and len(pricing_items) == 1:
            return "price", {"model_price": round_ratio(cost)}
        if unit != "token" or name in prices:
            return "skip", {}
        prices[name] = cost

    prompt, output = prices.get("input_text"), prices.get("output_image")
    if prompt is None or output is None:
        return "skip", {}
    if prompt == 0:
        if any(prices.values()):
            return "skip", {}
        return "token", {"model_ratio": 0.0}
    result = {
        "model_ratio": round_ratio(prompt * 1000.0 * USD_RATIO_UNIT),
        "completion_ratio": relative_ratio(output, prompt),
    }
    if "input_image" in prices:
        result["image_ratio"] = relative_ratio(prices["input_image"], prompt)
    return "token", result


def fetch_openrouter_catalog(caddy_base: str):
    chat_resp = http_json(f"{caddy_base}/api/v1/models", timeout=30)
    chat_models = chat_resp.get("data", [])
    if len(chat_models) < MIN_CHAT_MODELS:
        raise RuntimeError(
            f"OpenRouter /api/v1/models returned unexpectedly few models: {len(chat_models)}"
        )

    img_resp = http_json(f"{caddy_base}/api/v1/images/models", timeout=30)
    img_models = img_resp.get("data", [])
    if len(img_models) < MIN_IMAGE_MODELS:
        raise RuntimeError(
            f"OpenRouter /api/v1/images/models returned unexpectedly few models: {len(img_models)}"
        )

    chat_ids = {m["id"] for m in chat_models if isinstance(m, dict) and m.get("id")}
    img_only = [
        m for m in img_models if isinstance(m, dict) and m.get("id") and m["id"] not in chat_ids
    ]

    def fetch_ep(m):
        ep_path = m.get("endpoints")
        if not ep_path or not ep_path.startswith("/api/") or ".." in ep_path:
            return m["id"], []
        try:
            ep_data = http_json(f"{caddy_base}{ep_path}", timeout=20)
            eps = ep_data.get("endpoints", [])
            if eps:
                rates = eps[0].get("pricing")
                if rates and all(ep.get("pricing") == rates for ep in eps):
                    return m["id"], rates
        except Exception as e:
            print("[WARN] endpoint pricing unavailable", type(e).__name__, file=sys.stderr)
        return m["id"], []

    img_only_pricing = {}
    with concurrent.futures.ThreadPoolExecutor(max_workers=8) as ex:
        for mid, pricing in ex.map(fetch_ep, img_only):
            img_only_pricing[mid] = pricing

    return chat_models, img_models, img_only_pricing


def main() -> int:
    from catalog_guard import scheduled_change, verify_routes

    load_env_file("/opt/openrouter-gateway/private/newapi-sync.env")

    user_id = os.environ["NEWAPI_USER_ID"]
    access_token = os.environ["NEWAPI_ACCESS_TOKEN"]
    channel_id = int(os.environ.get("NEWAPI_CHANNEL_ID", "1"))
    test_model = os.environ.get("NEWAPI_TEST_MODEL", "openai/gpt-4o-mini").strip()
    enable_self_use = os.environ.get("NEWAPI_ENABLE_SELF_USE", "true").lower() == "true"

    newapi_base = f"http://{docker_container_ip('openrouter-gateway-new-api-1')}:3000"
    caddy_base = f"http://{docker_container_ip('openrouter-gateway-caddy-1')}:18443"
    api_headers = {
        "Authorization": f"Bearer {access_token}",
        "New-Api-User": str(user_id),
    }

    # 1. Fetch OpenRouter full catalog & image endpoint pricing
    chat_models, img_models, img_only_pricing = fetch_openrouter_catalog(caddy_base)

    # Preserve deterministic order: chat/multimodal models first, then image-only models
    def model_ids(rows):
        ids = []
        unique = set()
        for row in rows:
            mid = row["id"]
            if (
                not isinstance(mid, str)
                or len(mid) > 240
                or not re.fullmatch(r"~?[A-Za-z0-9._:+@/-]+", mid)
                or mid.removeprefix("~").startswith("cerebras-direct/")
                or mid in unique
            ):
                raise ValueError("invalid, duplicate or overlapping model ID")
            unique.add(mid)
            ids.append(mid)
        return ids

    merged_ids = model_ids(chat_models)
    chat_ids = set(merged_ids)
    image_only = [mid for mid in model_ids(img_models) if mid not in chat_ids]
    merged_ids.extend(image_only)
    seen = set(merged_ids)

    # OpenRouter speech tariffs are distinct from New API's estimated audio token rates.
    from tts import catalog as tts_catalog

    speech_doc, speech_ids = tts_catalog.read(http_json, caddy_base, seen)
    merged_ids.extend(speech_ids)
    # 2. Fetch existing New API channel & options
    ch_resp = http_json(f"{newapi_base}/api/channel/{channel_id}", headers=api_headers)
    if not ch_resp.get("success") or not ch_resp.get("data"):
        raise RuntimeError(f"Failed to read channel {channel_id}: {ch_resp.get('message')}")
    ch_data = ch_resp["data"]
    if (
        channel_id != 1
        or ch_data.get("type") != 20
        or ch_data.get("base_url") != "http://caddy:18443/api"
    ):
        raise RuntimeError(
            f"Channel {channel_id} type is {ch_data.get('type')}, expected 20 (OpenRouter)"
        )

    verify_routes(channel_id, ch_data)

    price_keys = (
        "ModelRatio",
        "CompletionRatio",
        "CacheRatio",
        "CreateCacheRatio",
        "ImageRatio",
        "ModelPrice",
    )
    self_use = "SelfUseModeEnabled"

    def options():
        resp = http_json(f"{newapi_base}/api/option/", headers=api_headers)
        if resp.get("success") is not True:
            raise RuntimeError("option readback failed")
        if resp.get("verse_prices") is not True:
            raise RuntimeError("gateway lacks scoped price updates")
        raw = {item["key"]: item["value"] for item in resp["data"]}
        values = {k: decode_json(raw[k]) for k in price_keys}
        for rates in values.values():
            if not isinstance(rates, dict) or not all(
                type(v) in (int, float) for v in rates.values()
            ):
                raise ValueError("invalid option map")
        if enable_self_use:
            values[self_use] = raw.get(self_use)
        return values, raw

    orig_dicts, opts_map = options()
    model_ratio = dict(orig_dicts["ModelRatio"])
    completion_ratio = dict(orig_dicts["CompletionRatio"])
    cache_ratio = dict(orig_dicts["CacheRatio"])
    create_cache_ratio = dict(orig_dicts["CreateCacheRatio"])
    image_ratio = dict(orig_dicts["ImageRatio"])
    model_price = dict(orig_dicts["ModelPrice"])

    stats = {
        "chat_models_total": len(chat_models),
        "image_models_total": len(img_models),
        "image_only_models_total": len(image_only),
        "merged_models_total": len(merged_ids),
        "priced_chat_ratio": 0,
        "priced_chat_free": 0,
        "skipped_chat_dynamic": 0,
        "skipped_chat_invalid_cache": 0,
        "priced_image_token": 0,
        "priced_image_fixed": 0,
        "skipped_image_pricing": 0,
    }

    unverified = set()
    # 3. Compute latest official pricing for /api/v1/models (overwrite OpenRouter entries)
    for m in chat_models:
        mid = m["id"]
        p = m.get("pricing") or {}
        prompt = parse_float(p.get("prompt"))
        completion = parse_float(p.get("completion"))

        if prompt is None or completion is None or prompt < 0 or completion < 0:
            unverified.add(mid)
            stats["skipped_chat_dynamic"] += 1
            continue

        try:
            caches = {}
            for key in ("input_cache_read", "input_cache_write"):
                if key in p:
                    price = parse_float(p[key])
                    if price is None or price < 0 or (price and not prompt):
                        raise ValueError("invalid cache price")
                    caches[key] = relative_ratio(price, prompt) if price else 0.0
        except (ValueError, OverflowError):
            # Keep the old base price and its ratios together.
            unverified.add(mid)
            stats["skipped_chat_invalid_cache"] += 1
            print("[WARN] invalid cache pricing, skipped", mid, file=sys.stderr)
            continue

        if prompt == 0 and completion > 0:
            unverified.add(mid)
            stats["skipped_chat_dynamic"] += 1
            continue

        model_price.pop(mid, None)
        model_ratio[mid] = round_ratio(prompt * 1000.0 * USD_RATIO_UNIT)
        if prompt:
            completion_ratio[mid] = relative_ratio(completion, prompt)
            stats["priced_chat_ratio"] += 1
        else:
            completion_ratio.pop(mid, None)
            stats["priced_chat_free"] += 1
        for key, ratios in (
            ("input_cache_read", cache_ratio),
            ("input_cache_write", create_cache_ratio),
        ):
            if key in caches:
                ratios[mid] = caches[key]
            else:
                ratios.pop(mid, None)

    # 4. Compute latest official pricing for image-only models
    for mid in image_only:
        try:
            mode, vals = extract_image_only_pricing(img_only_pricing.get(mid, []))
        except (ValueError, OverflowError):
            mode, vals = "skip", {}
        if mode == "token":
            model_price.pop(mid, None)
            model_ratio[mid] = vals["model_ratio"]
            completion_ratio.pop(mid, None)
            image_ratio.pop(mid, None)
            if "completion_ratio" in vals:
                completion_ratio[mid] = vals["completion_ratio"]
            if "image_ratio" in vals:
                image_ratio[mid] = vals["image_ratio"]
            stats["priced_image_token"] += 1
        elif mode == "price":
            model_price[mid] = vals["model_price"]
            model_ratio.pop(mid, None)
            completion_ratio.pop(mid, None)
            image_ratio.pop(mid, None)
            stats["priced_image_fixed"] += 1
        else:
            unverified.add(mid)
            stats["skipped_image_pricing"] += 1
            print("[WARN] incomplete or ambiguous image pricing, skipped", mid, file=sys.stderr)

    # 5. Semantic diff-before-write for options (skip unchanged keys)
    new_dicts = {
        "ModelRatio": model_ratio,
        "CompletionRatio": completion_ratio,
        "CacheRatio": cache_ratio,
        "CreateCacheRatio": create_cache_ratio,
        "ImageRatio": image_ratio,
        "ModelPrice": model_price,
    }
    # Newly listed dynamic or unpriced models must not become usable.
    if unverified:
        existing = set(ch_data["models"].split(","))
        merged_ids = [mid for mid in merged_ids if mid in existing or mid not in unverified]
        stats["merged_models_total"] = len(merged_ids)
    if enable_self_use:
        new_dicts[self_use] = "true"
    updated_options = [key for key, val in new_dicts.items() if val != orig_dicts[key]]
    expected = dict(orig_dicts)

    def check_options():
        actual, _ = options()
        if actual != expected:
            raise RuntimeError("price readback mismatch or concurrent edit")
        return actual

    if updated_options:
        os.makedirs(BACKUP_OPTIONS_DIR, exist_ok=True)
        snap_path = os.path.join(BACKUP_OPTIONS_DIR, "options-before-last-sync.json")
        with open(snap_path, "w", encoding="utf-8") as f:
            json.dump(
                {k: opts_map.get(k) for k in (*price_keys, self_use)},
                f,
                ensure_ascii=False,
                indent=2,
            )
        os.chmod(snap_path, 0o600)

        managed = seen - unverified
        for key in updated_options:
            live = check_options()[key]
            desired = new_dicts[key]
            if key == self_use:
                payload = {"key": key, "value": desired}
            else:
                payload = price_update(key, live, desired, managed)
            resp = http_json(
                f"{newapi_base}/api/option/",
                method="PUT",
                headers=api_headers,
                payload=payload,
                timeout=30,
            )
            if resp.get("success") is not True:
                raise RuntimeError(f"Failed updating option {key}")
            expected[key] = desired

    check_options()
    speech_digest, speech_changed = tts_catalog.publish(speech_doc)
    stats.update(speech_models_total=len(speech_ids), speech_catalog_sha256=speech_digest)
    # 6. Diff-before-write for channel 1 (models, test_model, settings)
    orig_settings = {}
    raw_settings = ch_data.get("settings") or ""
    if raw_settings:
        try:
            parsed = json.loads(raw_settings)
            if isinstance(parsed, dict):
                orig_settings = parsed
        except Exception:
            raise ValueError("invalid channel settings")

    new_settings = dict(orig_settings)
    new_settings["upstream_model_update_check_enabled"] = False
    new_settings["upstream_model_update_auto_sync_enabled"] = False
    new_settings.pop("upstream_model_update_last_detected_models", None)
    new_settings.pop("upstream_model_update_last_removed_models", None)
    new_settings.pop("upstream_model_update_last_check_time", None)

    new_models_str = ",".join(merged_ids)
    orig_models_str = (ch_data.get("models") or "").strip()
    desired_test_model = (
        test_model
        if (test_model and test_model in merged_ids)
        else (ch_data.get("test_model") or "")
    )
    orig_test_model = (ch_data.get("test_model") or "").strip()

    channel_changed = (
        orig_models_str != new_models_str
        or orig_test_model != desired_test_model
        or orig_settings != new_settings
    )

    if channel_changed:
        channel_patch = {
            "id": channel_id,
            "models": new_models_str,
            "settings": json.dumps(new_settings, ensure_ascii=False, separators=(",", ":")),
        }
        if desired_test_model:
            channel_patch["test_model"] = desired_test_model

        with scheduled_change(1, ch_data["models"], new_models_str):
            ch_put = http_json(
                f"{newapi_base}/api/channel/",
                method="PUT",
                headers=api_headers,
                payload=channel_patch,
                timeout=30,
            )
            if not ch_put.get("success"):
                raise RuntimeError(f"Failed updating channel {channel_id}: {ch_put.get('message')}")

    readback = http_json(f"{newapi_base}/api/channel/{channel_id}", headers=api_headers)
    after = readback.get("data") or {}
    if (
        readback.get("success") is not True
        or after.get("models") != new_models_str
        or after.get("base_url") != ch_data["base_url"]
        or after.get("type") != ch_data["type"]
        or (desired_test_model and after.get("test_model") != desired_test_model)
        or json.loads(after.get("settings") or "{}") != new_settings
    ):
        raise RuntimeError("catalog activation verification failed")
    verify_routes(channel_id, after)
    if channel_changed:
        check_options()
    summary = {
        "synced_at": datetime.datetime.now().astimezone().isoformat(),
        "channel_id": channel_id,
        "changed": bool(updated_options or channel_changed or speech_changed),
        "updated_speech_catalog": speech_changed,
        "updated_options": updated_options,
        "updated_channel": channel_changed,
        "test_model": desired_test_model,
        "self_use_mode_enabled": enable_self_use,
        "stats": stats,
        "sample_prices": {
            "openai/gpt-image-2.6-sunburst": {
                "ModelRatio": model_ratio.get("openai/gpt-image-2.6-sunburst"),
                "CompletionRatio": completion_ratio.get("openai/gpt-image-2.6-sunburst"),
                "ImageRatio": image_ratio.get("openai/gpt-image-2.6-sunburst"),
                "ModelPrice": model_price.get("openai/gpt-image-2.6-sunburst"),
            },
            "google/gemini-nano-banana-3": {
                "ModelRatio": model_ratio.get("google/gemini-nano-banana-3"),
                "CompletionRatio": completion_ratio.get("google/gemini-nano-banana-3"),
            },
            "bytedance-seed/seedream-5-5": {
                "ModelPrice": model_price.get("bytedance-seed/seedream-5-5"),
            },
            "recraft/recraft-v2": {
                "ModelPrice": model_price.get("recraft/recraft-v2"),
            },
        },
    }
    with open(SUMMARY_PATH, "w", encoding="utf-8") as f:
        json.dump(summary, f, ensure_ascii=False, indent=2)
    os.chmod(SUMMARY_PATH, 0o600)
    print(json.dumps(summary, ensure_ascii=False, indent=2))
    return 0


if __name__ == "__main__":
    try:
        directory = os.open("/opt/openrouter-gateway", os.O_RDONLY)
        fcntl.flock(directory, fcntl.LOCK_EX | fcntl.LOCK_NB)
        sys.exit(main())
    except Exception as exc:
        print(f"[ERROR] OpenRouter->NewAPI sync failed: {type(exc).__name__}", file=sys.stderr)
        sys.exit(1)
