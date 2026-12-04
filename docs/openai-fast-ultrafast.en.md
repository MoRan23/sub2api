# OpenAI Fast / Ultrafast controls

## Configuration

OpenAI and Composite groups support Force Fast, Force Ultrafast, Free Fast and Free Ultrafast. OpenAI OAuth, ordinary API Key, Codex-Engine and shadow accounts support the same preferences. New fields default to false; existing group Fast settings are preserved.

Account force settings take precedence over the group, then the client. Force Fast and Force Ultrafast are mutually exclusive within each scope. To change tiers through a partial API update, explicitly disable the old force flag and enable the new one. The two free flags are independent and effective when either the business account or group enables them. Shadows use their own preferences.

Saving affects new requests. Existing WebSocket sessions retain their settings until reconnection; each turn reads the currently cached capability declarations.

## Group scheduling

Forced-Ultrafast groups first select among accounts whose real cached catalog declares UF for the final mapped model, preserving normal priority, load, health and concurrency rules within that pool. A non-UF session binding yields to an available UF account. Busy or unavailable UF capacity falls back to the regular pool; when both pools are busy, UF receives queue preference. Temporary capacity spillover preserves the original UF binding.

Unmovable `previous_response_id` chains and Guardian affinity keep their existing ownership. An explicit account Force Fast setting still overrides the group. Unknown capabilities receive no UF preference. Scheduling reads only cached capabilities; missing catalogs warm in the background with at most four concurrent queries per gateway, a two-second deadline and a 30-second retry interval per source. Shadow accounts do not participate in UF preference; their existing post-selection tier handling is unchanged.

## Outbound behavior

Fast selects `service_tier="priority"`. Forced Ultrafast selects `service_tier="ultrafast"` only when the selected account's raw upstream catalog explicitly declares `service_tiers[].id == "ultrafast"` for the final mapped model. OAuth uses its authorization slot; API Key and Engine use their own upstreams.

A valid catalog that contains only model IDs, omits the final model, or has missing/empty tier declarations makes forced Ultrafast fall back to Fast (`priority`). No separate Force Fast setting is needed; the original account or group remains the policy source. A failed query without a usable cache, or a degraded or invalid catalog, preserves the client tier. Public catalogs, synthetic descriptors, model-family guesses and `additional_speed_tiers` are not capability evidence. Without forced Ultrafast, explicit client tiers retain existing handling.

Refresh builds an immutable capability index. Cache hits share this small index without cloning catalog bodies. Cached data older than 60 seconds triggers a background refresh while the current request continues using its declarations. Refresh failures also retain the cached capabilities; observation age alone does not skip the forced tier. The shared catalog cache keeps its existing five-minute eviction deadline. Cold queries wait at most two seconds and never alter account health. Existing URL, key, proxy and authorization isolation applies. Disabling forced Ultrafast avoids its catalog queries.

Global Fast/Flex rules remain authoritative; OAuth Guardian still removes the tier. No fields are added to independent Images or auxiliary requests. Retries and later WS frames use their own original bodies. Unchanged tier decisions reuse the body.

## Billing and diagnostics

Free means the customer pays the equivalent Standard price rather than the acceleration premium. Actual upstream tier, original cost, account cost and account quota accounting remain unchanged. Existing channel, long-context, peak and user multipliers still apply. Free Fast covers priority/Fast only; Free Ultrafast covers Ultrafast only. Requests that fall back to Fast use the Free Fast setting.

Queued billing stores compact flags without retaining complete extra maps or request bodies. Engine settlement snapshots preserve the same flags; missing fields in old snapshots default to false. Existing pricing lookup timing remains unchanged.

Fingerprint details show client tier, force source, forced tier, actual outbound tier and the capability decision. On fallback, the requested forced tier remains Ultrafast, capability is not declared by the catalog, and the outbound tier is priority (subject to global policy). Observations are isolated per physical request or WS turn. Historical records are not reinterpreted using the new rule.

## Storage and rollout

The account page's Model tiers button reads the selected OpenAI account's raw upstream models and `service_tiers`. Missing declarations are shown as undeclared; plan labels and local model descriptors do not supply tiers. `GET /api/v1/admin/accounts/:id/model-service-tiers` uses administrator access or a restricted management key's `accounts.read` permission and account resource scope. It does not change model mappings, allowlists or account configuration.

Migration `282_group_openai_ultrafast.sql` adds two default-false group columns. Authentication cache format advances to version 29. Account preferences remain booleans in `extra` under `force_openai_fast`, `force_openai_ultrafast`, `free_openai_fast`, and `free_openai_ultrafast`. Missing updates preserve existing values; repository locks recheck the effective force pair and protect settings from stale background snapshots.

Bulk forms submit only opted-in fields and treat the force pair atomically. Existing create, edit, copy, import and export flows are reused. Application rollback can retain the added columns and extra values; older code ignores the new controls. Disable business settings that depend on the new behavior before rollback.

No deployment, production model calls, Engine project changes or production configuration changes are part of this delivery. See the [verification record](openai-fast-ultrafast-verification.md).
