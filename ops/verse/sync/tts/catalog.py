"""Read both OpenRouter catalogs via the internal egress. Never supply upstream URLs from response data."""

import hashlib, json, os, re, tempfile, time
from decimal import Decimal
from pathlib import Path

ID = re.compile(r"[a-zA-Z0-9._-]+/[a-zA-Z0-9._:-]+")
PRICE = re.compile(r"[0-9]+(?:\.[0-9]+)?(?:[eE][+-]?[0-9]{1,3})?")
DEST = Path("/opt/openrouter-gateway/tts/catalog/speech.json")


def index(rows):
    if not isinstance(rows, list) or not rows:
        raise ValueError("missing speech data")
    items = {x["id"]: x for x in rows}
    if len(items) != len(rows) or any(
        not ID.fullmatch(i) or ".." in i or i.startswith("./") or i.endswith("/.") or len(i) > 128
        for i in items
    ):
        raise ValueError("invalid speech catalog")
    return items


def read(fetch, base, other):
    sr = fetch(base + "/api/v1/audio/speech/models", timeout=25)
    pr = fetch(base + "/api/v1/models?output_modalities=speech", timeout=25)
    speech = index(sr["data"])
    prices = index(pr["data"])
    if (
        len(speech) < 10
        or sr.get("total_count", len(speech)) != len(speech)
        or pr.get("total_count", len(prices)) != len(prices)
        or set(speech) != set(prices)
    ):
        raise ValueError("incomplete or inconsistent speech catalogs")
    if set(speech) & other:
        raise ValueError("collision with another modality")
    for mid, m in speech.items():
        if not any(o.get("type") == "speech" for o in m["output_modalities"]):
            raise ValueError("bad modality")
        if mid.startswith("cerebras-direct/"):
            raise ValueError("overlapping provider namespace")
        alias = prices[mid].get("canonical_slug")
        if alias:
            index([{"id": alias}])
        if prices[mid].get("links") is not None and not isinstance(prices[mid]["links"], dict):
            raise ValueError("invalid links")
        p = prices[mid]["pricing"]
        for key in ["prompt", "completion"]:
            raw = str(p[key])
            if len(json.dumps(p[key])) > 128 or not PRICE.fullmatch(raw):
                raise ValueError("invalid speech price")
            v = Decimal(raw)
            if not v.is_finite() or v < 0:
                raise ValueError("invalid speech price")
    return dict(speech=sr, prices=pr, synced_at=int(time.time())), list(speech)


def publish(doc, path=DEST):
    b = json.dumps(doc, ensure_ascii=False, separators=(",", ":")).encode()
    if path.exists():
        try:
            previous = len(index(json.loads(path.read_bytes())["speech"]["data"]))
        except (ValueError, KeyError, TypeError):
            # A corrupt file must not prevent publishing a fully verified replacement.
            previous = 0
        if len(doc["speech"]["data"]) < previous * 0.7:
            raise ValueError("unusual speech catalog removal")
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as f:
        try:
            f.write(b)
            f.flush()
            os.fsync(f.fileno())
            os.fchmod(f.fileno(), 0o644)
            os.replace(f.name, path)
        finally:
            Path(f.name).unlink(missing_ok=True)
    if path.read_bytes() != b:
        raise IOError("catalog verification failed")
    return hashlib.sha256(b).hexdigest()
