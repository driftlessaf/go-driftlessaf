-- Cost estimates for Claude, Gemini, Grok, and OpenAI GPT traffic. Claude,
-- Gemini and Grok rates are provider-agnostic: Anthropic direct
-- (api.anthropic.com) list prices match Vertex AI Global region list prices
-- for those models, so one price row covers both serving paths. GPT rows are
-- Bedrock-specific (see below). Each price row carries a pricing_provider
-- field (NULL = any provider) and price resolution already filters on it, so
-- making a model's rates diverge later is a one-line change per rate: add a
-- provider-specific row ('anthropic' | 'gcp.vertex_ai' | 'aws.bedrock') next
-- to (or instead of) its NULL row. A turn whose provider matches no row for
-- its model, such as a GPT turn without provider attribution, has NULL cost. Resolution picks exactly one row per tier — provider-
-- specific rows win over NULL rows, and LIMIT 1 bounds the match — so a NULL
-- row coexisting with provider-specific rows can never fan out the output or
-- double-count cost.
--
-- The provider column prefers the first non-empty canonical turns[].provider
-- value (gen_ai.provider.name), then falls back to the first non-empty
-- turns[].system compatibility value for historical rows. NULL is retained
-- for traces recorded before either field existed and for non-LLM traces with
-- no turns; such rows only match provider-agnostic (NULL) price rows.
--
-- Costs are summed over the per-call records in turns[]. Each turn carries
-- its own input / output / cache_read / cache_creation token counts, so
-- the cache discount and surcharge apply per call rather than once at the
-- trace level. Trace-level token fields were retired in DEV-1140 — they
-- were last-turn snapshots from an assigning RecordTokenUsage and
-- undercounted real spend on multi-turn traces by ~28x.
--
-- Tier matching is per-call (each turn classified independently against 200K,
-- or 272K for GPT), which matches Anthropic, Vertex and Bedrock billing
-- semantics. Each tier predicate measures the operation being billed. A
-- Claude request bills its uncached input, cache reads and cache writes
-- together, so Sonnet 4.5 and Haiku 5.5 tier on their sum. Gemini bills
-- content generation and cache creation as separate operations: generation
-- tiers on input_tokens, and cache creation on cache_creation_tokens, the
-- size of the cache written. Sonnet 4.6 is uniform-priced on both providers
-- so the tier never engages today; the logic is in place for Sonnet 4.5 /
-- Gemini 2.5 Pro / 3.x Pro / Grok 4.7 / GPT traffic.
--
-- Gemini input_tokens include cached tokens: googleexecutor records
-- PromptTokenCount, which per the genai usage metadata contract counts
-- CachedContentTokenCount too, and records the cached share again as
-- cache_read_tokens. Gemini input is therefore priced on input_tokens minus
-- cache_read_tokens so cached tokens bill once, at the cache-read rate. The
-- tier predicate keeps the full input_tokens, because Vertex tiers on the
-- whole prompt. Claude input_tokens already exclude cache reads. Correcting
-- here rather than in the executor keeps historical rows with recorded cache
-- reads right; changing what googleexecutor records would double-correct.
-- Rows whose implicit cache hits carry no cache_read_tokens stay priced at
-- the full input rate; older rows from executors without explicit caching,
-- such as the judge, are in that set.
--
-- OpenAI GPT models are served only through AWS Bedrock US geographic
-- profiles, so their rows carry pricing_provider 'aws.bedrock' and the
-- Geo CRIS rate, which includes Bedrock's 10% fee over OpenAI list prices.
-- OpenAI's usage contract counts both the tokens read from the cache
-- (input_tokens_details.cached_tokens) and the tokens written to it
-- (cache_write_tokens) inside input_tokens, and the Responses executor records
-- them again as cache_read_tokens and cache_creation_tokens. GPT input is
-- therefore priced on input_tokens minus both, and written tokens at the
-- cache-write rate. Bedrock's default caching mode for GPT-5.6 and later
-- writes to the cache on every call, at 1.25x input for the default 30-minute
-- TTL. A GPT call above 272K input tokens bills every token at the
-- long-context rate.
--
-- Model matching prefers the first non-empty turns[].logical_model value and
-- falls back to the trace-level model for historical rows. The logical model
-- is stable across serving providers, while routed trace-level model values
-- are exact provider IDs and may include provider-specific path prefixes.
-- Historical matching still tolerates the Vertex '@version' suffix (e.g.
-- claude-sonnet-4-6@default).
--
-- NULL semantics: when turns[] is empty (non-LLM traces from mcptool /
-- mcp-auth-test, or any future caller that doesn't open a turn), all
-- *_cost_usd columns are NULL — the SUM over an empty UNNEST is NULL,
-- not 0, and the trace-level fallback that COALESCE'd to 0 was retired
-- in DEV-1140. Downstream consumers must IFNULL these columns when
-- aggregating, or filter to ARRAY_LENGTH(turns) > 0 first. We could
-- IFNULL them here instead, but NULL is the more honest signal: it
-- distinguishes "no LLM call" from "LLM call costing $0" and forces
-- consumers to make an explicit choice.
--
-- Sources: https://cloud.google.com/gemini-enterprise-agent-platform/generative-ai/pricing
--          https://platform.claude.com/docs/en/pricing
--          https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-openai-gpt-6-1-terra.html
--          (and the GPT-6 Astra, GPT-5.6 Terra and GPT-5.6 Sol model cards)
WITH prices AS (
  SELECT * FROM UNNEST([
    -- USD per token = page price / 1e6
    -- Claude. Uniform across context size, except Sonnet 4.5 and Haiku 5.5
    -- (Large Context rows below). Cache creation (5m TTL) = 1.25x input. A
    -- turn whose cache_ttl_seconds is 3600 or more writes at the 1h rate, 2x
    -- input on Anthropic, Vertex and Bedrock alike; the final SELECT gets it by
    -- scaling the 5m rate by 1.6, so every Claude row must keep 5m = 1.25x input.
    -- Cache read = 0.1x input, except Fable 5.1, Fable 5.2, Mythos 5.1 and
    -- Mythos 5.2 (0.025x), Opus 5.5 and Sonnet 5.5 (0.05x), whose rows carry
    -- the reduced rate directly.
    STRUCT(
      'claude-opus-4-7' AS pricing_model, 'Standard' AS pricing_tier,
      CAST(NULL AS STRING) AS pricing_provider,  -- NULL = rate applies to any provider
      5.0e-6 AS input_price, 2.5e-5 AS output_price,
      5.0e-7 AS cache_read_price, 6.25e-6 AS cache_creation_price),
    STRUCT('claude-fable-5',      'Standard', NULL, 1.0e-5, 5.0e-5,  1.0e-6, 1.25e-5),
    STRUCT('claude-fable-5-1',    'Standard', NULL, 1.0e-5, 5.0e-5,  2.5e-7, 1.25e-5),
    -- Fable 5.2: $8 in / $40 out / $0.20 cache read / $10 5m cache write per
    -- MTok. Mythos 5.1 and 5.2 are Fable 5.1 and 5.2 under the Project
    -- Glasswing ids; the page lists them, with limited availability, at the
    -- matching Fable rates. None has a long-context tier. Retrieved 2026-11-30
    -- (Mythos 5.2 on 2026-12-10) from
    -- https://platform.claude.com/docs/en/about-claude/pricing
    STRUCT('claude-fable-5-2',    'Standard', NULL, 8.0e-6, 4.0e-5,  2.0e-7, 1.0e-5),
    STRUCT('claude-mythos-5-1',   'Standard', NULL, 1.0e-5, 5.0e-5,  2.5e-7, 1.25e-5),
    STRUCT('claude-mythos-5-2',   'Standard', NULL, 8.0e-6, 4.0e-5,  2.0e-7, 1.0e-5),
    STRUCT('claude-opus-5-5',     'Standard', NULL, 4.0e-6, 2.0e-5,  2.0e-7, 5.0e-6),
    -- claude-opus-5-6: $4.00 in / $20.00 out / $0.20 cache read / $5.00 5-minute cache write per MTok.
    -- Read 2026-12-22 from current_model_public_pricing: aws global us-east-1, aws_price_list, valid from 2026-12-01.
    STRUCT('claude-opus-5-6',     'Standard', NULL, 4.0e-6, 2.0e-5,  2.0e-7, 5.0e-6),
    STRUCT('claude-opus-5',       'Standard', NULL, 5.0e-6, 2.5e-5,  5.0e-7, 6.25e-6),
    STRUCT('claude-opus-4-8',     'Standard', NULL, 5.0e-6, 2.5e-5,  5.0e-7, 6.25e-6),
    STRUCT('claude-opus-4-6',     'Standard', NULL, 5.0e-6, 2.5e-5,  5.0e-7, 6.25e-6),
    STRUCT('claude-opus-4-5',     'Standard', NULL, 5.0e-6, 2.5e-5,  5.0e-7, 6.25e-6),
    STRUCT('claude-sonnet-4-6',   'Standard', NULL, 3.0e-6, 1.5e-5,  3.0e-7, 3.75e-6),
    -- Sonnet 5 / 5.5: $2 in / $10 out. Sonnet 5's introductory rate became the
    -- standard price (the scheduled 2026-09-01 increase to $3 / $15 was dropped).
    STRUCT('claude-sonnet-5',     'Standard', NULL, 2.0e-6, 1.0e-5,  2.0e-7, 2.5e-6),
    STRUCT('claude-sonnet-5-5',   'Standard', NULL, 2.0e-6, 1.0e-5,  1.0e-7, 2.5e-6),
    -- claude-sonnet-5-6: $2.00 in / $10.00 out / $0.10 cache read / $2.50 5-minute cache write per MTok.
    -- Read 2026-12-22 from current_model_public_pricing: aws global us-east-1, aws_price_list, valid from 2026-12-01.
    STRUCT('claude-sonnet-5-6',   'Standard', NULL, 2.0e-6, 1.0e-5,  1.0e-7, 2.5e-6),
    -- Sonnet 4.5 has a >200K Large Context tier; Sonnet 4.6 does not.
    STRUCT('claude-sonnet-4-5',   'Standard',      NULL, 3.0e-6, 1.5e-5,  3.0e-7, 3.75e-6),
    STRUCT('claude-sonnet-4-5',   'Large Context', NULL, 6.0e-6, 2.25e-5, 6.0e-7, 7.5e-6),
    STRUCT('claude-haiku-4-5',    'Standard',      NULL, 1.0e-6, 5.0e-6,  1.0e-7, 1.25e-6),
    -- Haiku 5.5: $0.10 / $0.50 when the whole prompt (input + cache read +
    -- cache write) is <= 100K tokens, $0.50 / $2.50 above. Claude input_tokens
    -- exclude cached tokens, so the tier switch below sums all three.
    STRUCT('claude-haiku-5-5',    'Standard',      NULL, 1.0e-7, 5.0e-7,  1.0e-8, 1.25e-7),
    STRUCT('claude-haiku-5-5',    'Large Context', NULL, 5.0e-7, 2.5e-6,  5.0e-8, 6.25e-7),
    -- Gemini (Vertex). Creating an explicit cache bills the tokens written at
    -- the standard input rate. Explicit cache storage is billed by the hour,
    -- which token counts cannot measure, so the view leaves it out.
    STRUCT('gemini-2.5-pro',                'Standard',      NULL, 1.25e-6, 1.0e-5, 1.25e-7,  1.25e-6),
    STRUCT('gemini-2.5-pro',                'Large Context', NULL, 2.5e-6,  1.5e-5, 2.5e-7,   2.5e-6),
    STRUCT('gemini-2.5-flash',              'Standard',      NULL, 3.0e-7,  2.5e-6, 3.0e-8,   3.0e-7),
    STRUCT('gemini-2.5-flash-lite',         'Standard',      NULL, 1.0e-7,  4.0e-7, 1.0e-8,   1.0e-7),
    STRUCT('gemini-2.0-flash',              'Standard',      NULL, 1.5e-7,  6.0e-7, 3.75e-8,  1.5e-7),
    STRUCT('gemini-2.0-flash-lite',         'Standard',      NULL, 7.5e-8,  3.0e-7, 1.875e-8, 7.5e-8),
    STRUCT('gemini-3-pro-preview',          'Standard',      NULL, 2.0e-6,  1.2e-5, 2.0e-7,   2.0e-6),
    STRUCT('gemini-3-pro-preview',          'Large Context', NULL, 4.0e-6,  1.8e-5, 4.0e-7,   4.0e-6),
    STRUCT('gemini-3.1-pro-preview',        'Standard',      NULL, 2.0e-6,  1.2e-5, 2.0e-7,   2.0e-6),
    STRUCT('gemini-3.1-pro-preview',        'Large Context', NULL, 4.0e-6,  1.8e-5, 4.0e-7,   4.0e-6),
    STRUCT('gemini-3-flash-preview',        'Standard',      NULL, 5.0e-7,  3.0e-6, 5.0e-8,   5.0e-7),
    STRUCT('gemini-3.1-flash-lite-preview', 'Standard',      NULL, 2.5e-7,  1.5e-6, 2.5e-8,   2.5e-7),
    STRUCT('gemini-3.1-flash-lite',         'Standard',      NULL, 2.5e-7,  1.5e-6, 2.5e-8,   2.5e-7),
    -- gemini-3.5-flash: uniform across context size (no Large Context tier);
    -- $1.50 in / $9.00 out / $0.15 cached-in per MTok (Standard, Global).
    -- https://cloud.google.com/gemini-enterprise-agent-platform/generative-ai/pricing
    STRUCT('gemini-3.5-flash',              'Standard',      NULL, 1.5e-6,  9.0e-6, 1.5e-7,   1.5e-6),
    STRUCT('gemini-3.5-flash-lite',         'Standard',      NULL, 3.0e-7,  2.5e-6, 3.0e-8,   3.0e-7),
    -- gemini-3.6-flash / gemini-3.8-flash: Google advertises $0.75 / $3.75
    -- through 2026-12-31, but pays it as 50% credits back on net spend. Each
    -- request is billed at the $1.50 / $7.50 list rate below.
    STRUCT('gemini-3.6-flash',              'Standard',      NULL, 1.5e-6,  7.5e-6, 1.5e-7,   1.5e-6),
    STRUCT('gemini-3.8-flash',              'Standard',      NULL, 1.5e-6,  7.5e-6, 1.5e-7,   1.5e-6),
    -- Gemini 4: uniform across context size; cache read = 0.05x input. These
    -- are the global endpoint's rates; a regional endpoint bills 10% more, and
    -- the view does not record which one served a call. The cyber-permissive
    -- variants bill at their base model's rates. Retrieved 2026-11-23 from the
    -- Cloud Billing catalog. Hydrogen and Neon write to an explicit cache at
    -- 1.25x input, the price list's rate from 2027-01-12, when Gemini 4 starts
    -- accepting explicit cache writes. The price list shows N/A for Argon's
    -- and Carbon's cache-write rate, so their rows price writes at zero.
    -- Retrieved 2026-12-09 from
    -- https://cloud.google.com/model-garden/pricing
    STRUCT('gemini-4-hydrogen',             'Standard',      NULL, 1.5e-6,  7.5e-6, 7.5e-8,   1.875e-6),
    STRUCT('gemini-4-neon',                 'Standard',      NULL, 3.0e-6,  1.5e-5, 1.5e-7,   3.75e-6),
    STRUCT('gemini-4-argon',                'Standard',      NULL, 4.0e-6,  2.0e-5, 2.0e-7,   0.0),
    STRUCT('gemini-4-carbon',               'Standard',      NULL, 4.0e-6,  2.0e-5, 2.0e-7,   0.0),
    -- grok-4.7 (xAI on Vertex AI): $2.00 in / $6.00 out / $0.50 cached-in per
    -- MTok up to 200K input tokens. Above 200K, every token in the call bills
    -- at $4.00 / $12.00 / $1.00. No cache-write charge. xAI direct rates match
    -- (https://docs.x.ai/developers/pricing). Retrieved 2026-10-06 from
    -- https://cloud.google.com/gemini-enterprise-agent-platform/generative-ai/pricing
    STRUCT('grok-4.7',                      'Standard',      NULL, 2.0e-6,  6.0e-6, 5.0e-7,  0.0),
    STRUCT('grok-4.7',                      'Large Context', NULL, 4.0e-6,  1.2e-5, 1.0e-6,  0.0),
    -- OpenAI GPT on AWS Bedrock, Standard tier, Geo CRIS (US). Cache read =
    -- 0.1x input, except GPT-6.1 Terra (0.05x). Cache write (30-minute TTL) =
    -- 1.25x input. Above 272K input tokens, input, cache and output rates
    -- step up (Large Context rows). Retrieved 2026-10-29 from the Bedrock
    -- model cards.
    STRUCT('gpt-6.1-terra', 'Standard',      'aws.bedrock', 1.1e-6,  5.5e-6,  5.5e-8, 1.375e-6),
    STRUCT('gpt-6.1-terra', 'Large Context', 'aws.bedrock', 2.2e-6,  8.25e-6, 1.1e-7, 2.75e-6),
    STRUCT('gpt-6-astra',   'Standard',      'aws.bedrock', 1.1e-5,  5.5e-5,  1.1e-6, 1.375e-5),
    STRUCT('gpt-6-astra',   'Large Context', 'aws.bedrock', 2.2e-5,  8.25e-5, 2.2e-6, 2.75e-5),
    STRUCT('gpt-5.6-terra', 'Standard',      'aws.bedrock', 2.2e-6,  1.32e-5, 2.2e-7, 2.75e-6),
    STRUCT('gpt-5.6-terra', 'Large Context', 'aws.bedrock', 4.4e-6,  1.98e-5, 4.4e-7, 5.5e-6),
    STRUCT('gpt-5.6-sol',   'Standard',      'aws.bedrock', 4.4e-6,  2.2e-5,  4.4e-7, 5.5e-6),
      -- gpt-6.1-sol: $2.20 in / $11.00 out / $0.11 cache read / $2.75 30-minute cache write per MTok.
      -- Large Context: $4.40 / $16.50 / $0.22 / $5.50.
      -- Read 2026-12-10 from current_model_public_pricing: aws regional us-east-1, aws_price_list, valid from 2026-10-01.
      STRUCT('gpt-6.1-sol', 'Standard', 'aws.bedrock', 2.2e-6, 1.1e-5, 1.1e-7, 2.75e-6),
      STRUCT('gpt-6.1-sol', 'Large Context', 'aws.bedrock', 4.4e-6, 1.65e-5, 2.2e-7, 5.5e-6),
    STRUCT('gpt-5.6-sol',   'Large Context', 'aws.bedrock', 8.8e-6,  3.3e-5,  8.8e-7, 1.1e-5)
  ])
),
attributed AS (
  SELECT
    t.*,
    -- Prefer canonical provider attribution, with a compatibility fallback for
    -- rows written before turns[].provider was added. Read the canonical field
    -- through JSON so this view can deploy before or after the source table's
    -- nested turns schema learns about provider.
    COALESCE(
      (
        SELECT NULLIF(JSON_VALUE(TO_JSON_STRING(turn), '$.provider'), '')
        FROM UNNEST(t.turns) AS turn WITH OFFSET AS turn_offset
        WHERE NULLIF(JSON_VALUE(TO_JSON_STRING(turn), '$.provider'), '') IS NOT NULL
        ORDER BY turn_offset
        LIMIT 1
      ),
      (
        SELECT turn.system
        FROM UNNEST(t.turns) AS turn WITH OFFSET AS turn_offset
        WHERE turn.system IS NOT NULL AND turn.system != ''
        ORDER BY turn_offset
        LIMIT 1
      )
    ) AS provider,
    -- Prefer the provider-independent model identity for routed rows. Read it
    -- through JSON so this view can deploy before or after the source table's
    -- nested turns schema learns about logical_model.
    COALESCE(
      (
        SELECT NULLIF(JSON_VALUE(TO_JSON_STRING(turn), '$.logical_model'), '')
        FROM UNNEST(t.turns) AS turn WITH OFFSET AS turn_offset
        WHERE NULLIF(JSON_VALUE(TO_JSON_STRING(turn), '$.logical_model'), '') IS NOT NULL
        ORDER BY turn_offset
        LIMIT 1
      ),
      NULLIF(t.model, '')
    ) AS model_for_pricing
  FROM `${project_id}.${dataset_id}.${source_table_id}` t
),
matched AS (
  SELECT
    a.* EXCEPT (model_for_pricing),
    CASE
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(anthropic/)?claude-fable-5-1(@.*)?$')                      THEN 'claude-fable-5-1'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(anthropic/)?claude-fable-5-2(@.*)?$')                      THEN 'claude-fable-5-2'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(anthropic/)?claude-mythos-5-1(@.*)?$')                     THEN 'claude-mythos-5-1'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(anthropic/)?claude-mythos-5-2(@.*)?$')                     THEN 'claude-mythos-5-2'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(anthropic/)?claude-fable-5(@.*)?$')                        THEN 'claude-fable-5'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(anthropic/)?claude-opus-5-6(@.*)?$')                       THEN 'claude-opus-5-6'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(anthropic/)?claude-opus-5-5(@.*)?$')                       THEN 'claude-opus-5-5'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(anthropic/)?claude-opus-5(@.*)?$')                         THEN 'claude-opus-5'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(anthropic/)?claude-opus-4-8(@.*)?$')                       THEN 'claude-opus-4-8'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(anthropic/)?claude-opus-4-7(@.*)?$')                       THEN 'claude-opus-4-7'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(anthropic/)?claude-opus-4-6(@.*)?$')                       THEN 'claude-opus-4-6'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(anthropic/)?claude-opus-4-5(-20251101)?(@.*)?$')           THEN 'claude-opus-4-5'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(anthropic/)?claude-sonnet-4-6(@.*)?$')                     THEN 'claude-sonnet-4-6'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(anthropic/)?claude-sonnet-5-5(@.*)?$')                     THEN 'claude-sonnet-5-5'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(anthropic/)?claude-sonnet-5-6(@.*)?$')                     THEN 'claude-sonnet-5-6'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(anthropic/)?claude-sonnet-5(@.*)?$')                       THEN 'claude-sonnet-5'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(anthropic/)?claude-sonnet-4-5(-20250929)?(@.*)?$')         THEN 'claude-sonnet-4-5'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(anthropic/)?claude-haiku-4-5(-20251001)?(@.*)?$')          THEN 'claude-haiku-4-5'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(anthropic/)?claude-haiku-5-5(@.*)?$')                      THEN 'claude-haiku-5-5'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(google/)?gemini-2\.5-pro(@.*)?$')                          THEN 'gemini-2.5-pro'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(google/)?gemini-2\.5-flash(@.*)?$')                        THEN 'gemini-2.5-flash'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(google/)?gemini-2\.5-flash-lite(@.*)?$')                   THEN 'gemini-2.5-flash-lite'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(google/)?gemini-2\.0-flash(-001)?(@.*)?$')                 THEN 'gemini-2.0-flash'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(google/)?gemini-2\.0-flash-lite(-preview)?(-02-05)?(@.*)?$') THEN 'gemini-2.0-flash-lite'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(google/)?gemini-3-pro-preview(@.*)?$')                     THEN 'gemini-3-pro-preview'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(google/)?gemini-3\.1-pro-preview(-customtools)?(@.*)?$')   THEN 'gemini-3.1-pro-preview'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(google/)?gemini-3-flash-preview(@.*)?$')                   THEN 'gemini-3-flash-preview'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(google/)?gemini-3\.1-flash-lite-preview(@.*)?$')           THEN 'gemini-3.1-flash-lite-preview'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(google/)?gemini-3\.1-flash-lite(@.*)?$')                   THEN 'gemini-3.1-flash-lite'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(google/)?gemini-3\.5-flash(@.*)?$')                        THEN 'gemini-3.5-flash'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(google/)?gemini-3\.5-flash-lite(@.*)?$')                   THEN 'gemini-3.5-flash-lite'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(google/)?gemini-3\.6-flash(@.*)?$')                        THEN 'gemini-3.6-flash'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(google/)?gemini-3\.8-flash(@.*)?$')                        THEN 'gemini-3.8-flash'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(google/)?gemini-4-hydrogen(@.*)?$')                        THEN 'gemini-4-hydrogen'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(google/)?gemini-4-neon(-cyber-permissive)?(@.*)?$')        THEN 'gemini-4-neon'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(google/)?gemini-4-argon(-cyber-permissive)?(@.*)?$')       THEN 'gemini-4-argon'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(google/)?gemini-4-carbon(-cyber-permissive)?(@.*)?$')      THEN 'gemini-4-carbon'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(xai/)?grok-4\.7(@.*)?$')                                   THEN 'grok-4.7'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(openai/)?gpt-6\.1-terra$')                                  THEN 'gpt-6.1-terra'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(openai/)?gpt-6-astra$')                                     THEN 'gpt-6-astra'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(openai/)?gpt-5\.6-terra$')                                  THEN 'gpt-5.6-terra'
      WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(openai/)?gpt-5\.6-sol$')                                    THEN 'gpt-5.6-sol'
        WHEN REGEXP_CONTAINS(LOWER(IFNULL(a.model_for_pricing, '')), r'^(openai/)?gpt-6\.1-sol$')                                   THEN 'gpt-6.1-sol'
      ELSE NULL
    END AS pricing_model
  FROM attributed a
),
priced AS (
  SELECT
    m.*,
    -- Resolve at most one price row per tier: provider-specific rows sort
    -- ahead of provider-agnostic (NULL) rows and LIMIT 1 bounds the match,
    -- so if someone later adds a provider-specific row next to a NULL row
    -- for the same (pricing_model, pricing_tier), the provider-specific
    -- rate wins instead of both rows fanning out and double-counting.
    (
      SELECT AS STRUCT
        p.input_price, p.output_price, p.cache_read_price, p.cache_creation_price
      FROM prices p
      WHERE p.pricing_model = m.pricing_model
        AND p.pricing_tier  = 'Standard'
        AND (p.pricing_provider IS NULL OR p.pricing_provider = m.provider)
      ORDER BY p.pricing_provider IS NULL  -- FALSE (provider-specific) first
      LIMIT 1
    ) AS p_std,
    (
      SELECT AS STRUCT
        p.input_price, p.output_price, p.cache_read_price, p.cache_creation_price
      FROM prices p
      WHERE p.pricing_model = m.pricing_model
        AND p.pricing_tier  = 'Large Context'
        AND (p.pricing_provider IS NULL OR p.pricing_provider = m.provider)
      ORDER BY p.pricing_provider IS NULL  -- FALSE (provider-specific) first
      LIMIT 1
    ) AS p_large
  FROM matched m
)
SELECT
  m.* EXCEPT (p_std, p_large),
  -- Per-call sums over turns[]. Each turn picks its own tier from the size
  -- of the billed operation (see header): input_tokens against 200K (272K
  -- for GPT), the whole prompt against 200K for Sonnet 4.5 and 100K for
  -- Haiku 5.5, and a Gemini cache write's own size. Gemini and GPT input cost
  -- excludes cache_read_tokens, and GPT input cost also excludes
  -- cache_creation_tokens (see header). Claude cache writes under a 1h TTL
  -- cost 1.6x the 5m rate; a NULL TTL (rows before the field existed, or no
  -- caching) keeps the 5m rate. Other families carry their own write rate,
  -- whatever TTL they record.
  (
    SELECT SUM(
      GREATEST(COALESCE(turn.input_tokens, 0)
        - IF(STARTS_WITH(m.pricing_model, 'gemini-') OR STARTS_WITH(m.pricing_model, 'gpt-'), COALESCE(turn.cache_read_tokens, 0), 0)
        - IF(STARTS_WITH(m.pricing_model, 'gpt-'), COALESCE(turn.cache_creation_tokens, 0), 0), 0) *
        IF((turn.input_tokens > 200000 AND m.pricing_model IN (
             'gemini-2.5-pro','gemini-3-pro-preview','gemini-3.1-pro-preview','grok-4.7'
           ))
           OR (m.pricing_model = 'claude-sonnet-4-5' AND COALESCE(turn.input_tokens, 0)
             + COALESCE(turn.cache_read_tokens, 0) + COALESCE(turn.cache_creation_tokens, 0) > 200000)
           OR (STARTS_WITH(m.pricing_model, 'gpt-') AND turn.input_tokens > 272000)
           OR (m.pricing_model = 'claude-haiku-5-5' AND COALESCE(turn.input_tokens, 0)
             + COALESCE(turn.cache_read_tokens, 0) + COALESCE(turn.cache_creation_tokens, 0) > 100000),
           p_large.input_price,
           p_std.input_price)
    )
    FROM UNNEST(m.turns) turn
  ) AS input_cost_usd,
  (
    SELECT SUM(
      COALESCE(turn.output_tokens, 0) *
        IF((turn.input_tokens > 200000 AND m.pricing_model IN (
             'gemini-2.5-pro','gemini-3-pro-preview','gemini-3.1-pro-preview','grok-4.7'
           ))
           OR (m.pricing_model = 'claude-sonnet-4-5' AND COALESCE(turn.input_tokens, 0)
             + COALESCE(turn.cache_read_tokens, 0) + COALESCE(turn.cache_creation_tokens, 0) > 200000)
           OR (STARTS_WITH(m.pricing_model, 'gpt-') AND turn.input_tokens > 272000)
           OR (m.pricing_model = 'claude-haiku-5-5' AND COALESCE(turn.input_tokens, 0)
             + COALESCE(turn.cache_read_tokens, 0) + COALESCE(turn.cache_creation_tokens, 0) > 100000),
           p_large.output_price,
           p_std.output_price)
    )
    FROM UNNEST(m.turns) turn
  ) AS output_cost_usd,
  (
    SELECT SUM(
      COALESCE(turn.cache_read_tokens, 0) *
        IF((turn.input_tokens > 200000 AND m.pricing_model IN (
             'gemini-2.5-pro','gemini-3-pro-preview','gemini-3.1-pro-preview','grok-4.7'
           ))
           OR (m.pricing_model = 'claude-sonnet-4-5' AND COALESCE(turn.input_tokens, 0)
             + COALESCE(turn.cache_read_tokens, 0) + COALESCE(turn.cache_creation_tokens, 0) > 200000)
           OR (STARTS_WITH(m.pricing_model, 'gpt-') AND turn.input_tokens > 272000)
           OR (m.pricing_model = 'claude-haiku-5-5' AND COALESCE(turn.input_tokens, 0)
             + COALESCE(turn.cache_read_tokens, 0) + COALESCE(turn.cache_creation_tokens, 0) > 100000),
           p_large.cache_read_price,
           p_std.cache_read_price)
    )
    FROM UNNEST(m.turns) turn
  ) AS cache_read_cost_usd,
  (
    SELECT SUM(
      COALESCE(turn.cache_creation_tokens, 0) *
        IF(STARTS_WITH(m.pricing_model, 'claude-') AND turn.cache_ttl_seconds >= 3600, 1.6, 1) *
        IF((turn.input_tokens > 200000 AND m.pricing_model = 'grok-4.7')
           OR (turn.cache_creation_tokens > 200000 AND m.pricing_model IN (
             'gemini-2.5-pro','gemini-3-pro-preview','gemini-3.1-pro-preview'
           ))
           OR (m.pricing_model = 'claude-sonnet-4-5' AND COALESCE(turn.input_tokens, 0)
             + COALESCE(turn.cache_read_tokens, 0) + COALESCE(turn.cache_creation_tokens, 0) > 200000)
           OR (STARTS_WITH(m.pricing_model, 'gpt-') AND turn.input_tokens > 272000)
           OR (m.pricing_model = 'claude-haiku-5-5' AND COALESCE(turn.input_tokens, 0)
             + COALESCE(turn.cache_read_tokens, 0) + COALESCE(turn.cache_creation_tokens, 0) > 100000),
           p_large.cache_creation_price,
           p_std.cache_creation_price)
    )
    FROM UNNEST(m.turns) turn
  ) AS cache_creation_cost_usd,
  (
    SELECT SUM(
      GREATEST(COALESCE(turn.input_tokens, 0)
        - IF(STARTS_WITH(m.pricing_model, 'gemini-') OR STARTS_WITH(m.pricing_model, 'gpt-'), COALESCE(turn.cache_read_tokens, 0), 0)
        - IF(STARTS_WITH(m.pricing_model, 'gpt-'), COALESCE(turn.cache_creation_tokens, 0), 0), 0) *
        IF((turn.input_tokens > 200000 AND m.pricing_model IN (
             'gemini-2.5-pro','gemini-3-pro-preview','gemini-3.1-pro-preview','grok-4.7'
           ))
           OR (m.pricing_model = 'claude-sonnet-4-5' AND COALESCE(turn.input_tokens, 0)
             + COALESCE(turn.cache_read_tokens, 0) + COALESCE(turn.cache_creation_tokens, 0) > 200000)
           OR (STARTS_WITH(m.pricing_model, 'gpt-') AND turn.input_tokens > 272000)
           OR (m.pricing_model = 'claude-haiku-5-5' AND COALESCE(turn.input_tokens, 0)
             + COALESCE(turn.cache_read_tokens, 0) + COALESCE(turn.cache_creation_tokens, 0) > 100000),
           p_large.input_price,
           p_std.input_price)
      + COALESCE(turn.output_tokens, 0) *
        IF((turn.input_tokens > 200000 AND m.pricing_model IN (
             'gemini-2.5-pro','gemini-3-pro-preview','gemini-3.1-pro-preview','grok-4.7'
           ))
           OR (m.pricing_model = 'claude-sonnet-4-5' AND COALESCE(turn.input_tokens, 0)
             + COALESCE(turn.cache_read_tokens, 0) + COALESCE(turn.cache_creation_tokens, 0) > 200000)
           OR (STARTS_WITH(m.pricing_model, 'gpt-') AND turn.input_tokens > 272000)
           OR (m.pricing_model = 'claude-haiku-5-5' AND COALESCE(turn.input_tokens, 0)
             + COALESCE(turn.cache_read_tokens, 0) + COALESCE(turn.cache_creation_tokens, 0) > 100000),
           p_large.output_price,
           p_std.output_price)
      + COALESCE(turn.cache_read_tokens, 0) *
        IF((turn.input_tokens > 200000 AND m.pricing_model IN (
             'gemini-2.5-pro','gemini-3-pro-preview','gemini-3.1-pro-preview','grok-4.7'
           ))
           OR (m.pricing_model = 'claude-sonnet-4-5' AND COALESCE(turn.input_tokens, 0)
             + COALESCE(turn.cache_read_tokens, 0) + COALESCE(turn.cache_creation_tokens, 0) > 200000)
           OR (STARTS_WITH(m.pricing_model, 'gpt-') AND turn.input_tokens > 272000)
           OR (m.pricing_model = 'claude-haiku-5-5' AND COALESCE(turn.input_tokens, 0)
             + COALESCE(turn.cache_read_tokens, 0) + COALESCE(turn.cache_creation_tokens, 0) > 100000),
           p_large.cache_read_price,
           p_std.cache_read_price)
      + COALESCE(turn.cache_creation_tokens, 0) *
        IF(STARTS_WITH(m.pricing_model, 'claude-') AND turn.cache_ttl_seconds >= 3600, 1.6, 1) *
        IF((turn.input_tokens > 200000 AND m.pricing_model = 'grok-4.7')
           OR (turn.cache_creation_tokens > 200000 AND m.pricing_model IN (
             'gemini-2.5-pro','gemini-3-pro-preview','gemini-3.1-pro-preview'
           ))
           OR (m.pricing_model = 'claude-sonnet-4-5' AND COALESCE(turn.input_tokens, 0)
             + COALESCE(turn.cache_read_tokens, 0) + COALESCE(turn.cache_creation_tokens, 0) > 200000)
           OR (STARTS_WITH(m.pricing_model, 'gpt-') AND turn.input_tokens > 272000)
           OR (m.pricing_model = 'claude-haiku-5-5' AND COALESCE(turn.input_tokens, 0)
             + COALESCE(turn.cache_read_tokens, 0) + COALESCE(turn.cache_creation_tokens, 0) > 100000),
           p_large.cache_creation_price,
           p_std.cache_creation_price)
    )
    FROM UNNEST(m.turns) turn
  ) AS total_cost_usd
FROM priced m
