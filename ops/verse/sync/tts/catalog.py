"""Read both OpenRouter catalogs via the internal egress. Never supply upstream URLs from response data."""

import hashlib, json, os, re, tempfile, time
from decimal import Decimal
from pathlib import Path

ID = re.compile(r"[a-zA-Z0-9._-]+/[a-zA-Z0-9._:-]+")
PRICE = re.compile(r"[0-9]+(?:\.[0-9]+)?(?:[eE][+-]?[0-9]{1,3})?")
DEST = Path("/opt/openrouter-gateway/tts/catalog/speech.json")


def index(rows):
    if (
        not isinstance(rows, list)
        or not rows
        or not all(isinstance(x, dict) and isinstance(x.get("id"), str) for x in rows)
    ):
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
    doc = dict(speech=sr, prices=pr, synced_at=int(time.time()))
    ids = validate(doc)
    if set(ids) & other:
        raise ValueError("collision with another modality")
    return doc, ids


def validate(doc):
    # Match the gateway's Go types, including every entry after the first speech match.
    def rows(source):
        data = index(source["data"])
        count = source.get("total_count", len(data))
        if type(count) is not int or count != len(data):
            raise ValueError("invalid speech count")
        return data

    speech, prices = rows(doc["speech"]), rows(doc["prices"])
    if len(speech) < 10 or speech.keys() != prices.keys():
        raise ValueError("incomplete or inconsistent speech catalogs")
    for mid, m in speech.items():
        outputs = m.get("output_modalities")
        if (
            not isinstance(outputs, list)
            or any(
                not isinstance(o, dict)
                or not isinstance(o.get("type"), str)
                or any(k != "type" and k.casefold() == "type" for k in o)
                for o in outputs
            )
            or not any(o["type"] == "speech" for o in outputs)
        ):
            raise ValueError("bad modality")
        if mid.startswith("cerebras-direct/"):
            raise ValueError("overlapping provider namespace")
        alias = prices[mid].get("canonical_slug")
        if alias is not None and alias != "":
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
    return list(speech)


def content(doc):
    return json.dumps({k: v for k, v in doc.items() if k != "synced_at"}, sort_keys=True)


def publish(doc, path=DEST):
    ids = validate(doc)
    b = json.dumps(doc, ensure_ascii=False, separators=(",", ":"), allow_nan=False).encode()
    changed = True
    if path.exists():
        try:
            old = json.loads(path.read_bytes())
            previous = len(index(old["speech"]["data"]))
            changed = content(old) != content(doc)
        except (ValueError, KeyError, TypeError):
            # A corrupt file must not prevent publishing a fully verified replacement.
            previous = 0
        if len(ids) < previous * 0.7:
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
    return hashlib.sha256(b).hexdigest(), changed
