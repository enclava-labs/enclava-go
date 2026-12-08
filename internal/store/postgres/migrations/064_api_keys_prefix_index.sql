-- 064: API-key authentication looks a key up by its prefix before any tenant
-- is known. The only existing index began with tenant_id, so the lookup
-- scanned the whole table on every authenticated request. The digest column
-- is part of the index so the match is resolved entirely from it.

CREATE INDEX IF NOT EXISTS idx_api_keys_prefix_hash ON api_keys (key_prefix, key_hash);
