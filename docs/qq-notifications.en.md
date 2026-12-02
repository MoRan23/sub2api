# QQ notifications and short-term OpenAI accounts

[中文](qq-notifications.md)

The administrator sidebar provides a **QQ notifications** page for account lifecycle notices, committed attribution changes, and account shortage alerts in selected Sub2API groups. Deploy the feature, then configure and enable it as an administrator. This delivery does not configure production automatically or send test messages.

## Short-term account settings

Account creation, editing, and bulk editing support the following `extra` fields for non-shadow OpenAI OAuth business accounts:

| Field | Type and default | Purpose |
| --- | --- | --- |
| `openai_short_term_enabled` | Boolean, default `false` | Disabled means a long-term account |
| `openai_expected_expires_at` | Optional RFC3339 timestamp or `null` | Expected expiry of a short-term account |

The form displays and selects the browser's local time to the minute. Editing the time clears seconds and milliseconds; the API normalizes stored timestamps to UTC. Opening the form leaves existing timestamps unchanged. An account can be marked short-term without an expected expiry. Until a time is supplied, expiry notices and expiry-based deletion do not apply. Disabling short-term mode preserves the timestamp for reuse; explicitly sending `null` clears it.

Partial updates preserve omitted fields. Stale background snapshots cannot overwrite the administrator's latest settings. Imports and bulk updates use the same validation. These fields are rejected for other platforms, account types, and shadow accounts. Duplicating OAuth accounts remains unsupported.

Expected expiry is advisory lifecycle metadata, separate from the existing `expires_at` and `auto_pause_on_expired` settings. Reaching it alone does not pause scheduling. Existing account status, authorization, rate limits, and hard-expiry rules continue to apply.

## Connecting the bot

Administrator page: `/admin/qq-notifications`.

Initial settings:

- Notifications disabled.
- Automatic deletion disabled.
- Empty Access Token and route list.
- Default OneBot HTTP endpoint: `https://ds.huhstsec.top/onebot/http`.

To configure the feature:

1. Enter the bot API Access Token. The management console password and API Access Token are different credentials. The page reports whether a token is configured and offers keep, replace, and clear actions; it never returns the saved token.
2. Run the connection check to read the bot's online status and joined groups. The page shows the group count; an empty response prompts you to check that the bot has joined the destination group. This does not send a group message or save the form.
3. Add routes. Choose a QQ group by name and ID from the searchable dropdown, or enter its ID manually, then select the Sub2API groups to monitor. When multiple routes match the same event and destination, one delivery is created for that QQ group.
4. Save the configuration. A test message can then be sent manually to a destination in a saved enabled route. Before a route is saved, the test section prompts you to add and save one; its dropdown does not list every bot group. Loading or saving the page never sends a test message automatically.
5. Enable notifications. Enable automatic deletion separately if needed. With the master switch off, background notification delivery and automatic deletion remain inactive.

Configuration versions prevent concurrent saves from overwriting each other. Reload if another administrator has saved a newer version. Routes are checked again before sending; removed or no longer matching deliveries are cancelled.

## Lifecycle notices and deletion

Lifecycle processing uses server time and current monitored-group membership. A background check runs every 30 seconds; account state changes are durably queued for the next pass. Saving configuration or manually retrying a delivery wakes the local worker. Backlogs are handled in bounded batches.

| Account condition | Action |
| --- | --- |
| Short-term account is within five minutes of expected expiry and has not expired | Send an approaching-expiry notice |
| OAuth account enters persisted `error` status before expiry | Send an account-error notice and check its monitored groups for shortages |
| Short-term account reaches expected expiry without an error | Send an expired-but-still-usable notice and retain existing scheduling rules |
| Short-term account is expired and in error, with deletion disabled | Send an expired-and-error notice |
| Short-term account is expired and in error, with deletion enabled | Delete it and send a deletion and cost report |
| An expired but usable short-term account later enters error status | Process the error; delete and report if automatic deletion is enabled |

An error means the account's persisted `status=error`. A single failed request, transient network failure, or rate limit alone is not a deletion condition. Long-term OAuth accounts also participate in error notifications, but this feature does not automatically delete them.

Expiry phases are deduplicated for the same expected-expiry timestamp. Changing that timestamp starts a new lifecycle cycle. After a restart, reconciliation processes the current state rather than replaying an already missed five-minute notice. Processing rechecks current settings and status, so an account that has been renewed, made long-term, or recovered is not deleted using stale state.

Deletion soft-deletes the parent and its OpenAI shadow accounts together and removes associated group links, scheduled tests, and scheduling state. Other independent business accounts are not deleted merely because they share authorization. Deletion and its report event commit in one database transaction. If the bot is unavailable, the report remains queued; deletion does not wait for message delivery.

### Cost reporting

Deletion reports summarize currently retained usage records. They include user charges, account costs, request counts, individual parent/shadow totals, a combined total, the earliest retained record, and the reporting cutoff. Account costs reuse the existing billing formula, including separation of Grok's fixed safety-rejection fee from multipliers.

The report covers records already posted when the deletion transaction calculates the totals. Records removed by retention and asynchronous billing not yet posted at that point are outside the report. Later billing does not rewrite a report already sent. Deletion adds no charge and performs no automatic refund.

## Attribution changes and account shortage alerts

OAuth accounts in monitored groups generate a change notice when attribution testing commits a change to model rules, group membership, or scheduling. This covers both long-term and short-term OAuth accounts. Cancelled, skipped, unfinished, awaiting-confirmation, stale, or unchanged results do not generate an account-change notice. API Key and Engine accounts are outside this OAuth notification and shortage policy.

When an account enters error status or a completed test returns a mismatch, the service checks related groups for another available OAuth account with a passing result. Attribution-driven group changes include the relevant monitored groups before and after the change.

Entering or clearing an account-wide rate limit, usage-threshold scheduling hold, or overload also queues a durable health check for its monitored groups. If every passing account is unavailable, the usual shortage notice is sent; a remaining available passing account suppresses it. Extending the same restriction window does not accumulate check events, and a continuous shortage is notified once. Periodic rechecks recognize natural expiry, allowing a new alert after recovery and a later shortage. Recovery before delivery cancels the message. A parent's temporary scheduling hold also rechecks its shadow accounts' groups; a parent's ordinary rate limit does not limit a shadow with independent quota. Model-specific restrictions retain the existing model scheduling behavior.

Enabling notifications, updating routes, and initially applying migration `314_qq_rate_limit_health.sql` queue a check for monitored groups with existing account-wide restrictions. Internal availability events only initiate health checks and never send individual account messages. Reconciliation runs every 30 seconds, followed by the existing delivery queue; without a backlog, a notice normally arrives within 30–60 seconds.

An account qualifies only if it:

- Remains a current, undeleted group member, is active, and has scheduling enabled.
- Meets existing authorization, hard-expiry, rate-limit, overload, temporary scheduling, and authorization-refresh requirements.
- Has its own latest valid completed test marked passed, matching its current authorization; a pass does not expire after 15 minutes.

Valid results include only passed and mismatch. A newer mismatch replaces an older pass. Execution failures, abnormal results, cancelled, skipped, and unfinished jobs do not replace that verdict. An available account whose latest valid result passed still prevents shortage alerts after repeated inconclusive tests. History cleanup preserves the same effective verdict. Accounts with persisted error status or disabled scheduling remain unavailable. Shadows use their own test records and also require usable parent authorization; results are not inherited between accounts. Momentary concurrency saturation does not establish a shortage.

If no account qualifies but an otherwise available, scheduling-enabled OAuth account has a queued, running, or retry-wait attribution test, the shortage alert waits for that result. The job must match the current authorization, and a running job must have a valid lease. Tests on scheduling-disabled, errored, unauthorized, or otherwise unavailable accounts do not suppress alerts. Waiting groups are rechecked every 30 seconds: a valid pass restores health; otherwise an alert is generated after testing ends.

A continuous shortage is notified once. Retesting preserves that outage's deduplication state, so another failed test does not repeat the alert. Recovery resets the state, allowing another alert after a later error or mismatch causes a shortage. Pending shortage deliveries recheck live health before sending: ongoing tests defer delivery and recovery cancels the stale message. The delivery check also uses the latest valid result, so skipped tests after an older pass do not cause a false alert. History cleanup preserves the latest effective OAuth result before its retention window, preventing a large number of skipped jobs from erasing that verdict.

## Delivery, retries, and diagnostics

Events and deliveries persist in PostgreSQL. Workers process bounded batches and coordinate multiple instances through database locks, delivery leases, and claim versions. A failed delivery retries with exponential backoff starting at 30 seconds and capped at 15 minutes. Pending work resumes after restart. Administrators can inspect deliveries and manually requeue eligible retries.

If QQ accepts a message but the server cannot save the acknowledgement, a retry can send the same message again. Group messages contain a stable event ID. The management API exposes delivery IDs, attempt counts, status, send time, and the bot message ID for correlation. Recorded failures use stable categories rather than bot responses containing tokens or internal connection details.

Processed events without unfinished deliveries are cleaned in batches after 30 days. Unfinished deliveries remain retained.

## Administrator API

Every endpoint requires administrator access and disables shared response caching. Prefix: `/api/v1/admin/qq-notifications`.

| Method and path | Purpose |
| --- | --- |
| `GET /config` | Read configuration with the token withheld |
| `PUT /config` | Save versioned settings and token actions |
| `POST /connection-test` | Read-only bot status check |
| `POST /groups` | Read-only bot group listing |
| `POST /test-message` | Explicit administrator test-message action |
| `GET /deliveries` | Cursor-paginated delivery history |
| `POST /deliveries/:id/retry` | Requeue an eligible delivery |

Enabling the feature does not add model probes or modify the Engine project. After deployment, enter the actual token and routes on the administrator page, then enable notifications and automatic deletion as required.
