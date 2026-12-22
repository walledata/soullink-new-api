-- Loaded in a transaction with a short lock timeout. No change to existing channel data.
CREATE SCHEMA verse_catalog;
REVOKE ALL ON SCHEMA verse_catalog FROM PUBLIC;
CREATE TABLE verse_catalog.approval (
  channel_id bigint PRIMARY KEY CHECK (channel_id IN (1,2)),
  request_id uuid NOT NULL,
  previous_models text NOT NULL,
  next_models text NOT NULL CHECK (next_models <> '' AND next_models <> previous_models),
  valid_until timestamptz NOT NULL
);
REVOKE ALL ON TABLE verse_catalog.approval FROM PUBLIC;

CREATE FUNCTION verse_catalog.guard_models() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog AS $guard$
DECLARE
  opts jsonb;
BEGIN
  IF NEW.models IS DISTINCT FROM OLD.models THEN
    DELETE FROM verse_catalog.approval
     WHERE channel_id = OLD.id
       AND previous_models = OLD.models AND next_models = NEW.models
       AND valid_until > clock_timestamp();
    IF NOT FOUND THEN
      RAISE EXCEPTION USING ERRCODE = 'P0001',
        MESSAGE = '此渠道模型列表只读，由每 4 小时的定时任务同步。请刷新渠道并保留原模型列表后再保存。';
    END IF;
  END IF;
  -- The built-in detector is not the external scheduler. Do not let a stale
  -- editor re-enable it or restore its pending-list metadata.
  IF NEW.settings IS DISTINCT FROM OLD.settings AND nullif(btrim(NEW.settings),'') IS NOT NULL THEN
    opts := NEW.settings::jsonb;
    IF opts <> 'null'::jsonb AND EXISTS (
      SELECT 1 FROM jsonb_each(opts) AS e(k,v)
       WHERE (lower(k) IN ('upstream_model_update_check_enabled','upstream_model_update_auto_sync_enabled')
              AND v NOT IN ('false'::jsonb, 'null'::jsonb))
          OR (lower(k) IN ('upstream_model_update_last_detected_models','upstream_model_update_last_removed_models')
              AND v NOT IN ('[]'::jsonb,'null'::jsonb))
          OR (lower(k) = 'upstream_model_update_last_check_time' AND v NOT IN ('0'::jsonb,'null'::jsonb))
    ) THEN
      RAISE EXCEPTION USING ERRCODE = 'P0001',
        MESSAGE = '此渠道已由每 4 小时的定时任务管理，请关闭内置上游更新并刷新渠道。';
    END IF;
  END IF;
  RETURN NEW;
END
$guard$;
CREATE TRIGGER verse_guard_models BEFORE UPDATE OF models, settings ON public.channels
FOR EACH ROW WHEN (OLD.id IN (1,2)) EXECUTE FUNCTION verse_catalog.guard_models();
