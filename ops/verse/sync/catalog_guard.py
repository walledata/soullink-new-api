"""Allow one exact catalog transition for the duration of the sync's New API PUT."""

import base64
import json
import subprocess
import uuid
from contextlib import contextmanager


def _sql(stmt):
    cmd = [
        "docker",
        "exec",
        "-i",
        "openrouter-gateway-postgres-1",
        "sh",
        "-c",
        'exec psql -XqAt -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"',
    ]
    p = subprocess.run(
        cmd,
        input="SET lock_timeout='2s'; SET statement_timeout='5s';\n" + stmt,
        timeout=12,
        capture_output=True,
        text=True,
    )
    if p.returncode:
        raise RuntimeError("catalog permission check failed in postgres")
    return p.stdout.strip()


def _value(s):
    encoded = base64.b64encode(s.encode("utf-8")).decode("ascii")
    return "convert_from(decode('%s','base64'),'UTF8')" % encoded


def verify_routes(i, channel):
    # Channel.Update commits the model list before UpdateAbilities. Compare both
    # tables in one snapshot, including on the next run when no PUT is planned.
    models, groups, status = channel["models"], channel["group"], channel["status"]
    if (
        type(i) is not int
        or i not in (1, 2)
        or type(status) is not int
        or not models
        or not groups
        or "" in groups.split(",")
    ):
        raise ValueError("invalid channel readback")
    result = _sql(
        f"""
        SELECT json_agg(json_build_array(a."group", a.model, a.enabled))
          FROM public.channels c JOIN public.abilities a ON a.channel_id = c.id
         WHERE c.id = {i} AND c.models = {_value(models)}
           AND c."group" = {_value(groups)} AND c.status = {status};
    """
    )
    rows = json.loads(result) if result else []
    expected = {
        (g, m, status == 1) for g in groups.split(",") for m in models.strip(",").split(",")
    }
    if len(rows) != len(expected) or {tuple(row) for row in rows} != expected:
        raise RuntimeError(f"channel {i} routing readback mismatch")


def _issue(i, old, new, request):
    return f"""
    INSERT INTO verse_catalog.approval AS pending
        (channel_id, request_id, previous_models, next_models, valid_until)
    SELECT id, '{request}'::uuid, models, {_value(new)}, clock_timestamp()+interval '45 seconds'
      FROM public.channels
     WHERE id={i} AND models={_value(old)}
       AND EXISTS (SELECT 1 FROM pg_trigger
                    WHERE tgrelid='public.channels'::regclass AND tgname='verse_guard_models'
                      AND tgfoid='verse_catalog.guard_models()'::regprocedure AND tgenabled IN ('O','A'))
    ON CONFLICT(channel_id) DO UPDATE SET
       request_id=excluded.request_id, previous_models=excluded.previous_models,
       next_models=excluded.next_models, valid_until=excluded.valid_until
    WHERE pending.valid_until <= clock_timestamp()
    RETURNING channel_id;
    """


@contextmanager
def scheduled_change(i, old, new):
    if type(i) is not int or i not in (1, 2) or not old or not new:
        raise ValueError("unexpected channel or empty catalog")
    if old == new:
        yield
        return
    request = uuid.uuid4()
    if _sql(_issue(i, old, new, request)) != str(i):
        raise RuntimeError("stale catalog, disabled guard, or concurrent sync")
    try:
        yield
    finally:
        # The trigger consumes the permission in the same transaction as the update.
        unused = _sql(
            f"DELETE FROM verse_catalog.approval WHERE channel_id={i} AND request_id='{request}'::uuid RETURNING 1;"
        )
    if (
        unused
        or _sql(f"SELECT 1 FROM public.channels WHERE id={i} AND models={_value(new)};") != "1"
    ):
        raise RuntimeError("scheduled catalog update not confirmed")
