"""Sync prices and append verified models to the existing Cerebras channel."""

import math
import fcntl
import json
import os
import re
import subprocess
import sys
import time
from decimal import Decimal, DecimalException

PREFIX = "cerebras-direct/"
FIELDS = ("CompletionRatio", "CacheRatio", "ModelRatio")
NAMES = re.compile(r"[A-Za-z0-9._:+@/-]{1,240}")


def check(ok, reason):
    if not ok:
        raise RuntimeError(reason)


def valid(name):
    return (
        isinstance(name, str)
        and NAMES.fullmatch(name)
        and name.startswith(PREFIX)
        and not name[len(PREFIX) :].startswith(PREFIX)
        and all(x not in ("", ".", "..") for x in name.split("/"))
    )


def ratio(value):
    val = round(value, 8)
    if not val.is_finite() or val < 0 or (value and not val):
        raise ValueError
    number = float(val)
    if not math.isfinite(number):
        raise ValueError
    return number


def derive(ids, public, fixed):
    check(
        isinstance(ids, list) and ids and all(valid(i) for i in ids) and len(ids) == len(set(ids)),
        "invalid saved-channel catalog",
    )
    check(isinstance(public, list) and public, "empty public catalog")
    raw = {}
    for row in public:
        key = PREFIX + row["id"]
        check(key not in raw, "ambiguous provider prices")
        raw[key] = row
    updates, skipped = {}, []
    for key in sorted(ids):
        row = raw.get(key) or {}
        price = row.get("pricing")
        if not isinstance(price, dict) or key in fixed or row.get("deprecated"):
            skipped.append(key)
            continue
        try:
            p, c = (Decimal(str(price[k])) for k in ("prompt", "completion"))
            # Cerebras charges normal input prices for cache hits unless a distinct price is published.
            cache = Decimal(str(price.get("input_cache_read", p)))
            if any(not x.is_finite() for x in (p, c, cache)) or p <= 0 or c <= 0 or cache < 0:
                raise ValueError
            updates[key] = dict(
                ModelRatio=ratio(p * 500000),
                CompletionRatio=ratio(c / p),
                CacheRatio=ratio(cache / p),
            )
        except (KeyError, ValueError, DecimalException, OverflowError):
            skipped.append(key)
    return updates, skipped


def run(apply=False):
    from catalog_guard import scheduled_change, verify_routes
    import sync_openrouter_newapi as n

    n.load_env_file("private/cerebras-sync.env")
    api = "http://" + n.docker_container_ip("openrouter-gateway-new-api-1") + ":3000"
    caddy = "http://" + n.docker_container_ip("openrouter-gateway-caddy-1") + ":18443"
    headers = {
        "New-Api-User": os.environ["NEWAPI_USER_ID"],
        "Authorization": "Bearer " + os.environ["NEWAPI_ACCESS_TOKEN"],
    }

    def call(path, payload=None):
        data = n.http_json(
            api + path,
            method="GET" if payload is None else "PUT",
            headers=headers,
            payload=payload,
            timeout=30,
        )
        check(data.get("success") is True, "admin API rejected operation")
        if apply and payload is None and path == "/api/option/":
            check(data.get("verse_prices") is True, "gateway lacks scoped price updates")
        return data.get("data")

    def options():
        values = {
            x["key"]: n.decode_json(x["value"])
            for x in call("/api/option/")
            if x["key"] in (*FIELDS, "ModelPrice")
        }
        check(
            all(isinstance(values.get(k), dict) for k in (*FIELDS, "ModelPrice")),
            "missing option map",
        )
        return values

    def guard():
        state = subprocess.check_output(
            ["systemctl", "show", "openrouter-newapi-sync.service", "-p", "ActiveState", "--value"],
            text=True,
        ).strip()
        check(state in ("inactive", "failed"), "another price sync is active")

    def routes(verify=False):
        channels = [call("/api/channel/" + str(i)) for i in (1, 2)]
        check(
            channels[1]["type"] == 1
            and channels[1]["base_url"] == "http://caddy:18443/cerebras"
            and channels[1]["name"] == "cerebras-47",
            "unexpected channel",
        )
        check(
            not any(x.startswith(PREFIX) for x in channels[0]["models"].split(",")),
            "overlapping provider namespace",
        )
        if verify:
            verify_routes(2, channels[1])
        return [c["models"] for c in channels]

    def catalog():
        ids = call("/api/channel/fetch_models/2")
        public = n.http_json(caddy + "/cerebras/public/v1/models", timeout=25)["data"]
        return ids, public

    original = routes(verify=apply)
    existing = original[1].split(",") if original[1] else []
    check(
        all(valid(m) for m in existing) and len(set(existing)) == len(existing),
        "invalid channel membership",
    )
    ids, public = catalog()
    guard()
    expected = options()
    updates, skipped = derive(ids, public, expected["ModelPrice"])
    changed = []
    for k in FIELDS:
        new = dict(expected[k])
        for model, values in updates.items():
            new[model] = values[k]
        if new == expected[k]:
            continue
        changed.append(k)
        if apply:
            guard()
            check(
                routes() == original and options() == expected,
                "concurrent changes; refresh required",
            )
            call("/api/option/", n.price_update(k, expected[k], new, updates))
            expected[k] = new
            check(options() == expected, "price readback mismatch")
    check(routes() == original, "channel models changed during sync")
    # An incomplete catalog or price feed must never remove existing routes.
    additions = sorted(set(updates).difference(existing))
    final = existing
    if apply and additions:
        # The previous writes are not an atomic transaction. Never enable until
        # fresh API reads confirm both the catalog and all effective prices.
        fresh_ids, fresh_public = catalog()
        fresh = options()
        check(fresh == expected, "price readback changed before activation")
        fresh_rates, _ = derive(fresh_ids, fresh_public, fresh["ModelPrice"])
        for model in additions:
            check(fresh_rates.get(model) == updates[model], "provider price or listing changed")
            for key in FIELDS:
                v = fresh[key].get(model)
                check(type(v) in (int, float) and v == updates[model][key], "price not verified")
        guard()
        check(routes() == original and options() == fresh, "concurrent edit before activation")
        final = existing + additions
        target = ",".join(final)
        with scheduled_change(2, original[1], target):
            call("/api/channel/", {"id": 2, "models": target})
    if apply:
        check(
            routes(verify=True) == [original[0], ",".join(final)],
            "channel membership readback mismatch",
        )
        check(options() == expected, "price change after activation")
    return dict(
        time=time.time(),
        apply=apply,
        ratios=updates,
        skipped=skipped,
        changed=changed,
        registered=final,
        listed=sorted(ids),
        planned=additions,
        enabled=additions if apply else [],
        retained=sorted(set(existing).difference(updates)),
    )


if __name__ == "__main__":
    try:
        check(sys.argv[1:] in ([], ["--apply"]), "unexpected argument")
        directory = os.open("/opt/openrouter-gateway", os.O_RDONLY)
        fcntl.flock(directory, fcntl.LOCK_EX | fcntl.LOCK_NB)
        result = run("--apply" in sys.argv)
        print(json.dumps(result, sort_keys=True), flush=True)
        # Missing prices are a per-model skip, not a failure of other models.
    except Exception as exc:
        print(
            "Cerebras sync failed:",
            type(exc).__name__,
            str(exc) if type(exc) is RuntimeError and len(str(exc)) < 55 else "",
            file=sys.stderr,
        )
        sys.exit(1)
