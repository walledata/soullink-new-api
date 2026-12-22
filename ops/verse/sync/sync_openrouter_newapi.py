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
        return json.loads(body)


def round_ratio(val: float) -> float:
    if val == 0:
        return 0.0
    result = round(float(val), 6)
    if not math.isfinite(result) or result <= 0:
        raise ValueError("invalid positive price")
    return result


def parse_float(v):
    if v is None or v == "" or isinstance(v, bool):
        return None
    try:
        f = float(v)
        if not math.isfinite(f) or (f == 0 and Decimal(str(v)) != 0):
            return None
        return f
    except (TypeError, ValueError, InvalidOperation, OverflowError):
        return None


def pick_image_unit_price(pricing_items: list[dict]) -> float | None:
    """
    Pick official per-image USD price for unit in ('image', 'megapixel', 'request').
    Prefer billable='output_image' with no variant (base default tier);
    if all items carry variants, prefer standard/1k/default tier, otherwise conservative median.
    """
    out_items = [
        p
        for p in pricing_items
        if p.get("billable") == "output_image"
        and p.get("unit") in ("image", "megapixel", "request")
        and parse_float(p.get("cost_usd")) is not None
        and parse_float(p.get("cost_usd")) >= 0
    ]
    if not out_items:
        return None

    # Prefer explicit image unit over megapixel if both exist without variant
    no_variant = [p for p in out_items if not p.get("variant")]
    if no_variant:
        img_unit = [p for p in no_variant if p.get("unit") == "image"]
        chosen = img_unit[0] if img_unit else no_variant[0]
        return round_ratio(float(chosen["cost_usd"]))

    # All variants named: prefer standard / default / 1k tier (avoiding ultra/4k)
    preferred_tokens = ("default", "standard", "medium", "high_1k", "1k", "low_1k")
    for tok in preferred_tokens:
        for p in out_items:
            v = str(p.get("variant", "")).lower()
            if v == tok or tok in v:
                return round_ratio(float(p["cost_usd"]))

    costs = sorted(float(p["cost_usd"]) for p in out_items)
    return round_ratio(costs[len(costs) // 2])


def extract_image_only_pricing(pricing_items: list[dict]) -> tuple[str, dict]:
    """
    Returns ('token', {'model_ratio': ..., 'completion_ratio': ..., 'image_ratio': ...})
    or ('price', {'model_price': ...})
    or ('skip', {})
    """
    relevant = {"input_text", "input_image", "output_image"}
    for item in pricing_items:
        if item.get("billable") in relevant and not item.get("variant"):
            price = parse_float(item.get("cost_usd"))
            if price is None or price < 0:
                return "skip", {}
    token_prices = {}
    for p in pricing_items:
        if p.get("unit") == "token" and not p.get("variant"):
            cost = parse_float(p.get("cost_usd"))
            if cost is not None and cost >= 0:
                token_prices[p.get("billable")] = cost

    if token_prices:
        input_text = token_prices.get("input_text")
        input_image = token_prices.get("input_image")
        output_image = token_prices.get("output_image")

        if input_text is not None and input_text > 0:
            res = {"model_ratio": round_ratio(input_text * 1000.0 * USD_RATIO_UNIT)}
            if output_image is not None and output_image >= 0:
                res["completion_ratio"] = round_ratio(output_image / input_text)
            if input_image is not None and input_image >= 0:
                res["image_ratio"] = round_ratio(input_image / input_text)
            return "token", res
        elif output_image is not None and output_image > 0:
            return "token", {
                "model_ratio": round_ratio(output_image * 1000.0 * USD_RATIO_UNIT),
                "completion_ratio": 1.0,
                "image_ratio": 1.0,
            }
        elif input_text == 0 and output_image == 0 and input_image in (None, 0):
            return "token", {"model_ratio": 0.0}

    per_img = pick_image_unit_price(pricing_items)
    if per_img is not None:
        return "price", {"model_price": per_img}

    return "skip", {}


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
            if eps and isinstance(eps[0], dict):
                return m["id"], eps[0].get("pricing", []) or []
        except Exception as e:
            print("[WARN] endpoint pricing unavailable", type(e).__name__, file=sys.stderr)
        return m["id"], []

    img_only_pricing = {}
    with concurrent.futures.ThreadPoolExecutor(max_workers=8) as ex:
        for mid, pricing in ex.map(fetch_ep, img_only):
            img_only_pricing[mid] = pricing

    return chat_models, img_models, img_only_pricing


def main() -> int:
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
    merged_ids = []
    seen = set()
    for m in chat_models:
        mid = m.get("id", "").strip()
        if not re.fullmatch(r"[A-Za-z0-9._:+@/-]{1,240}", mid) or mid.startswith(
            "cerebras-direct/"
        ):
            raise ValueError("invalid or overlapping model ID")
        if mid not in seen:
            seen.add(mid)
            merged_ids.append(mid)
    for m in img_models:
        mid = m.get("id", "").strip()
        if not re.fullmatch(r"[A-Za-z0-9._:+@/-]{1,240}", mid) or mid.startswith(
            "cerebras-direct/"
        ):
            raise ValueError("invalid or overlapping model ID")
        if mid not in seen:
            seen.add(mid)
            merged_ids.append(mid)

    # OpenRouter speech tariffs are distinct from New API's estimated audio token rates.
    from tts import catalog as tts_catalog

    speech_doc, speech_ids = tts_catalog.read(http_json, caddy_base, seen)
    merged_ids.extend(speech_ids)
    seen.update(speech_ids)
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

    opt_resp = http_json(f"{newapi_base}/api/option/", headers=api_headers)
    if not opt_resp.get("success"):
        raise RuntimeError(f"Failed to read options: {opt_resp.get('message')}")
    opts_map = {item["key"]: item["value"] for item in opt_resp.get("data", [])}

    def load_ratio_dict(key: str) -> dict:
        obj = json.loads(opts_map[key])
        if not isinstance(obj, dict):
            raise ValueError("invalid option map")
        return obj

    orig_dicts = {
        "ModelRatio": load_ratio_dict("ModelRatio"),
        "CompletionRatio": load_ratio_dict("CompletionRatio"),
        "CacheRatio": load_ratio_dict("CacheRatio"),
        "CreateCacheRatio": load_ratio_dict("CreateCacheRatio"),
        "ImageRatio": load_ratio_dict("ImageRatio"),
        "ModelPrice": load_ratio_dict("ModelPrice"),
    }

    model_ratio = dict(orig_dicts["ModelRatio"])
    completion_ratio = dict(orig_dicts["CompletionRatio"])
    cache_ratio = dict(orig_dicts["CacheRatio"])
    create_cache_ratio = dict(orig_dicts["CreateCacheRatio"])
    image_ratio = dict(orig_dicts["ImageRatio"])
    model_price = dict(orig_dicts["ModelPrice"])

    stats = {
        "chat_models_total": len(chat_models),
        "image_models_total": len(img_models),
        "image_only_models_total": len(img_only_pricing),
        "merged_models_total": len(merged_ids),
        "priced_chat_ratio": 0,
        "priced_chat_free": 0,
        "skipped_chat_dynamic": 0,
        "priced_image_token": 0,
        "priced_image_fixed": 0,
        "skipped_image_pricing": 0,
    }

    unverified = set()
    # 3. Compute latest official pricing for /api/v1/models (overwrite OpenRouter entries)
    for m in chat_models:
        mid = m.get("id", "").strip()
        if not mid:
            continue
        p = m.get("pricing") or {}
        prompt = parse_float(p.get("prompt"))
        completion = parse_float(p.get("completion"))

        if prompt is None or completion is None:
            unverified.add(mid)
            stats["skipped_chat_dynamic"] += 1
            continue

        if prompt < 0 or completion < 0:
            unverified.add(mid)
            stats["skipped_chat_dynamic"] += 1
            continue

        if prompt == 0 and completion == 0:
            model_price.pop(mid, None)
            model_ratio[mid] = 0.0
            completion_ratio.pop(mid, None)
            cache_ratio.pop(mid, None)
            create_cache_ratio.pop(mid, None)
            stats["priced_chat_free"] += 1
            continue

        if prompt <= 0:
            unverified.add(mid)
            stats["skipped_chat_dynamic"] += 1
            continue

        model_price.pop(mid, None)
        model_ratio[mid] = round_ratio(prompt * 1000.0 * USD_RATIO_UNIT)
        completion_ratio[mid] = round_ratio(completion / prompt)

        cache_read = parse_float(p.get("input_cache_read"))
        if cache_read is not None and cache_read >= 0:
            cache_ratio[mid] = round_ratio(cache_read / prompt)
        else:
            cache_ratio.pop(mid, None)

        cache_write = parse_float(p.get("input_cache_write"))
        if cache_write is not None and cache_write > 0:
            create_cache_ratio[mid] = round_ratio(cache_write / prompt)
        else:
            create_cache_ratio.pop(mid, None)

        stats["priced_chat_ratio"] += 1

    # 4. Compute latest official pricing for image-only models
    for mid, pricing_items in img_only_pricing.items():
        mode, vals = extract_image_only_pricing(pricing_items)
        if mode == "token":
            model_price.pop(mid, None)
            model_ratio[mid] = vals["model_ratio"]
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
    option_updates = []
    for key, new_d in new_dicts.items():
        if new_d != orig_dicts[key]:
            option_updates.append(
                (key, json.dumps(new_d, ensure_ascii=False, separators=(",", ":")))
            )
    if enable_self_use and opts_map.get("SelfUseModeEnabled") != "true":
        option_updates.append(("SelfUseModeEnabled", "true"))

    if option_updates:
        os.makedirs(BACKUP_OPTIONS_DIR, exist_ok=True)
        snapshot_keys = (
            "ModelRatio",
            "CompletionRatio",
            "CacheRatio",
            "CreateCacheRatio",
            "ImageRatio",
            "ModelPrice",
            "SelfUseModeEnabled",
        )
        snap_path = os.path.join(BACKUP_OPTIONS_DIR, "options-before-last-sync.json")
        with open(snap_path, "w", encoding="utf-8") as f:
            json.dump({k: opts_map.get(k) for k in snapshot_keys}, f, ensure_ascii=False, indent=2)
        os.chmod(snap_path, 0o600)

        for key, val in option_updates:
            resp = http_json(
                f"{newapi_base}/api/option/",
                method="PUT",
                headers=api_headers,
                payload={"key": key, "value": val},
                timeout=30,
            )
            if not resp.get("success"):
                raise RuntimeError(f"Failed updating option {key}: {resp.get('message')}")

    verification = http_json(f"{newapi_base}/api/option/", headers=api_headers)
    if verification.get("success") is not True:
        raise RuntimeError("option readback failed")
    actual = {item["key"]: item["value"] for item in verification["data"]}
    if any(json.loads(actual[k]) != v for k, v in new_dicts.items()):
        raise RuntimeError("price readback mismatch")
    speech_digest = tts_catalog.publish(speech_doc)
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
        test_model if (test_model and test_model in seen) else (ch_data.get("test_model") or "")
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

        from catalog_guard import scheduled_change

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
        or json.loads(after.get("settings") or "{}") != new_settings
    ):
        raise RuntimeError("catalog activation verification failed")
    updated_options = [k for k, _ in option_updates]
    summary = {
        "synced_at": datetime.datetime.now().astimezone().isoformat(),
        "channel_id": channel_id,
        "changed": bool(updated_options or channel_changed),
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
