# TODO: Optimization Audit - Virtroid

Audited 2026-10-29/30 at commit c395011 (main). Scope: the full repository. Every task below is a checkbox with a stable ID: `OA-QUICK-N.M` for quick wins, `OA-DEEP-N.M` for deeper work and `OA-VAL-N.M` for validation. N is the same area in all three.

## Context

### Technology stack, runtime environment and deployment
- **Control plane (one VPS, `deploy/vps/docker-compose.yml`).** HAProxy edge; `virtroidd` (Go: accounts, devices, billing, placement, runtimes, sessions, app catalogue, notification relay, operator console API); PostgreSQL (`backend/internal/store`, schema in `schema.sql`); `virtroid-provisioner` (per-account SEV-SNP VMs on Aleph Cloud, attestation-gated secret release, warm spares, retirement); `virtroid-payments` (USDT TRC20 via TronGrid, sweeps, swaps); Sia `indexd` (own Postgres, 12 GiB limit); Falco and Suricata with `falco-forwarder`.
- **Runtime VM (one per account, Aleph Cloud, 2 vCPU / 4 GiB).** A Nix-built, measured, read-only image (`deploy/aleph`). It runs `virtnoded` (Android container lifecycle, viewer, installs, GNSS, Tor, Sia snapshots), `viewercrypt` (viewer encryption proxy), Tor, and the Android 16 container. The container is LineageOS-based, renders in software (SwiftShader), encodes with C2SoftAvcEnc, and runs `third_party/scrcpy-server`. The Docker store is rebuilt from the image at every boot.
- **Android client (`android-client/app`).** Kotlin app code plus a Java scrcpy viewer (MediaCodec H.264, audio, mic passthrough, camera import) and a notification relay service. `android-client/runtime-agent` runs inside the runtime.
- **Operator console (`operator-console`).** React and Vite, served by `virtroidd`.

### Current performance and known pain points
- **First session start.** About a minute or two. The path is phone, then `virtroidd`, provisioner (warm spare or new VM, boot, attestation, unlock), `virtnoded` (Sia restore, Android boot, installs), and back to the phone (attestation check, connect, first frame).
- **Snapshots.** A mainnet test measured save at 4.8 MiB/s and restore at 18.3 MiB/s (64 MiB).
- **Viewer.** The stream is 752x1600 at about 4 Mbps. Already measured and fixed in the Android image, and not re-reported here:
  - encoder at libavc's fastest preset, an RGBA-to-YUV fast path, and one encoder thread (encoder CPU -53%);
  - UFFD GC off, so the boot image and odex load;
  - blur flags off;
  - wallpaper zoom off.

  Remaining gesture CPU goes to the encoder and to SurfaceFlinger composing the virtual display. 4 vCPUs halve jank, but VMs have 2 as a cost choice. Mic injection drops about 5-8% of audio in 20 ms gaps.
- **Scale.** Tens to low hundreds of accounts and a handful of concurrent sessions, with one VPS as the control-plane ceiling. Costs that matter: Aleph VM hours, Sia storage, TronGrid quota, VPS CPU and RAM, and user-visible latency.

### Scope and method
- **Slices.** 16 independent read-only audits:
  - store (two parts), HTTP API, `virtroidd` loops and catalogue;
  - `virtnoded` lifecycle, snapshots and Sia, viewer stream path, GNSS and persona;
  - provisioner and payments, Android viewer, Android app, scrcpy server and image config;
  - operator console, infrastructure and CI;
  - two cross-cutting sweeps: the Start Session critical path, and operating cost.
- **Verification.** Every candidate was checked against the code by independent reviewers. Critical/High candidates got three reviewers (refute, fix safety, real-world impact) and were kept only if a majority did not refute. Medium/Low candidates got one reviewer covering refute and fix safety. Reviewer corrections are applied: severities, line references, and fixes marked "Fix as corrected by the verifier".
- **Counts.** 153 candidates; 4 refuted and dropped (including a CI-minutes item, since the repository is public and the job takes about a minute). Of the 149 kept, 25 merged into others as duplicates across slices, leaving **124 tasks: 97 quick wins and 27 deeper optimizations.**
- **Diffs.** All 61 diffs in *Proposed Code Changes* pass `git apply --check` against c395011. 37 more were dropped because they did not apply; those items describe the change in prose instead.
- **Out of scope.** Nothing here weakens the security model: attestation, encryption, the one-account-per-VM rule, Tor egress, and the fresh persona at every start are intentional. A planned gap round (upgrade-boot cost, runtime composition, VM memory budget) was not run.

## Optimization Summary

### Overall health
- **Control-plane database.** Healthy at today's scale. Queries are indexed for the hot API paths. The waste is in background sweeps: the session reaper aggregates every session ever recorded every 30 s, retention deletes have no `created_at` index, and nonce pruning runs inside every signed request. Several history tables only grow. Nothing here is urgent; it all compounds with growth.
- **Control-plane API and loops.** Sound, with two reliability gaps. Long-running routes outlive the 30 s read and HAProxy server timeouts (OA-QUICK-2.1), and a few never-acked notifications can block a phone's queue for 7 days (OA-DEEP-2.1).
- **Provisioner, payments and VM cost.** The largest money risk. A ready VM whose node stops reporting is never retired (OA-DEEP-3.1). One slow Aleph CLI call stalls every VM's provisioning step (OA-DEEP-3.3). TronGrid is polled more than needed and without the API key (OA-QUICK-3.1).
- **Runtime node and session start.** Start latency is mostly waiting, not computing. Polling cadences add seconds, provisioner steps run one pass apart, the runtime is reported online only after first-boot extras, and adb calls have no bound.
- **Snapshots and Sia.** Correct but disk-heavy. Restores make three passes over a temp file. Snapshots are staged in RAM-backed TMPDIR on a 4 GiB VM. A same-VM restart re-downloads what the VM just uploaded. A failed upload falls straight back to local disk.
- **Viewer and streaming.** The encoder work already landed. What's left: a rotation stall on the phone (High), decoder and AudioTrack low-latency settings, the encoder declaring 60 fps when it gets ~30, the mic jitter buffer, and edge-relay buffering.
- **Android app.** Main-thread work: PBKDF2 on unlock, log-store rewrites per line, camera reads. Also duplicate polling, and wait loops that keep running in the background.
- **Infrastructure and CI.** Fine. The main item is pruning old releases and images on the VPS.

**Verdict:** no Critical findings, 2 High, 34 Medium and 88 Low. The system is in good shape for its current scale. The highest-value work is closing two cost and reliability holes and cutting start-path waits.

### Top 3 highest-impact improvements
1. **Retire VMs whose node has stopped reporting** (OA-DEEP-3.1, High). Each wedged VM is billed until someone notices, about $41/month per VM.
2. **Keep the stream playing when the runtime's display rotates** (OA-DEEP-6.2, High). Today the reader can wait forever for a new surface and the session looks frozen.
3. **Cut Start Session waits**, together: OA-QUICK-3.4 (chain provisioner steps and poll fast while a VM boots), OA-QUICK-4.3 (report online before first-boot extras), OA-QUICK-4.9 (honour `retry_after`, drop the 5 s readiness step), OA-DEEP-5.1 (restore a same-VM restart locally) and OA-DEEP-8.1 (take `docker load` off the cold-boot path). Expect seconds off every start and tens of seconds off same-VM restarts.

### Biggest risk if no changes are made
Silent cost and stuck sessions as usage grows. Wedged VMs keep billing with no retire rule. One slow provisioner call delays every account's start. Long API calls are cut off by 30 s timeouts. History tables and their 30 s full-table sweeps grow with every session ever run, so VPS load and backup size rise even with flat usage.

## Quick Wins

### 1. Control-plane database

- [ ] **OA-QUICK-1.1 Index created_at for the runtime_logs and security_events retention deletes**:
  - **Category**: DB
  - **Severity**: Medium
  - **Evidence**: [store.go:4363](backend/internal/store/store.go:4363), [store.go:4369](backend/internal/store/store.go:4369), [store.go:4394](backend/internal/store/store.go:4394), [store.go:4396](backend/internal/store/store.go:4396), [schema.sql:538](backend/internal/store/schema.sql:538), [schema.sql:731](backend/internal/store/schema.sql:731) (+8 more). PruneRuntimeLogs runs `DELETE FROM runtime_logs WHERE created_at < $1` every SESSION_REAPER_INTERVAL (30 s). runtime_logs has only idx_runtime_logs_runtime_created_at (runtime_id, created_at DESC), where created_at is not the leading column, so each run is a sequential scan of a table holding up to 2000 rows per runtime (runtimeLogRetentionRows) across every runtime ever created. AppendSecurityEventLimited runs `DELETE FROM security_events WHERE created_at < $1` inside the ingest transaction on every Falco/Suricata event. …
  - **Fix**: Add single-column created_at indexes so both DELETEs become index range scans that usually match nothing. Optionally run the security_events retention only when the per-minute bucket is first created (the upsert returns event_count = 1), which makes it at most once per node per minute.
  - **Impact**: Quiet periods: both tables are small, so the gain is microseconds to a few milliseconds per call. Under a noisy Falco rule: security_events grows toward about 1.2M rows per node (120/min x 7 days). Each ingest then does a full Seq Scan, roughly 100-300 ms of VPS CPU and I/O while the ingest transaction is held open, at 120 or more scans per minute. …
  - **Tradeoffs / risks**: Two extra B-tree indexes add a small cost to each insert. EnsureSchema builds them with a plain CREATE INDEX inside the migration transaction, which blocks writes to these tables while it runs. That is fine at current sizes; on a large table, build with CREATE INDEX CONCURRENTLY beforehand. …
  - **Correctness**: This adds indexes only, so query results do not change. TestPruneRuntimeLogsUsesConfiguredRetention (store_test.go:478) and TestAppendSecurityEventLimitedStopsAfterNodeRateLimit (store_test.go:3797) still apply. …
  - **Validate**: EXPLAIN on both DELETEs against production-sized data: expect Seq Scan now and Index Scan after. pg_stat_user_tables.seq_scan / seq_tup_read for runtime_logs and security_events over an hour.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)
  - **Merged**: also found as "Run the runtime_logs retention DELETE hourly, not on every 30s reaper tick"

- [ ] **OA-QUICK-1.2 Stop pruning nonce tables inside every signed request**:
  - **Category**: DB
  - **Severity**: Low
  - **Evidence**: [store.go:3565](backend/internal/store/store.go:3565), [store.go:3579](backend/internal/store/store.go:3579), [store.go:3606](backend/internal/store/store.go:3606), [store.go:3619](backend/internal/store/store.go:3619), [store.go:3745](backend/internal/store/store.go:3745), [store.go:3758](backend/internal/store/store.go:3758) (+10 more). RememberDeviceRequestNonce, RememberNodeRequestNonce and RememberRuntimeCapabilityNonce each open a transaction, run a table-wide `DELETE FROM <x>_request_nonces WHERE expires_at < NOW()`, then INSERT ... ON CONFLICT DO NOTHING, then COMMIT. That is 4 round trips and a write to every expired row's page, on every authenticated request. Device-signed requests come from every phone call. During a start, MainActivity/ControlsActivity poll runtime state every 1 s (runtimeWaitDelayMs), and the list screen polls entitlement plus states every 2 s (RUNTIME_POLL_DELAY_MS). …
  - **Fix**: Make each Remember*Nonce a single autocommit INSERT ... ON CONFLICT DO NOTHING (atomic on its own). Add a Store.PruneExpiredRequestNonces that deletes expired device and node nonces, and call it from sessionReaperLoop every 30 s. Capability nonces are already pruned there. Optionally fold TouchRuntimeCapability into the capability-nonce INSERT through a CTE, so a capability request writes once.
  - **Impact**: Each signed request saves 3 round trips (BEGIN, DELETE, COMMIT), roughly 0.3-1 ms on the VPS's local Postgres, plus occasional short waits on DELETE row locks when requests run concurrently. With tens to low hundreds of accounts and a handful of live sessions, that is a few hundred fewer statements per minute and slightly less WAL. …
  - **Tradeoffs / risks**: Expired nonces stay up to one reaper interval (30 s) longer, so the nonce tables hold about 5-10 minutes of rows. That is negligible with the existing expires_at indexes.
  - **Correctness**: Replay protection is unchanged. A nonce's expires_at is its signed timestamp + 5 min, and requireSignedRequest, requireNodeRequest and the capability path reject any timestamp more than 5 min from now before inserting the nonce. So once a nonce expires, a replay of it fails the skew check. …
  - **Validate**: pg_stat_statements: count and total_time for `DELETE FROM device_request_nonces`, `node_request_nonces` and `runtime_capability_nonces`. Also check pg_locks / log_lock_waits for waits on those tables during a session start with 2+ VMs reconciling. …
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Merged**: also found as "Record request nonces with one INSERT instead of a 4-round-trip transaction that also sweeps the table"

- [ ] **OA-QUICK-1.3 Answer GetRuntimeState with one query, as ListRuntimeStates already does**:
  - **Category**: DB
  - **Severity**: Low
  - **Evidence**: [store.go:1730](backend/internal/store/store.go:1730), [store.go:1739](backend/internal/store/store.go:1739), [store.go:1753](backend/internal/store/store.go:1753), [store.go:1771](backend/internal/store/store.go:1771), [store.go:1662](backend/internal/store/store.go:1662), [api.go:1479](backend/internal/httpapi/api.go:1479). GetRuntimeState runs three separate autocommit queries. The first reads the runtime row. The second reads the current device session (SELECT id FROM sessions ... ORDER BY updated_at DESC LIMIT 1). The third reads `SELECT EXISTS(...), idleStopAtSQL FROM runtimes AS r WHERE r.id = $1`, which reads the runtimes row again. ListRuntimeStates (store.go:1662-1685) computes the same three things in one statement with scalar subqueries. The phone calls GET /api/v1/me/runtimes/{id}/state every 1 s for the first 30 s of a start, then every 2 s (MainActivity.kt:880-891, ControlsActivity.kt:447-512). …
  - **Fix**: Fold the two session subqueries and idleStopAtSQL into the runtime SELECT, aliased r, as in ListRuntimeStates. (Diff: see OA-QUICK-1.3 under Proposed Code Changes.)
  - **Impact**: Saves 2 DB round trips (sub-millisecond each on the local compose network) per state poll, about 75 polls per 1-2 minute start for each phone. That is roughly 150 fewer small queries per start and maybe 1 ms less latency per request. This is negligible at the current scale; the benefit is mostly code consistency with ListRuntimeStates and a single-snapshot result.
  - **Tradeoffs / risks**: Slightly larger SQL; it matches the existing ListRuntimeStates statement, so the pattern is already in use.
  - **Correctness**: Same predicates, same ownership filter (account_id + id + deleted_at IS NULL), and the same buildRuntimeState inputs. ErrRuntimeNotFound still comes from sql.ErrNoRows. …
  - **Validate**: pg_stat_statements calls per GET .../state; HTTP latency of the endpoint before and after; run the runtime_idle integration test with VIRTROID_TEST_DATABASE_URL.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Classification**: Reuse Opportunity · **Removal safety**: Needs Verification · **Reuse scope**: local file

- [ ] **OA-QUICK-1.4 Remove duplicate balance and trial-seconds queries from the entitlement summary**:
  - **Category**: DB
  - **Severity**: Low
  - **Evidence**: [store.go:3023](backend/internal/store/store.go:3023), [store.go:3030](backend/internal/store/store.go:3030), [store.go:3090](backend/internal/store/store.go:3090), [store.go:3125](backend/internal/store/store.go:3125), [store.go:3133](backend/internal/store/store.go:3133), [billing.go:281](backend/internal/store/billing.go:281) (+1 more). GetAccountEntitlementSummary runs up to 8 sequential autocommit queries: account_entitlements, runtime counts, runtime_start_events in the last 24 h, trialRuntimeSecondsUsed, accountStorageBytesUsed (with a JSON decode per manifest), accountBalance, then paidBalanceCheck. trialRuntimeSecondsUsed re-reads the account_entitlements row the first query already fetched. paidBalanceCheck calls accountBalance again, a second `SUM(amount_micro)` over the account's whole ledger, which the code already holds in `balance`. …
  - **Fix**: Select trial_runtime_seconds_used in the first query, and compare the balance already fetched instead of calling paidBalanceCheck. A further step: fold the runtime counts and the 24-hour start count into the first statement as scalar subqueries, which would make it 3-4 round trips in all. (Diff: see OA-QUICK-1.4 under Proposed Code Changes.)
  - **Impact**: Each GET /me/entitlement saves one primary-key read for every account, and paid accounts with pricing on also save one SUM over the account's ledger. That is 1 of 5 round trips for trial accounts and 2 of 8 for paid ones. The saving is on the order of 0.1-1 ms of database time per request. …
  - **Tradeoffs / risks**: None. The summary is not transactional today either, so dropping the second balance read removes a possible disagreement between BalanceMicro and the start-block decision rather than adding one.
  - **Correctness**: paidBalanceCheck returns ErrRuntimeBalance exactly when pricing.Enabled() && source=='paid' && (balance < minimum || balance <= 0). Both guards already hold inside this branch (`strings.EqualFold(source, "paid")` and `s.pricing.Enabled()`), so the inline comparison is equivalent. …
  - **Validate**: pg_stat_statements calls for `SELECT COALESCE(SUM(amount_micro)` and `SELECT trial_runtime_seconds_used` per /me/entitlement request; run billing_integration_test.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-1.5 Move notification-delivery pruning out of the per-delivery path (it seq-scans)**:
  - **Category**: DB
  - **Severity**: Low
  - **Evidence**: [store.go:3376](backend/internal/store/store.go:3376), [store.go:3392](backend/internal/store/store.go:3392), [store.go:3419](backend/internal/store/store.go:3419), [store.go:3435](backend/internal/store/store.go:3435), [schema.sql:689](backend/internal/store/schema.sql:689), [schema.sql:693](backend/internal/store/schema.sql:693) (+8 more). Every EnqueueRuntimeNotificationDelivery (and EnqueueSecurityNoticeDelivery) opens a transaction and runs `DELETE FROM runtime_notification_deliveries WHERE expires_at < NOW() OR (delivered_at IS NOT NULL AND delivered_at < NOW() - INTERVAL '24 hours')` before its INSERT. receiveRuntimeNotification calls it once per subscribed device for every Android notification the runtime agent forwards (rate limit 120/min per runtime). delivered_at has no index; the only indexes are the partial (device_id, created_at) WHERE delivered_at IS NULL and (expires_at). …
  - **Verifier correction**: 1. Line numbers and code are accurate. 2. The correctness note says no sqlmock test asserts the DELETE. That is wrong: backend/internal/store/store_test.go:3911-3916 (TestEnqueueSecurityNoticeDeliveryUsesNodeDeviceDedupe) expects ExpectBegin, …
  - **Fix**: Apply the proposed diff to both Enqueue functions. Add PruneNotificationDeliveries(ctx) (int64, error), which runs the four single-predicate DELETEs and sums RowsAffected. Add the two partial delivered_at indexes. In backend/cmd/virtroidd/main.go sessionReaperLoop, after the PruneRuntimeLogs block, add: `prunedDeliveries, err := pg.PruneNotificationDeliveries(ctx); if err != nil { log.Printf("notification delivery retention sweep failed: %v", err) }` with no return, and optionally include prunedDeliveries in the summary log. Update store_test.go TestEnqueueSecurityNoticeDeliveryUsesNodeDeviceDedupe to expect only the INSERT, with no Begin, DELETE or Commit. Add a sqlmock test asserting PruneNotificationDeliveries issues the four DELETEs. (Fix as corrected by the verifier.)
  - **Impact**: At today's scale (tens to low hundreds of accounts, the table at most thousands of rows), each enqueue saves about 3 round trips and a sub-millisecond scan, roughly 0.5-2 ms per notification per device, and no longer takes delete row locks. …
  - **Tradeoffs / risks**: Expired and old delivered rows linger up to 30 s longer. Two small partial indexes add a little write cost on ack (UPDATE delivered_at).
  - **Correctness**: ListPendingNotificationDeliveries already filters `delivered_at IS NULL AND expires_at > NOW()` (store.go:3477, 3482), so rows awaiting pruning are never streamed. …
  - **Validate**: EXPLAIN (ANALYZE, BUFFERS) on the current DELETE against a table seeded with ~100k delivered rows: expect a Seq Scan. Track pg_stat_user_tables.seq_scan for runtime_notification_deliveries per notification. …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)
  - **Merged**: also found as "Stop sweeping the whole delivery table inside every notification enqueue"

- [ ] **OA-QUICK-1.6 Keep pooled connections idle instead of closing all but 4**:
  - **Category**: DB
  - **Severity**: Low
  - **Evidence**: [store.go:883](backend/internal/store/store.go:883), [store.go:884](backend/internal/store/store.go:884), [store.go:885](backend/internal/store/store.go:885). New() sets SetMaxOpenConns(12), SetMaxIdleConns(4), SetConnMaxLifetime(30m) and no SetConnMaxIdleTime. virtroidd is the only long-running pool (virtroid-admin is a CLI). Concurrent DB work comes from the phone polls (each signed request makes 4+ sequential round trips today), node reconcile and transition polls from every VM, notification streams polling every 15 s per device, the 30 s reaper transaction, the per-minute usage meter, and the hourly catalog sync.
  - **Fix**: Set the idle pool equal to the open limit, and expire idle connections by idle time rather than closing them on release. (Diff: see OA-QUICK-1.6 under Proposed Code Changes.)
  - **Impact**: Small. At most a few milliseconds saved on the occasional request that would otherwise dial a new connection after a burst of more than 4 concurrent queries. At current scale this is probably rare. It is effectively free, and its value grows as concurrent sessions and VMs increase.
  - **Tradeoffs / risks**: Up to 12 idle Postgres backends instead of 4 while traffic is bursty; they are reclaimed after 5 minutes idle.
  - **Correctness**: Pool tuning only; no query or transaction semantics change.
  - **Validate**: db.Stats(): watch MaxIdleClosed and WaitCount (expose via the existing observability or a debug log); also pg_stat_database / log_connections for connection churn during a session start with several VMs reconciling.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: PLAUSIBLE (one adversarial review)

- [ ] **OA-QUICK-1.7 Remove the no-op account SELECT in CreateRuntime**:
  - **Category**: Dead code / Reuse
  - **Severity**: Low
  - **Evidence**: [store.go:1575](backend/internal/store/store.go:1575), [store_test.go:1949](backend/internal/store/store_test.go:1949). `if _, err := tx.ExecContext(ctx, `SELECT 1 FROM accounts WHERE id = $1 AND deleted_at IS NULL`, accountID); err != nil {` ExecContext discards the rows, so a missing or deleted account still returns err == nil and nothing is checked. It takes no lock either (no FOR UPDATE). The real gate is ensureRuntimeCreateEntitlementTX, which does `SELECT ... FROM account_entitlements ... FOR UPDATE` and returns ErrRuntimeEntitlement when the row is gone. DeleteAccount removes that row (store.go:1263).
  - **Fix**: Delete the statement (behaviour-neutral), and update the sqlmock expectation at store_test.go:1949. If an explicit account check is wanted, replace it with QueryRowContext(...).Scan and return ErrAccountNotFound. That changes the error a deleted account sees, so it is a behaviour change to decide separately.
  - **Impact**: One fewer database round trip (well under a millisecond on the local Postgres) per CreateRuntime call. That call is rare, so the runtime effect is negligible. The main gain is clarity: a line that looks like an account check but checks nothing is gone.
  - **Tradeoffs / risks**: None.
  - **Correctness**: ExecContext on a SELECT can only fail on a database or connection error, never on missing rows, so removing it changes no outcome. A deleted account is still refused by ensureRuntimeCreateEntitlementTX (ErrRuntimeEntitlement), because DeleteAccount deletes account_entitlements in the same transaction that soft-deletes …
  - **Validate**: go test ./internal/store -run CreateRuntime
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Classification**: Dead Code · **Removal safety**: Safe · **Reuse scope**: local file

- [ ] **OA-QUICK-1.8 Stop the 30 s session reaper aggregating every session ever recorded, and index its capability sweeps**:
  - **Category**: DB
  - **Severity**: Low
  - **Evidence**: [store.go:6496-6524](backend/internal/store/store.go:6496), [store.go:8040-8087](backend/internal/store/store.go:8040), [store.go:53](backend/internal/store/store.go:53), [store.go:65](backend/internal/store/store.go:65), [schema.sql:775](backend/internal/store/schema.sql:775), [schema.sql:778](backend/internal/store/schema.sql:778) (+10 more). ReapStaleSessions runs every SessionReaperInterval (default 30 s, main.go:144-151), so 2,880 times a day, in one transaction. Its idle-stop statement starts `WITH latest_session AS (SELECT runtime_id, MAX(updated_at) AS last_session_at FROM sessions GROUP BY runtime_id)` and LEFT JOINs that to runtimes (store.go:6497-6505). Nothing ever deletes from sessions: the only writes are INSERT per viewer connect (store.go:7180, 7271) and status UPDATEs; there is no `DELETE FROM sessions` anywhere in the repo. …
  - **Fix**: Apply the finding's store.go and schema.sql changes: 1. Replace the latest_session CTE with `LEFT JOIN LATERAL (SELECT MAX(s.updated_at) AS last_session_at FROM sessions s WHERE s.runtime_id = r.id) ls ON TRUE`. 2. Change `FOR UPDATE` to `FOR UPDATE OF r`. 3. Add `idx_sessions_runtime_updated_at ON sessions (runtime_id, updated_at DESC)`. 4. Add `idx_runtime_capabilities_unrevoked_expires_at ON runtime_capabilities (expires_at) WHERE revoked_at IS NULL`. 5. Also update store_test.go:4011, changing `mock.ExpectQuery("WITH latest_session")` to `mock.ExpectQuery("WITH candidates AS")`, so the sqlmock test still matches the reaper's idle-stop statement. … (Fix as corrected by the verifier.)
  - **Impact**: Today the gain is small. With roughly 100k-400k session rows after a year, each tick saves on the order of 10-80 ms of Postgres CPU and buffer reads, and the reaper transaction, which holds FOR UPDATE locks on idle candidates, gets shorter. …
  - **Tradeoffs / risks**: Two more indexes to maintain on session and capability writes: a few per viewer connect and heartbeat, which is negligible. idx_sessions_runtime_id becomes a redundant prefix of the new index and could be dropped later; keep it for now so the FK cascade plan is unchanged. …
  - **Correctness**: LATERAL MAX without GROUP BY always yields one row (NULL when the runtime has no sessions). That is exactly what the LEFT JOIN to the grouped CTE produced, so idleRuntimeLastActivitySQL sees the same ls.last_session_at. Before, FOR UPDATE locked only r because WITH queries are exempt from locking clauses; …
  - **Validate**: On the VPS: `EXPLAIN (ANALYZE, BUFFERS)` the reaper's candidates statement and the two capability UPDATEs, before and after (run them in a transaction and ROLLBACK). Look for HashAggregate over sessions and Seq Scan on runtime_capabilities going away. …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)
  - **Merged**: also found as "Limit the session reaper's MAX(updated_at) aggregate to running runtimes instead of the whole sessions table"; "Stop full-table scans every 30 s in the session reaper"

- [ ] **OA-QUICK-1.9 Look up deleted VMs by primary key in the per-minute reconcile instead of hashing all of them**:
  - **Category**: DB
  - **Severity**: Low
  - **Evidence**: [provisioning.go:588-623](backend/internal/store/provisioning.go:588), [provisioning.go:551-560](backend/internal/store/provisioning.go:551), [main.go:241](backend/cmd/virtroidd/main.go:241). ReconcileProvisionedVMs runs every minute under the global provisioning lock. Its runtime-reset statement selects live runtimes `AND (host_id IN (SELECT id FROM provisioned_vms WHERE state = 'deleted') OR blob_host_id IN (SELECT id FROM provisioned_vms WHERE state = 'deleted'))` (provisioning.go:595-597). Because of the OR, the planner cannot use a semi-join and evaluates two hashed SubPlans, each built from every VM ever deleted. That set grows with every 30-minute retire, roughly a VM per account per day of use, and is never pruned. …
  - **Verifier correction**: The IN lines are 596-597, not 595-597; the statement itself spans 588-623. The account-deleted UPDATE (provisioning.go:551-556) does not have to scan every provisioned_vms row, deleted ones included. …
  - **Fix**: Correlate on the live runtime and probe provisioned_vms_pkey: `AND (host_id IS NOT NULL OR blob_host_id IS NOT NULL) AND EXISTS (SELECT 1 FROM provisioned_vms v WHERE v.state = 'deleted' AND (v.id = runtimes.host_id OR v.id = runtimes.blob_host_id))`. The work becomes O(live runtimes with a host). Optionally add `AND p.state <> 'deleted'` to the account-deleted UPDATE so it can use idx_provisioned_vms_live. That changes only retire_reason on rows that are already deleted, so confirm nothing reads that. (Diff: see OA-QUICK-1.9 under Proposed Code Changes.)
  - **Impact**: At today's tens to hundreds of accounts, provisioned_vms likely holds thousands to a few tens of thousands of deleted rows. That means two seq scans plus hash builds of a few milliseconds each per minute, so the effect is negligible now. …
  - **Tradeoffs / risks**: None material. A correlated SubPlan with a BitmapOr on the primary key per row is the expected plan; confirm with EXPLAIN.
  - **Correctness**: NULL host_id or blob_host_id never matched `IN (...)` before and never matches `v.id = NULL` now. A runtime referencing a deleted VM through either column matches in both versions. …
  - **Validate**: `EXPLAIN (ANALYZE, BUFFERS)` the affected CTE's SELECT on the VPS, before and after. Expect 'hashed SubPlan' over provisioned_vms to change to Index Scan on provisioned_vms_pkey. …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-1.10 Index the operator overview's 24-hour activity and incident queries**:
  - **Category**: DB
  - **Severity**: Low
  - **Evidence**: [operator.go:151-156](backend/internal/store/operator.go:151), [operator.go:172-184](backend/internal/store/operator.go:172), [operator_services.go:98-116](backend/internal/store/operator_services.go:98), [schema.sql:787-790](backend/internal/store/schema.sql:787). Each Observatory overview load (operatorapi/api.go:149-161, on demand; the console does not auto-poll) runs six buckets, each with two correlated COUNTs: `SELECT COUNT(*) FROM sessions s WHERE s.created_at >= b.bucket AND ...` and `SELECT COUNT(*) FROM runtime_start_events e WHERE e.created_at >= b.bucket ...` (operator.go:181-182). sessions has no created_at index, and runtime_start_events' only index leads with account_id (schema.sql:790), so that is 12 full scans of two unpruned tables. …
  - **Fix**: Add created_at indexes so each bucket COUNT is an index range scan, and an expression index for the incident ordering. Alternatively, rewrite the activity query as one pass per table over the last 24 h, grouped by bucket. Once history pruning lands, these matter even less.
  - **Impact**: Negligible today: the overview probably takes milliseconds to tens of milliseconds at the current row counts, and the page is operator-only and loaded on demand. Overview latency stays flat as session and start-event history grows. Write cost is one extra index entry for each session insert and each start event. …
  - **Tradeoffs / risks**: Three more indexes, written on each session insert, start event and security event: tiny at these rates. Skip the sessions and start-event indexes if the history-pruning finding is implemented and the tables stay small.
  - **Correctness**: Index-only change; query results are identical. Covered by the operatorapi tests and the OperatorSnapshot usage in store tests.
  - **Validate**: `EXPLAIN ANALYZE` the activity query and the incidents query on the VPS, before and after. Time the /operator overview endpoint.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-1.11 Remove the unused Store.HostPublicKey**:
  - **Category**: Dead code / Reuse
  - **Severity**: Low
  - **Evidence**: [store.go:4579-4597](backend/internal/store/store.go:4579), [schema.sql:398-403](backend/internal/store/schema.sql:398), [schema.sql:570-575](backend/internal/store/schema.sql:570), [schema.sql:768](backend/internal/store/schema.sql:768). `grep -rn HostPublicKey` across the whole repo (Go, Kotlin/Java, scripts, deploy, CI; worktree copies excluded) finds only its definition at store.go:4579. No interface in httpapi or operatorapi declares it, and no test calls it. Related legacy schema: account_app_selections is still created (schema.sql:398) with an index (schema.sql:768), copied into runtime_app_selections and then emptied with `DELETE FROM account_app_selections` on every startup (schema.sql:570-575). No Go code reads or writes it.
  - **Fix**: Delete HostPublicKey. ErrHostNotFound is still used by getBlobKeyHostTX and RuntimeBlobKeyTarget. Later, once no rollback target writes account_app_selections, drop the migration block, the index and the table. (Diff: see OA-QUICK-1.11 under Proposed Code Changes.)
  - **Impact**: Maintenance only: 20 fewer lines and no runtime or performance effect. Dropping the legacy table later would save an INSERT...SELECT and a DELETE on an empty table at each virtroidd startup. Each is sub-millisecond, so the saving is negligible.
  - **Tradeoffs / risks**: None for HostPublicKey. Dropping account_app_selections makes rolling back to a pre-runtime-selections binary impossible, so do that part only after confirming no such rollback target remains.
  - **Correctness**: No callers anywhere in the repo, so removing it cannot change behaviour. `go build ./...` and `go vet ./...` from backend/ confirm. The table removal needs verification against the release and rollback history.
  - **Validate**: `cd backend && go build ./... && go vet ./...` after removal; repo-wide grep for HostPublicKey returns nothing.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Classification**: Dead Code · **Removal safety**: Safe · **Reuse scope**: local file

- [ ] **OA-QUICK-1.12 Index sessions(runtime_id, updated_at) and bound the never-pruned sessions table**:
  - **Category**: DB
  - **Severity**: Low
  - **Evidence**: [store.go:57](backend/internal/store/store.go:57), [store.go:65](backend/internal/store/store.go:65), [store.go:1681](backend/internal/store/store.go:1681), [store.go:1778](backend/internal/store/store.go:1778), [schema.sql:604](backend/internal/store/schema.sql:604), [schema.sql:778](backend/internal/store/schema.sql:778) (+1 more). Every viewer connect inserts a new sessions row (INSERT ... ON CONFLICT (runtime_id) WHERE status IN ('pending','active'), store.go:7179). Ended sessions are only re-marked closed, stale or expired, and nothing deletes them (grep found no `DELETE FROM sessions`). idleStopAtSQL (store.go:57-68) computes `SELECT MAX(viewed.updated_at) FROM sessions viewed WHERE viewed.runtime_id = r.id` for every runtime in ListRuntimeStates and GetRuntimeState, which the phone polls every 1-2 s during transitions. The only matching index is idx_sessions_runtime_id (runtime_id), so the MAX reads every historical session of that runtime from the heap. …
  - **Fix**: (1) In schema.sql after line 778, add `CREATE INDEX IF NOT EXISTS idx_sessions_runtime_updated_at ON sessions (runtime_id, updated_at);`. Optionally drop idx_sessions_runtime_id later. idleStopAtSQL then becomes a one-row index probe with no code change. (2) In ReapStaleSessions, remove the latest_session CTE and the LEFT JOIN. Define the last-activity expression with a correlated scalar subquery, e.g. `GREATEST(COALESCE((SELECT MAX(s.updated_at) FROM sessions s WHERE s.runtime_id = r.id), r.started_at, r.created_at), COALESCE(r.started_at, r.created_at))`. Share it as a constant with idleStopAtSQL so the two cannot drift apart. Keep `FOR UPDATE` (or narrow it to `FOR UPDATE OF r`). … (Fix as corrected by the verifier.)
  - **Impact**: Small at the current scale. A runtime with a few thousand ended sessions costs about 1 ms per 2 s poll today, and the index makes that about 0.05 ms. The reaper's full-table aggregate (perhaps 10-50 ms per tick at around 100k rows after a year) becomes a few index probes. The prune caps table and index growth. …
  - **Tradeoffs / risks**: One more index to maintain on a table that gets heartbeat updates every 20 s per active session; updated_at changes break HOT updates for those rows. Measure write amplification. Pruning loses long-term session history; …
  - **Correctness**: The index alone changes no results. Pruning only ended sessions older than the window cannot affect idle logic: idleRuntimeLastActivitySQL and idleStopAtSQL take GREATEST(last session, started_at), and a running runtime's started_at is newer than any pruned row whenever the window exceeds the longest run. …
  - **Validate**: `SELECT runtime_id, COUNT(*) FROM sessions GROUP BY 1 ORDER BY 2 DESC LIMIT 5` in production to see how much history has built up. EXPLAIN (ANALYZE, BUFFERS) on the ListRuntimeStates statement and on the reaper's latest_session CTE, before and after the index.
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)


### 2. Control-plane API, background loops and operator console

- [ ] **OA-QUICK-2.1 Give long-running API routes deadlines that fit them (ReadTimeout 30s, WriteTimeout 60s and HAProxy timeout server 30s are shorter than the work)**:
  - **Category**: Reliability
  - **Severity**: Medium
  - **Evidence**: [main.go:78](backend/cmd/virtroidd/main.go:78), [main.go:79](backend/cmd/virtroidd/main.go:79), [main.go:80](backend/cmd/virtroidd/main.go:80), [haproxy.cfg:23](deploy/vps/haproxy.cfg:23), [haproxy.cfg:51](deploy/vps/haproxy.cfg:51), [api.go:121](backend/internal/httpapi/api.go:121) (+10 more). virtroidd's http.Server sets `ReadTimeout: 30 * time.Second` (main.go:79), the deadline for the whole request including its body, and `WriteTimeout: 60 * time.Second` (main.go:80), counted from the end of the headers. HAProxy's defaults have `timeout server 30s` (haproxy.cfg:23), and `backend virtroidd_api` (haproxy.cfg:51) does not override it. The handlers expect much longer. Sealed imports allow 32 MiB plus 512 bytes (`maxRuntimeFileImportBytes`/`maxRuntimeVideoImportBytes`, api.go:121-123). …
  - **Verifier correction**: - Session create is POST /api/v1/me/runtimes/{id}/session, not /sessions. Relay-token is POST /api/v1/me/sessions/{id}/relay-token, at api.go:2442 (its prepareViewer call is around 2474). - The haproxy virtroidd_api backend starts at line 50; …
  - **Fix**: Make the timeouts agree from end to end, phone to edge to virtroidd to VM: 1. In importMyRuntimeMedia, call http.NewResponseController(w).SetReadDeadline(now + ~110s) before requireRuntimeCapabilityRequest, and set a write deadline of read deadline + runtimeMediaProxyTimeout. Alternatively, cut runtimeMediaProxyTimeout so the whole call fits inside the client's 120s callTimeout. 2. In createMyRuntimeSession and issueMySessionRelayToken, set a write deadline of viewerPrepareProxyTimeout + 30s. 3. Add `timeout server 150s` to `backend virtroidd_api` only. 4. On the client (VirtroidApi.kt:312-315), use a derived OkHttpClient with callTimeout and readTimeout of about 3 min for the /files, /photos, /videos, /session and /relay-token calls only. … (Fix as corrected by the verifier.)
  - **Impact**: This is a real bug in one feature, not a performance fix. Today a sealed import must finish uploading within 30s. A 32 MiB video or file needs an uplink of about 9 Mbit/s, and a 16 MiB photo about 4.5 Mbit/s. Many LTE uplinks fall below that, and those imports fail outright with a 400 that looks like a client error. …
  - **Tradeoffs / risks**: An unauthenticated client can hold one connection on an import route for up to 3 minutes by sending the body slowly. The body is still capped at 32.5 MiB by withJSON. Add an HAProxy per-source connection limit for /files, /photos and /videos if that matters. …
  - **Correctness**: No change to authentication, sealing or attestation. ResponseController deadlines override the connection deadlines for the current request only, which is the documented net/http behaviour, and the observability responseRecorder implements Unwrap (observability.go:387) so the calls reach the connection. …
  - **Validate**: Throttle a phone or emulator to 5 Mbit/s uplink and import a 30 MiB video: today expect a 400 after about 30 s, and with the fix a 2xx. …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (three-lens adversarial review)

- [ ] **OA-QUICK-2.2 Send an ETag with demo assets so must-revalidate ends in 304, not a full re-download**:
  - **Category**: Network
  - **Severity**: Low
  - **Evidence**: [api.go:604](backend/internal/demoapi/api.go:604), [api.go:618-626](backend/internal/demoapi/api.go:618), [index.html:8-9](backend/internal/demoapi/web/index.html:8), [index.html:48-51](backend/internal/demoapi/web/index.html:48), [styles.css:27](backend/internal/demoapi/web/styles.css:27), [api.go:604-627](backend/internal/demoapi/api.go:604) (+1 more). serveAsset sets `Cache-Control: public, max-age=0, must-revalidate` on every non-index asset (api.go:624), then calls `http.ServeContent(w, r, path, time.Time{}, bytes.NewReader(content))` (api.go:626). Because modtime is the zero time, ServeContent sends no Last-Modified, and no ETag is set anywhere. So the browser has nothing to revalidate with: If-None-Match and If-Modified-Since never match, and every revalidation returns 200 with the whole body. …
  - **Fix**: Compute a strong ETag for each embedded asset once (sha256 of the embedded bytes, cached by path, since the embedded files cannot change while the binary runs) and set it before ServeContent. ServeContent already handles If-None-Match and answers 304. Keep the must-revalidate policy, which stays correct across releases because a new binary gives changed files new ETags. Add a test: GET /demo/app.js, then send the returned ETag as If-None-Match and expect 304.
  - **Impact**: A returning visitor's reload of /demo/ drops from about 1.38 MB of asset bodies to six 304 responses of a few hundred bytes each. That is a small saving in VPS egress and TLS and Go CPU at the current traffic, plus faster reloads. Nothing changes for first-time visitors or for runtime sessions.
  - **Tradeoffs / risks**: One sha256 per asset per process lifetime (about 1.4 MB hashed once). fs.ReadFile still copies the file on each request, including 304s, which is negligible.
  - **Correctness**: Cache policy and paths are unchanged, and index.html keeps no-store. The ETag is derived only from public embedded bytes, so it adds no tracking identifier. The map's keys are limited to embedded file paths because unknown paths fall back to index.html, which takes the no-store branch. …
  - **Validate**: curl -sI https://<host>/demo/assets/session-viewer.png shows no ETag or Last-Modified today. After the fix, curl -sI -H 'If-None-Match: <etag>' should return 304. In browser devtools, reload /demo/ and compare transferred bytes before and after.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Merged**: also found as "Give demo static assets an ETag so must-revalidate returns 304 instead of resending 1.4 MB"

- [ ] **OA-QUICK-2.3 Re-encode the demo's oversized background screenshots (908 KB and 362 KB PNGs)**:
  - **Category**: Network
  - **Severity**: Low
  - **Evidence**: [session-viewer.png](backend/internal/demoapi/web/assets/session-viewer.png), [observatory.png](backend/internal/demoapi/web/assets/observatory.png), [my-runtimes.png](backend/internal/demoapi/web/assets/my-runtimes.png), [index.html:47-52](backend/internal/demoapi/web/index.html:47), [styles.css:12](backend/internal/demoapi/web/styles.css:12), [styles.css:27](backend/internal/demoapi/web/styles.css:27) (+1 more). session-viewer.png is 1080x2400 RGBA and 907,636 bytes. my-runtimes.png is 1080x2400 and 82,932 bytes. observatory.png is 1440x1650 RGB and 362,205 bytes. Their rendered size is small. .device-layer is `width: calc(var(--phone-w) * .87)` with `--phone-w: clamp(250px, 24vw, 356px)`, so at most about 310 CSS px (about 620 device px at 2x), drawn at `opacity: .32` with `filter: saturate(.5) brightness(.62)`. .ambient__console draws observatory.png at `opacity: .14` with a mask. These images are fetched on every demo page view.
  - **Fix**: Resize to 720 px wide (observatory.png to about 1200 px) and re-encode as WebP q75-80, or JPEG, since the layers sit on an opaque #0d110e background. Update the three references (index.html:48, index.html:51, styles.css:27). Keep aspect-ratio 1080/2400 in CSS, which still matches 720x1600. Example: `cwebp -resize 720 0 -q 78 session-viewer.png -o session-viewer.webp`.
  - **Impact**: Demo image bytes per page view fall from about 1.35 MB to about 120-200 KB, roughly 85-90% less. Because the current headers allow no 304, this saving applies to every visit, not only the first. virtroidd's embedded binary also shrinks by about 1.1 MB. VPS bandwidth and CPU barely change at the current traffic; the visible gain is load time for demo visitors on mobile networks.
  - **Tradeoffs / risks**: Lossy re-encoding is slightly softer, which can't be seen at opacity .14-.32 with the brightness and saturate filters. WebP needs a modern browser, which every browser the demo already targets supports.
  - **Correctness**: The change is presentation only. CSP `img-src 'self' data:` already allows same-origin WebP. TestDemo* only checks /demo/ and app.js, not image names.
  - **Validate**: Check the file sizes after re-encoding (ls -l). Compare transferred bytes in the devtools network panel for an uncached /demo/ load, and compare screenshots before and after at 1x and 2x to confirm no visible difference.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-2.4 Delete the unreferenced welcome.mp4 and welcome-poster.png embedded in virtroidd**:
  - **Category**: Dead code / Reuse
  - **Severity**: Low
  - **Evidence**: [welcome.mp4](backend/internal/demoapi/web/assets/welcome.mp4), [welcome-poster.png](backend/internal/demoapi/web/assets/welcome-poster.png), [api.go:32-33](backend/internal/demoapi/api.go:32). `//go:embed web` (demoapi/api.go:32) embeds every file under web/, including assets/welcome.mp4 (228,191 B) and assets/welcome-poster.png (237,530 B, 720x1600). A repo-wide grep for `welcome-poster` and `welcome.mp4` (all tracked dirs, deploy/, android-client/, .github, tests, plus the untracked video/ dir) finds no references. demo index.html, app.js, stream-bridge.js and styles.css reference only my-runtimes.png, session-viewer.png, observatory.png and virtroid-icon.png. Both files came in with c6b0f66 and have no users.
  - **Fix**: Delete both files. Nothing else changes.
  - **Impact**: The virtroidd binary and image shrink by about 465 KB (about 454 KiB), and /demo/assets loses two public URLs. Nothing changes at runtime, apart from saving bandwidth if anything does fetch those URLs.
  - **Tradeoffs / risks**: None, unless someone links to these URLs from outside the repo, which can't be verified from here.
  - **Correctness**: Nothing in code, tests, or deploy references these files. A request for a removed path falls back to index.html (serveAsset api.go:609-617), the same behavior as any unknown path. Covered by go test ./internal/demoapi/....
  - **Validate**: `go build ./cmd/virtroidd` and compare binary sizes before and after. Run `rg -n 'welcome-poster|welcome\.mp4'` to recheck for references.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Classification**: Dead Code · **Removal safety**: Safe · **Reuse scope**: local file

- [ ] **OA-QUICK-2.5 Refresh the operator overview on a visibility-aware timer; today it is fetched once and labelled "Live"**:
  - **Category**: Reliability
  - **Severity**: Low
  - **Evidence**: [App.tsx:1488-1504](operator-console/src/App.tsx:1488), [App.tsx:278](operator-console/src/App.tsx:278), [App.tsx:736](operator-console/src/App.tsx:736), [api.go:169](backend/internal/operatorapi/api.go:169), [services.go:310-321](backend/internal/operatorapi/services.go:310). App loads getSession and then getOverview once in a `useEffect(..., [])` (App.tsx:1488-1504). No interval or refetch exists anywhere: grep finds no setInterval or setTimeout outside the preview fixture delay. Sessions last up to 8 h (api.go:96-99), yet the Topbar always shows `<StatusDot status="good" /> Live` (App.tsx:278) and the hero says `Updated just now` (App.tsx:736). On the server, siaMonitor.current() only starts a refresh in the background and returns the old status (services.go:313-320). …
  - **Fix**: Add a refresh effect that runs while authenticated in live mode. Use setTimeout chaining, which avoids overlapping requests. Skip the fetch while document.visibilityState is hidden, abort on unmount, keep the last snapshot on transient errors, and return to the login screen on 401. Replace the hard-coded "Updated just now" with the snapshot time. Optionally, also refetch right away on visibilitychange to visible. (Diff: see OA-QUICK-2.5 under Proposed Code Changes.)
  - **Impact**: Operator data is at most about 30 s old while the tab is visible, instead of frozen for up to the 8 h session. The Sia status is current from the second poll on. Load is about 2 small /operator/v1/overview requests per minute per visible tab: 3 store calls with LIMITed queries, which is negligible at tens to hundreds of accounts. There is no user-facing runtime or cost impact; …
  - **Tradeoffs / risks**: A refresh re-renders the whole tree every 30 s. That is negligible: lists are capped server-side at 25 runtimes, 12 incidents, 20 deposits, 50 balances and 100 VMs. …
  - **Correctness**: The change is read-only polling of the same authenticated endpoint, with the same cookie, CSP (connect-src 'self') and no-store responses. A 401 still routes to LoginScreen, and logout sets authenticated=false, which runs the effect's cleanup. Preview mode (no live API) is excluded. …
  - **Validate**: With the console open in devtools, look at the network panel: today there is exactly one /operator/v1/overview per load. After the fix there should be one every 30 s while the tab is visible and none while it is hidden. …
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-2.6 Compress the console's JS and CSS at the edge (276 KB JS and 55 KB CSS go out uncompressed)**:
  - **Category**: Network
  - **Severity**: Low
  - **Evidence**: [api.go:220-240](backend/internal/operatorapi/api.go:220), [haproxy.cfg:51-52](deploy/vps/haproxy.cfg:51). serveApp serves the embedded Vite build with `http.ServeContent(...)` (api.go:239) and no Content-Encoding. HAProxy has no `compression` directive (haproxy.cfg:13-52). The production bundle is operator-console/dist/assets/index-CG2WBr99.js at 276,293 B (82,756 B gzipped) and index-D_2-SgjT.css at 54,636 B (11,225 B gzipped). Caching headers are already right: hashed assets get `public, max-age=31536000, immutable`, and index.html and JSON responses get no-store. So this cost is paid once per release per operator browser, plus the demo's small CSS and JS on every visit.
  - **Fix**: Add `compression algo gzip` and `compression type text/css text/javascript application/javascript` to `backend virtroidd_api` in deploy/vps/haproxy.cfg. Do not list text/html or application/json. Validate with `haproxy -c -f deploy/vps/haproxy.cfg`. To verify in production, request a hashed asset with `Accept-Encoding: gzip` and confirm `Content-Encoding: gzip` comes back. Then confirm /operator/v1/overview and the /operator/ HTML come back uncompressed. (Diff: see OA-QUICK-2.6 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: A cold console load drops from about 331 KB to about 94 KB (-70%). With immutable hashed assets, that saving comes once per release per operator browser. The public demo's static JS and CSS also shrink by about 70% on every first visit. VPS bandwidth and CPU barely change either way. The visible effect is a faster first console load over a phone connection.
  - **Tradeoffs / risks**: Gzipping 276 KB once per cold console load costs a few ms of HAProxy CPU. It also applies to any text/javascript the demo's ws-scrcpy proxy returns, which is harmless.
  - **Correctness**: Content bytes and headers are otherwise unchanged, and caching and immutable hashing are unaffected. It is restricted to static, secret-free types, so the security model is unchanged. deploy/vps/test-compose-config.sh does not parse haproxy.cfg, so validate with `haproxy -c -f deploy/vps/haproxy.cfg`.
  - **Validate**: curl -s -o /dev/null -w '%{size_download} %{content_type}\n' -H 'Accept-Encoding: gzip' https://<host>/operator/assets/index-*.js should drop from 276293 to about 83k, and `curl -sI` should show Content-Encoding: gzip. …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-2.7 Give the metering and provisioning loops a per-iteration deadline**:
  - **Category**: Reliability
  - **Severity**: Low
  - **Evidence**: [main.go:200](backend/cmd/virtroidd/main.go:200), [main.go:241](backend/cmd/virtroidd/main.go:241), [main.go:151](backend/cmd/virtroidd/main.go:151), [store.go:877-892](backend/internal/store/store.go:877), [provisioning.go:520](backend/internal/store/provisioning.go:520), [billing.go:59-110](backend/internal/store/billing.go:59). usageLoop (every 1 min), provisioningLoop (every 1 min) and sessionReaperLoop (every 30s) all pass the process-lifetime ctx straight to pg.MeterUsage(ctx), pg.ReconcileProvisionedVMs(ctx, policy) and pg.ReapStaleSessions(ctx, ...), with no deadline. Only the catalog sync (20 min) and the Sia release (2 min) set one. The DSN in deploy/vps/docker-compose.yml:48 sets no statement_timeout or lock_timeout, and a repo-wide grep finds none. ReconcileProvisionedVMs blocks on `SELECT pg_advisory_xact_lock($1)`, which EnsureAccountVM also takes on the session-start path (provisioning.go:205). The reaper takes plain `FOR UPDATE` row locks on runtimes.
  - **Fix**: Wrap each iteration in context.WithTimeout, kept below the tick interval. The reaper is already covered in the runtime_logs finding's diff, which adds iterCtx to ReapStaleSessions (that hunk overlaps this one, so it lives there). Optionally also set lock_timeout or statement_timeout for these sessions (e.g. `SET LOCAL lock_timeout = '10s'` in the transactions) as defence in depth. (Diff: see OA-QUICK-2.7 under Proposed Code Changes.)
  - **Impact**: There is no steady-state performance change. This is a robustness fix: in the rare case of a wedged lock or a half-open DB connection, trial and balance stops and VM retirement and spare top-ups resume within about a minute, with an error logged, instead of stalling until virtroidd restarts. That caps unintended Aleph VM-hours from a stalled retirement or billing loop. …
  - **Tradeoffs / risks**: A legitimately slow iteration over 50s would now fail and retry. Every one of these is a short, DB-only transaction, so that indicates a real problem anyway.
  - **Correctness**: All three store functions run in one transaction each, and a cancelled context rolls it back. MeterUsage counts from runtimes.billed_through and accumulates ledger rows per hour by ON CONFLICT (billing.go:55-58), so a rolled-back pass is recounted by the next one and nothing is lost or double-charged. …
  - **Validate**: In a staging DB, hold the provisioning advisory lock from psql (`BEGIN; SELECT pg_advisory_xact_lock(6226698196563652979);`) and watch the logs. Today the loop goes silent. …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-2.8 Skip unchanged rows (and batch) in the F-Droid catalog upsert**:
  - **Category**: DB
  - **Severity**: Low
  - **Evidence**: [fdroid.go:80-87](backend/internal/appcatalog/fdroid.go:80), [fdroid.go:208](backend/internal/appcatalog/fdroid.go:208), [store.go:2855-2941](backend/internal/store/store.go:2855), [store.go:2899-2902](backend/internal/store/store.go:2899). On every index change, and on every restart until state is persisted, replaceFDroidEntries passes about 4k compatible apps (max 10,000) to UpsertAppCatalogEntries. That function sends one `INSERT ... ON CONFLICT (package_name) DO UPDATE SET ... catalog_updated_at = EXCLUDED.catalog_updated_at, updated_at = NOW() WHERE EXCLUDED.version_code >= app_catalog.version_code` per entry inside one transaction. entryForPackage stamps every entry with CatalogUpdatedAt: now (fdroid.go:208). Because the guard is `>=`, every unchanged app is rewritten too.
  - **Fix**: Add an IS DISTINCT FROM guard over the content columns (including enabled, so disabled rows are still re-enabled), so that only real changes are written. As a follow-up, send the batch as array parameters through a single `INSERT ... SELECT * FROM unnest($1::text[], ...)`, so a sync is one round trip instead of about 4k. (Diff: see OA-QUICK-2.8 under Proposed Code Changes.)
  - **Impact**: Per sync after an index change or restart, row rewrites drop from about 4k (up to 10k) to the dozens of apps that actually changed. That removes about 95% of the dead tuples, WAL and index updates for app_catalog. In absolute terms this is small: a few thousand row updates a few times a day on one VPS, so autovacuum and WAL load drop slightly. …
  - **Tradeoffs / risks**: catalog_updated_at and updated_at now move only when an app changes. The returned 'upserted' count (logged by main.go) becomes the number of changed rows.
  - **Correctness**: Downgrade protection (version_code >=) is kept. EXCLUDED.enabled is always TRUE from VALUES, so a disabled row that reappears is still re-enabled. Missing packages are still disabled by disableMissingCatalogEntriesTX, which is unchanged. …
  - **Validate**: Compare pg_stat_user_tables.n_tup_upd and n_dead_tup for app_catalog around one sync before and after. Time the sync with the existing startup log, or by wrapping UpsertAppCatalogEntries in a timer.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-2.9 Build one Sia indexd Registry and share it, instead of two with separate caches**:
  - **Category**: Dead code / Reuse
  - **Severity**: Low
  - **Evidence**: [main.go:35](backend/cmd/virtroidd/main.go:35), [api.go:359-363](backend/internal/httpapi/api.go:359), [sia.go:15-30](backend/internal/httpapi/sia.go:15), [siaindexd.go:71-77](backend/internal/siaindexd/siaindexd.go:71), [siaindexd.go:147-159](backend/internal/siaindexd/siaindexd.go:147), [siaindexd.go:221-240](backend/internal/siaindexd/siaindexd.go:221) (+1 more). main.go:35 calls httpapi.NewSiaRegistry(cfg) for siaReleaseLoop, and httpapi.New calls NewSiaRegistry(cfg) again (api.go:359) for runtimeSiaCredentials and the wallet endpoint. That gives two Registry values, each with its own `registered map[string]bool` and `quotaSet`. DeleteAccount on main's registry deletes from a map that never has entries (main's registry never registers), while the httpapi registry keeps `registered[accountID] = true` for deleted accounts. httpapi's `log.Printf("sia storage is off")` error branch can never run, because main.go:36 already log.Fatalf's on the same error. …
  - **Verifier correction**: Line numbers and the two-constructor description are correct. Three corrections. (a) The explanation says "the quota PUT runs once per instance", but main's registry never calls ensureQuota (it only reaches register via Credentials, which main never calls). …
  - **Fix**: In main.go, keep the single httpapi.NewSiaRegistry(cfg) call. Pass its result in through a new httpapi.NewWithSia(cfg, st, sia), and turn New(cfg, st) into a thin wrapper that builds the registry (logging and leaving Sia off on error, as today) and calls NewWithSia. Tests keep calling New unchanged. Leave operatorapi's siaMonitor as it is. Expected impact is cleanup only: one Registry and one source of truth for the registered cache. No performance change. (Fix as corrected by the verifier.)
  - **Impact**: No performance, latency or cost change. There is already one quota PUT per process, and deleted accounts are blocked by the store before the cache is read. The gain is code hygiene only: one Registry, removal of a branch that cannot run in production, and DeleteAccount clearing the cache that Credentials actually reads. …
  - **Tradeoffs / risks**: httpapi.New's signature or a wrapper changes. Tests that call httpapi.New would need the extra argument unless a wrapper is added.
  - **Correctness**: Registry is goroutine-safe (mutex-guarded maps), so sharing one instance between the release loop and request handlers is safe. Behaviour is otherwise identical: registration stays idempotent per the package doc. …
  - **Validate**: Grep for NewSiaRegistry and confirm a single call site after the change. In the logs, the quota PUT to /quotas/<name> now appears once per process instead of once per registry.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Classification**: Reuse Opportunity · **Removal safety**: Safe · **Reuse scope**: service-wide

- [ ] **OA-QUICK-2.10 Refresh the operator console's Sia status in the background, or wait briefly when it is stale**:
  - **Category**: Latency
  - **Severity**: Low
  - **Evidence**: [services.go:296-321](backend/internal/operatorapi/services.go:296), [api.go:169](backend/internal/operatorapi/api.go:169), [api.go:182-183](backend/internal/operatorapi/api.go:182), [App.tsx:1488-1504](operator-console/src/App.tsx:1488). siaMonitor.current() returns the cached status and only starts an asynchronous refresh when the status is more than 30s old (services.go:316-319). The console fetches /operator/v1/overview once when it mounts and never polls (App.tsx:1488-1504 has no interval). So the first overview after a restart always shows Sia as 'warn: checking' (api.go:182-183), and every later visit shows indexer data as old as the previous visit (possibly hours), even though a refresh finishes a second or two later.
  - **Fix**: In services.go, add `done chan struct{}` to siaMonitor and a constant siaStatusWait = 2*time.Second. Add start(), which runs under m.mu or while the monitor is not yet shared. If !refreshing, it sets refreshing=true, makes a new done channel and runs `go m.refresh(done)`. It then returns m.done. Call m.start() once at the end of newSiaMonitor. In current(): lock; if now.Sub(CheckedAt) <= siaStatusMaxAge, return the status. Otherwise call done := m.start(), unlock, then select on done or a 2s timer, then lock again and return m.status. refresh(done) stores the status, clears refreshing and closes done, all under the lock. In services_test.go, delete the "first status should be unchecked" assertion at lines 115-117 and keep the polling loop. … (Fix as corrected by the verifier.)
  - **Impact**: Small, operator-only. The first overview after a virtroidd restart shows real Sia health instead of "checking". Loads more than 30s after the last check show data under about 2s old. Normally that costs a few hundred ms more for 5 local admin GETs, and at most 2s when indexd is slow. No effect on users, VM costs or session latency.
  - **Tradeoffs / risks**: The ticker option adds a constant ~0.2 requests/s to indexd. The bounded-wait option adds up to about 2s to an overview after a long idle period.
  - **Correctness**: Read-only admin GETs. The admin password handling and response limits are unchanged. Existing operatorapi tests build overviews through attachServices with a supplied siaStatus, so they are unaffected.
  - **Validate**: Restart virtroidd, open /operator/ and note that the Sia service row shows 'checking'. After the fix it shows the contract count on first load.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-2.11 Wait for a wake instead of re-querying the delivery queue on every 15 s notification-stream keepalive**:
  - **Category**: DB
  - **Severity**: Low
  - **Evidence**: [notifications.go:33](backend/internal/httpapi/notifications.go:33), [notifications.go:188](backend/internal/httpapi/notifications.go:188), [notifications.go:194](backend/internal/httpapi/notifications.go:194), [notifications.go:219](backend/internal/httpapi/notifications.go:219), [notifications.go:223](backend/internal/httpapi/notifications.go:223), [store.go:3462](backend/internal/store/store.go:3462). streamMyNotifications loops `for { deliveries, err := a.store.ListPendingNotificationDeliveries(...); ...; select { case <-r.Context().Done(): ...; case <-wake: ...; case <-ticker.C: write ": keepalive" } }` (notifications.go:194-229). A keepalive tick drops out of the select and the loop re-runs the UNION ALL plus three-way join query (store.go:3470-3490). The ticker fires every notificationStreamHeartbeat = 15 s (notifications.go:33). …
  - **Fix**: On a keepalive tick, write the keepalive and keep waiting. Re-query only on a wake, or as a safety net every 20 ticks (5 min). (Diff: see OA-QUICK-2.11 under Proposed Code Changes.)
  - **Impact**: Idle stream queries drop about 95%, from 4 to 0.2 per minute per connected phone. That saves roughly 380 cheap indexed queries per minute at 100 phones, a negligible share of VPS CPU and DB capacity at today's scale. It starts to matter only in the thousands of phones. Delivery latency does not change.
  - **Tradeoffs / risks**: If a future process enqueues deliveries without going through notificationHub, for example a second virtroidd replica, its rows would arrive within 5 min instead of 15 s. At that point replace the hub with Postgres LISTEN/NOTIFY (pg_notify on enqueue, keyed by device_id).
  - **Correctness**: No security change, and the stream still authenticates once on connect. The wake channel is subscribed (notifications.go:188) before the first query and is buffered with capacity 1, and notify does a non-blocking send (notifications.go:91-100), so an enqueue that races a query is never lost. …
  - **Validate**: Run pg_stat_statements on the ListPendingNotificationDeliveries query: today calls ≈ 4 × connected phones × minutes, and afterwards about 0.2 × phones × minutes plus deliveries and acks. …
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-2.12 Buffer a sealed import once instead of copying up to 32 MiB twice**:
  - **Category**: Memory
  - **Severity**: Low
  - **Evidence**: [api.go:3054](backend/internal/httpapi/api.go:3054), [api.go:3059](backend/internal/httpapi/api.go:3059), [api.go:2184](backend/internal/httpapi/api.go:2184), [api.go:2203](backend/internal/httpapi/api.go:2203), [api.go:3500](backend/internal/httpapi/api.go:3500), [api.go:3649](backend/internal/httpapi/api.go:3649) (+1 more). requireRuntimeCapabilityRequest runs `body, err := io.ReadAll(r.Body)` and then `r.Body = io.NopCloser(bytes.NewReader(body))` (api.go:3054-3059). forwardSealedRuntimeImport then runs `body, err := io.ReadAll(r.Body)` again (api.go:2184), copying the whole buffer into a second growing slice before proxying it (api.go:2203). Bodies can be up to 32 MiB plus 512 bytes for /files and /videos and 16 MiB for /photos (api.go:121-123, apiRequestBodyLimit at api.go:3909). The first buffer stays referenced by r.Body until the request ends. Frequency: every photo, video and file import. …
  - **Fix**: Same approach as the finding: readAndRestoreBody restores a bufferedBody that remembers its slice and returns that slice on a second call. Use it in requireRuntimeCapabilityRequest, requireSignedRequest, requireNodeRequest and forwardSealedRuntimeImport. Keep the "io" import in provisioner.go. Do not pre-grow the buffer from Content-Length. (Fix as corrected by the verifier.)
  - **Impact**: For each authenticated sealed import at the 32 MiB cap, peak live heap drops from about 64 MiB to about 32 MiB, and allocation falls from about 128 MiB to about 64 MiB. The /photos route at 16 MiB saves half that. At current scale, with a handful of concurrent sessions and occasional imports, this saves tens of MiB at peak on the VPS. …
  - **Tradeoffs / risks**: None material. The returned slice is shared, and no caller mutates it: they hash it, decode it as JSON or proxy it.
  - **Correctness**: The bytes that are signed, hashed and proxied are identical: the same buffer is hashed by the auth check and forwarded, so the security model is unchanged. JSON handlers that decode r.Body read from the restored bytes.Reader exactly as before. MaxBytesReader errors still come through io.ReadAll on the first read. …
  - **Validate**: Benchmark or pprof: POST a 32 MiB sealed body to /api/v1/me/runtimes/{id}/videos?sealed=1 against an httptest node and compare runtime.MemStats.TotalAlloc and HeapInuse peak per request before and after (expect about 2x lower).
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Classification**: Reuse Opportunity · **Removal safety**: Needs Verification · **Reuse scope**: module-wide

- [ ] **OA-QUICK-2.13 Bound the process-wide cache of pinned-node HTTP clients**:
  - **Category**: Memory
  - **Severity**: Low
  - **Evidence**: [node_endpoint.go:63](backend/internal/httpapi/node_endpoint.go:63), [node_endpoint.go:65](backend/internal/httpapi/node_endpoint.go:65), [node_endpoint.go:86](backend/internal/httpapi/node_endpoint.go:86). `var pinnedNodeClients sync.Map // pin -> *http.Client` stores one *http.Client with its own *http.Transport (MaxIdleConnsPerHost 4, IdleConnTimeout 90 s) for every TLS SPKI pin it has seen (node_endpoint.go:63-88), and never deletes any. Each provisioned VM has a fresh TLS key, and VMs retire after PROVISIONER_RETIRE_AFTER (30 min in production), so every VM ever used adds an entry. Frequency: one entry per VM lifetime, created on its first callback (blob-key verify, seal attest, viewer prepare, media).
  - **Fix**: Use a mutex-guarded map with a cap. When the cap is reached, close idle connections and drop all entries. Live nodes rebuild their client with one TLS handshake. (Diff: see OA-QUICK-2.13 under Proposed Code Changes.)
  - **Impact**: Small. Today's growth is about 1-3 KB per VM ever called back since the last virtroidd restart. At the current scale (tens to low hundreds of accounts, frequent redeploys) that is well under a few MB in practice. The cap bounds it to about 256 entries (under 1 MB). The cost is one extra TLS handshake per live node when the cache resets, which is negligible. …
  - **Tradeoffs / risks**: Lookups take a mutex instead of sync.Map, which is irrelevant at a few calls per session start. An in-flight request on an evicted client finishes normally, because CloseIdleConnections leaves active connections alone.
  - **Correctness**: Pin verification is unchanged (verifySPKIPin in VerifyConnection): each new client is built with the same pinned TLS config, and only caching changes. Covered by node_endpoint_test.go:68-74, which checks the right pin connects and a wrong pin fails.
  - **Validate**: Count distinct hosts.tls_spki_sha256 values seen since virtroidd's last restart (or provisioned_vms rows created since then); that equals today's map size. Compare heap profiles (pprof inuse_space under net/http.(*Transport)) after a week of uptime.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-2.14 Memoize derived TRON deposit addresses instead of re-deriving up to 5000 every 30 s**:
  - **Category**: CPU
  - **Severity**: Low
  - **Evidence**: [wallet.go:24](backend/internal/httpapi/wallet.go:24), [wallet.go:104](backend/internal/httpapi/wallet.go:104), [wallet.go:115](backend/internal/httpapi/wallet.go:115), [wallet.go:56](backend/internal/httpapi/wallet.go:56), [wallet.go:172](backend/internal/httpapi/wallet.go:172), [tron.go:97](backend/internal/tron/tron.go:97) (+1 more). paymentsWatchList runs `deposits.Address(uint32(watch.Index))` for each of up to maxWatchedDeposits = 5000 watched indexes (wallet.go:20, 114-122). Each call does a BIP32 public derivation (HMAC-SHA512 and secp256k1 point math) and a TRON address encode (tron.go:97-110). depositKey() also re-parses the xpub on every wallet or payments request (wallet.go:24-33). The payments service fetches the watch list every 30 s by default (cmd/virtroid-payments/main.go:154).
  - **Fix**: Cache addresses by index for the process lifetime. The xpub comes from immutable config and the map is bounded by the number of wallets. Use the cache in getMyWallet, paymentsWatchList and paymentsDeposit.
  - **Impact**: At today's scale (tens to low hundreds of wallets) this saves a few ms of CPU per 30 s poll, which is negligible. At the 5000-index cap it saves roughly 0.2-0.5 s of one core per watch-list fetch on virtroidd. That is about 1% of a core, counting the extra fetches from the treasury cycle. …
  - **Tradeoffs / risks**: The cache holds about 150 bytes per wallet index for the process lifetime and is bounded by the number of accounts with wallets.
  - **Correctness**: Addresses are a pure function of (xpub, index). The cache key includes the xpub, so a config change cannot serve a stale address. paymentsDeposit still compares the reported address to the derived one, so the payments service still cannot credit an address it made up. Covered by wallet_test.go and tron_test.go.
  - **Validate**: Add a Go benchmark of tron.DepositKey.Address (expect tens of µs per call) multiplied by the watch-list length. Or profile the paymentsWatchList handler with pprof under 5000 synthetic indexes.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-2.15 Remove the package max() that shadows the builtin and the unreachable 413 branch in forwardSealedRuntimeImport**:
  - **Category**: Dead code / Reuse
  - **Severity**: Low
  - **Evidence**: [api.go:3997](backend/internal/httpapi/api.go:3997), [api.go:2186](backend/internal/httpapi/api.go:2186), [api.go:3054](backend/internal/httpapi/api.go:3054). api.go:3997-4002 defines `func max(a, b int) int`. go.mod declares `go 1.27.3`, which has the builtin generic max, and the package already uses the builtin `min` (api.go:3966). All six call sites pass two ints (api.go:542,1114,1191,2086,2477 and notifications.go:306), and a repo-wide grep finds no test or other file that relies on the package-level max. In forwardSealedRuntimeImport, `errors.As(err, &maxBytesErr)` returning 413 (api.go:2186-2190) can never fire. …
  - **Fix**: Delete the local max. Map *http.MaxBytesError to 413 in requireRuntimeCapabilityRequest and drop the dead branch from forwardSealedRuntimeImport. (Diff: see OA-QUICK-2.15 under Proposed Code Changes.)
  - **Impact**: Code cleanup only, with no performance effect: it removes 7 dead lines and one unreachable branch. It also gives an oversize chunked upload to the capability-authenticated runtime routes the correct 413 status instead of 400, which is rare in practice.
  - **Tradeoffs / risks**: None.
  - **Correctness**: Builtin max gives identical results for two ints. The 413 mapping uses the same code that withJSON uses for declared oversize bodies (api.go:3900). Covered by TestAPIRequestBodyLimit* (api_test.go:97,127). Run `go vet ./...` and `go test ./internal/httpapi/` after the change.
  - **Validate**: `go build ./...` and `go test ./internal/httpapi/` pass. Send a chunked body of 33 MiB to /files?sealed=1 with valid capability headers: expect 413.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Classification**: Dead Code · **Removal safety**: Safe · **Reuse scope**: local file

- [ ] **OA-QUICK-2.16 Persist the F-Droid sync state so restarts neither refetch the 69 MB index nor drop the anti-rollback timestamp**:
  - **Category**: Network
  - **Severity**: Low
  - **Evidence**: [main.go:111-130](backend/cmd/virtroidd/main.go:111), [fdroid_signed.go:47-89](backend/internal/appcatalog/fdroid_signed.go:47), [fdroid.go:92-158](backend/internal/appcatalog/fdroid.go:92), [schema.sql:396](backend/internal/store/schema.sql:396). appCatalogSyncLoop keeps `var state appcatalog.SignedSyncState` only in memory (main.go:113) and calls runSync() as soon as the process starts (main.go:130). After any restart, state.IndexSHA256 is empty, so syncSigned never takes its `entry.Index.SHA256 == last.IndexSHA256` shortcut (fdroid_signed.go:77). It downloads and stream-decodes the whole index-v2.json, then upserts every compatible app. A HEAD request today returned `content-length: 69284236` (69 MB uncompressed; gzip is negotiated through DefaultTransport). The `entry.Timestamp < last.Timestamp` rollback check (fdroid_signed.go:73) is also reset to 0 on every restart. …
  - **Fix**: Keep the design, but key the saved digest on a catalog-mapping version as well as max_apps, so a deploy that changes how entries are derived still forces one full resync. (a) In backend/internal/appcatalog/fdroid.go, add `const CatalogMappingVersion = 1`, with a comment saying to bump it whenever entryForPackage, latestCompatibleVersion, recommendedPackages, sortAndCapEntries or the entry fields change. (b) Store it in the table: add a column `mapping_version INTEGER NOT NULL DEFAULT 0`, or replace max_apps with a single `sync_key TEXT` such as fmt.Sprintf("m%d/max%d", appcatalog.CatalogMappingVersion, maxApps). … (Fix as corrected by the verifier.)
  - **Impact**: Saves one ~10-15 MB gzip download, a few seconds of decode CPU with its allocation churn, and a ~4k-row app_catalog rewrite per virtroidd restart or deploy. That is probably a handful per week, so the effect on the VPS is minor. As a side benefit, the entry-timestamp rollback check holds across restarts; the per-app version downgrade check is already persisted in the database.
  - **Tradeoffs / risks**: Adds a table and two store methods. If app_catalog is restored from an older backup while this state row survives, the catalog is not refilled until F-Droid's index changes (normally within hours). Deleting the row forces a resync.
  - **Correctness**: The entry is still fetched and its signature verified on every run, and the index is still pinned by SHA-256. Only the skip decision uses the persisted digest. A changed maxApps clears the saved digest, so a cap change still triggers a full resync. The monotonic WHERE keeps the stored timestamp from going backwards. …
  - **Validate**: Restart virtroidd and check that the startup log line 'app catalog sync: upserted=...' no longer appears unless F-Droid's index changed. Check egress on the VPS (e.g. …
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)


### 3. Provisioner, payments and VM cost

- [ ] **OA-QUICK-3.1 Poll TronGrid every 30 s only while a wallet is open, and wire the TronGrid API key into compose**:
  - **Category**: Cost
  - **Severity**: Medium
  - **Evidence**: [watch.go:26-31](backend/cmd/virtroid-payments/watch.go:26), [watch.go:96-116](backend/cmd/virtroid-payments/watch.go:96), [main.go:146-166](backend/cmd/virtroid-payments/main.go:146), [docker-compose.yml:300-327](deploy/vps/docker-compose.yml:300), [wallet.go:20](backend/internal/httpapi/wallet.go:20). Every 30 s (main.go:154), cycle() calls transfersTo, at least one TronGrid request, for every address whose wallet was opened in the last 24 h (`recentlyViewed = 24 * time.Hour`, watch.go:29, 107-110). Every other address gets one request each 30 min. The app refreshes the wallet every 15 s while it is open (WalletActivity.kt:185), which keeps wallet_viewed_at current, so "viewed within 24 h" means "opened today". Each such address costs 2,880 TronGrid requests a day. The compose payments service never passes TRONGRID_API_KEY_FILE (docker-compose.yml:300-327 lists only TRONGRID_URL), so production runs keyless. …
  - **Fix**: Keep the proposed logic: - An address viewed within 15 min (walletOpen) is checked every cycle. - One viewed within 24h is checked every 5 min (recentCheckEvery). - Any other address is checked every 30 min. In compose, pass TRONGRID_API_KEY_FILE=/run/secrets/trongrid-api-key and mount ${TRONGRID_API_KEY_FILE:-/dev/null} read-only. Update payments.md:19 (polling cadence) and 143-144 (set TRONGRID_API_KEY_FILE in .env to a host file readable by PAYMENTS_SECRET_GID). The corrected diff below has valid hunk headers and gofmt alignment. It was verified with git apply --check on HEAD c395011, gofmt -l, go vet and go test ./cmd/virtroid-payments in a scratch copy. (Fix as corrected by the verifier.)
  - **Impact**: Today, with a handful to low tens of daily wallet openers, there is no user-visible effect. Deposit detection stays at about 30s because fewer than 27 addresses fit inside one keyless 30s cycle. The issue becomes real at about 25-30 accounts opening their wallet in the same day, which is plausible at low hundreds of accounts. …
  - **Tradeoffs / risks**: A deposit to a wallet opened earlier that day but closed now is found within 5 min instead of 30 s. The user sees it as soon as they reopen the wallet, because reopening makes the address "open" again for the next cycle. An empty key file keeps today's keyless behaviour.
  - **Correctness**: Crediting is idempotent and the scan window logic is untouched; only how often addresses are checked changes. An empty file from /dev/null leaves apiKey "", so main.go keeps the 1.1 s gap. …
  - **Validate**: SELECT count(*) FROM accounts WHERE wallet_viewed_at > now() - interval '24 hours' gives the current recent-address count. Log a TronGrid request counter per hour and any 403/429 responses. …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (three-lens adversarial review)

- [ ] **OA-QUICK-3.2 Limit Suricata's EVE output to alerts and make the forwarder survive log rotation**:
  - **Category**: Reliability
  - **Severity**: Medium
  - **Evidence**: [main.go:199-264](backend/cmd/falco-forwarder/main.go:199), [main.go:290-303](backend/cmd/falco-forwarder/main.go:290), [docker-compose.yml:659-690](deploy/vps/docker-compose.yml:659). Suricata runs with the image's default suricata.yaml: compose overrides only the entrypoint, the -i/-S/-l flags and the rules, and the repo mounts no suricata.yaml (docker-compose.yml:659-690). Upstream defaults enable eve-log with flow, dns, tls, http, anomaly and stats (every 8 s) records as well as alert. eve.json sits in the suricata-logs volume, and nothing in the stack rotates it: the container is read_only with the entrypoint replaced. The forwarder runs json.Unmarshal on every line (main.go:294) and then drops everything that is not event_type alert (main.go:301-303). …
  - **Fix**: 1) Mount a small reviewed override (suricata.yaml include, or `--set` for outputs.eve-log.types) that keeps only `alert`, which is all the forwarder sends (README: "only explicit EVE alert records"), and turn off stats and flow in EVE. 2) Make tail() notice when the path now points to a different file, or the file shrank below the read offset, and reopen it from the start. Then logrotate with copytruncate, or Suricata's own rotation, is safe. 3) Optionally skip parsing lines with a cheap `bytes.Contains(line, []byte(`"event_type":"alert"`))` check before Unmarshal.
  - **Impact**: With EVE limited to alerts, eve.json grows from tens to hundreds of MB a day (estimated; it depends on the host's flow count, and stats records alone are on the order of 10^4 records a day) to kilobytes a day, given the small SYN-scan ruleset. The forwarder's JSON parsing drops by the same ratio, but that CPU cost is minor. …
  - **Tradeoffs / risks**: Flow, DNS and stats telemetry is no longer kept locally. If the operator wants it for forensics, keep it in a separate rotated file rather than the forwarded one.
  - **Correctness**: No security event is lost. The forwarder already drops everything but alerts, and on rotation it drains the old file to EOF before switching and reads the new file from the start. The rotation check is one os.Stat every 500 ms while idle. main_test.go covers the line handlers; …
  - **Validate**: On the VPS: `docker run --rm -v virtroid_suricata-logs:/l alpine du -sh /l`, plus a count of event_type values (`jq -r .event_type /l/eve.json | sort | uniq -c`) to confirm the mix. Check daily growth.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-3.3 Don't create an account's VM for a start the entitlement check will reject**:
  - **Category**: Cost
  - **Severity**: Medium
  - **Evidence**: [api.go:1742-1749](backend/internal/httpapi/api.go:1742), [provisioner.go:38-69](backend/internal/httpapi/provisioner.go:38), [store.go:4040-4042](backend/internal/store/store.go:4040), [MainActivity.kt:720-722](android-client/app/src/main/java/io/virtroid/client/MainActivity.kt:720). createRuntimeBlobKeyLease sends an ErrNoReadyHost for operation=start straight to writeNoReadyHost (api.go:1746-1749). That calls store.EnsureAccountVM, which claims a warm spare or inserts a new provisioned VM, without any entitlement check. Trial time, balance and start quota are checked only in StartRuntimeOnHost (ensureRuntimeStartEntitlementTX, store.go:4040), which the phone can reach only after the VM is ready. …
  - **Fix**: Add a read-only store method, CheckRuntimeStartEntitlement(ctx, accountID, runtimeID). It opens a transaction, loads the runtime row (without FOR UPDATE), and returns nil when desired_state is 'running' or cleanup_pending is set, so that startRuntime's own handling still applies. Otherwise it returns ensureRuntimeStartEntitlementTX(ctx, tx, s.pricing, accountID, runtimeID), then rolls back. In createRuntimeBlobKeyLease, when err is ErrNoReadyHost and operation == "start", call it first. … (Diff: see OA-QUICK-3.3 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: For each start that will be refused, this avoids one VM create and boot (or one consumed warm spare), plus up to RetireAfter (30 min) of VM time, about $0.03-0.11 at about $0.057/h. It also stops out-of-trial or unentitled accounts from using up ProvisionerMaxVMs capacity. The user sees the refusal in under a second instead of after a 1-2 minute cold start. …
  - **Tradeoffs / risks**: Adds one entitlement read per start lease that finds no host, which happens only on the cold path. Check the actual constant name for the active-quota code in the store package; RuntimeActiveQuotaCode is illustrative.
  - **Correctness**: This is fail-fast only. The authoritative check is still ensureRuntimeStartEntitlementTX under the runtime row lock, so a race can only fall through to today's behaviour. Wipe/delete are unaffected. Tests: backend/internal/httpapi/provisioner_test.go (writeNoReadyHost) and the blob-key-lease handler tests. …
  - **Validate**: Count provisioned_vms rows whose account then had runtime_logs or errors with RuntimeTrialTimeExceeded/RuntimeBalanceInsufficient within the setup window. After the change, that count should be 0.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-3.4 Chain provisioner steps and poll fast while a VM comes up; read the Aleph listing only when a VM needs it**:
  - **Category**: Latency
  - **Severity**: Medium
  - **Evidence**: [main.go:52-61](backend/cmd/virtroid-provisioner/main.go:52), [main.go:130](backend/cmd/virtroid-provisioner/main.go:130), [reconcile.go:120-128](backend/cmd/virtroid-provisioner/reconcile.go:120), [reconcile.go:248-260](backend/cmd/virtroid-provisioner/reconcile.go:248), [reconcile.go:262-275](backend/cmd/virtroid-provisioner/reconcile.go:262), [reconcile.go:33](backend/cmd/virtroid-provisioner/reconcile.go:33) (+5 more). main.go:52-61 runs r.runOnce, then waits `time.After(interval)` with interval = PROVISIONER_POLL_INTERVAL, default "10s" (main.go:130). So the loop repeats every 10 s plus the work time. Every runOnce first runs `aleph instance list` (reconcile.go:125, aleph.go:100-114), whatever state the VMs are in. That costs about 2.5 s of CLI and Aleph API time per tick (from the 2026-10-28 production cold-start baseline: request to create took 17 s, made up of the 10 s poll plus the 2.5 s list), about 6,900 runs a day when nothing is happening. Each state change waits for the next tick. …
  - **Fix**: Apply (1) through (4) as proposed, and move (5) into the same change. In `unlocking`, keep a per-VM retry wait. After an error whose message shows a connect-stage failure ("connection refused", "connection reset", "no route", "timed out" before any report was fetched), set the wait to unlockConnectRetry = 5 s. For any other transient error (KDS, 5xx, pending), keep unlockRetryEvery = 30 s. Delete the entry when an unlock succeeds. Keep the fall-through from `creating` only together with this short retry, so an early first attempt costs at most about 5 s instead of 30 s. … (Fix as corrected by the verifier.)
  - **Impact**: With the backoff included, about 8-20 s off a typical 108 s cold start (roughly 10-18%), and cold starts are the common start path after any idle gap longer than the 30 min retire. The savings break down as follows. Pickup: about 3 s on average with a 5 s idle poll. Waiting for the address: about 4-5 s on average (10-12.5 s polls become 2-4.5 s). …
  - **Tradeoffs / risks**: While a VM is being created, virtroidd sees one signed GET (with a nonce insert) every 2 s, and the listing runs every 2 s plus its own 2.5 s. That lasts only the roughly 60 s a VM spends coming up. With a 3 s idle poll, virtroidd gets about 3x more Work requests (about 29k a day, each a few ms). …
  - **Correctness**: Steps for unlocking, booting and ready VMs never read `instance`, `found` or `all`: unlock and watchBoot use only the vm fields from the control plane. So skipping the listing for them changes nothing. …
  - **Validate**: Over 3-5 cold starts before and after, compare the provisioner log lines ("created instance", "attested and unlocked") and the provisioned_vms state timestamps with the phone's start-to-online time. …
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (three-lens adversarial review)
  - **Merged**: also found as "Skip the 10 s Aleph `instance list` CLI run while no VM needs it"; "Unlock a new VM in the same provisioner pass that records its address, and don't burn the 30 s unlock retry while the agent is still down"

- [ ] **OA-QUICK-3.5 Stop re-verifying and re-reporting the latest deposit on every scan, and stop the scan window moving backwards**:
  - **Category**: Network
  - **Severity**: Low
  - **Evidence**: [watch.go:120-165](backend/cmd/virtroid-payments/watch.go:120), [wallet.go:185-205](backend/internal/store/wallet.go:185), [payments_test.go:215](backend/cmd/virtroid-payments/payments_test.go:215), [watch.go:120-166](backend/cmd/virtroid-payments/watch.go:120). checkAddress sets `latest := since` (watch.go:132) and ends with `w.scanned[addr] = latest.Add(-scanOverlap)` (watch.go:164). With a deposit at time T, every later scan asks TronGrid for min_timestamp = T-1h, gets that same transfer back, and for each txID calls verifier.verifyTransfer (a POST to PublicNode) and then reportDeposit, a signed POST to virtroidd (watch.go:145-163). virtroidd runs CreditDeposit, a transaction doing `SELECT ... FROM accounts ... FOR UPDATE` plus an INSERT ... ON CONFLICT DO NOTHING (wallet.go:194-215). …
  - **Fix**: Apply the watch.go change as proposed, keyed as reported[txID+"|"+watched.Address]. In the same change, update TestWatcherReportsVerifiedDepositsOnceAndSkipsForeignAddresses to expect control.reports == 1 after the second cycle. Also make it assert that the verifier is not called again for a reported tx: give fakeVerifier a call counter and switch it to a pointer receiver. (Diff: see OA-QUICK-3.5 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: For each funded address, the fix removes one PublicNode gettransactioninfobyid POST and one signed virtroidd request per check. Each of those requests is a Postgres transaction that locks the account row with SELECT FOR UPDATE. That is about 2,880 per day while the wallet counts as recently viewed and 48 per day otherwise. …
  - **Tradeoffs / risks**: A small in-memory map that gains one entry per deposit (tens of bytes each). It is rebuilt after a restart at the cost of one 30-day re-verification, the same as today.
  - **Correctness**: Only a transfer that was verified and accepted by the control plane (2xx) is marked. A failed verify or report returns an error before marking, so it is retried, as today. CreditDeposit is idempotent, so skipping a re-report changes no balance. The forward movement of the window is identical to today's (latest-1h); …
  - **Validate**: Count POST /api/v1/internal/payments/deposits per hour in virtroidd's logs (or the HAProxy/virtroidd access logs) against new usdt_deposits rows; today the ratio is many reports per credit. Count PublicNode gettransactioninfobyid calls the same way.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Merged**: also found as "Stop re-verifying and re-reporting already credited deposits on every check"

- [ ] **OA-QUICK-3.6 Fetch each compute node's executions list once per tick, not once per VM boot check**:
  - **Category**: Network
  - **Severity**: Low
  - **Evidence**: [progress.go:90-101](backend/cmd/virtroid-provisioner/progress.go:90), [boot.go:26-27](backend/cmd/virtroid-provisioner/boot.go:26), [boot.go:57-58](backend/cmd/virtroid-provisioner/boot.go:57), [reconcile.go:294](backend/cmd/virtroid-provisioner/reconcile.go:294), [reconcile.go:310](backend/cmd/virtroid-provisioner/reconcile.go:310), [reconcile.go:333-337](backend/cmd/virtroid-provisioner/reconcile.go:333) (+8 more). Every booting or ready VM gets watchBoot every 20 s (bootCheckEvery, reconcile.go:333-337). That calls bootIdentity, then agentAddress, then execution(), which GETs the compute node's whole `/v2/about/executions/list` (every execution on that CRN, read up to 4 MiB) just to find one VM's mapped 8443 port (progress.go:95-100). unlock() calls bootIdentity twice (reconcile.go:294 and 310), so two more full-list fetches per unlock. Each `creating` tick fetches the list again for progress (reconcile.go:252, Progress, then execution).
  - **Fix**: Cache the decoded executions map per node URL for a few seconds (executionsTTL = 5 s), so each tick fetches each CRN once. The TLS dial that reads the boot identity still happens on every check, so boot detection stays live. (Diff: see OA-QUICK-3.6 under Proposed Code Changes.)
  - **Impact**: List downloads drop from (creating + booting + ready VMs) per check interval to about one per CRN per check window. That is roughly a V/C reduction: negligible today with a few VMs, about 5 requests/s down to well under 1/s at around 100 ready VMs on a few CRNs. It does not change user-visible latency or VM cost. …
  - **Tradeoffs / risks**: Progress notes and port mappings can be up to 5 s stale. The cache holds one decoded list per configured CRN (few entries).
  - **Correctness**: Trust is unchanged: the boot identity still comes from a live TLS handshake, and attestation is still the CLI's job. If a VM restarts and gets a new mapped port within the 5 s window, the stale address fails to dial, so bootIdentity returns "". …
  - **Validate**: Count GET /v2/about/executions/list per minute (a log counter in getJSON) with N ready VMs, before and after.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)
  - **Merged**: also found as "Fetch each CRN's execution list once per tick, not once per VM"; "Alephs's executions list is fetched once per VM per check; cache it per compute node"

- [ ] **OA-QUICK-3.7 Bound `aleph instance list` with a short timeout instead of the CLI's 10-minute limit**:
  - **Category**: Reliability
  - **Severity**: Low
  - **Evidence**: [aleph.go:82-84](backend/cmd/virtroid-provisioner/aleph.go:82), [aleph.go:100-114](backend/cmd/virtroid-provisioner/aleph.go:100), [main.go:160](backend/cmd/virtroid-provisioner/main.go:160). Every CLI call, including the read-only listing that runs on every reconcile tick (reconcile.go:125), gets the same `timeout: 10 * time.Minute` (main.go:160, applied in runAs at aleph.go:83). The listing normally takes about 2.5 s.
  - **Fix**: Give List its own deadline: add `ctx, cancel := context.WithTimeout(ctx, listTimeout); defer cancel()` at the top of cliDriver.List, with `const listTimeout = time.Minute`. Optionally, also set `cmd.WaitDelay = 5 * time.Second` in runAs, so a killed CLI whose child processes still hold its pipes cannot keep Run blocked. Shorter deadlines for Delete and Unlock can be a separate change once their normal durations have been measured. Keep 10 min for create. (Diff: see OA-QUICK-3.7 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: This only matters when Aleph or a CRN stalls. A hung listing would then hold up the provisioner for at most 1 minute instead of 10: VM creates, unlocks and deletes would pause for about 1 minute rather than 10, and retired VMs would keep burning credits for that long. Normal ticks are unchanged. …
  - **Tradeoffs / risks**: A listing that truly needs more than 1 min (very many instances) would fail each tick; logs would show it clearly.
  - **Correctness**: runAs wraps the given ctx with WithTimeout(d.timeout), so the shorter deadline wins. A failed listing makes runOnce return early with an error, as it does today on list failure; nothing is created or deleted on that tick. TestCLIDriverArguments and TestCLIDriverDeploysOnTheOwnersBehalf still apply.
  - **Validate**: Log the List duration per tick; check for any runs over 30 s in production logs.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-3.8 Derive each deposit address once instead of re-deriving its private key every watch cycle**:
  - **Category**: CPU
  - **Severity**: Low
  - **Evidence**: [watch.go:101-106](backend/cmd/virtroid-payments/watch.go:101), [tron.go:170-188](backend/internal/tron/tron.go:170). On every 30 s cycle, before the due check, cycle() calls `w.wallet.Address(uint32(watched.Index))` for every watched address, up to 5,000 (watch.go:102). Wallet.Address derives the child private key (HMAC-SHA512 plus a scalar add, tron.go:174-178), computes its public key (a scalar multiplication) and Keccak, then discards the key without zeroing it.
  - **Fix**: Cache index-to-address in the watcher after the first derivation. (Diff: see OA-QUICK-3.8 under Proposed Code Changes.)
  - **Impact**: Today, with tens to hundreds of addresses, this saves about 1-20 ms of CPU per 30 s cycle, which is negligible. At the 5,000-address cap it saves about 0.3-0.5 s per 30 s (about 1-2% of one VPS core), or about 6x that if the poll interval is set to the 5 s minimum. It does not change user-visible latency, TronGrid quota or cost.
  - **Tradeoffs / risks**: About 50 B per index in memory.
  - **Correctness**: The derivation for an index is deterministic for a fixed seed, so caching gives the same comparison with the control plane's address. The check that every shown address belongs to this seed still runs every cycle. …
  - **Validate**: pprof CPU profile of virtroid-payments over a few cycles with a large watch list; count hdkeychain Derive calls.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-3.9 Make the tracked retire-after default match production (30m) and document the VM policy knobs**:
  - **Category**: Cost
  - **Severity**: Low
  - **Evidence**: [docker-compose.yml:65-69](deploy/vps/docker-compose.yml:65), [.env.example:1-110](deploy/vps/.env.example:1), [config.go:273](backend/internal/config/config.go:273), [README.md:249](deploy/aleph/README.md:249). Compose passes `PROVISIONER_RETIRE_AFTER: ${PROVISIONER_RETIRE_AFTER:-2h}`, config.go defaults to 2*time.Hour, and the README says 'default 2 h'. Production runs 30m (set only in the VPS's untracked .env). .env.example has no PROVISIONER_* entries at all, so a deploy built from the template retires a VM 2 h after its runtime left. The VM-hours per session are: session + idle_timeout_seconds (default 1800, schema.sql:507) + retire-after + teardown.
  - **Fix**: Set the default to 30m in compose (docker-compose.yml:69) and in config.go:273 (30*time.Minute). Add PROVISIONER_MAX_VMS=0, PROVISIONER_WARM_SPARES=0 and PROVISIONER_RETIRE_AFTER=30m, with a short cost comment, to .env.example after RUNTIME_LOG_RETENTION=720h. Change README:249 to say "default 30 min". Optionally add the same lines to generate-env.sh. Then run deploy/vps/test-compose-config.sh, deploy/vps/test-env-safety.sh and go test ./backend/internal/config/... (Fix as corrected by the verifier.)
  - **Impact**: This changes nothing on the current production VPS, which already sets 30m explicitly. It only matters if the VPS is redeployed from the template or generate-env.sh, or the .env is lost. In that case each retired VM would sit idle about 1.5 h longer, roughly $0.085 at 57,000 micro-USD/h (config.go:92). That applies only to runtimes whose snapshots are in Sia; …
  - **Tradeoffs / risks**: A shorter retire means more cold VM creates (first start 'a minute or two') for users who return 30-120 min later. That is the production choice already; warm spares are the knob for start latency.
  - **Correctness**: Only defaults and documentation change, and production keeps its explicit value. Also change config.go:273 to 30*time.Minute (config_test.go may assert the default). Run deploy/vps/test-env-safety.sh and test-compose-config.sh, which parse these files.
  - **Validate**: `SELECT retire_reason, avg(deleted_at - last_used_at) FROM provisioned_vms WHERE state='deleted' GROUP BY 1;` shows the real idle tail per retired VM.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-3.10 Request the account's VM when a runtime is created, so it boots while the user goes back to tap Start**:
  - **Category**: Latency
  - **Severity**: Low
  - **Evidence**: [api.go:1579-1601](backend/internal/httpapi/api.go:1579), [provisioner.go:38-56](backend/internal/httpapi/provisioner.go:38), [NewRuntimeActivity.kt:233-270](android-client/app/src/main/java/io/virtroid/client/NewRuntimeActivity.kt:233), [MainActivity.kt:732-739](android-client/app/src/main/java/io/virtroid/client/MainActivity.kt:732). createMyRuntime only inserts the runtime (api.go:1579-1601). VM provisioning starts only when the user later taps Start and the start lease hits ErrNoReadyHost → writeNoReadyHost → EnsureAccountVM (provisioner.go:50). In between, NewRuntimeActivity polls until the runtime is created, waits 550ms, finishes (NewRuntimeActivity.kt:249-270), and the user returns to the list and taps Start. A new runtime is almost always started straight away.
  - **Fix**: After CreateRuntime succeeds, best effort: if the account's region is provisioned and its entitlement allows a start, call EnsureAccountVM. It is idempotent, respects MaxVMs, and claims a ready spare first. Log failures and never fail the create. (Diff: see OA-QUICK-3.10 under Proposed Code Changes.)
  - **Impact**: Only first starts with no warm spare (spares default to 0) and no live account VM benefit. The saving is the create-to-tap gap: 550 ms, the activity transition, the list refresh and the tap, typically about 2-10 s of a 60-120 s cold start, roughly 3-10%. Repeat starts within RetireAfter, and accounts that already have a VM, gain nothing. …
  - **Tradeoffs / risks**: VM credits are spent if the user never starts the runtime. The claimed VM is retired after RetireAfter of no use (30m in production, 2h compose default), so the worst case is about $0.03-0.11 per unused create. It also consumes a warm spare earlier.
  - **Correctness**: EnsureAccountVM runs under the provisioning advisory lock, returns an existing VM, enforces MaxVMs, and only claims spares in the account's region. Placement still requires the VM's heartbeat, and secrets still flow only after attestation. …
  - **Validate**: For first starts, measure the time from runtime creation to session start and from start tap to online in the phone logs, before and after. Also count provisioned VMs retired 'unused' that never hosted a runtime, to watch the cost side.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)


### 4. Runtime node and session start

- [ ] **OA-QUICK-4.1 Bound every adb shell command so a wedged adbd cannot stall the single reconcile goroutine**:
  - **Category**: Reliability
  - **Severity**: Medium
  - **Evidence**: [main.go:3334](backend/cmd/virtnoded/main.go:3334), [main.go:3843](backend/cmd/virtnoded/main.go:3843), [main.go:3413](backend/cmd/virtnoded/main.go:3413), [main.go:3449](backend/cmd/virtnoded/main.go:3449), [main.go:3466](backend/cmd/virtnoded/main.go:3466), [main.go:3683](backend/cmd/virtnoded/main.go:3683) (+3 more). adbShellCapture runs `exec.CommandContext(ctx, n.cfg.ADBPath, "-s", serial, "shell", cmd).CombinedOutput()` with whatever ctx the caller passes. On the reconcile path that ctx is the process-lifetime ctx from main (`context.WithCancel(context.Background())`, main.go:541), which has no deadline. These callers pass it straight through: androidPackageInstalled (`pm path`, once per app per check, main.go:3843), applyRuntimeAppPolicy (`appops set`, 3683), setDefaultHomeActivity (3859), and ensureNotificationAgent's `pm uninstall`, `am broadcast -W ...` and enableNotificationListener (3413, 3449, 3466). …
  - **Fix**: Give adbShellCapture a default per-command timeout (60 s; every shell command it runs is short) and set cmd.WaitDelay, so a killed adb whose child still holds the output pipe cannot block Wait. As a follow-up, give execInContainerCapture a per-exec deadline (for example 60 s, or 50 s for startViewerService's ~41 s script) rather than relying on the docker client's 5-minute Timeout. Do not add one deadline over the whole reconcile pass: a stop that uploads a large snapshot at about 4.8 MiB/s can rightly take minutes. (Diff: see OA-QUICK-4.1 under Proposed Code Changes.)
  - **Impact**: Probably rare: a wedged adbd or a hung `am broadcast -W` or `cmd package` is unusual, and these calls run only on the first ready pass and then every 1 to 5 minutes. But at tens to low hundreds of accounts, with each VM running these calls throughout every session, it will eventually happen. …
  - **Tradeoffs / risks**: A shell command that really needs more than 60 s would now fail. None exists today: installs go through adbInstallAPK and adbInstallMultipleAPKs, which keep their own 3- and 4-minute limits. A timed-out command is retried on the next check (1 minute later), as other failures already are.
  - **Correctness**: Callers already treat errors from adbShellCapture as retryable or non-fatal. androidPackageInstalled returning false on a timeout after an install leads to errInstalledPackageMissing and a tainted-runtime discard, so 60 s leaves plenty of margin for `pm path`. …
  - **Validate**: Confirm by pointing NODE_ADB_PATH at a fake adb whose `shell` sleeps forever, in installed_apps_test.go or a boot-test VM. Today ensureSelectedAppsInstalled never returns; with the fix it returns after 60 s. …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (three-lens adversarial review)

- [ ] **OA-QUICK-4.2 Cut serial round trips and duplicate probes from viewer prepare (session connect)**:
  - **Category**: Latency
  - **Severity**: Medium
  - **Evidence**: [main.go:3098](backend/cmd/virtnoded/main.go:3098), [main.go:3107](backend/cmd/virtnoded/main.go:3107), [main.go:3123](backend/cmd/virtnoded/main.go:3123), [main.go:3127](backend/cmd/virtnoded/main.go:3127), [main.go:3130](backend/cmd/virtnoded/main.go:3130), [main.go:3135](backend/cmd/virtnoded/main.go:3135) (+10 more). Each session connect (POST /api/v1/internal/viewer/prepare) does all of this in sequence: fetchAssignments (a signed VM→VPS round trip); inspectContainer; androidBootCompleted (one docker exec, which is 3 Docker API calls plus a process start in Android); ensureAndroidInteractive, whose script repeats that boot check itself (`getprop sys.boot_completed` at line 199) and runs a full `dumpsys window` twice back to back (211-212, and again at 234-235); a synchronous appendRuntimeLog (3123, another VPS round trip plus a nonce INSERT); startViewerService (an exec whose script already waits for `[ -S viewer.sock ] && [ -s public_key ]`); …
  - **Fix**: (a) Send best-effort info logs from a goroutine with a 10 s timeout, using the appendRuntimeLogAsync from the finding, at main.go:2037, 2041, 3123 and 3135. Keep warn and error logs synchronous. (b) Remove the androidBootCompleted call from prepareViewer. The probe's first step already returns `virtroid_ready=0 reason=booting`. (c) Read `dumpsys window` once per check, but filter it right away with a single grep for both patterns, then split that small result. Never hold or printf the full dump. (d) Follow-up: have startViewerService's script print `virtroid_viewer_key=$(cat "$public_key")` before both `exit 0` paths, the reuse path and the ready loop. … (Diff: see OA-QUICK-4.2 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: Per session connect, this removes: - one or two getprop execs; - one full `dumpsys window` (each costs roughly 50-300 ms of system_server and shell CPU on a busy 2-vCPU VM); - two signed VM-to-VPS log round trips, each with a Postgres insert. That is about 150-500 ms off the time to return the viewer key. Part (d) would save another 100-300 ms (two more execs). …
  - **Tradeoffs / risks**: Async logs can reach the control plane slightly out of order relative to status updates; they are display-only. Goroutine-per-log is bounded (a handful per start or connect, each with a 10 s timeout); a single ordered sender queue is the stricter alternative. …
  - **Correctness**: The probe's semantics are unchanged: same greps against one consistent snapshot. TestAndroidInteractiveProbeAcceptsFocusedSecondaryDisplay still sees exactly two `grep -m 1 "mCurrentFocus=Window"` and two `grep -m 1 "mAwake=true"`, and no `grep -m 1 "mCurrentFocus="`. …
  - **Validate**: In a kept boot-test VM, time handlePrepareViewer end to end (control-plane request to 202) over 20 connects, before and after. Count execs per connect with `docker events --filter event=exec_start`. …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)
  - **Merged**: also found as "The interactive probe on the session path runs `dumpsys window` twice per check, and prepareViewer repeats probes reconcile just did"

- [ ] **OA-QUICK-4.3 Report the runtime online before the notification agent and selected-app installs, not after**:
  - **Category**: Latency
  - **Severity**: Medium
  - **Evidence**: [main.go:1990-1999](backend/cmd/virtnoded/main.go:1990), [main.go:2017-2023](backend/cmd/virtnoded/main.go:2017), [main.go:2032-2049](backend/cmd/virtnoded/main.go:2032), [main.go:3360-3464](backend/cmd/virtnoded/main.go:3360), [main.go:3536-3630](backend/cmd/virtnoded/main.go:3536), [VirtroidApi.kt:163-165](android-client/app/src/main/java/io/virtroid/client/api/VirtroidApi.kt:163) (+1 more). In ensureRuntimeRunning's booted branch, all of the following run synchronously before `reportRuntimeStatus(... Status: "running", ConnectionStatus: "online")` (main.go:2044): ensureNotificationAgent (adb connect with retries up to 45s, verifyAPKFile, `adb install`, a PUT to the control plane, `am broadcast -W`, up to 6 listener-enable retries; main.go:3360-3464), the interactive probe, and ensureSelectedAppsInstalled (adb connect; per app `pm path`; and for apps not yet installed, download, `adb install` and policy; main.go:3536-3630). The comment at main.go:1994 already calls notification forwarding auxiliary. …
  - **Fix**: Keep the same reorder: boot-complete check, interactive probe (transition pass), gnss, region, viewer prewarm, then report running/online, then the notification agent and ensureSelectedAppsInstalled, with the tainted-runtime discard kept unchanged. Fix the last hunk header to `@@ -2041,10 +2024,32 @@`. If the trusted catalog can carry a set_as_home app, install and apply policy for those apps before the online report, and install the rest after it. Add a test that the online status report happens before any adb install on the transition pass. (Diff: see OA-QUICK-4.3 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: This matters only on a runtime's first start, or after a new catalogue pick: - Notification agent install, provisioning broadcast and listener enable on a 2-vCPU VM still finishing boot: roughly 3-8 s. - Each picked F-Droid app (download from f-droid.org, then adb install and dexopt): roughly 5-20 s. …
  - **Tradeoffs / risks**: Installs now compete for CPU with the user's first seconds of streaming (encoder and SurfaceFlinger), so there may be some early jank. Apps appear a little after the home screen does. A tainted-install discard now ends a session that is already open. …
  - **Correctness**: Security handling is unchanged: errInstalledPackageMissing still discards the runtime, the APK hash pins are untouched, and region/timezone is still applied before apps can see the screen. The steady-state reconcile pass (every 10s) still runs installs and re-reports online, as it does today. …
  - **Validate**: From runtime_logs timestamps per start, take the gap between 'Runtime container ... started' and the 'running/online' status. Compare it with the gap between 'Metadata-only runtime notification forwarding is ready' / 'Installed selected app' and 'Encrypted …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (three-lens adversarial review)

- [ ] **OA-QUICK-4.4 Back off on GNSS feed accept errors instead of spinning**:
  - **Category**: Reliability
  - **Severity**: Low
  - **Evidence**: [gnss.go:170-177](backend/cmd/virtnoded/gnss.go:170). gnssFeeds.serve loops `conn, err := feed.listener.AcceptUnix(); if err != nil { if errors.Is(err, net.ErrClosed) { return }; continue }`. Any accept error other than a closed listener (EMFILE/ENFILE when virtnoded runs out of file descriptors, ENOBUFS, ECONNABORTED) goes straight back to accept4 with no delay and no log line. The loop runs for the whole life of a runtime's feed. The same pattern is in backend/cmd/viewercrypt/main.go:98-102, which at least logs.
  - **Fix**: Add a capped exponential backoff (5 ms doubling to 1 s) on non-ErrClosed accept errors and reset it after a successful accept. Optionally log the first error in each run of errors. stop() still works: it closes the listener, and the next AcceptUnix returns ErrClosed after at most one sleep. (Diff: see OA-QUICK-4.4 under Proposed Code Changes.)
  - **Impact**: Nothing changes in normal operation. The fix only matters in an unlikely failure mode (persistent accept errors, realistically fd exhaustion after a leak elsewhere). There it stops a goroutine spinning at 100% of one of the VM's 2 vCPUs. This is cheap hardening, not a measurable optimisation.
  - **Tradeoffs / risks**: During a burst of accept errors, stop() can take up to 1 s longer to return. Fixes handed out during an outage come back up to 1 s later, and the HAL gets no fix in either case.
  - **Correctness**: Only the error branch changes. The protocol, socket permissions and per-runtime isolation are untouched. Covered by TestGNSSFeedAnswersOnlyALocationRequestWithAPlace, TestGNSSFeedsKeepRuntimesApart, TestGNSSFeedReplacesASocketLeftByAnEarlierNode and TestNodeWithoutFeedsIgnoresThem (gnss_test.go), which exercise serve …
  - **Validate**: Not reproduced. To confirm, lower virtnoded's RLIMIT_NOFILE in a boot-test VM (prlimit --nofile=64:64 on its pid), hold descriptors open, and watch `top -H -p <virtnoded pid>`: one thread should sit at about 100% before the change and near 0% after.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: PLAUSIBLE (one adversarial review)

- [ ] **OA-QUICK-4.5 Drop the write-only gnssSatellite.glonassChannel field**:
  - **Category**: Dead code / Reuse
  - **Severity**: Low
  - **Evidence**: [gnss_sky.go:258](backend/cmd/virtnoded/gnss_sky.go:258), [gnss_sky.go:303](backend/cmd/virtnoded/gnss_sky.go:303). gnssSatellite has `glonassChannel int`, which gnssSky fills on every tracked signal (`glonassChannel: orbit.glonassChannel`). A repo-wide grep for `glonassChannel` (backend, tests, android-client, deploy, .github) finds reads only of gnssOrbit.glonassChannel: gnss_receiver.go:119 for the G1 carrier and gnss_sky_test.go:46-47. Nothing reads the satellite's copy. The GLONASS channel already reaches the record through signal.carrierHz.
  - **Fix**: Remove the field and its assignment. gnssOrbit.glonassChannel stays. (Diff: see OA-QUICK-4.5 under Proposed Code Changes.)
  - **Impact**: Cleanup only. Each tracked signal's struct gets 8 bytes smaller (about 40-90 per fix), which makes no measurable runtime difference. The real gain is that no field is left that looks used but is not.
  - **Tradeoffs / risks**: None. If a later record format needs the channel, the field comes back with it.
  - **Correctness**: No reader exists, so the Sv lines, NMEA, DOP and receiver record are byte-identical. The compiler catches any missed reference. gnss_sky_test.go (TestGNSSSky*, TestGNSSLocationRecordCarriesTheSky, TestGNSSNMEADescribesTheFix) covers the output.
  - **Validate**: `go build ./cmd/virtnoded && go test ./cmd/virtnoded -run 'GNSS'` from backend/ pass unchanged.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Classification**: Dead Code · **Removal safety**: Safe · **Reuse scope**: local file

- [ ] **OA-QUICK-4.6 Skip identical running/online status posts on every 10 s pass**:
  - **Category**: Cost
  - **Severity**: Low
  - **Evidence**: [main.go:2044](backend/cmd/virtnoded/main.go:2044), [main.go:2442](backend/cmd/virtnoded/main.go:2442), [main.go:426](backend/cmd/virtnoded/main.go:426). For a runtime that is already running and online, every full reconcile pass (every 10 s) ends in `reportRuntimeStatus(... Status: "running", ConnectionStatus: "online" ...)` (2044-2049). On the VPS that is a signed request, a nonce transaction, and `UPDATE runtimes SET ... updated_at = NOW()` (store.go updateRuntimeObservationRecord). The only value that changes is load_average, which only the operator console reads (store/operator.go:119); no liveness check reads runtimes.updated_at (the idle reaper uses viewer heartbeats).
  - **Fix**: When the fetched assignment already shows running/online with the same adb_port and no last_error, report only if a minute has passed since the last report for that runtime. Any transition (transitioningOnline) or difference is still reported immediately.
  - **Impact**: Per running runtime (one per VM), status POSTs and runtimes UPDATEs drop from 6 to 1 per minute, along with the nonce work and the signature check on each. Total control-plane requests from the reconcile loop drop about 40%, because the assignments GET stays. At today's handful of concurrent sessions this saves a few requests per minute on the VPS, which is negligible. …
  - **Tradeoffs / risks**: The operator console's load_average and the runtime's updated_at refresh every 60 s instead of every 10 s. An external edit of container_name alone (nothing does this) would be corrected within 60 s rather than 10 s.
  - **Correctness**: Any status, connection_status, adb_port or last_error difference still triggers a report, because transitioningOnline covers status/connection and the explicit checks cover the rest. Only no-op updates are suppressed. After a node restart the map is empty, so the first pass reports. …
  - **Validate**: On the VPS, count POST /api/v1/internal/runtimes/{id}/status per minute per host in access logs or virtroidd metrics, before and after, with one runtime online.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-4.7 Poll the viewer's start at 200 ms instead of 1 s steps**:
  - **Category**: Latency
  - **Severity**: Low
  - **Evidence**: [main.go:162](backend/cmd/virtnoded/main.go:162), [main.go:4543](backend/cmd/virtnoded/main.go:4543), [main.go:4550](backend/cmd/virtnoded/main.go:4550). Three waits on the viewer start path poll with `sleep 1`: the in-guest viewer script waits for scrcpy.sock (`for i in 1..10; do [ -S ] && break; sleep 1; done`, line 162); startViewerService waits for the old viewer to stop (1..10, line 4543); and it waits for `running && -S viewer.sock && -s public_key` (1..30, line 4550). The prewarm runs these before the runtime is reported online, and a viewer restart (for example a phone whose clamped long side is not 1600) runs them on session connect.
  - **Fix**: Use counted while loops with `sleep 0.2` and five times the iterations, which keeps the same total timeouts. (Diff: see OA-QUICK-4.7 under Proposed Code Changes.)
  - **Impact**: Saves about 0.5-1 s on average from the time to online at every runtime start (two chained 1 s poll overshoots), which is under 2% of the "minute or two" first start. A viewer restart at connect saves up to about 1.5 s. The extra cost is negligible: a few more getprop and stat calls per second during the wait.
  - **Tradeoffs / risks**: Up to five times more getprop and stat calls during the wait; negligible. The viewer script asset is rewritten at node start (ensureAssets), so the change takes effect after a node restart or image update.
  - **Correctness**: Total timeouts are unchanged (10 s, 10 s, 30 s). mksh supports `$(( ))`, and `set -eu` is fine with these constructs. The added Go strings contain no `%`, so the fmt.Sprintf arguments are unchanged. …
  - **Validate**: Compare runtime_logs gaps between 'Prewarming encrypted viewer bridge.' and 'Encrypted viewer bridge prewarmed.' across 10 boot-test starts before and after; the 'viewer-start' line in /data/local/tmp/virtroid-viewer.log gives the in-guest side.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-4.8 Remove the unused viewer-launch, provisioning and helper code from virtnoded**:
  - **Category**: Dead code / Reuse
  - **Severity**: Low
  - **Evidence**: [main.go:1880](backend/cmd/virtnoded/main.go:1880), [main.go:3155](backend/cmd/virtnoded/main.go:3155), [main.go:4433](backend/cmd/virtnoded/main.go:4433), [main.go:4440](backend/cmd/virtnoded/main.go:4440), [main.go:4483](backend/cmd/virtnoded/main.go:4483), [main.go:4588](backend/cmd/virtnoded/main.go:4588) (+6 more). A repo-wide grep over backend, android-client, deploy, CI and tests (excluding stale copies under .claude/worktrees) finds no callers of: ensureRuntimeProvisioned (1880-1941), startViewerServer (4440-4481, an adb-launched viewer with exec.Command lacking a context and a wait goroutine), startViewerProcessInContainer (4588-4607), adbLogcatCapture (4433-4438), setContainerProp (4483-4491), containerGateway (5289-5303) or derefInt (5396-5401). execInContainerDetachedAny (4897) is called only by startViewerProcessInContainer, and execInContainerDetached (4663) only by execInContainerDetachedAny. …
  - **Fix**: Delete the functions listed. Drop the host viewer log block in waitForViewerPort along with viewerCommandLogPath. Remove the local max so the built-in is used. The diff covers the small helpers; remove ensureRuntimeProvisioned, startViewerServer, startViewerProcessInContainer, execInContainerDetachedAny, execInContainerDetached and viewerCommandLogPath the same way, and let `go build ./... && go vet ./...` confirm. (Diff: see OA-QUICK-4.8 under Proposed Code Changes.)
  - **Impact**: Roughly 250-300 fewer lines in main.go, with no runtime or performance effect. It removes maintenance surface and an old adb viewer-launch path that bypasses the in-guest init service.
  - **Tradeoffs / risks**: None, unless someone planned to revive the adb-launched viewer, which would bypass the in-guest init service and its sealed key handoff and should not come back anyway.
  - **Correctness**: The compiler enforces it: any remaining reference fails `go build`. The built-in max has the same semantics for ints. The Gateway field of dockerInspectResponse stays (it is decoded but harmless). Covered by `go test ./cmd/virtnoded/...` and CI.
  - **Validate**: `cd backend && go build ./... && go vet ./... && go test ./cmd/virtnoded/...` after removal; `grep -rn 'startViewerServer\|ensureRuntimeProvisioned\|execInContainerDetached' backend` returns nothing.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Classification**: Dead Code · **Removal safety**: Safe · **Reuse scope**: local file

- [ ] **OA-QUICK-4.9 Polling cadences add an average of 4-6 s of pure wait to each start; honor retry_after and stop the 5 s readiness step**:
  - **Category**: Latency
  - **Severity**: Low
  - **Evidence**: [RuntimeHostProvisioning.kt:9](android-client/app/src/main/java/io/virtroid/client/RuntimeHostProvisioning.kt:9), [RuntimeHostProvisioning.kt:23-33](android-client/app/src/main/java/io/virtroid/client/RuntimeHostProvisioning.kt:23), [RuntimeHostProvisioning.kt:65](android-client/app/src/main/java/io/virtroid/client/RuntimeHostProvisioning.kt:65), [provisioner.go:23](backend/internal/httpapi/provisioner.go:23), [provisioner.go:58-69](backend/internal/httpapi/provisioner.go:58), [MainActivity.kt:851-891](android-client/app/src/main/java/io/virtroid/client/MainActivity.kt:851) (+2 more). These polls are serialized and each adds about half its interval on average. (a) While the VM is prepared, the phone retries the whole start lease every 5s (RuntimeHostProvisioning.kt:9,65). It ignores the server's `retry_after_seconds`, which is also a fixed 5 (provisioner.go:23,58), even after the VM is in booting/ready and the node's first heartbeat is seconds away: about 2.5s on average after the VM becomes placeable. (b) The node's transition poll (2s, config.go:311) picks up the start assignment (about 1s on average) and notices boot completion (about 1s). …
  - **Fix**: Make these changes: 1. The server sends retry_after_seconds=2 (and Retry-After: 2) when vm.State is booting, and keeps 5s for earlier states. 2. The client parses retry_after_seconds, clamps it to 1-10s and sleeps for that value. 3. Cap runtimeWaitDelayMs at 2s in both MainActivity.kt:884-891 and ControlsActivity.kt:505-512. Better: move the delay into one shared helper so the two copies cannot drift. 4. Move updateProvisioningMetadata/listRuntimeLogs out of the readiness critical path. Launch it in a separate coroutine, or run it only on every Nth iteration, so the getRuntimeState check is not delayed by a second signed round trip. 5. Add a RuntimeHostProvisioningTest case for retry_after_seconds, covering clamping and the default. … (Fix as corrected by the verifier.)
  - **Impact**: On starts that have to bring up the account's VM, which is most starts after 30 minutes idle, about 1.5s is saved on average, from the 5s lease retry dropping to 2s. Readiness detection saves about 1.5s more, but only when Android boot plus restore passes 120s after the start is accepted, which the code does not show. …
  - **Tradeoffs / risks**: Long first boots poll at 0.5 Hz instead of 0.2 Hz, about 2 signed requests per 2s per starting phone, which is negligible at this scale. Long-poll needs a server-side wait (LISTEN/NOTIFY or a short internal poll) and HAProxy timeouts above the wait.
  - **Correctness**: Only timing changes. Request contents, signatures and the lease/attestation flow are unchanged, and the RUNTIME_HOST_PROVISIONING_MAX_WAIT_MS deadline still bounds the retries. …
  - **Validate**: Instrument the phone's app log with timestamps at 'host ready' (first non-provisioning lease response), 'start accepted', 'state online observed' and 'createSession sent'. …
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)


### 5. Snapshots and Sia storage

- [ ] **OA-QUICK-5.1 Retry a failed Sia upload before falling back to the VM's disk**:
  - **Category**: Reliability
  - **Severity**: Medium
  - **Evidence**: [blobstore_sia.go:271-286](backend/cmd/virtnoded/blobstore_sia.go:271), [blobstore.go:438-448](backend/cmd/virtnoded/blobstore.go:438), [store.go:6955-6961](backend/internal/store/store.go:6955), [provisioning.go:563-571](backend/internal/store/provisioning.go:563), [README.md:257-259](deploy/aleph/README.md:257). siaBlobStore.persistFromDir calls objects.put once (blobstore_sia.go:276-286) and returns `upload snapshot to sia: %w` on any error. persistSessionData then, for any non-quota, non-cancel error, re-snapshots to the local-disk store (blobstore.go:439-447: "Sia is unreachable or not ready: this generation stays on the node's disk"). The status update for a local-disk manifest sets blob_host_id to this VM (store.go:6957-6960 "Only a local-disk snapshot ties the runtime to this node"), and the retire query skips any VM referenced by r.blob_host_id (provisioning.go:568-570). …
  - **Verifier correction**: The line numbers and code descriptions are right. The put call spans blobstore_sia.go:276-286, and newSnapshotID is called at 259-262. The retire query's NOT EXISTS clause is at provisioning.go:568-571. Three claims are wrong or missing context: 1. …
  - **Fix**: Keep the proposed loop: 3 attempts, re-seek the immutable snapshot.enc to offset 0, use a fresh snapshotID and a fresh chunkHasher per attempt, release the RLock while waiting, wait 5 s doubling with jitter, and stop at once on ctx.Done(). In tests, zero the delay with a package-level init() in blobstore_sia_test.go, so every path is covered, including newSiaTestNode and nodeAgent.siaStore(). Add a failure counter to fakeSiaObjects (putFailures int, decremented on each put) and a test where put fails once and then succeeds: the manifest's store must be sia-indexd, and only the committed snapshot may remain after cleanupBlobStorage. In the tradeoffs, record that the worst-case stop time is about 3x one upload attempt. … (Fix as corrected by the verifier.)
  - **Impact**: The effect depends on how often Sia uploads fail briefly, and nothing measured here gives that rate. Each such failure costs one idle 2-vCPU/4 GiB Aleph VM that stays up until the account next starts and stops, which can be days, instead of retiring after 30 min. While that lasts, the account's newest data sits only on a disk that is wiped on reboot. …
  - **Tradeoffs / risks**: A stop that will fail anyway takes ~20 s longer before falling back. Retrying a persistent error such as too few hosts is wasted but bounded. Each failed attempt can leave unpinned slabs that count against quota until the next PruneSlabs, which already runs on the next delete.
  - **Correctness**: The upload source is the same immutable encrypted file, re-read from offset 0. The chunk hashes come from the hasher of the attempt that succeeded, and hasher.total is still checked against totalBytes. The committed/remove defer is registered only after a successful put, as before. …
  - **Validate**: Count 'Sia storage was unavailable, so this snapshot stays on the runtime server' runtime-log lines and runtimes with blob_store_kind='local-disk' AND blob_host_id IS NOT NULL on a Sia image. Correlate with provisioned_vms that are never retired. …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (three-lens adversarial review)

- [ ] **OA-QUICK-5.2 Stop staging whole snapshots in the VM's RAM-backed TMPDIR**:
  - **Category**: Memory
  - **Severity**: Medium
  - **Evidence**: [blobstore.go:977](backend/cmd/virtnoded/blobstore.go:977), [blobstore.go:1106-1110](backend/cmd/virtnoded/blobstore.go:1106), [blobstore.go:1510](backend/cmd/virtnoded/blobstore.go:1510), [blobstore.go:1627-1631](backend/cmd/virtnoded/blobstore.go:1627), [vm-init.sh:8](deploy/aleph/nix/vm-init.sh:8), [vm-init.sh:24-27](deploy/aleph/nix/vm-init.sh:24). localBlobStore and renterdBlobStore build their temp path with filepath.Join(os.TempDir(), "virtroid-...enc") for both persist and restore. In the runtime VM, vm-init.sh exports TMPDIR=/run/tmp and mounts /run as tmpfs with no size= option, which defaults to 50% of RAM (~2 GiB on a 4096 MiB VM). virtnoded inherits that environment. The local store is the Sia fallback on every stop where Sia fails (blobstore.go:442) and the primary store on local-disk images. Runs on every local save and restore.
  - **Fix**: Stage on the runtime filesystem (the encrypted data disk) the way the Sia store already does (_blobstore/sia-tmp). Add a tempDir field set by blobStores() to RuntimeRoot/_blobstore/staging, falling back to os.TempDir() when it is empty (stores built directly in tests). Deeper follow-up: have the local store cut chunk files straight from the encrypted stream and drop the temp file. (Diff: see OA-QUICK-5.2 under Proposed Code Changes.)
  - **Impact**: Applies only to the local-disk path: the Sia-failure fallback, or nodes configured as local-disk. During a save or restore it frees RAM equal to the compressed snapshot (hundreds of MiB to about 2 GiB on a 4 GiB VM). It also removes the ENOSPC failure for compressed snapshots bigger than roughly 2 GiB minus whatever else is on /run, so the fallback works for large accounts. …
  - **Tradeoffs / risks**: Staging I/O now goes through dm-crypt on the data disk (CPU for AES, plus disk writes) instead of RAM, and needs free disk equal to one compressed snapshot. The local preflight already checks disk headroom on that filesystem.
  - **Correctness**: Same file names and lifecycle (deferred Remove). Only the directory changes, and it is private (0700) under RuntimeRoot/_blobstore, outside the local store's namespace directories, so pruneRuntime/clearRuntime never see it. …
  - **Validate**: On a kept boot-test VM: `df /run` and `free -m` during a forced local-fallback save of a 1-2 GiB /data before and after; confirm ENOSPC/OOM disappears and Shmem in /proc/meminfo stays flat.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-5.3 Stop archive/tar from looking up every Android uid in /etc/passwd**:
  - **Category**: CPU
  - **Severity**: Low
  - **Evidence**: [blobstore.go:2821](backend/cmd/virtnoded/blobstore.go:2821), [blobstore.go:2866](backend/cmd/virtnoded/blobstore.go:2866), [flake.nix:45](deploy/aleph/nix/flake.nix:45). addDirectoryEntry and addRegularFileEntry call tar.FileInfoHeader(info, "") for every entry under /data. With a plain fs.FileInfo, archive/tar's statUnix calls user.LookupId and user.LookupGroupId and caches only successes (stdlib archive/tar/stat_unix.go: `else if u, err := user.LookupId(...); err == nil { userMap.Store(...) }`). The image is built with CGO_ENABLED=0 (flake.nix:45), so each lookup opens and parses /etc/passwd or /etc/group. Android's uids/gids (1000 system, 10xxx apps, 9997 everyone, ...) are not in the VM's passwd, so every lookup fails and repeats on every entry. Runs per file and directory on every save.
  - **Fix**: Wrap the FileInfo in a type that implements tar.FileInfoNames and returns empty names, which turns the lookups off. (Diff: see OA-QUICK-5.3 under Proposed Code Changes.)
  - **Impact**: Removes about 2 failed passwd/group open+parse cycles (~10 syscalls) per non-root /data entry on each save. That is roughly 10-20 µs per entry, or about 0.3-1 s of CPU per save for 30-50k entries on the 2-vCPU VM. Because the tar is written to a temp file before upload, the time comes off stop/save latency, which is small next to compression, encryption and upload. …
  - **Tradeoffs / risks**: Tar headers no longer carry host user/group names (they were the VM's names anyway, never Android's).
  - **Correctness**: FileInfoHeader still calls sysStat with the embedded Sys(), so Uid/Gid/mode/mtime are unchanged and populateTarOwnership still runs on the original info. Restore never reads Uname/Gname, and old snapshots restore as before. Covered by TestSnapshotRoundTrip, TestSnapshotWriter* and TestExtractTar*. …
  - **Validate**: On a kept boot-test VM: `strace -c -f -e trace=openat -p $(pidof virtnoded)` during a stop, and count opens of /etc/passwd and /etc/group (expect about 2 per entry before the change, 0 after). Or time writeSnapshotWithContext on a copy of a real /data.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-5.4 Skip per-entry symlink walks and MkdirAll under directories the restore created**:
  - **Category**: Algorithm
  - **Severity**: Low
  - **Evidence**: [blobstore.go:2980-2985](backend/cmd/virtnoded/blobstore.go:2980), [blobstore.go:3011-3016](backend/cmd/virtnoded/blobstore.go:3011), [blobstore.go:3147-3174](backend/cmd/virtnoded/blobstore.go:3147). For every tar entry, extractTarToRoot calls ensureRootPathHasNoSymlinks(root, entryName, true), which does root.Lstat on every prefix of the path (each os.Root Lstat itself opens each intermediate directory, so the cost is O(depth²) openat/close per entry), then root.MkdirAll(path.Dir(entryName)), which walks the components again, and finally root.OpenFile/Mkdir. Typical Android paths are 4-7 components deep (e.g. app/~~x==/pkg-y==/oat/arm64/base.odex). Runs per entry on every restore, before Android starts.
  - **Fix**: Track the directories this extraction created (Mkdir returned nil), plus the root ".". When an entry's parent is in that set, skip ensureRootPathHasNoSymlinks and MkdirAll: the leaf is still protected by O_CREATE|O_EXCL for files and by the EEXIST plus Lstat-is-dir check for directories. Paths whose parents existed before, or were made implicitly, keep the full check. (Diff: see OA-QUICK-5.4 under Proposed Code Changes.)
  - **Impact**: Per entry, this cuts path-resolution syscalls from about d^2 + 4d to about 2d, roughly 60 down to about 12-15 for a depth-6 file. With about 1-1.5 us per openat/close/fstatat inside the SEV-SNP guest (syscalls cause no VM exits), that is about 1 M fewer syscalls for 30k entries, or roughly 0.5-2 s off restore. With a few thousand entries the saving is under 0.3 s. …
  - **Tradeoffs / risks**: A small map of created directory names (bounded by entry count, which is already capped at 1M).
  - **Correctness**: os.Root still confines every operation. The fast path applies only beneath directories this run created itself in a root that nothing else writes to during the restore (restoreDir is fresh, unmounted, and the container is not running). …
  - **Validate**: `strace -c -f` (openat, newfstatat, mkdirat counts) during prepareSessionData on a kept VM restoring a realistic /data, or a Go benchmark extracting a synthetic 30k-file, depth-6 archive before and after.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-5.5 Drop the fsync of a staging file every caller deletes**:
  - **Category**: I/O
  - **Severity**: Low
  - **Evidence**: [blobstore.go:2271-2282](backend/cmd/virtnoded/blobstore.go:2271). writeSnapshotWithContext calls file.Sync() on the whole encrypted snapshot and then syncDirectory(filepath.Dir(snapshotPath)). Its production callers (local, renterd and Sia persistFromDir) all re-open that file, copy it into their store (local chunks get their own writeFileAndSync, Sia/renterd upload it) and delete it via defer. The only other caller, writeSnapshot, is used only by tests. Runs once per stop.
  - **Fix**: Remove the Sync and the directory sync, and leave a comment saying why. (Diff: see OA-QUICK-5.5 under Proposed Code Changes.)
  - **Impact**: One forced write-back of the whole compressed snapshot is saved per stop. On the production Sia path the upload is network-bound (about 4.8 MiB/s), so for 64 MiB the fsync is roughly 0.2-0.5 s against about 13 s of upload, a few percent. …
  - **Tradeoffs / risks**: None for the current callers. A future caller that keeps this file as its durable copy would need to sync it itself.
  - **Correctness**: Readers in the same process see the data through the page cache. The local store's durability comes from writeFileAndSync on each chunk plus syncDirectory on the staging and base dirs (blobstore.go:1051, 1075-1084), which stay. …
  - **Validate**: Time writeSnapshotWithContext on a kept VM for a 256 MiB+ /data with and without the Sync (or `strace -T -e fsync`).
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-5.6 Leave anr, tombstones and system/dropbox out of snapshots**:
  - **Category**: Cost
  - **Severity**: Low
  - **Evidence**: [blobstore.go:343](backend/cmd/virtnoded/blobstore.go:343), [blobstore.go:372-385](backend/cmd/virtnoded/blobstore.go:372), [blobstore.go:2795-2798](backend/cmd/virtnoded/blobstore.go:2795). After every restore, prepareSessionData calls pruneEphemeralAndroidState, which RemoveAll's /data/anr, /data/system/dropbox and /data/tombstones (blobstore.go:343, 372-385). The tar walker still archives, compresses, encrypts and uploads those directories on every stop (addEntry, blobstore.go:2795-2798). Runs once per stop.
  - **Fix**: Share one list between pruning and the walker, and skip those directories at save time. (Diff: see OA-QUICK-5.6 under Proposed Code Changes.)
  - **Impact**: Usually from 0 up to a few MiB less per snapshot before compression, and less after gzip, since ANR traces and DropBox text compress well. It can reach 10-20+ MiB after crash loops: DropBox is limited to about 10 MiB, and the most recent tombstones (on the order of 32) are kept. …
  - **Tradeoffs / risks**: None functionally: restored state is identical. Crash dumps were never available after a restore anyway.
  - **Correctness**: pruneEphemeralAndroidState still runs (covering legacy snapshots that contain these dirs), and RemoveAll on a missing path returns nil. Android's init.rc and DropBoxManagerService recreate the directories at boot, exactly as after today's prune. …
  - **Validate**: On a kept VM after some use: `du -sh /srv/virtroid/runtimes/*/data/{anr,tombstones,system/dropbox}` before a stop, and compare manifest TotalBytes with and without the change.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-5.7 Use 16 MiB verification chunks for Sia manifests**:
  - **Category**: Network
  - **Severity**: Low
  - **Evidence**: [blobstore_sia.go:131-139](backend/cmd/virtnoded/blobstore_sia.go:131), [blobstore.go:54-55](backend/cmd/virtnoded/blobstore.go:54), [blobstore.go:1229-1247](backend/cmd/virtnoded/blobstore.go:1229), [main.go:263](backend/cmd/virtnoded/main.go:263). siaStore() sets chunkSize: blobChunkSize (4 MiB). A Sia snapshot is one object, and its chunks exist only as manifest hash entries (chunkHasher and copyStreamedBlobChunk stream them without buffering). Each entry carries Index, a ~110-char Key, Size and a 64-hex SHA256 (~220 bytes of JSON). The manifest travels in every assignment poll (runtimeAssignment.BlobManifestJSON, main.go:263) every 10 s, or every 2 s during transitions, and is parsed several times per stop. Validation already accepts chunks up to maxBlobChunkSize = 16 MiB, both in virtnoded (blobstore.go:1229, 1246) and on the control plane (store.go chunk.Size <= 16<<20).
  - **Fix**: Set the Sia store's chunk size to maxBlobChunkSize. Existing 4 MiB manifests keep restoring, because restore uses the per-manifest chunk sizes. (Diff: see OA-QUICK-5.7 under Proposed Code Changes.)
  - **Impact**: Sia manifests get about 4x smaller: about 56 KiB down to 14 KiB per GiB of snapshot, or about 220 KiB down to 55 KiB for a 4 GiB snapshot. For each assigned runtime, the assignment response shrinks by that much on every 10 s poll (2 s during transitions). That is a few KB/s of VPS egress, JSON encoding and Postgres row reads per host. …
  - **Tradeoffs / risks**: Integrity failures are localized to 16 MiB instead of 4 MiB, which only matters for diagnostics. If the streaming verified restore is adopted, its per-chunk buffer becomes 16 MiB.
  - **Correctness**: validateBlobManifestForRuntime enforces chunk.Size <= manifest.ChunkSize <= maxBlobChunkSize, and the control plane accepts chunk sizes up to 16 MiB with counts below 16 GiB / 4 MiB. Chunk key format and MAC are unchanged. maxBlobManifestChunks is still an upper bound. …
  - **Validate**: len(marshalBlobManifest(manifest)) for a test snapshot before and after, and the response size of /api/v1/internal/hosts/<id>/assignments for a host with a large running runtime.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-5.8 Remove unused validateBlobManifest**:
  - **Category**: Dead code / Reuse
  - **Severity**: Low
  - **Evidence**: [blobstore.go:1170-1172](backend/cmd/virtnoded/blobstore.go:1170). `func validateBlobManifest(manifest *blobManifest) error { return validateBlobManifestForRuntime(manifest, "") }`. A repo-wide grep for `validateBlobManifest(` across backend (tests included), android-client, deploy and .github finds only its definition. Every caller uses validateBlobManifestForRuntime.
  - **Fix**: Delete it. (Diff: see OA-QUICK-5.8 under Proposed Code Changes.)
  - **Impact**: Cleanup only, with no effect at runtime. It removes 4 lines and an easy-to-misuse validation entry point that skips the runtime-ID binding.
  - **Tradeoffs / risks**: None.
  - **Correctness**: No references. The package compiles without it (go vet ./... would flag any leftover use).
  - **Validate**: `grep -rn 'validateBlobManifest(' /Users/mbp/Virtroid` returns only the definition, and `go build ./...` / `go test ./cmd/virtnoded/` pass after removal.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Classification**: Dead Code · **Removal safety**: Safe · **Reuse scope**: local file

- [ ] **OA-QUICK-5.9 Use crypto/hkdf instead of the hand-rolled hkdfSHA256**:
  - **Category**: Dead code / Reuse
  - **Severity**: Low
  - **Evidence**: [blobkey_envelope.go:185-206](backend/cmd/virtnoded/blobkey_envelope.go:185), [blobstore.go:2451-2461](backend/cmd/virtnoded/blobstore.go:2451). blobkey_envelope.go implements RFC 5869 by hand (hkdfSHA256 + hmacDigest), while blobstore.go in the same package already uses the standard crypto/hkdf (hkdf.Key) for snapshot keys. hmacDigest is used only by hkdfSHA256. Runs once per blob-key envelope decrypt (session start).
  - **Fix**: Implement hkdfSHA256 with hkdf.Key, which gives byte-identical output (Extract = HMAC(salt, secret), Expand T(i) = HMAC(PRK, T(i-1)||info||i)), and delete hmacDigest. Imports: drop crypto/hmac and hash, add crypto/hkdf. (Diff: see OA-QUICK-5.9 under Proposed Code Changes.)
  - **Impact**: Removes about 20 lines of custom crypto code. Runtime and performance are unchanged: it runs once per blob-key envelope decrypt and produces the same bytes.
  - **Tradeoffs / risks**: None. All callers pass a 32-byte salt and length 32.
  - **Correctness**: For a non-empty salt, the output is byte-identical to RFC 5869 as implemented by hand. Envelope tests compute their wrapping keys with hkdfSHA256 and the phone's derivation must still match, so run TestRuntimeBlobKeyAcceptsVerifierMatch, TestRuntimeBlobKeyRejectsVerifierMismatch, the blob_seal_key_test.go envelope …
  - **Validate**: go test ./cmd/virtnoded/ -run 'BlobKey|Seal' passes. Optionally add a known-answer test against RFC 5869 test case 1.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Classification**: Reuse Opportunity · **Removal safety**: Safe · **Reuse scope**: local file


### 6. Viewer and streaming (node, scrcpy server, Android viewer)

- [ ] **OA-QUICK-6.1 Request low-latency decoding on every decoder, with vendor keys and a fallback**:
  - **Category**: Latency
  - **Severity**: Medium
  - **Evidence**: [VideoDecoder.java:116-131](android-client/app/src/main/java/org/client/scrcpy/decoder/VideoDecoder.java:116), [VideoDecoder.java:155-166](android-client/app/src/main/java/org/client/scrcpy/decoder/VideoDecoder.java:155). requestLowLatency() sets KEY_PRIORITY=0, and sets KEY_LOW_LATENCY=1 only when the decoder that `MediaCodec.createDecoderByType("video/avc")` picked advertises FEATURE_LowLatency. No vendor low-latency or picture-order keys are set, and no decoder that supports FEATURE_LowLatency is looked for. This runs on every configure (session start, each surface re-attach). Its effect applies to every decoded frame (about 60 per second while the screen changes).
  - **Fix**: Build the format in one helper that takes an extraTuning flag: - extraTuning=true: KEY_PRIORITY 0, KEY_LOW_LATENCY 1 on API 30+ (always), and the vendor keys chosen by codec name. - extraTuning=false: exactly today's format (KEY_PRIORITY 0, and KEY_LOW_LATENCY only when FEATURE_LowLatency is advertised). Configure with extraTuning=true first. On IllegalArgumentException or IllegalStateException, call releaseCodecLocked(), create a new decoder, and configure it with extraTuning=false, so the fallback is today's production behaviour. Keep the MediaCodecInfo import and add java.util.Locale. Verify with a queue-to-release latency log on at least one Qualcomm, one Exynos and one Tensor phone. … (Diff: see OA-QUICK-6.1 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: Depends on the phone, and not yet measured. On phones whose default AVC decoder holds output for display reordering (commonly older and mid-range Qualcomm, and some Exynos/Kirin/Amlogic), the decoder adds 1 to 4 frames of latency during continuous motion: about 16 to 66 ms at 60 fps on every frame of every session. …
  - **Tradeoffs / risks**: Picture-order mode would be wrong for streams with B-frames, but this encoder sends none. Vendor keys are matched by codec name. The fallback path costs one extra codec create only on decoders that reject a key.
  - **Correctness**: Codec2 ignores keys it does not know. The fallback keeps today's behaviour when a key is rejected: today that failure throws out of loop() and ends the session. CodecException is a subclass of IllegalStateException, so the catch covers it. csd buffers are duplicated so a second configure sees the full SPS/PPS. …
  - **Validate**: Temporarily record System.nanoTime() per queued input (FIFO) in decodeSample, and compute the queue-to-release delta in the output loop. Log p50 and p95 decode latency on a Qualcomm phone before and after. …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: PLAUSIBLE (three-lens adversarial review)

- [ ] **OA-QUICK-6.2 Measure stream lateness on a monotonic clock, and give audio the same rolling baseline as video**:
  - **Category**: Reliability
  - **Severity**: Medium
  - **Evidence**: [Scrcpy.java:744-751](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:744), [Scrcpy.java:812-833](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:812), [Scrcpy.java:864-870](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:864), [ScrcpySessionHost.kt:65](android-client/app/src/main/java/io/virtroid/client/viewer/ScrcpySessionHost.kt:65). Per video packet: `long now = System.currentTimeMillis(); long offset = now - pts/1000;` with a minimum that rises 10 ms per minute, and key frames are skipped when `behind >= 750`. Per audio packet (about 47 per second): `if (lastAudioOffset == 0) lastAudioOffset = System.currentTimeMillis() - pts/1000;` set from the first packet only, then the packet is decoded only if `now - (lastAudioOffset + pts/1000) < delay`, where delay = 50 (ScrcpySessionHost.kt:65). Server PTS values are monotonic: Surface timestamps and AudioRecord TIMEBASE_MONOTONIC.
  - **Fix**: Use SystemClock.elapsedRealtime() for the video and audio arrival times, keep the audio minimum with the same 10 ms/minute creep as video, and drop audio only when offset minus that minimum is at least max(delay, LATE_AUDIO_MS = 150). (Diff: see OA-QUICK-6.2 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: Wall-clock steps during a session are rare, but when one happens today video freezes until reconnect and audio goes silent; the fix removes that. The audio baseline fix matters more often. Audio latency becomes bounded at about 150 ms over the quickest audio seen, instead of depending on the first packet. …
  - **Tradeoffs / risks**: LATE_AUDIO_MS = 150 accepts more jitter than today's effective 50 ms before dropping. That means fewer audible gaps on mobile networks, at up to 150 ms of extra audio latency in the worst case. Tune it with the low-latency AudioTrack change.
  - **Correctness**: Only differences between offsets are used, so the time base does not matter as long as it is monotonic. elapsedRealtime is monotonic, and the server's PTS values are monotonic too. The video logic is unchanged apart from the clock source. streamBehindMs keeps the same meaning for the latency readout. …
  - **Validate**: On a test phone, turn off automatic time and set the clock 2 s ahead during a session. Today the picture freezes at the next key frame. With the fix nothing happens. For audio drift, log (offset - lastAudioOffset) every 10 s over a 60-minute session.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-6.3 Play runtime audio on a low-latency AudioTrack**:
  - **Category**: Latency
  - **Severity**: Medium
  - **Evidence**: [AudioDecoder.java:34-38](android-client/app/src/main/java/org/client/scrcpy/decoder/AudioDecoder.java:34), [AudioDecoder.java:222-243](android-client/app/src/main/java/org/client/scrcpy/decoder/AudioDecoder.java:222). `new AudioTrack(AudioManager.STREAM_MUSIC, 48000, CHANNEL_OUT_STEREO, PCM_16BIT, getMinBufferSize(...), MODE_STREAM)` uses the deprecated constructor with no performance mode, created on every audio CONFIG. Each decoded AAC frame (about 47 per second) is copied into `new byte[info.size]` and written with a blocking write.
  - **Fix**: Build the track with AudioTrack.Builder, USAGE_MEDIA attributes, PERFORMANCE_MODE_LOW_LATENCY, and a buffer of at least two AAC frames to absorb network jitter. Optionally reuse one growable pcm array instead of allocating per frame. It must stay a copy, so the codec read lock is never held across the blocking write. (Diff: see OA-QUICK-6.3 under Proposed Code Changes.)
  - **Impact**: On phones that send media to deep_buffer (Pixels and many OEM builds), audio should lag about 40-120 ms less and line up with video again. On devices that already use the primary output it gains about 10-30 ms, and on Bluetooth output nothing. It costs no server or cloud resources. …
  - **Tradeoffs / risks**: A smaller buffer underruns more easily on jittery networks, so keep the two-frame floor and tune it together with LATE_AUDIO_MS. The fast path also uses slightly more power.
  - **Correctness**: Same format, sample rate and blocking stream-mode writes. minSdk is 28, so the Builder and setPerformanceMode (API 26) are always available. The lifecycle and lock structure are unchanged. No unit test covers AudioDecoder. Check by hand on two or three devices.
  - **Validate**: `adb shell dumpsys media.audio_flinger` during a session shows which output thread (FastMixer, primary or deep_buffer) the client's track is on. Compare AudioTrack.getTimestamp() latency, or clap-to-sound and lip-sync on a test video, before and after.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-6.4 Cap unsent bytes on the edge relay so slow phone links back up to the encoder instead of queueing in HAProxy**:
  - **Category**: Latency
  - **Severity**: Medium
  - **Evidence**: [haproxy.cfg:54](deploy/vps/haproxy.cfg:54), [docker-compose.yml:555](deploy/vps/docker-compose.yml:555), [relay_forward.go:129](backend/cmd/virtnoded/relay_forward.go:129), [viewer_socket.go:21](backend/cmd/virtnoded/viewer_socket.go:21), [main.go:1625](backend/cmd/virtnoded/main.go:1625). On the direct path the design keeps buffers small on purpose. viewer_socket.go:12-25 sets 64 KiB unix buffers and TCP_NOTSENT_LOWAT=128 KiB on the phone's socket (main.go:1625-1629). viewercrypt sets socketBuffer = 64<<10. The scrcpy server's LocalSocket uses a 64 KiB send buffer and adaptBitRate times each write (ScreenEncoder.java:339-341). The comments say why: video the network cannot carry should wait in the encoder, which then skips frames. The fallback path is different. Phones that cannot reach the node directly (Scrcpy.java:572-580, e.g. …
  - **Verifier correction**: The location and code citations are correct. The size of the problem is overstated. "Up to ~4 MiB / ~8 s" is the tcp_wmem ceiling, not the usual size. …
  - **Fix**: Give the edge container's network namespace the same unsent-data cap the node uses: set net.ipv4.tcp_notsent_lowat=131072 (it applies to IPv6 TCP too). Also apply limitUnsentData to the VPS virtnoded's HAProxy-facing socket in forwardRelayToNode, so the bridge hop is bounded as well. Optionally check whether `option http-no-delay` on the relay backend changes touch latency through HAProxy's tunnel (not verified here).
  - **Impact**: This only affects relayed sessions (phones on IPv4-only networks) while the phone link is slower than the ~4 Mbps stream: cellular dips, handoffs, weak Wi-Fi. A handful of concurrent sessions are relayed at most. …
  - **Tradeoffs / risks**: TCP_NOTSENT_LOWAT only changes when a socket counts as writable. Throughput for bulk API responses is unaffected beyond a few more wakeups (Cloudflare runs 16 KiB globally). The compose change alters the deployment-tree digest, so it goes through the normal reviewed deploy.
  - **Correctness**: No bytes, ordering or security properties change. This is the same socket option the node already sets on direct sessions. Docker allows namespaced net.* sysctls for containers on bridge networks, and the edge uses edge-egress/control/sia. …
  - **Validate**: Force the edge path (e.g. an IPv4-only Wi-Fi), throttle the phone link to ~2 Mbps (tc netem on the AP, or Android's network speed emulation), and gesture continuously. …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: PLAUSIBLE (three-lens adversarial review)

- [ ] **OA-QUICK-6.5 Dexpreopt the bundled F-Droid client instead of running it JIT-only on every fresh runtime**:
  - **Category**: CPU
  - **Severity**: Low
  - **Evidence**: [Android.bp:7-17](deploy/aosp/device/virtroid/Android.bp:7), [lineage_redroid_x86_64.mk:63-69](deploy/aosp/device/virtroid/lineage_redroid_x86_64.mk:63), [components.md:82](deploy/aosp/components.md:82). `android_app_import { name: "F-Droid", presigned: true, preprocessed: true, product_specific: true, dex_preopt: { enabled: false } }`. components.md's own decision is "Keep full dexpreopt: a slightly bigger image, but apps start faster on every fresh VM", and the README says SystemUI and the launcher are compiled with `speed`. F-Droid is the store every user opens, and its index update (thousands of apps of JSON) runs in its process at first launch and then periodically.
  - **Fix**: In Android.bp, remove F-Droid's `dex_preopt { enabled: false }` block and leave the runtime agent as it is. In lineage_redroid_x86_64.mk, add `PRODUCT_DEXPREOPT_SPEED_APPS += F-Droid` so dex2oat compiles F-Droid with `speed`, as SystemUI and the launcher are, and not with the default filter. Rebuild. If the uses-library check fails, set `optional_uses_libs` or `enforce_uses_libs: false` on the module. Then confirm three things: check-signatures.py passes, the boot test passes (including the extension's install permission), and `pm art dump org.fdroid.fdroid` shows compiler filter `speed` from the image's oat/, not a first-boot verify. (Diff: see OA-QUICK-6.5 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: These are estimates, not measurements. On each fresh runtime it saves roughly 1-3 s of first-boot dex verification on 2 vCPUs. With a `speed` filter, F-Droid's cold start and first repository index parse should be noticeably faster: plausibly a second or more on cold start and several seconds on the index parse, versus interpreted plus JIT. …
  - **Tradeoffs / risks**: Bigger image, which every VM downloads. The build may fail if Soong's uses-library or class-loader-context check flags the import; if so, declare `optional_uses_libs` or set `enforce_uses_libs: false` for this module. If F-Droid updates itself from its own repository, the /data copy shadows the preopted one.
  - **Correctness**: The APK bytes and signature are unchanged, so the privileged extension's signature pin still matches. Verify with deploy/aosp/check-signatures.py and the boot test, which already checks that F-Droid's extension holds the install permission. …
  - **Validate**: On a fresh runtime from the boot test, compare `am start -W org.fdroid.fdroid/.views.main.MainActivity` TotalTime and the duration of the first repository index update (logcat) with and without preopt. Compare the time to sys.boot_completed on a first boot. …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-6.6 Write each video packet from one reused buffer instead of two per-frame array copies**:
  - **Category**: Memory
  - **Severity**: Low
  - **Evidence**: [ScreenEncoder.java:321-341](third_party/scrcpy-server/src/main/java/org/server/scrcpy/ScreenEncoder.java:321), [VideoPacket.java:78-99](third_party/scrcpy-server/src/main/java/org/server/scrcpy/model/VideoPacket.java:78), [ByteUtils.java:12-26](third_party/scrcpy-server/src/main/java/org/server/scrcpy/model/ByteUtils.java:12). For every encoded frame (up to 30/s, plus 10/s of repeats while the screen is still), `byte[] b = new byte[outputBuffer.remaining()]; outputBuffer.get(b);` copies the frame. Then `new VideoPacket(...).toByteArray()` allocates `values = new byte[14 + data.length]` and copies again, plus two ByteBuffer allocations in intToBytes and longToBytes. Then `outputStream.write(bytes)`. IDR frames at 752x1600 are tens to hundreds of KiB, which go to ART's large-object space.
  - **Fix**: Keep one grow-only byte[] in ScreenEncoder. Write the 14-byte header in place with a new VideoPacket.writeHeader, which uses the same big-endian layout as toArray. Copy the codec output straight into the buffer after the header and write it in one call. The buffer can be reused because LocalSocket's OutputStream.write copies into the kernel before returning, and the write runs under SynchronizedOutputStream's lock.
  - **Impact**: Removes about 1 MB/s of large-object allocation and about 0.5 MB/s of memcpy in the scrcpy-server process at 4 Mbps, which probably means a few fewer concurrent GCs per minute. The CPU saving is likely well under 1% of a vCPU. Touch-to-frame latency is unlikely to change measurably, because the encoder and SurfaceFlinger dominate. …
  - **Tradeoffs / risks**: The buffer keeps up to the largest frame seen (a few hundred KiB) for the life of the session.
  - **Correctness**: The bytes on the wire must be identical. Add a unit test next to CommandPacketTest that compares writeHeader plus payload against VideoPacket.toArray for a few sizes and timestamps, including negative and large values. The wire format is unchanged, so the client is unaffected. …
  - **Validate**: Run `simpleperf record` or `am dumpheap` on the server process, or check ART GC counts in logcat (`Background concurrent copying GC`), across a 60 s scrolling session before and after. Expect far fewer GCs in the scrcpy-server pid.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-6.7 Apply key-frame requests straight away instead of after the next output buffer**:
  - **Category**: Latency
  - **Severity**: Low
  - **Evidence**: [ScreenEncoder.java:122-124](third_party/scrcpy-server/src/main/java/org/server/scrcpy/ScreenEncoder.java:122), [ScreenEncoder.java:302-315](third_party/scrcpy-server/src/main/java/org/server/scrcpy/ScreenEncoder.java:302), [EventController.java:155-157](third_party/scrcpy-server/src/main/java/org/server/scrcpy/EventController.java:155). `asyncRequestKeyFrame()` only sets a flag. The encode loop checks it only after `codec.dequeueOutputBuffer(bufferInfo, -1)` returns and then calls `setParameters(REQUEST_SYNC_FRAME)`, which affects the next input frame. The phone requests a key frame on every resume (Scrcpy.resume() -> requestNewKeyFrame()) and after a lost frame.
  - **Fix**: Keep the codec in use in a volatile field, set it after codec.start() and clear it before codec.stop(). asyncRequestKeyFrame() calls setParameters on it directly and falls back to the flag while the codec is being replaced. (Diff: see OA-QUICK-6.7 under Proposed Code Changes.)
  - **Impact**: Only on a still screen: picture after resume, or after a dropped or late key frame, arrives on average about 50 ms sooner and at most about 100 ms sooner. Worst case drops from about 200 ms to about 100 ms. While the screen is moving, outputs arrive every ~16 ms, so the saving is negligible. No CPU, bandwidth or cost change.
  - **Tradeoffs / risks**: setParameters can now run concurrently from two threads (adaptBitRate on the encode thread and this one); MediaCodec serializes both through its looper.
  - **Correctness**: If the codec is released at the same moment, the call raises IllegalStateException, which is caught; the flag fallback covers it, and a new codec starts on an IDR anyway. Protocol and security are unchanged. No unit test covers it; …
  - **Validate**: Log the time on the phone from requestNewKeyFrame() to the first KEY_FRAME packet received, on a still screen, over 20 background-to-foreground cycles, before and after.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-6.8 Serialize runtime-agent uploads across JobService instances and rewrite the encrypted queue once per drain**:
  - **Category**: Reliability
  - **Severity**: Low
  - **Evidence**: [NotificationUploadJob.kt:16-45](android-client/runtime-agent/src/main/java/io/virtroid/runtimeagent/NotificationUploadJob.kt:16), [NotificationQueue.kt:38-51](android-client/runtime-agent/src/main/java/io/virtroid/runtimeagent/NotificationQueue.kt:38), [NotificationQueue.kt:61-69](android-client/runtime-agent/src/main/java/io/virtroid/runtimeagent/NotificationQueue.kt:61), [RuntimeNotificationListener.kt:15-34](android-client/runtime-agent/src/main/java/io/virtroid/runtimeagent/RuntimeNotificationListener.kt:15), [SecureAgentPrefs.kt:16-41](android-client/runtime-agent/src/main/java/io/virtroid/runtimeagent/SecureAgentPrefs.kt:16). Every posted notification (including updates of a non-ongoing notification, which get a new postTime and so a new eventId) calls `enqueue`, and enqueue calls `scheduler.schedule(job)` with a fixed JOB_ID. JobScheduler stops a running job that has the same ID. Its service instance is then unbound and destroyed (`onDestroy -> executor.shutdownNow()`, which does not interrupt blocking HttpURLConnection I/O). The new job gets a new instance with its own `Executors.newSingleThreadExecutor()`, so two drains can iterate `queue.read()` at the same time. …
  - **Verifier correction**: The line numbers and code descriptions are accurate. Correction 1: it is not true that shutdownNow() leaves the old drain running freely and sending the same events in parallel. …
  - **Fix**: Make the upload executor process-wide (in the companion object) so drains from any JobService instance run one after another. Each drain re-reads the queue, so a later run only sends what is still pending. Drop shutdownNow(). Collect the delivered, duplicate and rejected IDs and remove them from the queue in one write at the end, or when a RETRY stops the drain. Optionally cache the AgentConfig and the SecretKey in memory, invalidated by provision(), to drop the per-notification keystore round trips.
  - **Impact**: Small. A notification that arrives while a drain is running probably costs one extra POST over Tor and one 409 on virtroidd, not a duplicate of the whole queue. During a backlog drain (up to 100 events after an outage), batching cuts about 100 keystore decrypt/encrypt cycles of a queue of up to ~50 KB, plus 100 prefs writes, down to one. …
  - **Tradeoffs / risks**: A crash in the middle of a drain re-sends the events already delivered in that drain; the server answers them with 409 (DUPLICATE) and they are then removed. One idle executor thread lives for the life of the process (which is already persistent because the NLS is bound).
  - **Correctness**: Encryption (sealed body, AES-GCM with AAD) and the queue's at-rest encryption are unchanged. Delivery stays at-least-once with server dedup by event_id. There are no tests in runtime-agent; add a Robolectric or JVM test of removeAll and of the drain loop with a fake upload. …
  - **Validate**: Post 10 notifications within 2 s in a runtime (`cmd notification post`) and count POSTs to /api/v1/runtime-notifications/{id} and 409 responses in virtroidd's logs, before and after.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: PLAUSIBLE (one adversarial review)

- [ ] **OA-QUICK-6.9 Stop starting LiveDisplay, Health and Profiles services that components.md cuts and nothing in the image drives**:
  - **Category**: Memory
  - **Severity**: Low
  - **Evidence**: [config.xml:6-13](deploy/aosp/device/virtroid/overlay/lineage-sdk/lineage/res/res/values/config.xml:6), [components.md:50-52](deploy/aosp/components.md:50). The overlay keeps `ProfileManagerService`, `LiveDisplayService` and `HealthInterfaceService` in config_externalLineageServices. components.md marks "AudioFX, LiveDisplay: Cut (No speakers or display hardware to tune)" and "Lineage Health (charging control): Cut (No battery)". The Profiles UI lives in LineageParts, which the image cuts, just like Trust, which this overlay already removed for that reason. These services start once per boot inside system_server.
  - **Fix**: Add device/virtroid/lineage_unavailable_features.xml with <unavailable-feature> entries for org.lineageos.profiles, org.lineageos.livedisplay and org.lineageos.health. Copy it to $(TARGET_COPY_OUT_VENDOR)/etc/permissions, where vendor permission files may change features, in lineage_redroid_x86_64.mk next to handheld_core_hardware.xml. Optionally also drop the three entries from the overlay and update its comment. Before relying on it, run `logcat | grep LineageSystemServer` on the current image to confirm the services start today, and `pm list features | grep lineageos` to confirm the feature names. Then boot-test and exercise QS edit, Settings and keyguard. (Diff: see OA-QUICK-6.9 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: Small. If the features are declared today, system_server stops loading three mostly idle services. That likely saves well under a few MiB of PSS, plus a handful of receivers and alarms (Profiles' triggers, LiveDisplay's twilight/display listeners). It also stops advertising three org.lineageos.* features to apps. If the features are not declared, there is no runtime effect. …
  - **Tradeoffs / risks**: A framework or Settings path that assumes these services exist could crash; the boot test catches that. If the features are not declared today, the change has no runtime effect and only aligns the config with components.md.
  - **Correctness**: No security impact. Run deploy/aleph/test/boot-test.sh, then in the runtime run `service list | grep -i lineage`, open Settings and the power menu, and check logcat for `Not starting service` / FATAL.
  - **Validate**: Before the change, run `logcat -b system | grep LineageSystemServer` to see which services actually start, `dumpsys alarm | grep -i lineage`, `dumpsys location` for twilight requests, and `dumpsys meminfo system` PSS. Compare after.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: PLAUSIBLE (one adversarial review)

- [ ] **OA-QUICK-6.10 Remove unused scrcpy-server code: legacy display path, Position, settings provider, client-side packet parsing**:
  - **Category**: Dead code / Reuse
  - **Severity**: Low
  - **Evidence**: [ScreenEncoder.java:81-111](third_party/scrcpy-server/src/main/java/org/server/scrcpy/ScreenEncoder.java:81), [ScreenEncoder.java:223-243](third_party/scrcpy-server/src/main/java/org/server/scrcpy/ScreenEncoder.java:223), [Device.java:35-37](third_party/scrcpy-server/src/main/java/org/server/scrcpy/Device.java:35), [Device.java:94-109](third_party/scrcpy-server/src/main/java/org/server/scrcpy/Device.java:94), [Position.java:1-54](third_party/scrcpy-server/src/main/java/org/server/scrcpy/Position.java:1), [ContentProvider.java:1-162](third_party/scrcpy-server/src/main/java/org/server/scrcpy/wrappers/ContentProvider.java:1) (+9 more). Grepping third_party/scrcpy-server/src (main and test) and android-client finds no callers of: ScreenEncoder's private createDisplay/setDisplaySurface/destroyDisplay (only commented-out lines 176/188/209; ScreenCapture has its own copies), buildDisplayListMessage (the only call is commented out at line 150; it is also the only user of DisplayManager.getDisplayIds and getDisplayInfo(int)), Device.getPhysicalPoint(Position) and all of Position, Device.getDeviceName, ActivityManager.createSettingsProvider/removeContentProviderExternal with ContentProvider and SettingsException, WindowManager.getRotation, Command.exec/execReadLine, …
  - **Verifier correction**: - ScreenEncoder.java:81-111 is not all dead. It also contains configure (89-91) and setSize (93-96), which are used at lines 179 and 185. The dead parts are 81-87, 98-107 and 109-111. …
  - **Fix**: Delete: - ScreenEncoder: createDisplay (81-87), setDisplaySurface (98-107), destroyDisplay (109-111), buildDisplayListMessage (223-243), the commented-out call sites at 150/176-177/188/209, and the now-unused SurfaceControl and DisplayManager imports. - DisplayManager: getDisplayIds and getDisplayInfo(int), plus the 5-arg DisplayInfo constructor if it is then unreferenced. - Device: getDeviceName, getPhysicalPoint(Position), and the Build import. - Position.java. - ActivityManager: createSettingsProvider, removeContentProviderExternal, getRemoveContentProviderExternalMethod and the removeContentProviderExternalMethod field. Keep getContentProviderExternal, which FakeContext uses. … (Fix as corrected by the verifier.)
  - **Impact**: No measurable CPU, memory or latency gain. ART verifies classes lazily, so classes that are never loaded cost nothing at runtime. The jar shrinks by a few KB of dex. The real benefit is roughly 400-500 fewer lines to audit in a process that runs with system privileges, and fewer reflective calls on hidden APIs to keep working across Android releases. …
  - **Tradeoffs / risks**: None functionally; some of it might be wanted again for a future display-id option, and it can be recovered from git.
  - **Correctness**: None of the listed members is reached by any path from Server.main. The build (`:scrcpy-server:assembleRelease`, lintRelease and testDebugUnitTest in CI) confirms compile-level safety. The embedded asset hash (backend/third_party/verify-scrcpy-server-asset.sh) must be refreshed.
  - **Validate**: Run `./gradlew :scrcpy-server:assembleRelease :scrcpy-server:testDebugUnitTest` after the removal, compare the jar size, and boot-test the viewer.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Classification**: Dead Code · **Removal safety**: Likely Safe · **Reuse scope**: local file

- [ ] **OA-QUICK-6.11 Read captured photos and videos off the main thread**:
  - **Category**: I/O
  - **Severity**: Low
  - **Evidence**: [SessionActivity.kt:501-504](android-client/app/src/main/java/io/virtroid/client/SessionActivity.kt:501), [VirtroidApi.kt:1157-1179](android-client/app/src/main/java/io/virtroid/client/api/VirtroidApi.kt:1157), [CameraCaptureActivity.kt:132](android-client/app/src/main/java/io/virtroid/client/CameraCaptureActivity.kt:132), [SessionActivity.kt:503](android-client/app/src/main/java/io/virtroid/client/SessionActivity.kt:503), [RuntimeImportSeal.kt:29](android-client/app/src/main/java/io/virtroid/client/security/RuntimeImportSeal.kt:29), [VirtroidApi.kt:1158](android-client/app/src/main/java/io/virtroid/client/api/VirtroidApi.kt:1158). importCapturedMedia() calls `lifecycleScope.launch { runCatching { val bytes = candidate.readBytes() ...` on the main dispatcher, reading up to 16 MiB (photo) or 32 MiB (video). The import API then seals the whole array in memory (RuntimeImportSeal.seal), so the peak is about 2-3 copies (up to about 64-96 MB). Photos are captured at up to 4096x4096 JPEG at the default quality.
  - **Fix**: Quick: wrap the read in withContext(Dispatchers.IO). Deeper: stream the file through a chunked seal into an OkHttp RequestBody, which needs a chunked seal format agreed with the node. Optionally cap photo resolution and JPEG quality (CaptureRequest.JPEG_QUALITY of about 90) to cut upload time on cellular. (Diff: see OA-QUICK-6.11 under Proposed Code Changes.)
  - **Impact**: On each camera import (rare and user-initiated), this removes a one-off main-thread stall of roughly 20-150 ms (16-32 MiB read plus allocation) and makes it less likely that touch input hitches right after returning from the camera. It does not change memory peaks (about 128 MiB for a 32 MiB video during sealing) or upload time. …
  - **Tradeoffs / risks**: None for the quick fix. Streaming seal is a larger cross-service change.
  - **Correctness**: Same bytes and same sealing path (importRuntime* already switches to Dispatchers.IO). The size and canonical-path checks still run before the read. Dispatchers and withContext are already imported in SessionActivity. RuntimeImportSealTest still covers the seal.
  - **Validate**: Use StrictMode.ThreadPolicy detectDiskReads in a debug build, or a Perfetto main-thread slice around the import, while importing a 30 s video.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Merged**: also found as "Read camera captures off the main thread and seal imports without extra full-size copies"

- [ ] **OA-QUICK-6.12 Wait longer for a decoder input buffer before forcing a key frame**:
  - **Category**: Latency
  - **Severity**: Low
  - **Evidence**: [VideoDecoder.java:16-19](android-client/app/src/main/java/org/client/scrcpy/decoder/VideoDecoder.java:16), [VideoDecoder.java:181-184](android-client/app/src/main/java/org/client/scrcpy/decoder/VideoDecoder.java:181), [Scrcpy.java:839-847](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:839). decodeSample() runs on the socket reader thread and calls dequeueInputBuffer(10_000 us). On timeout it returns false. The loop treats that as `frameLost`, sets waitKeyFrame, drops every frame until the next IDR, and calls requestNewKeyFrame().
  - **Fix**: Raise INPUT_TIMEOUT_US to about 50 ms. Add a debug counter of failed input dequeues to confirm how often it happens. (Diff: see OA-QUICK-6.12 under Proposed Code Changes.)
  - **Impact**: Small and unmeasured. It helps only when the phone's decoder keeps every input buffer for 10-50 ms. Then it avoids a freeze that lasts until the next IDR arrives (at least one round trip plus the time to encode the IDR) and avoids one extra IDR for the runtime's software encoder on 2 vCPUs. …
  - **Tradeoffs / risks**: During a stall, audio packets behind the video packet wait up to 50 ms. stop() and release (sometimes on the main thread) may wait up to 50 ms for the read lock.
  - **Correctness**: Only the timeout changes. The lock and lifecycle semantics are unchanged, and configure() runs on the same reader thread, so it never contends. No unit test covers it.
  - **Validate**: Count decodeSample false returns and requestNewKeyFrame calls per session in a debug build. Compare IDR counts in the server log ("request new key frame") over a 10-minute session with heavy UI interaction on the phone.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: PLAUSIBLE (one adversarial review)

- [ ] **OA-QUICK-6.13 Fix the second finger's coordinates on pointer down and up**:
  - **Category**: Reliability
  - **Severity**: Low
  - **Evidence**: [Scrcpy.java:402-425](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:402). For ACTION_POINTER_DOWN and ACTION_POINTER_UP (which fall to `default` because getAction() includes the index bits), the packet carries `touch_event.getX()` and `getY()`, which are pointer index 0's position, together with pointerId of the action index.
  - **Fix**: At Scrcpy.java:424, send touch_event.getX(actionIndex) and touch_event.getY(actionIndex) instead of getX()/getY(). This sends the position of the pointer that went down or up, matching the pointerId already taken from actionIndex. (Diff: see OA-QUICK-6.13 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: A correctness fix with no performance effect. On every multi-finger gesture, the second (or later) finger goes down and lifts at its real position instead of the first finger's. That removes the initial span jump in pinch-zoom and makes two-finger taps hit the right target. Single-finger input is unchanged.
  - **Tradeoffs / risks**: None.
  - **Correctness**: For DOWN, UP and CANCEL, actionIndex is 0, so behaviour is identical. The server (EventController.injectTouch) already uses the per-pointer point for POINTER_DOWN and POINTER_UP. No unit test covers it.
  - **Validate**: In the runtime, enable Developer options > Pointer location, put one finger down, tap with a second finger elsewhere, and watch where the second touch lands.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-6.14 Raise the scheduling priority of the stream, decoder and audio threads**:
  - **Category**: Concurrency
  - **Severity**: Low
  - **Evidence**: [Scrcpy.java:105-117](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:105), [Scrcpy.java:203-209](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:203), [VideoDecoder.java:206-210](android-client/app/src/main/java/org/client/scrcpy/decoder/VideoDecoder.java:206), [AudioDecoder.java:204-208](android-client/app/src/main/java/org/client/scrcpy/decoder/AudioDecoder.java:204). The reader thread (an anonymous `new Thread(...)` in start()), the virtroid-video-decoder and virtroid-audio-decoder workers, and virtroid-viewer-command all run at the default priority (nice 0). They are on the per-frame and per-touch path.
  - **Fix**: Call android.os.Process.setThreadPriority at the start of each thread's run: THREAD_PRIORITY_DISPLAY for the reader, video output and command threads, THREAD_PRIORITY_AUDIO for the audio worker. Name the reader thread.
  - **Impact**: Small and unmeasured. The most likely gain is fewer scheduling delays of a few milliseconds for frame release and touch writes when the phone is under load (background sync, thermal throttling onto little cores). On an idle flagship the change will probably be invisible. …
  - **Tradeoffs / risks**: These threads mostly block, so the CPU cost is negligible.
  - **Correctness**: Priority only. Fully qualified android.os.Process avoids shadowing java.lang.Process. No behaviour change, and no test covers it.
  - **Validate**: Perfetto sched trace of a gesture-heavy minute: compare runnable-to-running delay for the decoder and reader threads before and after.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: PLAUSIBLE (one adversarial review)

- [ ] **OA-QUICK-6.15 Reuse the packet buffer in the stream read loop**:
  - **Category**: Memory
  - **Severity**: Low
  - **Evidence**: [Scrcpy.java:740-771](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:740), [ByteUtils.java:19-31](android-client/app/src/main/java/org/client/scrcpy/model/ByteUtils.java:19), [VideoPacket.java:52-71](android-client/app/src/main/java/org/client/scrcpy/model/VideoPacket.java:52), [ViewerEncryption.java:316-333](android-client/app/src/main/java/org/client/scrcpy/crypto/ViewerEncryption.java:316). For every packet (about 60 video and 47 audio per second), the loop allocates `new byte[size]`. readHead allocates an 8-byte array plus a BigInteger for the PTS, and bytesToInt uses a BigInteger for the length. Below that, EncryptedInputStream.readFrame allocates the ciphertext array, the plaintext array and a ByteArrayInputStream per frame, and calls Cipher.getInstance per frame. So each video frame is copied about three times through fresh arrays, and arrays of 12 KB or more go to ART's large-object space.
  - **Fix**: Reuse one growable packet buffer in loop(): decodeSample, configure and fromArray all copy before the next read. Replace the BigInteger conversions with shifts. Separately, in the crypto slice, keep one Cipher per direction, re-init it per frame, and decrypt into a reused buffer.
  - **Impact**: The Scrcpy-layer change removes one of the roughly three full-size copies of each frame, about 0.5 MB/s of short-lived allocation at 4 Mbps, plus two BigIntegers and an 8-byte array per packet (~100 packets/s). The crypto change would remove most of the rest, along with ~100+ Cipher.getInstance lookups per second. …
  - **Tradeoffs / risks**: Holds one buffer of up to 4 MB for the session, sized to the largest IDR seen.
  - **Correctness**: Every consumer copies synchronously (MediaCodec buffer.put, ByteBuffer.wrap over a copied data array, CommandPacket.fromArray given an exact-size copy). The size cap is unchanged. …
  - **Validate**: Android Studio memory profiler allocation tracking for 60 s of streaming: count of byte[] allocations and bytes per second from Scrcpy.loop and ViewerEncryption, before and after.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-6.16 Start the first automatic reconnect at the initial delay, not double it**:
  - **Category**: Latency
  - **Severity**: Low
  - **Evidence**: [SessionActivity.kt:179-197](android-client/app/src/main/java/io/virtroid/client/SessionActivity.kt:179), [SessionActivity.kt:856-863](android-client/app/src/main/java/io/virtroid/client/SessionActivity.kt:856), [SessionActivity.kt:972-973](android-client/app/src/main/java/io/virtroid/client/SessionActivity.kt:972). onDisconnected() sets `viewerReconnectDelayMs = (viewerReconnectDelayMs * 2)` before the session check, then markHeartbeatHealthy() calls retryViewerConnection(viewerReconnectDelayMs). The first retry after any drop therefore waits 2 s, and VIEWER_RECONNECT_INITIAL_DELAY_MS (1 s) is never used for an automatic retry.
  - **Fix**: Same approach: stop doubling in onDisconnected. In markHeartbeatHealthy, only when no reconnect job is active, use the current delay for the retry, then double it, capped at VIEWER_RECONNECT_MAX_DELAY_MS. The only change from the original is corrected hunk headers. (Diff: see OA-QUICK-6.16 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: About 1 s saved on every automatic viewer recovery after a stream drop: the first retry waits 1 s instead of 2 s. Later retries in a failure streak go 1, 2, 4, 8, 10 s instead of 2, 4, 8, 10 s. …
  - **Tradeoffs / risks**: None material. The backoff is still exponential and capped, and onConnected still resets it.
  - **Correctness**: The delay still resets to the initial value on connect and on the retry button. The isActive guard keeps a heartbeat from double-scheduling or over-doubling while a retry is in flight (retryViewerConnection has the same guard). A fresh relay token and attestation check are still required for every reconnect. …
  - **Validate**: Toggle airplane mode for 3 s during a session, and time from the onDisconnected log line to "Opening viewer transport" in AppLogStore, before and after.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-6.17 Remove dead viewer helpers and pre-API-28 branches**:
  - **Category**: Dead code / Reuse
  - **Severity**: Low
  - **Evidence**: [Util.java:1-75](android-client/app/src/main/java/org/client/scrcpy/utils/Util.java:1), [Scrcpy.java:34](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:34), [Scrcpy.java:58-60](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:58), [Scrcpy.java:101](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:101), [VideoPacket.java:19-50](android-client/app/src/main/java/org/client/scrcpy/model/VideoPacket.java:19), [AudioPacket.java:19-50](android-client/app/src/main/java/org/client/scrcpy/model/AudioPacket.java:19) (+6 more). Repo-wide grep (android-client/app/src including tests, runtime-agent, deploy, CI) finds no callers of Util.getServerHostAndPort, dpToPx or getParamUrl (Util is only imported, unused, at Scrcpy.java:34). The same grep finds no uses of Scrcpy.LOCAL_IP or LOCAL_FORWART_PORT. socketInputStream is written but never read. VideoPacket and AudioPacket fromArray, toArray, toByteArray and isVideoPacket are unused, and AudioPacket.getStreamSettings and StreamSettings are a copy of the video ones. ControlPacket.readHead and fromArray, CommandPacket.readHead, and SessionActivity.sendSystemKey are unused. …
  - **Verifier correction**: 1) The VideoPacket range 77-141 includes getStreamSettings (106-137), which is live: it is called at Scrcpy.java:779 on every CONFIG packet, and VideoPacket.StreamSettings (168-171) is used at Scrcpy.java:741. …
  - **Fix**: Delete Util.java and the Util import (Scrcpy.java:34), LOCAL_IP and LOCAL_FORWART_PORT (Scrcpy.java:58-60), and the socketInputStream field and its two assignments (Scrcpy.java:101, :550, :620). Delete SessionActivity.sendSystemKey (SessionActivity.kt:677-679). In the packet model, remove `abstract public T fromArray(byte[] array);` from MediaPacket and drop `@Override` from CommandPacket.fromArray. Then delete: - In VideoPacket and AudioPacket: the 4-argument constructor, fromArray, toArray, isVideoPacket and toByteArray. In AudioPacket only, also getStreamSettings and StreamSettings, plus the ByteBuffer import if it becomes unused. - In ControlPacket: the (Type, byte[]) constructor, readHead and fromArray. Keep the static toArray. … (Fix as corrected by the verifier.)
  - **Impact**: About 250-300 fewer source lines, plus a few dead branches. If the blanket keep rule is removed after a smoke test, the release APK shrinks by a few KB. There is no measurable effect on runtime latency or CPU; this is a maintainability cleanup only.
  - **Tradeoffs / risks**: None for the deletions. Narrowing the keep rule needs a release-build smoke test.
  - **Correctness**: Deleted symbols have no references in main, test, runtime-agent, deploy or CI. Util's DEFAULT_ADB_PORT use goes away with it; Scrcpy keeps its own constant. CommandPacketTest uses CommandPacket.fromArray and toArray, which stay. SDK branch collapse keeps the API 21+ path, which is the only one that runs on minSdk 28.
  - **Validate**: `./gradlew :app:compileDebugKotlin :app:testDebugUnitTest :app:assembleRelease`, then compare APK size with apkanalyzer before and after.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Classification**: Dead Code · **Removal safety**: Safe · **Reuse scope**: module-wide

- [ ] **OA-QUICK-6.18 Reuse one AES-GCM Cipher and fixed buffers per viewer stream on Android**:
  - **Category**: CPU
  - **Severity**: Low
  - **Evidence**: [ViewerEncryption.java:316](android-client/app/src/main/java/org/client/scrcpy/crypto/ViewerEncryption.java:316), [ViewerEncryption.java:352](android-client/app/src/main/java/org/client/scrcpy/crypto/ViewerEncryption.java:352). For every received frame, EncryptedInputStream.readFrame allocates a new byte[4] and byte[frameLength] (readFully), calls Cipher.getInstance("AES/GCM/NoPadding") (a provider lookup plus a new Conscrypt cipher with a native EVP context), builds a new SecretKeySpec, a nonce and a GCMParameterSpec, allocates the plaintext in doFinal(ciphertext), and wraps it in a new ByteArrayInputStream (lines 316-332). EncryptedOutputStream.write does the same per control, mic or command packet, plus Arrays.copyOfRange of the plaintext and a third copy into `frame` (356-373). …
  - **Fix**: Apply the proposed change, but size the decrypt output buffer to the ciphertext limit. Conscrypt's AEAD doFinal-into-array checks for output space without subtracting the tag. Keep one SecretKeySpec and one Cipher per direction, created in the constructors, and re-init each frame with the new GCMParameterSpec. Use the doFinal(in, off, len, out, outOff) overload with fixed per-stream buffers, and serve reads with position/limit. Leave Scrcpy.loop's per-packet buffer as a separate follow-up: the packet array may be passed on to MediaCodec or audio, so reusing it needs its own ownership review. Before merging, add a JVM round-trip test and run an on-device or boot-test session with keyframes larger than 32 KiB. (Diff: see OA-QUICK-6.18 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: Small. It removes a few hundred Cipher.getInstance and init calls, and about 1-1.5 MB/s of short-lived arrays, from the phone's viewer read thread. That is likely well under 1% of one core and a slight reduction in GC work, with no measurable change expected in touch-to-frame latency. Packets on the wire are unchanged. …
  - **Tradeoffs / risks**: Two fixed 32 KiB buffers per stream (~130 KiB total per session). The streams stay single-reader. The output side is already synchronized.
  - **Correctness**: The wire format, nonce sequence, key and tag length are unchanged. Re-initialising a GCM Cipher with the same key and a new IV is allowed in both modes; Conscrypt and SunJCE only reject reusing the previous IV for encryption, and the nonce strictly increments. GCMParameterSpec clones the IV. …
  - **Validate**: simpleperf or Android Studio CPU and allocation tracking on the viewer process during a 60 s gesture loop with audio on: count Cipher.getInstance samples and allocated bytes/s in EncryptedInputStream before and after. …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-6.19 Write each viewercrypt frame in one syscall from reusable buffers**:
  - **Category**: I/O
  - **Severity**: Low
  - **Evidence**: [main.go:499](backend/cmd/viewercrypt/main.go:499), [main.go:523](backend/cmd/viewercrypt/main.go:523). encryptedConn.Write makes two writes per frame, the 4-byte length and then the ciphertext (main.go:538-543), and Seal(nil, ...) allocates a fresh ciphertext per frame (533). Read allocates the ciphertext (509) and the plaintext (Open(nil, ...), 513), then copies through a bytes.Buffer (518-520). The node's io.Copy reads the unix socket and turns each read into one tls.Conn.Write (main.go:1642). Whenever its read wakes between viewercrypt's two writes, a lone 4-byte TLS record and TCP segment go to the phone. …
  - **Fix**: Seal into a per-connection buffer that already holds the 4-byte prefix and send it in one Write. Decrypt in place into a per-connection 32 KiB frame buffer and serve Read from a slice, replacing bytes.Buffer. (Diff: see OA-QUICK-6.19 under Proposed Code Changes.)
  - **Impact**: Small but certain: one fewer write syscall and 2-3 fewer heap allocations (about 32 KiB of churn at peak) per frame, at roughly 100-200 frames/s on a 2 vCPU VM. That is likely well under 1% of a vCPU, next to an encoder and SurfaceFlinger that dominate CPU. …
  - **Tradeoffs / risks**: About 64 KiB of fixed buffers per connection (at most 16 connections).
  - **Correctness**: The bytes on the wire are identical (same length prefix, nonce sequence and ciphertext). Seal appends after the 4-byte prefix within capacity and never overlaps p. Open with ciphertext[:0] is the documented in-place form, and on auth failure an error is returned and pending is not set. …
  - **Validate**: `strace -c -f -e trace=write -p <viewercrypt pid>` during a 60 s gesture loop: write calls should roughly halve. On the phone side, count application_data records of 26-33 bytes in a tcpdump of the node's TLS stream (record lengths are visible), or compare …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-6.20 Ship AMD's ARK/ASK chains in the image instead of fetching them from AMD KDS on every VM boot**:
  - **Category**: Reliability
  - **Severity**: Low
  - **Evidence**: [snp_attestation.go:167](backend/cmd/virtnoded/snp_attestation.go:167), [snp_attestation.go:236](backend/cmd/virtnoded/snp_attestation.go:236), [snp_attestation.go:280](backend/cmd/virtnoded/snp_attestation.go:280), [snp_attestation.go:288](backend/cmd/virtnoded/snp_attestation.go:288), [vm-init.sh:66](deploy/aleph/nix/vm-init.sh:66). Attestation is not per connect: attestNode builds it once (main.go:547, before the first heartbeat) and handlers serve n.snpAttestation. But cachedAMD's disk cache lives in TLSDir/amd, and vm-init.sh:66-72 creates a fresh dm-crypt filesystem with a random key at every boot. So every VM boot fetches both the VCEK and the static cert_chain from https://kdsintf.amd.com, with NODE_SNP_ATTESTATION=required (vm-init.sh:182). On failure attestNode retries 5 times with 5/10/15/20/25 s sleeps and a 30 s client timeout, then log.Fatalf (snp_attestation.go:288-305). …
  - **Fix**: Commit AMD's public chains as deploy/aleph/nix/amd/cert-chain-{milan,genoa,turin}.pem, downloaded once from kdsintf.amd.com/vcek/v1/<Product>/cert_chain, with the ARK hash checked against ARK_SHA256 in SnpAttestationVerifier.kt. Install them read-only in rootfs.nix at usr/share/virtroid/amd. Add a bundledAMDDir constant and a bundledDir field to attestationSource. Have cachedAMD check bundledDir after cacheDir and before the network, for the chain only (pass "" for VCEKs). Set the field in attestNode. Add a unit test showing a bundled chain is used and cert_chain is never requested. This change alters the measurement, so it needs an image release. (Diff: see OA-QUICK-6.20 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: Saves one HTTPS request to AMD KDS on each VM boot (warm spares, and account VMs after the 30-minute retire), typically about 0.1-1 s off the time to "SNP attestation ready". It also halves exposure to KDS throttling. A throttled fetch can add 5-75 s of retries or kill a required boot, which costs owner-paid VM hours. …
  - **Tradeoffs / risks**: Adds three small PEM files to the measured image, so it needs an image release. The files must be refreshed if AMD ever reissues an ASK (rare; the chain is still parsed and checked for 2 certificates).
  - **Correctness**: The bundle content is identical to what KDS serves, and phones verify ARK->ASK->VCEK->report themselves, so trust does not move to the image. The existing `len(chain) != 2` check still applies. …
  - **Validate**: In boot-test or production VM logs, time from virtnoded start to 'virtnoded SNP attestation ready', and count KDS requests and 429s per boot (the telemetry or HTTP client logs). Expect one KDS request per boot instead of two.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)


### 7. Android client app

- [ ] **OA-QUICK-7.1 Stop re-reading, re-encrypting and rewriting the whole log store on every log line**:
  - **Category**: I/O
  - **Severity**: Medium
  - **Evidence**: [AppLogStore.kt:88](android-client/app/src/main/java/io/virtroid/client/data/AppLogStore.kt:88), [AppLogStore.kt:114](android-client/app/src/main/java/io/virtroid/client/data/AppLogStore.kt:114), [AppLogStore.kt:18](android-client/app/src/main/java/io/virtroid/client/data/AppLogStore.kt:18), [SecureLocalVault.kt:190](android-client/app/src/main/java/io/virtroid/client/security/SecureLocalVault.kt:190), [KeystorePrefs.kt:29](android-client/app/src/main/java/io/virtroid/client/data/KeystorePrefs.kt:29), [VirtroidApplication.kt:51](android-client/app/src/main/java/io/virtroid/client/VirtroidApplication.kt:51). Every call to log() or info()/warn()/error() goes to persist(next). persist (1) runs sanitizeMessage, which is 3 regex replaces, again over all 200 entries; (2) calls migrateToEncryptedIfNeeded(). That method decrypts the whole entries blob through an AndroidKeyStore AES-GCM key (KeystorePrefs.decrypt), parses 200 JSON entries and sanitizes them, merges, sorts and sanitizes again, re-encrypts with Keystore and calls apply() on the prefs file, then calls vault.clearNamespace(). clearNamespace re-encrypts the whole vault and synchronously rewrites secure-vault/local-state.v1 even when nothing was removed (SecureLocalVault.kt:190-196). …
  - **Fix**: In persist: drop the re-sanitize and the discarded migrateToEncryptedIfNeeded() call, and drop the extra legacy prefs remove. Only when vault.contains(NAMESPACE, KEY_ENTRIES), decode the vault entries and merge them into `bounded` (distinctBy id, sortedBy timestamp, takeLast MAX_ENTRIES) before writing, then clear the namespace. In migrateToEncryptedIfNeeded, return the decoded encrypted entries without rewriting when there is no legacy or vault data. In SecureLocalVault.clearNamespace, persist only when document.remove(namespace) actually removed something. Then, as a follow-up, make persistence write-behind: one serial background dispatcher with a short debounce, while clearAll keeps writing immediately. (Fix as corrected by the verifier.)
  - **Impact**: Each log line, once the log is full, goes from about 3 Keystore AES ops and 3 getKey binder calls on a ~50 KB blob, plus ~1,800 regex passes, 2 JSON passes, 2 apply() calls and 2 vault rewrites, down to 1 encrypt, 1 encode and 1 apply(). On a typical TEE phone that is very roughly 20-60 ms down to 5-20 ms of main-thread time per line; these figures are not measured. …
  - **Tradeoffs / risks**: With write-behind, a crash can lose the last ~250 ms of log lines. On the quick path, the load returns stored entries re-sorted rather than re-merged; that is the same set, since there are no other sources.
  - **Correctness**: The final on-disk state after persist is unchanged. Before: migrate wrote merged data, persist overwrote it with `bounded`, removed the legacy key and cleared the vault namespace. After: persist writes `bounded`, the legacy key is removed inside KeystorePrefs.putString, and the vault namespace is cleared when present. …
  - **Validate**: Perfetto/systrace a debug build around appLogs.info on the main thread (binder transactions to keystore2, android.security.keystore2 slices, and the 'QueuedWork' wait in activityStop). …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (three-lens adversarial review)

- [ ] **OA-QUICK-7.2 Run the app-lock PIN/passphrase check (2x PBKDF2 210k) off the main thread**:
  - **Category**: CPU
  - **Severity**: Medium
  - **Evidence**: [UnlockActivity.kt:139](android-client/app/src/main/java/io/virtroid/client/UnlockActivity.kt:139), [UnlockActivity.kt:175](android-client/app/src/main/java/io/virtroid/client/UnlockActivity.kt:175), [AppLockStore.kt:69](android-client/app/src/main/java/io/virtroid/client/security/AppLockStore.kt:69), [AppLockStore.kt:314](android-client/app/src/main/java/io/virtroid/client/security/AppLockStore.kt:314), [SecureLocalVault.kt:337](android-client/app/src/main/java/io/virtroid/client/security/SecureLocalVault.kt:337), [PrivacySecurityActivity.kt:223](android-client/app/src/main/java/io/virtroid/client/PrivacySecurityActivity.kt:223). UnlockActivity.appendPin calls `appLockStore.verify(pinBuffer.toString())` directly from the digit button click handler, and unlockWithPassphrase does the same. verify() runs deriveCredentialHash (PBKDF2WithHmacSHA256, PBKDF2_ITERATIONS = 210_000). On a match it runs unlockVault -> SecureLocalVault.unlockOrCreate -> deriveKey, a second 210_000-iteration PBKDF2. It then unwraps the vault DEK through a Keystore AES key, reads and decrypts the vault file, persists it, runs LocalVaultMigration.migrateUnlocked (5 stores, with Keystore prefs ops) and writes several log lines (see the AppLogStore finding). This runs at every app unlock; …
  - **Fix**: Same approach as proposed. In UnlockActivity, snapshot the PIN and set inputLocked = true, or disable unlockButton in passphrase mode. Then run appLockStore.verify on Dispatchers.Default via lifecycleScope.launch + withContext, and handle the result on Main. In PrivacySecurityActivity.setAppLockEnabled, which is already a suspend function on lifecycleScope, wrap saveCredential in withContext(Dispatchers.Default) inside the existing runCatching. Optionally disable the lock switch while it runs. Keep the KDF iteration count unchanged. (Diff: see OA-QUICK-7.2 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: Android's PBKDF2WithHmacSHA256 is a Java (BouncyCastle-style) provider. At 210k iterations it typically costs about 150-500 ms per derivation on current mid-range phones, and more on low-end or throttled ones. …
  - **Tradeoffs / risks**: Adds an async gap: input must stay locked meanwhile (inputLocked / disabled button, as in the diff). If the activity is destroyed mid-verify, the side effects (markUnlocked) still happen and only the UI result is dropped, which matches the current behaviour.
  - **Correctness**: The same verify() runs with the same arguments; only the thread changes. acceptPin/rejectPin already set inputLocked themselves, and the delete button and digits check inputLocked. Lockout accounting (recordFailure) runs inside verify as before. No unit test covers UnlockActivity; …
  - **Validate**: Trace a PIN entry with Perfetto: the main-thread slice from the 8th digit click to acceptPin should drop from hundreds of ms to under 16 ms. Or use StrictMode / Choreographer skipped-frames logs ('Skipped N frames').
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (three-lens adversarial review)

- [ ] **OA-QUICK-7.3 Give the notification SSE stream a read timeout matched to the server's 15 s keepalive**:
  - **Category**: Reliability
  - **Severity**: Medium
  - **Evidence**: [NotificationRelayService.kt:466](android-client/app/src/main/java/io/virtroid/client/push/NotificationRelayService.kt:466), [NotificationRelayService.kt:95](android-client/app/src/main/java/io/virtroid/client/push/NotificationRelayService.kt:95), [NotificationRelayService.kt:133](android-client/app/src/main/java/io/virtroid/client/push/NotificationRelayService.kt:133), [notifications.go:33](backend/internal/httpapi/notifications.go:33), [notifications.go:224](backend/internal/httpapi/notifications.go:224). STREAM_CLIENT uses `.readTimeout(0, TimeUnit.MILLISECONDS)` and `.callTimeout(0, ...)`, so `source.readUtf8Line()` can block forever. The server writes `: keepalive` every notificationStreamHeartbeat = 15 s. startStreamLoop() returns early while `streamJob?.isActive == true`, so reopening the app (NotificationRelayManager.startIfRegistered -> onStartCommand) does not replace a hung stream. Only ACTION_RECONNECT, sent on an identity change, cancels the call. The retry loop has a 2 s->60 s exponential backoff with no jitter.
  - **Fix**: 1. Set STREAM_CLIENT readTimeout to 45 s (3x notificationStreamHeartbeat) and keep callTimeout(0). Add a comment tying the value to backend notificationStreamHeartbeat. 2. In consumeStream, set an `established` flag (or call a callback) once the first line is read, then in startStreamLoop reset retryDelayMs = INITIAL_RETRY_DELAY_MS and consecutiveFailures = 0 when that flag is set, whether the stream ended cleanly or by exception. 3. Delay with jitter: delay(retryDelayMs / 2 + Random.nextLong(retryDelayMs)), then double retryDelayMs, capped at 60 s. 4. Optional: a ConnectivityManager default-network callback that calls reconnect() on onAvailable for a different network than the one last seen. … (Diff: see OA-QUICK-7.3 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: This is a real reliability gain for a core, user-visible feature, at almost no cost. Half-open TCP is common on phones: Wi-Fi that stays associated but loses its upstream, cellular stalls or handovers that don't tear down the interface, carrier NAT resets, and a VPS crash or hard reboot that sends no FIN. …
  - **Tradeoffs / risks**: Under heavy packet loss, a few spurious reconnects (each one signed request plus a DB touch on the server). If the server heartbeat is ever lengthened, this timeout must follow it.
  - **Correctness**: Security is unchanged: same pinning, signing and envelope checks. Deliveries are acknowledged and deduplicated (hasSeenEvent/rememberEvent), and the server re-sends pending ones on reconnect, so a reconnect cannot lose or duplicate notifications. There are no unit tests for the service; …
  - **Validate**: On a debug build, black-hole the VPS IP (iptables DROP on a test network or airplane-mode toggle variants) while the relay is connected; before the fix the thread stays in readUtf8Line indefinitely (dumpsys activity service / jstack); …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (three-lens adversarial review)

- [ ] **OA-QUICK-7.4 Make the runtime start/ready wait loops pause while the screen is not started**:
  - **Category**: Reliability
  - **Severity**: Medium
  - **Evidence**: [MainActivity.kt:851](android-client/app/src/main/java/io/virtroid/client/MainActivity.kt:851), [MainActivity.kt:729](android-client/app/src/main/java/io/virtroid/client/MainActivity.kt:729), [ControlsActivity.kt:422](android-client/app/src/main/java/io/virtroid/client/ControlsActivity.kt:422), [ControlsActivity.kt:486](android-client/app/src/main/java/io/virtroid/client/ControlsActivity.kt:486), [NewRuntimeActivity.kt:325](android-client/app/src/main/java/io/virtroid/client/NewRuntimeActivity.kt:325). Only the startRuntime retries pass `beforeAttempt = { withStarted { } }`, with the comment "If the user leaves the app anyway, wait for them to come back instead of failing to sign while the phone is locked". The loops that follow, MainActivity.waitForRuntimeReady (up to CONNECT_WAIT_MAX_MS = 10 min, polling every 1-5 s), ControlsActivity.waitForRuntimeStartable/waitForRuntimeReady and NewRuntimeActivity.waitForRuntimeProvisioned, keep calling signed endpoints from lifecycleScope while the activity is stopped. …
  - **Fix**: At the top of each of the four polling loops, add `withStarted { }`: MainActivity.waitForRuntimeReady, ControlsActivity.waitForRuntimeStartable, ControlsActivity.waitForRuntimeReady and NewRuntimeActivity.waitForRuntimeProvisioned. Add `import androidx.lifecycle.withStarted` to NewRuntimeActivity. Optionally, count only foreground time toward the wait budget. Leave the existing FLAG_KEEP_SCREEN_ON handling as it is. (Fix as corrected by the verifier.)
  - **Impact**: This mainly removes a user-facing failure. If the phone locks or the user switches apps during the one-to-two-minute first start, provisioning, or persona-rotation restart, the flow now resumes on return instead of showing an error and needing a re-tap. Server load drops a little: about 1 signed GET per 1-5 s per backgrounded waiting client, which is negligible at this scale. …
  - **Tradeoffs / risks**: The wall-clock timeout still counts stopped time, so a user who returns after more than 10 minutes gets the timeout message at once; the runtime itself is unaffected.
  - **Correctness**: withStarted returns immediately while STARTED, so foreground behaviour is unchanged. When stopped it suspends cancellably: the activity's destruction still cancels the job, as today. No security change. No unit tests cover these loops; …
  - **Validate**: Start a runtime from the list, press Home or lock for 60 s, and check virtroidd logs: requests from the device should stop while away. On unlock, the connect should finish without an error dialog.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-7.5 Stop the runtime list polling the same state twice and serially during a start**:
  - **Category**: Network
  - **Severity**: Low
  - **Evidence**: [MainActivity.kt:212](android-client/app/src/main/java/io/virtroid/client/MainActivity.kt:212), [MainActivity.kt:988](android-client/app/src/main/java/io/virtroid/client/MainActivity.kt:988), [MainActivity.kt:851](android-client/app/src/main/java/io/virtroid/client/MainActivity.kt:851), [MainActivity.kt:1014](android-client/app/src/main/java/io/virtroid/client/MainActivity.kt:1014), [MainActivity.kt:297](android-client/app/src/main/java/io/virtroid/client/MainActivity.kt:297), [MainActivity.kt:1409](android-client/app/src/main/java/io/virtroid/client/MainActivity.kt:1409) (+5 more). Each refreshRuntimes() runs these one after another: getEntitlement, then listRuntimeStates, then reconcileStoredActiveSession -> getSessionState when a session is stored, then updateProvisioningMetadata -> listRuntimeLogs for every transitioning runtime. All are signed with the device key (DeviceIdentityStore.signedHeaders) and awaited in sequence. While any runtime is transitioning, updateRuntimePolling repeats this every RUNTIME_POLL_DELAY_MS = 2_000 ms after the previous run. …
  - **Fix**: (1) Skip the list poll tick while connectJob is active. (2) Fetch entitlement and runtime states concurrently. (3) Further: refresh the entitlement only on showBusy refreshes or every Nth poll, since it changes on payments and starts, not every 2 s. Fetch listRuntimeLogs only when the runtime's status or connectionStatus changed, or at most every 5 s. Reconcile the stored session only on showBusy/onResume refreshes. Update existing card views in place, keyed by runtime id, instead of re-inflating them. (Diff: see OA-QUICK-7.5 under Proposed Code Changes.)
  - **Impact**: During the container-boot and ready wait after startRuntime is accepted (typically tens of seconds per start, not the whole VM provisioning), signed control-plane requests from the phone drop from about 2.5-3 req/s to about 1.5 req/s (roughly 40%), and card re-inflations from both loops drop to the wait loop's alone. …
  - **Tradeoffs / risks**: While connectJob is waiting for the VM to provision (startRuntime retried every 5 s), other runtimes' cards refresh only when that flow renders. Only one runtime runs per account, so this is acceptable. Throttling entitlement could show a stale trial banner for a few seconds.
  - **Correctness**: No request changes content or signing. Both reads ran before and still do; coroutineScope rethrows the first failure into the existing runCatching, so error handling is unchanged (CancellationException is filtered as before). …
  - **Validate**: Count /api/v1/me/* requests per device in the HAProxy or virtroidd log during one start from the runtime list, before and after. Also time refreshRuntimes on resume (Trace section) on a real network.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)
  - **Merged**: also found as "While a connect waits, the list's own 2 s poll runs as well, duplicating signed requests"

- [ ] **OA-QUICK-7.6 Skip relay re-registration work and duplicate service starts on every MainActivity resume**:
  - **Category**: Latency
  - **Severity**: Low
  - **Evidence**: [NotificationRelayManager.kt:23](android-client/app/src/main/java/io/virtroid/client/push/NotificationRelayManager.kt:23), [MainActivity.kt:108](android-client/app/src/main/java/io/virtroid/client/MainActivity.kt:108), [MainActivity.kt:168](android-client/app/src/main/java/io/virtroid/client/MainActivity.kt:168), [VirtroidApplication.kt:36](android-client/app/src/main/java/io/virtroid/client/VirtroidApplication.kt:36), [KeystoreEncryptedPrefs.kt:41](android-client/app/src/main/java/io/virtroid/client/security/KeystoreEncryptedPrefs.kt:41), [PushEncryptionKeyStore.kt:49](android-client/app/src/main/java/io/virtroid/client/security/PushEncryptionKeyStore.kt:49). NotificationRelayManager.ensureRegistered() runs on the main thread from MainActivity.onCreate and again from onResume, so twice at cold start, and from Application.onCreate. Each call: identityStore.load() (3 Keystore AES decrypts); startService() when an identity exists; SessionStore reads; PushEncryptionKeyStore.publicKeyMaterial() (2 Keystore decrypts plus PKCS8/X509 parsing); NotificationRelayKeyStore.publicKeyMaterial() (KeyStore.load + getCertificate binder); identityStore.save(), unconditionally (3 Keystore encrypts plus a prefs apply); and startService() a second time (line 40). …
  - **Verifier correction**: The Application call is at VirtroidApplication.kt:43, not :36, and it passes startRelay=false, so it does not start the service. The call count understates the binder work: every KeystoreEncryptedPrefs encrypt and decrypt also does KeyStore.load + getKey …
  - **Fix**: Keep today's registration semantics, key comparison included, and move the work off the main thread. ensureRegistered launches the existing body on a single-threaded IO dispatcher, which serialises the cold-start onCreate and onResume calls and the Application call. Inside it, save the identity only when it changed and start the service at most once per call. startForegroundService from a worker thread is fine while an activity is in the foreground. NotificationRelayService.start already catches the background-start IllegalStateException, and the Application call passes startRelay=false. … (Diff: see OA-QUICK-7.6 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: Not measured. Each MainActivity resume with an unlocked vault does about 8 Keystore AES operations, each with its own KeyStore.load + getKey binder call, plus 1 getCertificate and 2 startForegroundService IPCs on the UI thread. That is roughly 10-40 ms on TEE-backed devices, and it runs twice at cold start (onCreate + onResume). …
  - **Tradeoffs / risks**: A per-process memo: if the server drops the subscription mid-process, it is re-registered only at the next process start. That matches today's `registeredKey` short-circuit, which already suppresses re-upserts in-process.
  - **Correctness**: RelayIdentity is a data class built from the same trimmed/normalized fields that load() returns, so equality means the stored values are identical and the save is a no-op rewrite. The service is still started exactly once per call (line 25 when an identity exists, otherwise after the first save). …
  - **Validate**: Perfetto trace of MainActivity.onResume: count binder transactions to keystore2 and ActivityManager startService; compare main-thread time before and after.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-7.7 Honour the daily update-check throttle that already exists (checkDue is never called)**:
  - **Category**: Cost
  - **Severity**: Low
  - **Evidence**: [UpdatePrompt.kt:21](android-client/app/src/main/java/io/virtroid/client/update/UpdatePrompt.kt:21), [AppUpdater.kt:39](android-client/app/src/main/java/io/virtroid/client/update/AppUpdater.kt:39), [AppUpdater.kt:67](android-client/app/src/main/java/io/virtroid/client/update/AppUpdater.kt:67), [MainActivity.kt:153](android-client/app/src/main/java/io/virtroid/client/MainActivity.kt:153). MainActivity.onCreate (savedInstanceState == null) calls `UpdatePrompt.check(this, quiet = true)`. That always runs `AppUpdater(activity).newerRelease()`, an unauthenticated GET https://api.github.com/repos/mattyperrott/Virtroid/releases/latest. `AppUpdater.checkDue()` ("Whether a daily automatic check is due", CHECK_EVERY_MS = 24 h) has no callers anywhere in the repo, and newerRelease already writes KEY_CHECKED_AT. Every check also builds a new OkHttpClient with its own pool and threads.
  - **Fix**: Skip quiet checks unless checkDue() is true; manual checks (PrivacySecurityActivity) still run every time. (Diff: see OA-QUICK-7.7 under Proposed Code Changes.)
  - **Impact**: Automatic GitHub release checks drop from one per MainActivity creation (at least one per app launch or unlock, likely 3-10 a day for an active user) to at most one per 24 h per phone. That removes most of the rate-limit exposure for phones sharing an IP, and the "update available" sheet appears at most once a day instead of on every launch. …
  - **Tradeoffs / risks**: A new release is noticed up to 24 h later through the automatic path; users can still check manually at any time.
  - **Correctness**: Only the quiet path is gated; APK hash, package and signer verification in install() are untouched. AppUpdaterTest covers compareVersions/sha256 only, so verify manually: cold-start twice and check that the second start makes no api.github.com request.
  - **Validate**: Count api.github.com requests from one device over a day (proxy or adb logcat 'Update check'); before: one per MainActivity creation, after: at most one per 24 h.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-7.8 Stop compiling a Regex 68k times while loading cities.tsv**:
  - **Category**: CPU
  - **Severity**: Low
  - **Evidence**: [CityCatalog.kt:66](android-client/app/src/main/java/io/virtroid/client/data/CityCatalog.kt:66), [CityCatalog.kt:80](android-client/app/src/main/java/io/virtroid/client/data/CityCatalog.kt:80), [LocationPickerActivity.kt:72](android-client/app/src/main/java/io/virtroid/client/LocationPickerActivity.kt:72). CityCatalog.read() calls `fold(fields[0])` and `fold(fields[1])` for each of about 34,170 rows. fold() runs `Normalizer.normalize(.., NFD).replace(Regex("\\p{Mn}+"), "")`, so a new Regex (Pattern.compile) is built about 68k times, and NFD normalization runs on every string. Only about 7.1k rows contain any non-ASCII byte; the ASCII-name column is ASCII by definition. The load runs once per process on Dispatchers.IO when the location picker opens; the list stays empty until it finishes. search() folds the query per keystroke, which is negligible.
  - **Fix**: Precompile the combining-mark regex once, and take an ASCII fast path that only lower-cases.
  - **Impact**: This removes about 68k Pattern.compile calls and native Matcher allocations, plus about 61k NFD passes on ASCII or empty strings, from a one-time load per process. Android's regex is ICU-backed and goes through JNI, at an estimated several microseconds or more per compile. …
  - **Tradeoffs / risks**: None.
  - **Correctness**: For ASCII input, NFD is the identity and no \p{Mn} chars exist, so the fast path returns exactly the old result. Non-ASCII input takes the same path as before. CityCatalogTest.foldIgnoresCaseAndAccents covers São Paulo / Zürich / MUNCHEN.
  - **Validate**: Time CityCatalog.get() on a device (Trace section or System.nanoTime log) on a cold process, before and after; run CityCatalogTest.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-7.9 Stop allocating Paths every frame in the home-screen logo animation**:
  - **Category**: Memory
  - **Severity**: Low
  - **Evidence**: [AnimatedVirtroidMarkView.kt:186](android-client/app/src/main/java/io/virtroid/client/ui/AnimatedVirtroidMarkView.kt:186), [AnimatedVirtroidMarkView.kt:201](android-client/app/src/main/java/io/virtroid/client/ui/AnimatedVirtroidMarkView.kt:201), [AnimatedVirtroidMarkView.kt:216](android-client/app/src/main/java/io/virtroid/client/ui/AnimatedVirtroidMarkView.kt:216), [AnimatedVirtroidMarkView.kt:237](android-client/app/src/main/java/io/virtroid/client/ui/AnimatedVirtroidMarkView.kt:237), [AnimatedVirtroidMarkView.kt:319](android-client/app/src/main/java/io/virtroid/client/ui/AnimatedVirtroidMarkView.kt:319), [screen_my_runtimes.xml:33](android-client/app/src/main/res/layout/screen_my_runtimes.xml:33). AnimatedVirtroidMarkView sits in the runtime list header (screen_my_runtimes.xml). Its ValueAnimator repeats INFINITE (5.6 s cycle) and calls invalidate() on every frame while the window is visible. onDraw allocates 3 new highlight Paths (drawUpper/drawMiddle/drawLower), plus a segment Path and a DashPathEffect during the energy phase, on every frame. The vertical bob (-0.35 dp * sin) changes every frame, so the view never stops redrawing, even in the part of the cycle where every piece's amount() is 0.
  - **Fix**: Hoist the three constant highlight Paths into fields and reuse one energySegment Path via reset(). Keep the per-frame DashPathEffect, since its phase changes. Optionally, with the designer's agreement, skip invalidate() while phase is in the idle window (above 0.89 or below 0.12) and drop the sub-pixel bob, or add a startDelay between cycles. (Diff: see OA-QUICK-7.9 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: This removes 3 Path allocations on every frame, plus 1 more for about 37% of each cycle. That is roughly 200 per second at 60 Hz, or about 400 at 120 Hz, while the runtime list is visible. It also lets Skia's path caches hit for the constant highlight paths. …
  - **Tradeoffs / risks**: The optional cadence change alters the animation slightly; check it with whoever designed it.
  - **Correctness**: The paths are constant and drawn identically; getSegment with startWithMoveTo=true writes into a reset path, the same result as a fresh one. No tests; verify visually.
  - **Validate**: Android Studio Memory Profiler allocation tracking on MainActivity for 10 s (android.graphics.Path count). For battery/frames: `adb shell dumpsys gfxinfo io.virtroid.client` frame counts while idle on the list.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-7.10 Remove ActiveSessionStore.touch(): it re-encrypts the session every heartbeat for a field nobody reads**:
  - **Category**: Dead code / Reuse
  - **Severity**: Low
  - **Evidence**: [ActiveSessionStore.kt:30](android-client/app/src/main/java/io/virtroid/client/data/ActiveSessionStore.kt:30), [SessionActivity.kt:600](android-client/app/src/main/java/io/virtroid/client/SessionActivity.kt:600), [SessionActivity.kt:900](android-client/app/src/main/java/io/virtroid/client/SessionActivity.kt:900), [MainActivity.kt:271](android-client/app/src/main/java/io/virtroid/client/MainActivity.kt:271), [SessionActivity.kt:896-901](android-client/app/src/main/java/io/virtroid/client/SessionActivity.kt:896), [SessionActivity.kt:597-601](android-client/app/src/main/java/io/virtroid/client/SessionActivity.kt:597) (+2 more). touch(sessionId) runs load(): a Keystore AES decrypt of the session JSON plus migration checks. It then runs save(copy(savedAtMs = now)): a Keystore AES encrypt, a prefs apply and a 17-key remove apply. Callers: the SessionActivity heartbeat every SESSION_HEARTBEAT_INTERVAL_MS = 20 s for the whole viewer session, the stream-reconnect check, and every MainActivity refresh (every 2 s while polling) when a session is stored. A repo-wide grep finds `savedAtMs` read nowhere outside ActiveSessionStore's own encode/decode.
  - **Fix**: Delete ActiveSessionStore.touch() (ActiveSessionStore.kt lines 30-36, plus the blank line at 37). Remove the call at SessionActivity.kt:600 (disconnect check) and at SessionActivity.kt:900 (heartbeat loop). In MainActivity.reconcileStoredActiveSession, rewrite the onSuccess branch as `if (!it.canResumeRuntime(activeSession.runtimeId)) { recordSessionEnd; clear; warn }`. Keep KEY_SAVED_AT and the savedAtMs field: save() still stamps it from the data-class default, which keeps the stored format compatible. (Fix as corrected by the verifier.)
  - **Impact**: Small. The fix removes one Keystore decrypt, one Keystore encrypt (each with KeyStore.load and getKey binder calls) and two SharedPreferences apply() writes from the main thread every 20 s of viewing. That is likely a few milliseconds per heartbeat, about 180 times an hour. …
  - **Tradeoffs / risks**: None: no code reads savedAtMs.
  - **Correctness**: savedAtMs is never consumed (repo-wide grep: only ActiveSessionStore encode/decode and the data class default). Session validity comes from the server (getSessionState / heartbeat), not from this timestamp. No tests reference touch().
  - **Validate**: grep -rn savedAtMs android-client; Perfetto on SessionActivity shows keystore2 binder transactions every 20 s before, none after.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Classification**: Dead Code · **Removal safety**: Safe · **Reuse scope**: module-wide
  - **Merged**: also found as "Move the heartbeat's Keystore session rewrite off the main thread"

- [ ] **OA-QUICK-7.11 Avoid redundant Keystore lookups per signed request**:
  - **Category**: Latency
  - **Severity**: Low
  - **Evidence**: [DeviceIdentityStore.kt:73](android-client/app/src/main/java/io/virtroid/client/security/DeviceIdentityStore.kt:73), [RuntimeCapabilityStore.kt:54](android-client/app/src/main/java/io/virtroid/client/security/RuntimeCapabilityStore.kt:54), [RuntimeCapabilityStore.kt:140](android-client/app/src/main/java/io/virtroid/client/security/RuntimeCapabilityStore.kt:140), [KeystorePrefs.kt:70](android-client/app/src/main/java/io/virtroid/client/data/KeystorePrefs.kt:70), [KeystoreEncryptedPrefs.kt:88](android-client/app/src/main/java/io/virtroid/client/security/KeystoreEncryptedPrefs.kt:88). DeviceIdentityStore.signedHeaders calls publicKeyMaterial(), which does KeyStore.getInstance + load(null) + getCertificate, only to make sure the key exists. It then calls privateKey(), which does load(null) + getKey. RuntimeCapabilityStore.signedHeaders does publicKeyMaterial() (load + getCertificate, plus RuntimeCapabilityAliasRegistry.register: a StringSet read and copy) to recompute capabilityId, then privateKey() (load + getKey). Every KeystorePrefs/KeystoreEncryptedPrefs encrypt/decrypt does load + getKey before the cipher op. These run on every API request: about 3.4 req/s during a start, and every prefs read/write.
  - **Verifier correction**: The locations are right: signedHeaders is at DeviceIdentityStore.kt:73 and the publicKeyMaterial() call at :80; RuntimeCapabilityStore.kt:54/:60; register at :140; KeystorePrefs.kt:70; KeystoreEncryptedPrefs.kt:88. Four claims need correcting. …
  - **Fix**: Make only the DeviceIdentityStore change: drop the throwaway publicKeyMaterial() call, and have privateKey() generate the key when it is missing. Optionally, in RuntimeCapabilityStore, keep a companion ConcurrentHashMap<alias, publicKeyBase64> that publicKeyMaterial() fills, and remove the entry in clear() (and therefore rotate()) and wipe the map in clearAllRegistered(). signedHeaders then performs only getKey, and the generate-if-missing path in privateKey() still uses KeystoreKeyPolicy.generateSigningKey(alias) after register(alias). Do not cache SecretKey handles in KeystorePrefs/KeystoreEncryptedPrefs: decrypt failures are swallowed into defaultValue, so a stale handle would silently look like missing data. … (Diff: see OA-QUICK-7.11 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: The saving is about one keystore2 binder transaction per device-signed request, roughly 0.2 to 1 ms, on Dispatchers.IO and before a 50 to 300 ms network round trip. During a start (about 3.4 req/s) that is under 1% of request time and not visible to users. Capability-signed requests could save one more lookup with a public-key memo. …
  - **Tradeoffs / risks**: Cached handles must be invalidated on key rotation or deletion; deleteDeviceKey/rotate/clear are the only mutation points.
  - **Correctness**: Same key, same signature input, same headers. If the key is missing, it is generated with the same policy (StrongBox preferred, unlocked-device-required), as publicKeyMaterial() did before. Security is unchanged: signing still happens inside the Keystore under the same constraints. …
  - **Validate**: Perfetto with binder tracing: count transactions to android.system.keystore2 per api call before and after.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-7.12 Merge the two copies of the Keystore-encrypted prefs helper (and the two HKDFs)**:
  - **Category**: Dead code / Reuse
  - **Severity**: Low
  - **Evidence**: [KeystorePrefs.kt:13](android-client/app/src/main/java/io/virtroid/client/data/KeystorePrefs.kt:13), [KeystoreEncryptedPrefs.kt:13](android-client/app/src/main/java/io/virtroid/client/security/KeystoreEncryptedPrefs.kt:13), [PushEncryptionKeyStore.kt:86](android-client/app/src/main/java/io/virtroid/client/security/PushEncryptionKeyStore.kt:86), [BlobKeyEnvelopeCrypto.kt:177](android-client/app/src/main/java/io/virtroid/client/security/BlobKeyEnvelopeCrypto.kt:177). data/KeystorePrefs and security/KeystoreEncryptedPrefs have the same encrypt/decrypt/secretKey bodies and the same 'enc_' key prefix, 12-byte IV prefix, URL-safe no-padding Base64 and AES/GCM spec without StrongBox; `diff` of their crypto sections differs only in `return null` vs `return@runCatching null`. KeystorePrefs is used by AppLogStore, ActiveSessionStore and DeviceIdentityStore; KeystoreEncryptedPrefs by SessionStore, IdentityPasswordStore, PushEncryptionKeyStore and NotificationRelayIdentityStore. …
  - **Fix**: Change KeystoreEncryptedPrefs so that its primary constructor is `internal class KeystoreEncryptedPrefs(private val prefs: SharedPreferences, private val keyAlias: String)`. Add `constructor(context: Context, prefsName: String, keyAlias: String) : this(context.applicationContext.getSharedPreferences(prefsName, Context.MODE_PRIVATE), keyAlias)`. Optionally give getString a default `defaultValue: String? = null`. In AppLogStore.kt:16, ActiveSessionStore.kt:11 and DeviceIdentityStore.kt:5/89/91/106, replace KeystorePrefs with KeystoreEncryptedPrefs and import io.virtroid.client.security.KeystoreEncryptedPrefs. Then delete data/KeystorePrefs.kt. … (Fix as corrected by the verifier.)
  - **Impact**: About 80-100 fewer lines of duplicated Keystore/AES-GCM and HKDF code, and one place to audit or harden in the future. No runtime, latency or cost effect at any scale.
  - **Tradeoffs / risks**: Touches 3 call sites and needs a device check of an upgrade path (old data still decrypts).
  - **Correctness**: The ciphertext format, key aliases and Keystore spec are the same, so existing stored values decrypt unchanged. The only behavioural difference is that KeystorePrefs.getString's legacy path does an extra `prefs.edit().remove(key).apply()`, which putString already does. …
  - **Validate**: `diff` the two files' crypto sections; after the merge, upgrade a device from the previous build and confirm logs, active session and device alias survive.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Classification**: Reuse Opportunity · **Removal safety**: Likely Safe · **Reuse scope**: module-wide

- [ ] **OA-QUICK-7.13 Delete unused API and key-derivation methods**:
  - **Category**: Dead code / Reuse
  - **Severity**: Low
  - **Evidence**: [VirtroidApi.kt:350](android-client/app/src/main/java/io/virtroid/client/api/VirtroidApi.kt:350), [VirtroidApi.kt:735](android-client/app/src/main/java/io/virtroid/client/api/VirtroidApi.kt:735), [VirtroidApi.kt:1078](android-client/app/src/main/java/io/virtroid/client/api/VirtroidApi.kt:1078), [VirtroidApi.kt:1274](android-client/app/src/main/java/io/virtroid/client/api/VirtroidApi.kt:1274), [VirtroidApi.kt:1334](android-client/app/src/main/java/io/virtroid/client/api/VirtroidApi.kt:1334), [IdentityPasswordStore.kt:82](android-client/app/src/main/java/io/virtroid/client/security/IdentityPasswordStore.kt:82). A repo-wide grep over android-client (Kotlin and Java, tests included), deploy, scripts and .github finds no callers of VirtroidApi.registerIdentity, updateAppSelections, importRuntimeFile, closeSession or endSession (about 150 lines; endSession also seals the account key for a stop), nor of IdentityPasswordStore.unlock(accountId, deviceId, password), which runs a 210k PBKDF2 on the caller's thread. AppUpdater.checkDue is also unused but should be used (see the update-check finding).
  - **Fix**: Remove the five VirtroidApi methods and IdentityPasswordStore.unlock. If endSession/closeSession are planned for a 'stop on close' feature, keep them but mark them clearly in a TODO with the owner. (Diff: see OA-QUICK-7.13 under Proposed Code Changes.)
  - **Impact**: About 160 fewer lines of client code to review, including one unused key-sealing path and one unused PBKDF2 path. No change at runtime or in APK size, because R8 already strips these from release builds.
  - **Tradeoffs / risks**: endSession and closeSession may correspond to server endpoints that other clients use; removing the client methods does not affect the server.
  - **Correctness**: No call sites exist (grep `\.registerIdentity(`, `\.updateAppSelections(`, `\.importRuntimeFile(`, `\.closeSession(`, `\.endSession(`, `\.unlock(` over android-client: only definitions and AccountMasterKeyCrypto.unlock in tests). IdentityCrypto.deriveBlobAccessKey stays (used by IdentityKeyManager and tests).
  - **Validate**: ./gradlew :app:compileDebugKotlin :app:testDebugUnitTest succeed after removal.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Classification**: Dead Code · **Removal safety**: Likely Safe · **Reuse scope**: module-wide

- [ ] **OA-QUICK-7.14 Enable resource shrinking and keep only English resources in release**:
  - **Category**: Cost
  - **Severity**: Low
  - **Evidence**: [build.gradle.kts:78](android-client/app/build.gradle.kts:78), [build.gradle.kts:96](android-client/app/build.gradle.kts:96). The release block sets `isMinifyEnabled = true` but not `isShrinkResources`. The app has a single `values` directory (English only), yet the last release APK (app/build/outputs/apk/release/app-release.apk, 5.0 MB) contains a stored 1,545,464-byte resources.arsc with 85 locale configurations and 7,244 resource entries, almost all from Material/AppCompat. The 2.1 MB classes.dex and 693 KB compressed cities.tsv are the other big items.
  - **Fix**: Turn on resource shrinking and keep only the English locale (AGP 9 DSL: androidResources.localeFilters; on older AGP this was defaultConfig.resourceConfigurations). (Diff: see OA-QUICK-7.14 under Proposed Code Changes.)
  - **Impact**: resources.arsc should drop from about 1.5 MB (stored) to a few hundred KB, and unused abc_/mtrl_ res files go too. That is likely about 0.8-1.2 MB off a 5.0 MB APK (about 15-25%), which cuts GitHub release download and update size. The startup gain from mapping a smaller arsc is negligible. This has no effect on VM cost or on control-plane or runtime latency.
  - **Tradeoffs / risks**: Material/AppCompat built-in strings (for example accessibility labels) always show in English, which already matches the app's own strings. Resources looked up only dynamically would be removed by the shrinker, but grep finds no getIdentifier use; R.raw resources are referenced statically.
  - **Correctness**: No code changes. The release security gate (verifyReleaseSecurityManifest) runs on the merged manifest, which is unaffected. Verify with CI `:app:lintRelease`, an assembleRelease, and launching the release build.
  - **Validate**: Compare `ls -l app-release.apk` and `aapt2 dump configurations` before and after (85 locale configs -> 1), or use Android Studio's APK Analyzer.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)


### 8. Infrastructure and CI

- [ ] **OA-QUICK-8.1 Prune old release bundles and backend images on the VPS**:
  - **Category**: Reliability
  - **Severity**: Medium
  - **Evidence**: [release-on-vps.sh:77-91](deploy/vps/release-on-vps.sh:77), [release-on-vps.sh:140-143](deploy/vps/release-on-vps.sh:140), [apply-local-release.sh:234](deploy/vps/apply-local-release.sh:234), [build-local-release.sh:143](deploy/vps/build-local-release.sh:143). Each release creates /var/lib/virtroid-release-bundles/<sha>/ with a full uncompressed `docker save` of the backend image (build-local-release.sh:143), and `docker load`s it as virtroid-backend:release-<sha> (apply-local-release.sh:234). The BuildKit or legacy build cache for the build stage, which includes the compiled Go cache, is also left behind. A repo-wide grep for prune, `docker rmi`, `image rm` or `builder gc` under deploy/ finds nothing: no script ever removes old bundles, tagged images or build cache. Releases are frequent (566 commits; memory notes several releases a week). This runs at every release.
  - **Fix**: After cleanup_stage, call a cleanup function that cannot fail the release. Keep the 5 newest bundle directories plus the current sha. Remove virtroid-backend:release-* tags that no longer have a bundle (no -f, so tags in use are kept). Run `docker builder prune -f --filter until=168h`. Each step is guarded with `|| true` or a warning, so a cleanup error only prints a message. (Diff: see OA-QUICK-8.1 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: Disk used by release artifacts stops growing and stays at about five bundles and images, roughly 1-3 GB in all. Today it grows by an estimated 0.3-1.5 GB per release (bundle tar about 0.2 GB, image layers about 0.15 GB, the rest build cache), so at several releases a week that is tens of GB a year. That removes a slow disk-full risk to Postgres on the only control-plane host. …
  - **Tradeoffs / risks**: Rolling back further than five releases rebuilds the bundle from source; release-on-vps.sh already does that when a bundle is missing (lines 78-91). The prune runs only after a fully successful apply.
  - **Correctness**: It runs after apply-local-release.sh has finished and health checks passed. The current release's bundle is skipped explicitly and is the newest anyway. `docker image rm` without -f cannot remove an image a container (virtroidd, virtnoded, falco-forwarder) references. …
  - **Validate**: On the VPS: `du -sh /var/lib/virtroid-release-bundles; docker image ls virtroid-backend | wc -l; docker system df` now and after the next releases.
  - **Effort**: S · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-8.2 Fit container memory limits to the VPS and size indexd from measured use**:
  - **Category**: Memory
  - **Severity**: Low
  - **Evidence**: [docker-compose.yml:14](deploy/vps/docker-compose.yml:14), [docker-compose.yml:204](deploy/vps/docker-compose.yml:204), [docker-compose.yml:405](deploy/vps/docker-compose.yml:405), [docker-compose.yml:444](deploy/vps/docker-compose.yml:444), [docker-compose.yml:473](deploy/vps/docker-compose.yml:473), [docker-compose.yml:520-522](deploy/vps/docker-compose.yml:520) (+3 more). The default mem_limits add up to postgres 1g + virtroidd 512m + virtnoded 1g + provisioner 512m + payments 256m + indexd-postgres 2g + indexd 12g + edge 256m = about 17.5 GiB. falco 1g + forwarder 256m + suricata 1g bring it to about 19.75 GiB, and the renterd + renterd-mysql profile (4g + 2g) to about 25.75 GiB. The VPS-local virtnoded can also start ReDroid runtimes at NODE_RUNTIME_MEMORY_BYTES=4294967296 each. indexd's 12g is justified only by 'The first chain sync alone takes more than 4 GiB'. No service sets mem_reservation, and postgres has no OOM protection.
  - **Verifier correction**: The line numbers match: 14, 204, 405, 444, 473, 520-522 (the indexd limit is at 521), 610, 701, and .env.example:68 is NODE_RUNTIME_MEMORY_BYTES. The sum leaves out virtroid-admin's 128m (:367). Some parts of the evidence overstate the risk. …
  - **Fix**: Measure indexd's steady-state RSS (`docker stats --no-stream virtroid-indexd`) and set INDEXD_MEMORY_LIMIT to about 1.5x that, raising it only for a resync. Check that the enabled profiles' limits plus page cache headroom fit `free -g`. Give postgres a reservation and a lower OOM score, e.g. add `mem_reservation: 512m` and `oom_score_adj: -500` under postgres. Remove the renterd profile from production if indexd replaced it (see the renterd finding). (Diff: see OA-QUICK-8.2 under Proposed Code Changes.)
  - **Impact**: Unknown until someone runs `free -g` and `docker stats` on the VPS. The likely benefit is small. At most it closes an unlikely host-OOM path that could briefly restart Postgres during an indexd resync. If indexd's steady-state RSS turns out to be a few GiB, it may let the VPS be downsized, but nothing in the repo shows the VPS is oversized or undersized.
  - **Tradeoffs / risks**: Lowering indexd's limit too far causes OOM restarts during resyncs, so size it from measurements and raise it temporarily for a resync. oom_score_adj needs the Docker daemon to allow it (rootful Docker does).
  - **Correctness**: Only resource policy changes. No service behavior, network isolation or secret handling changes. deploy/vps/test-compose-config.sh validates the compose file and should be run with all profiles.
  - **Validate**: On the VPS: `free -g`, `docker stats --no-stream`, `cat /sys/fs/cgroup/system.slice/docker-*.scope/memory.peak` (or the container's memory.peak) for indexd and postgres over a week, and `journalctl -k | grep -i oom`.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: PLAUSIBLE (one adversarial review)

- [ ] **OA-QUICK-8.3 Keep Docker on the classic overlay2 store in the VM so docker load writes the image once**:
  - **Category**: I/O
  - **Severity**: Low
  - **Evidence**: [rootfs.nix:126-129](deploy/aleph/nix/rootfs.nix:126), [vm-init.sh:154-155](deploy/aleph/nix/vm-init.sh:154), [vm-init.sh:170](deploy/aleph/nix/vm-init.sh:170), [boot-test.sh:628-631](deploy/aleph/test/boot-test.sh:628). dockerd starts with no storage settings (vm-init.sh:154: `dockerd --data-root /srv/virtroid/docker --exec-root /run/docker ...`), and the measured root contains no /etc/docker/daemon.json. Its Docker comes from aleph-vm's nixpkgs (locked mid-2026). The boot test sizes the data disk because "our own Android build alone fills about 4 GiB once Docker has stored and unpacked it" (boot-test.sh:628-631). Storing and unpacking is how the containerd image store works, which is the default for fresh Docker 29 installs: it keeps every layer tar as a content blob and also unpacks it into a snapshot. This runs once per VM boot.
  - **Fix**: Measure into the root a daemon.json that pins the classic store. dockerd reads /etc/docker/daemon.json by default. (Diff: see OA-QUICK-8.3 under Proposed Code Changes.)
  - **Impact**: Verifiers split. One run found Moby's classic loader also untars the whole archive into a temp dir on the same data disk before applying layers, so bytes written and hashed per boot are about the same under both stores; the sure saving is ~2 GiB of data-disk space (the containerd store keeps the layer blobs). Measure docker load time and disk use under both before switching.
  - **Tradeoffs / risks**: Changes the measured root, so it needs a new image release and measurement approval. The classic graph drivers are deprecated in the long run.
  - **Correctness**: No code depends on the image ID format: a repo-wide grep finds no use of imageId, RepoDigests or .Id in virtnoded or the provisioner. NODE_RUNTIME_IMAGE is a tag and the container-profile label is read through `docker image inspect` (runtime_container.go:84), which both stores support. …
  - **Validate**: Check the existing boot test console for 'Storage Driver: overlayfs' with 'driver-type: io.containerd.snapshotter.v1' (containerd store) versus 'overlay2'. Then compare `du -sh /srv/virtroid/docker` and `time docker load` (via BOOT_TEST_SED) before and after.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: PLAUSIBLE (one adversarial review)

- [ ] **OA-QUICK-8.4 Format the throwaway data disk without a journal or zeroing, and drop dm-crypt's work queues**:
  - **Category**: I/O
  - **Severity**: Low
  - **Evidence**: [vm-init.sh:66-71](deploy/aleph/nix/vm-init.sh:66). At every boot: `cryptsetup open --type plain --cipher aes-xts-plain64 --key-size 512 --key-file /dev/urandom --keyfile-size 64 /dev/vdb virtroid-data`, then `mkfs.ext4 -q -L virtroid-data`, then `mount -o nosuid,nodev` (vm-init.sh:67-71). VM_DATA_MIB defaults to 30720 (docker-compose.yml:250). The key is random per boot and the disk is never read again after the VM stops (comment at 61-65).
  - **Fix**: Use `--sector-size 4096 --perf-no_read_workqueue --perf-no_write_workqueue` on the plain mapping, `-O ^has_journal -E nodiscard` on mkfs, and `noatime,noinit_itable` on the mount.
  - **Impact**: A cold VM boot loses about 128 MiB of synchronous journal zeroing, likely 0.3-1.5 s depending on Aleph disk throughput. It also loses throttled background inode-table zeroing during docker load and Android's first boot, and the journal's extra metadata writes during the multi-GB docker load and app installs. …
  - **Tradeoffs / risks**: Needs a cryptsetup recent enough for --sector-size in plain mode (2.4+) and the perf flags (2.3.4+, kernel 5.9+). Check `cryptsetup --version` in the root. Changes the measured root, so it needs a new image. …
  - **Correctness**: Cipher, key size and per-boot random key are unchanged, so confidentiality and freshness are the same. Sector size and workqueue flags only change how the same AES-XTS is applied. …
  - **Validate**: In a kept boot-test VM, time the mkfs line (BOOT_TEST_SED to prefix `time`). Watch `iostat -x 1` or /proc/diskstats on dm-0 for ext4lazyinit writes during the first two minutes. …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-8.5 Build the backend binaries in one go build with a persistent Go build cache**:
  - **Category**: Cost (build/CI)
  - **Severity**: Low
  - **Evidence**: [Dockerfile:24-31](backend/Dockerfile:24), [build-local-release.sh:115-126](deploy/vps/build-local-release.sh:115), [release-on-vps.sh:86-87](deploy/vps/release-on-vps.sh:86). The Dockerfile copies the whole backend (`COPY backend/ ./`) and the operator UI dist, then runs six separate `RUN ... go build -trimpath -ldflags="-s -w" -o /out/<cmd> ./cmd/<cmd>` steps (Dockerfile:26-31). Any backend or UI change invalidates every one of them. GOCACHE lives only in the build layers, so each release compiles all dependencies (Sia SDK, crypto, pgx and so on) from scratch, then links six binaries one after another. The build runs on the production VPS (release-on-vps.sh:87 calls build-local-release.sh), next to virtroidd, Postgres and indexd. This runs at every release.
  - **Verifier correction**: The line numbers are right: the Dockerfile builds are at 26-31 (24-25 are the COPYs), build-local-release.sh's docker build is at 115-126, and release-on-vps.sh:87 calls it. The finding is wrong that each of the six RUN steps rebuilds the dependencies. …
  - **Fix**: Ship three changes together, and check on the VPS first that `docker buildx version` works. (1) Add `docker-buildx` to the packages in deploy/vps/prepare-redroid-host.sh and install it on the live VPS. (2) In build-local-release.sh, before the docker build, fail early with a clear message if `docker buildx version` fails, and set DOCKER_BUILDKIT=1 for the build. (3) Apply the single go build with the cache mount, as in the diff below. Optionally, cap the cache with a periodic `docker builder prune --filter type=exec.cachemount --keep-storage 2GB`. If BuildKit cannot be guaranteed, apply only the single-invocation part without the mount; that gains only parallel linking. (Fix as corrected by the verifier.)
  - **Impact**: Applies only to release builds, a few times a week, not steady state. A warm cache cuts the VPS build phase from a cold compile of the whole module graph (an estimated one to a few minutes of multi-core CPU on the production host) to recompiling only the changed packages plus linking, likely tens of seconds. Single-invocation parallel linking alone saves a few seconds. …
  - **Tradeoffs / risks**: `RUN --mount` needs BuildKit (the docker-buildx plugin). prepare-redroid-host.sh installs docker.io and docker-compose-v2 but not docker-buildx, so add that package. The legacy builder fails this Dockerfile loudly instead of misbuilding it. The cache mount is root-only state on the VPS. …
  - **Correctness**: The binaries are the same: same flags, same -trimpath, same output names (only viewercrypt is renamed, as before). Go cache entries are keyed by a hash of all inputs, so a stale entry cannot be used for changed code. go.sum verification still happens in the `go mod download` layer. …
  - **Validate**: On the VPS: `time sudo virtroid-release-on-vps` (build phase) for two consecutive releases, before and after, and `pidstat`/`top` for virtroidd and postgres CPU and API latency during the build.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-QUICK-8.6 Turn on Gradle's build cache and parallel execution in the Android CI job**:
  - **Category**: Cost (build/CI)
  - **Severity**: Low
  - **Evidence**: [ci.yml:87-123](.github/workflows/ci.yml:87), [gradle.properties:1-3](android-client/gradle.properties:1), [gradle.properties:1](android-client/gradle.properties:1), [ci.yml:106](.github/workflows/ci.yml:106). Every push and PR runs, in one serial Gradle invocation, `./gradlew --no-daemon :app:testDebugUnitTest :app:lintDebug :app:lintRelease :app:assembleDebug ... :runtime-agent:lintDebug :runtime-agent:lintRelease ... :scrcpy-server:assembleRelease` (ci.yml:110-123). android-client/gradle.properties sets only jvmargs, AndroidX and code style: no org.gradle.caching and no org.gradle.parallel. setup-gradle restores Gradle's user home, but without --build-cache no task output is reused, so every run recompiles Kotlin and runs four lint passes from scratch. …
  - **Verifier correction**: The commit counts are off. In `git log -200` (199 commits reachable), 65 commits touch android-client/, third_party/scrcpy-server/ or backend/third_party/. So about 67% of commits do not touch Android inputs, not "~80% of 333 revisions". …
  - **Fix**: Pass --build-cache --parallel. setup-gradle already persists the local build cache, writing it only from the default branch. Optionally drop :runtime-agent:lintDebug, and move the job to a path-filtered workflow (paths: android-client/**, third_party/scrcpy-server/**, backend/third_party/**), the same pattern as the runtime-image finding. (Diff: see OA-QUICK-8.6 under Proposed Code Changes.)
  - **Impact**: On the roughly two-thirds of commits that do not touch Android inputs, compile, unit-test and lint tasks should mostly come from the cache. That likely cuts the Gradle step from several minutes to about a minute or two (configuration, cache download, the uncached verify tasks). …
  - **Tradeoffs / risks**: Cached task outputs come from earlier runs on the default branch. setup-gradle makes non-default branches read-only by default, which limits cache poisoning from PRs. The parallel build uses more runner memory; the 2 GB Gradle heap fits a 16 GB runner.
  - **Correctness**: Gradle reuses an output only when every task input (sources, dependencies, AGP and lint versions, configuration) hashes the same, so test, lint and verifyReleaseSecurityManifest give the same results. CodeQL's Java build (codeql.yml:81-86) keeps its own `clean` and is unaffected. Coverage: the job itself. …
  - **Validate**: Compare the 'Unit tests, lint, debug build...' step duration over the next ten runs before and after. Use `--scan` or the Gradle build summary to count FROM-CACHE tasks.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)
  - **Merged**: also found as "Turn on the Gradle build cache and parallel execution for CI"

- [ ] **OA-QUICK-8.7 Check Suricata's health every minute after startup instead of every 5 seconds**:
  - **Category**: CPU
  - **Severity**: Low
  - **Evidence**: [docker-compose.yml:686-691](deploy/vps/docker-compose.yml:686), [deploy.sh:843-860](deploy/vps/deploy.sh:843). `test: ["CMD-SHELL", "test -f /var/log/suricata/eve.json && kill -0 1"]` with `interval: 5s` (docker-compose.yml:686-691). That is 17,280 runc exec calls a day, each a shell plus a container exec through dockerd, containerd and runc. Every other service checks at 10-30 s. The check only matters while deploy.sh waits up to 60 s for 'healthy' (deploy.sh:846).
  - **Fix**: First confirm on the VPS that the Docker server is 25.0 or newer and Compose is 2.20.2 or newer. If so, apply the diff with a corrected hunk header. If the engine version cannot be guaranteed, a version-agnostic option is interval 30s, timeout 3s, retries 4, start_period 30s and start_interval 2s. On engine 25+ the probe runs every 2 s during startup. On older engines the first probe runs at 30 s, still inside deploy.sh's 60 s wait. Either way this gives about 6x fewer execs (2,880 a day). (Fix as corrected by the verifier.)
  - **Impact**: This only applies when the nids profile is enabled. It cuts health execs from 17,280 to 1,440 a day (12x), or to 2,880 (6x) with the 30 s variant. That saves an estimated 0.3-1.5% of one VPS core from dockerd/containerd/runc exec overhead, plus some event and log churn. There is no user-visible latency effect. It is a small, constant saving, so Low severity is right.
  - **Tradeoffs / risks**: On Docker engines older than 25 start_interval is ignored, so the first check would come only after 60 s, past deploy.sh's 60 s wait. Check `docker version` first. An unhealthy Suricata is reported after about 3 min instead of 1 min.
  - **Correctness**: The test command is unchanged, and test-compose-config.sh:98 greps only for it. During start_period the check runs every 2 s and the first success marks the container healthy, so wait_for_healthy_container still sees 'healthy' within seconds. …
  - **Validate**: `docker events --filter event=exec_start --since 10m | wc -l` before and after. Run `deploy.sh health` after a release to confirm Suricata turns healthy within the wait.
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

## Deeper Optimizations

### 1. Control-plane database

- [ ] **OA-DEEP-1.1 Prune history tables that only grow (sessions, start events, revoked capabilities, deleted VMs)**:
  - **Category**: Architectural (DB)
  - **Severity**: Low
  - **Evidence**: [schema.sql:604-618](backend/internal/store/schema.sql:604), [schema.sql:751-756](backend/internal/store/schema.sql:751), [schema.sql:577-588](backend/internal/store/schema.sql:577), [schema.sql:798-817](backend/internal/store/schema.sql:798), [store.go:7180](backend/internal/store/store.go:7180), [store.go:7271](backend/internal/store/store.go:7271) (+10 more). Repo-wide grep for DELETE shows pruning only for nonces, runtime_logs, security events, notification deliveries and blob-key handoffs. These tables are never pruned: sessions (a row per viewer connect, store.go:7180/7271), runtime_start_events (a row per runtime start, store.go:7965), runtime_capabilities (rows only get revoked_at set, store.go:8000-8087), and provisioned_vms rows in state 'deleted'. With PROVISIONER_RETIRE_AFTER=30m, roughly every day an account uses its runtime creates and deletes a VM. Every read of these tables only needs recent rows. Start quota counts the last 24 h (store.go:7683-7686). …
  - **Fix**: Add Store.PruneHistory(ctx, HistoryRetention{Sessions, StartEvents, Capabilities, DeletedVMs}). Read the windows from config, defaulting to 30d, 7d (kept at 2d or more so the 24 h quota always works), 7d and 0 (0 means disabled). Call it from sessionReaperLoop behind a lastPrunedHistory timestamp, so it runs at most once an hour. A failure is only logged. Each table gets a batched loop of LIMIT 5000 that stops when fewer than 5000 rows come back: - sessions: DELETE FROM sessions WHERE id IN (SELECT id FROM sessions WHERE status NOT IN ('pending','active') AND ended_at IS NOT NULL AND ended_at < NOW() - $1 LIMIT 5000) - runtime_start_events: DELETE ... … (Fix as corrected by the verifier.)
  - **Impact**: Small at the current scale. Assume about 100 accounts, a few sessions and starts per account per day, and one VM per active account per day. That gives roughly 100k-400k session rows, 50k-100k start events and about 30k deleted VM rows a year. Indexed per-runtime queries barely notice. …
  - **Tradeoffs**: Loses long-term session and start history, which only the 24 h operator chart reads today. If that history is wanted for analytics, roll it up into a daily counts table before deleting. …
  - **Correctness**: No security check reads rows older than the proposed windows. Capabilities older than 7 days are already revoked or expired, and UpsertRuntimeCapability re-creates a capability with revoked_at=NULL on conflict anyway, so deleting changes nothing it relies on. Do not delete pending or active sessions. …
  - **Validate**: `SELECT relname, n_live_tup, pg_total_relation_size(relid) FROM pg_stat_user_tables ORDER BY 3 DESC` on the VPS now, and again after a week with pruning. Also compare autovacuum durations and Sia nightly backup size.
  - **Effort**: M · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Merged**: also found as "Add retention for sessions, capabilities, start events and deleted VM rows"

- [ ] **OA-DEEP-1.2 Meter usage with set-based statements and a stored balance instead of per-runtime loops and full-ledger SUMs**:
  - **Category**: Architectural (DB)
  - **Severity**: Low
  - **Evidence**: [billing.go:59-110](backend/internal/store/billing.go:59), [billing.go:116-186](backend/internal/store/billing.go:116), [billing.go:191-232](backend/internal/store/billing.go:191), [billing.go:92-103](backend/internal/store/billing.go:92), [billing.go:295-302](backend/internal/store/billing.go:295), [store.go:7935-7961](backend/internal/store/store.go:7935) (+2 more). MeterUsage runs every minute in one transaction. meterRuntimeTimeTX takes `FOR UPDATE OF r SKIP LOCKED` on every running runtime of a trial or paid account (billing.go:118-126). Then, per runtime, it issues: one UPDATE account_entitlements (trial), or one ledger upsert per UTC-hour part (paid), plus `UPDATE runtimes SET billed_through = $2 WHERE id = $1` (billing.go:150-183). Each runtime costs 2-3 round trips while the row locks are held until commit. The paid-stop query then evaluates, per running paid runtime, `(SELECT COALESCE(SUM(l.amount_micro), 0) FROM account_ledger l WHERE l.account_id = r.account_id) <= 0` (billing.go:99). …
  - **Verifier correction**: - Location store.go:6851-6923 is UpdateRuntimeObservation. The explanation's store.go:6929-6978 is updateRuntimeObservationRecord, the helper it calls. The UPDATE runtimes that blocks on metering's locks runs inside UpdateRuntimeObservation's transaction. …
  - **Fix**: Defer the bigger change and take the cheap, low-risk steps first. 1. **Batch the billed_through update.** Collect the ids the loop processed (one NOW() per tx, so all share d.now) and run one `UPDATE runtimes SET billed_through = $2 WHERE id = ANY($1::uuid[])` after the loop. This drops one round trip per runtime and keeps the Go splitByHour/mulDivRound logic as is. 2. **Add timing to MeterUsage.** Log wall time and the due-runtime count, so lock hold time is measured before it is optimized. 3. **Stored balance, only when measurements show ledger SUMs matter.** - Add accounts.balance_micro BIGINT NOT NULL DEFAULT 0. - Update it in the same statement as each ledger write, with a CTE: `WITH l AS (INSERT ... ON CONFLICT ... DO UPDATE ... … (Fix as corrected by the verifier.)
  - **Impact**: At today's scale (a handful to tens of running runtimes, local Postgres), metering holds row locks for roughly 10-50 ms per minute, and each balance SUM costs about 1-5 ms on an account with a year of history. Neither is user-visible. Batching billed_through removes about a third of metering's statements. A stored balance would turn those few-ms checks into sub-ms ones. …
  - **Tradeoffs**: SQL rounding has to match Go exactly. ROUND(numeric) rounds half away from zero, which equals mulDivRound's half-up for positive values, and Postgres timestamps are microsecond-exact. A stored balance is a denormalization: every ledger write path must update it in the same transaction, or balances drift. …
  - **Correctness**: Charges stay idempotent: the same references and the same ON CONFLICT accumulate into the per-hour row. SKIP LOCKED semantics are unchanged, and runtimes skipped this minute are billed from billed_through next minute. …
  - **Validate**: Log MeterUsage wall time and number of running runtimes. pg_stat_statements calls per minute for `UPDATE runtimes SET billed_through` and the ledger upsert. …
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)


### 2. Control-plane API, background loops and operator console

- [ ] **OA-DEEP-2.1 Stop a few never-acked deliveries from blocking every later notification for 7 days**:
  - **Category**: Architectural (Reliability)
  - **Severity**: Medium
  - **Evidence**: [notifications.go:192](backend/internal/httpapi/notifications.go:192), [notifications.go:195](backend/internal/httpapi/notifications.go:195), [notifications.go:201](backend/internal/httpapi/notifications.go:201), [notifications.go:34](backend/internal/httpapi/notifications.go:34), [store.go:3489](backend/internal/store/store.go:3489), [store.go:3248](backend/internal/store/store.go:3248) (+2 more). Each stream pass fetches the oldest 20 pending rows (`ListPendingNotificationDeliveries(..., notificationStreamBatchSize)` with `ORDER BY q.created_at ASC LIMIT $3`, notifications.go:195, store.go:3489-3490). It then skips the ones already in a per-connection `sent` map (notifications.go:192,202). A row leaves the result only when the phone acks it. The phone does not ack in two cases: when decryption fails (processDelivery `.getOrNull() ?: return`, NotificationRelayService.kt:150-157), and when `!canPostNotifications() || !showNotification(event)` returns early (kt:164). …
  - **Fix**: (1) Server, required. Give ListPendingNotificationDeliveries an `excludeIDs []string` parameter and add `AND NOT (q.id = ANY($4::uuid[]))` to the outer WHERE, ordered by `q.created_at ASC, q.id ASC`. In streamMyNotifications, pass the keys of `sent`. If len(sent) goes over about 500, reset the map (the client dedups by event_id and acks duplicates). Add a store integration test: 25 pending rows, exclude the first 20, and assert the newest 5 come back. (2) Server, optional. … (Fix as corrected by the verifier.)
  - **Impact**: This hits users on Android 13+ who denied POST_NOTIFICATIONS but still have the relay running. After 20 runtime notifications pile up, every later delivery stops for as long as the permission stays denied (up to the 7-day TTL), including the security notices the app would record in-app. Each reconnect also resends up to 20 envelopes (about 80 KiB at most). …
  - **Tradeoffs**: The query gains an array parameter capped at a few hundred UUIDs, which is cheap with the partial (device_id, created_at) indexes. Deleting pending rows on a key change drops notifications that were undecryptable anyway. …
  - **Correctness**: The security model is unchanged: envelopes stay encrypted to the device key, and only the selection and cleanup of rows change. Account and device scoping in the query joins stays as it is. The UNION ALL ids are UUIDs and unique across both tables, so `<> ALL` on q.id is unambiguous. …
  - **Validate**: In staging, enqueue 21 deliveries to a device whose phone has notifications disabled, then enable notifications and send another: today the newest never arrives. …
  - **Effort**: M · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)


### 3. Provisioner, payments and VM cost

- [ ] **OA-DEEP-3.1 Retire ready VMs (and skip spares) whose node has stopped reporting**:
  - **Category**: Architectural (Cost)
  - **Severity**: High
  - **Evidence**: [provisioning.go:540-578](backend/internal/store/provisioning.go:540), [provisioning.go:222-234](backend/internal/store/provisioning.go:222), [provisioning.go:657-689](backend/internal/store/provisioning.go:657), [main.go:226-262](backend/cmd/virtroidd/main.go:226), [reconcile.go:326-340](backend/cmd/virtroid-provisioner/reconcile.go:326), [schema.sql:798-828](backend/internal/store/schema.sql:798). ReconcileProvisionedVMs (every minute from provisioningLoop) first refreshes `last_used_at = NOW()` for every VM that any non-deleted runtime points at through host_id or blob_host_id (provisioning.go:540-547). The only automatic retire rules are: setup-timeout, which applies only to requested/creating/unlocking/booting; account-deleted; and 'unused', which needs `state = 'ready'` and NOT EXISTS a runtime on the VM (provisioning.go:524-578). None of the retire rules reads hosts.last_heartbeat_at (only placement, store.go:2790, and the operator overview, store.go:4516, do). A runtime's host_id is cleared only by its node's own observation (store.go updateRuntimeObservationRecord), so a dead or wedged node never clears it. …
  - **Verifier correction**: 1) "Nothing reads hosts.last_heartbeat_at" is wrong. Placement and cleanup read it (store.go:7360, 7416, 7473, 7546). So does the provisioner, through NodeSeenAt (provisioning.go:282-301, used at reconcile.go:345). …
  - **Fix**: 1) In ReconcileProvisionedVMs, after the 'unused' rule, add this, gated by policy.NodeSilentAfter > 0 and a process-uptime guard passed in the policy: UPDATE provisioned_vms p SET desired='absent', retire_reason='node-silent', failure=CASE WHEN failure='' THEN 'its node stopped reporting' ELSE failure END WHERE p.desired='present' AND p.state='ready' AND COALESCE((SELECT h.last_heartbeat_at FROM hosts h WHERE h.id=p.id), p.ready_at, p.state_changed_at) < NOW() - make_interval(secs => $1). Skip the update when the candidate count is at least 3 and more than half of the ready VMs. … (Fix as corrected by the verifier.)
  - **Impact**: Cost: each wedged VM costs about $1.37/day ($41/month) until someone notices. At tens to low hundreds of accounts, with an unknown wedge rate (likely a few a month at most), that is tens of dollars a month. …
  - **Tradeoffs**: A VM whose node is cut off from the control plane but still serving a phone directly would be torn down after the threshold, and its unsaved changes since the last snapshot are lost. A long threshold and the uptime and mass-silence guards keep that rare. …
  - **Correctness**: Retiring goes through the existing desired='absent' path: the provisioner FORGETs the instance, then the 'deleted' report revokes the node key and drops the host row (provisioning.go:394-416). Runtimes with remote (Sia) snapshots keep them (provisioning.go:589-617). No security or attestation checks change. …
  - **Validate**: On production run: `SELECT p.id, p.account_id, h.last_heartbeat_at FROM provisioned_vms p LEFT JOIN hosts h ON h.id = p.id WHERE p.state='ready' AND p.desired='present' AND (h.last_heartbeat_at IS NULL OR h.last_heartbeat_at < NOW() - INTERVAL '30 …
  - **Effort**: M · **Confidence**: Confirmed · **Verification**: CONFIRMED (three-lens adversarial review)

- [ ] **OA-DEEP-3.2 Sweep only addresses that received a deposit instead of polling every address's balance every 30 min**:
  - **Category**: Architectural (Cost)
  - **Severity**: Medium
  - **Evidence**: [treasury.go:175-201](backend/cmd/virtroid-payments/treasury.go:175), [treasury.go:205-225](backend/cmd/virtroid-payments/treasury.go:205), [treasury_chain.go:26-55](backend/cmd/virtroid-payments/treasury_chain.go:26), [treasury_config.go:26](backend/cmd/virtroid-payments/treasury_config.go:26), [docker-compose.yml:300-321](deploy/vps/docker-compose.yml:300), [main.go:146-166](backend/cmd/virtroid-payments/main.go:146) (+5 more). Every PAYMENTS_TREASURY_INTERVAL (30 min), treasury.cycle fetches the watch list again (treasury.go:187, the same call the watcher makes every 30 s). Then for every listed address, up to 5,000, it calls t.chain.account, a TronGrid GET /v1/accounts/{addr} through the shared gate, then sleeps 200 ms (treasury.go:191-199, 220). Most addresses hold nothing: anything at or above the 20 USDT SweepMin is swept, and smaller amounts stay but are never swept. Keyless (see the TronGrid finding), each address costs about 1.3 s.
  - **Fix**: Add a `sweepHints` type with a mutex and a map[string]watchedAddress. The watcher calls hints.add(watched) after any successful reportDeposit for the address, credited or duplicate. The treasury gets a `hints *sweepHints` and a `lastFull time.Time`. In cycle(), when lastFull is zero or more than 24h old, do today's pass over control.watchList and set lastFull. Otherwise build the candidate list as hints.snapshot() (copied under the lock) plus every address in t.pending, deduplicated. For each candidate run the same index bounds check and sweep(). Call hints.remove(address) only when sweep returned nil and either the balance was below SweepMinMicro or a pending tx was recorded. … (Fix as corrected by the verifier.)
  - **Impact**: Treasury /v1/accounts calls go from 48N a day to about N (one daily full pass) plus 1-3 per deposit. At 200 accounts that is about 9,600 fewer a day, roughly 50% of this process's total TronGrid traffic, since the watcher's own about 48N stays. …
  - **Tradeoffs**: A deposit missed by the watcher (TronGrid gap) is swept within 24 h instead of 30 min. That only affects when funds move to the treasury, not crediting. A little in-process state is shared between two goroutines.
  - **Correctness**: Sweeping reads the on-chain balance and signs only from the derived key, as today; it only changes which addresses get looked at. Pending fee top-ups keep being checked through t.pending. The daily full pass keeps today's completeness guarantee. …
  - **Validate**: Log the duration and TronGrid request count of each treasury cycle; count /v1/accounts/ calls per day before and after.
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)
  - **Merged**: also found as "Cut TronGrid volume: wire the API key, sweep only funded addresses, back off idle ones"

- [ ] **OA-DEEP-3.3 Run each VM's provisioning step in its own worker so one slow CLI call does not stall every VM**:
  - **Category**: Architectural (Concurrency)
  - **Severity**: Medium
  - **Evidence**: [reconcile.go:141-157](backend/cmd/virtroid-provisioner/reconcile.go:141), [reconcile.go:227-237](backend/cmd/virtroid-provisioner/reconcile.go:227), [reconcile.go:289-306](backend/cmd/virtroid-provisioner/reconcile.go:289), [main.go:155-161](backend/cmd/virtroid-provisioner/main.go:155), [aleph.go:82-98](backend/cmd/virtroid-provisioner/aleph.go:82), [main.go:160](backend/cmd/virtroid-provisioner/main.go:160) (+5 more). runOnce steps through the VMs one after another (`for _, vm := range vms { ... r.step(ctx, vm, ...) }`, reconcile.go:141-157). A step can run `aleph instance create` (reconcile.go:227) or `aleph instance unlock` (reconcile.go:295, with attestation, KDS fetch and secret injection), plus up to two 10 s boot-identity TLS dials. Each CLI call may take up to cliDriver.timeout = 10 min (main.go:160). The measured create-to-attested time is 44 s per VM.
  - **Fix**: 1) Keep one goroutine per VM ID with an in-flight set. Each tick launches step(vm) for VMs not already in flight and returns at once; a VM never runs two steps at a time. 2) Guard the reconciler's maps (lastUnlock, lastProgress, lastBootCheck, seenBoot, restarts, forgotten) with a mutex, or move them into a per-VM state struct the worker owns. 3) Share the per-tick listing read-only. 4) Limit concurrent aleph CLI processes with a semaphore of about 4, so the Aleph API and CRNs are not hammered. 5) Keep the orphan sweep on the main loop, after workers that need the listing finish or on the next listing.
  - **Impact**: In the common case of 1-2 VMs coming up at once, the second VM's create or unlock is delayed by the first VM's CLI run, roughly 10-40 s, plus up to about 20 s per slow or unreachable live VM's boot check per tick. In the worst case, a VM whose unlock hangs blocks the whole provisioner for up to 10 min per attempt. …
  - **Tradeoffs**: More moving parts. Tests need -race, and the duplicate-create guards (create records written before submit) must stay per-VM. Aleph rate limits need the semaphore.
  - **Correctness**: Each VM's step sequence stays strictly serial, so the create-record-before-submit invariant (reconcile.go:223-226) and attest-before-secrets are unchanged. The shared maps are touched only for one VM's key at a time, but still need a lock. reconcile_test.go drives runOnce with fakes; …
  - **Validate**: Log the start and end of each CLI invocation with the VM ID. Count ticks where one VM's step waited behind another's CLI, and compute per-tick wall time against the sum of CLI durations.
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)
  - **Merged**: also found as "Run provisioner steps for different VMs concurrently"; "Run provisioner VM steps concurrently and adapt the 10 s cadence; one VM's CLI call stalls every other VM's start"


### 4. Runtime node and session start

- [ ] **OA-DEEP-4.1 Report a runtime online before first-boot extras, and download selected APKs while Android boots**:
  - **Category**: Architectural (Latency)
  - **Severity**: Medium
  - **Evidence**: [main.go:1990](backend/cmd/virtnoded/main.go:1990), [main.go:2017](backend/cmd/virtnoded/main.go:2017), [main.go:2029](backend/cmd/virtnoded/main.go:2029), [main.go:2032](backend/cmd/virtnoded/main.go:2032), [main.go:2044](backend/cmd/virtnoded/main.go:2044), [main.go:3404](backend/cmd/virtnoded/main.go:3404) (+3 more). Once sys.boot_completed is 1, ensureRuntimeRunning does all of the following in order on one goroutine before it reports `running/online` (2044): (1) the notification agent: adb connect, `adb install -r -g` of the agent APK, a control-plane PUT, `am broadcast -W`, and up to 6 listener-enable attempts with 250 ms-1.5 s backoff (3404-3462); (2) the interactive probe; (3) ensureSelectedAppsInstalled: another adb connect, then for each selected app not yet installed, a download from f-droid.org (5-minute client timeout) and `adb install -r -g` (3-minute timeout), sequential (3570-3621); (4) region apply (3 docker execs); …
  - **Fix**: In ensureRuntimeRunning's ready branch: 1. Pre-online, in this order: - the interactive probe; - a fast policy pass that applies applyRuntimeAppPolicy to selected apps that are already installed (keep the existing applyExistingPolicy logic) and installs any SetAsHome app that is missing, so the first frame shows the right launcher; - gnss start, ensureRuntimeRegion, the viewer prewarm; - reportRuntimeStatus running/online. 2. After the report, in the same pass: - ensureNotificationAgent, with the shouldAttempt/finish gate unchanged; - ensureSelectedAppsInstalled for the remaining apps. Keep the errInstalledPackageMissing path to discardTaintedRuntime and return its joined error. … (Fix as corrected by the verifier.)
  - **Impact**: This only affects a runtime's first start with selected F-Droid apps, or the first start after the user selects new apps. - Selected apps: time-to-online drops by the download time per app (network-bound, a few seconds each, more for large APKs) plus the pm install and dex2oat time on 2 vCPUs (a few seconds to tens of seconds per app). …
  - **Tradeoffs**: dex2oat from installs now runs while the user's first session is live on 2 vCPUs, so expect some jank in the first minute (installs could be delayed until the screen has been idle a few seconds). Notification forwarding starts slightly later. …
  - **Correctness**: The security checks stay the same: SHA-256 pin verification before rename and before install, the f-droid.org-only URL check, and package identity checked after install. The reconcile goroutine still owns installs; the prefetch goroutine only fills the pin-addressed cache, with verify-then-rename. …
  - **Validate**: From production data: per start, take the runtime_logs.created_at gaps between 'Runtime container ... started', 'Metadata-only runtime notification forwarding is ready.', 'Installed selected app ...', 'Runtime region applied.', 'Prewarming encrypted viewer …
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-DEEP-4.2 Replace the unconditional 2 s assignments poll with a control-plane wake-up and polling only while something is transitioning**:
  - **Category**: Architectural (Cost)
  - **Severity**: Low
  - **Evidence**: [main.go:1714](backend/cmd/virtnoded/main.go:1714), [main.go:1720](backend/cmd/virtnoded/main.go:1720), [main.go:1743](backend/cmd/virtnoded/main.go:1743), [main.go:1981](backend/cmd/virtnoded/main.go:1981), [main.go:2357](backend/cmd/virtnoded/main.go:2357), [main.go:720](backend/cmd/virtnoded/main.go:720). reconcileLoop runs reconcileTransitionsOnce every NODE_TRANSITION_POLL_INTERVAL (default 2 s; the VM's node.env leaves it at the default), and that pass always calls fetchAssignments, a signed GET, even when no runtime is transitioning or the VM is a warm spare with no assignment. On top of that: the full pass every 10 s (another GET), a status POST every 2 s while booting (1981-1988), a status POST every 10 s while running, and a heartbeat every 30 s. That comes to about 44 signed requests per minute per live VM, 36 of them assignment polls. …
  - **Fix**: On the node: add `reconcileNow chan struct{}` (capacity 1) to nodeAgent. Add POST /api/v1/internal/reconcile on the public listener, guarded by requireControlPlaneCallback, with a small or empty body. It does a non-blocking send `select { case n.reconcileNow <- struct{}{}: default: }` and returns 202. In reconcileLoop, have both reconcileOnce and reconcileTransitionsOnce return whether any fetched assignment was transitioning (runtimeIsTransitioning). After each pass, set `transitions = transitionTicker.C` if something is transitioning, otherwise `transitions = nil`, using one transitionTicker created up front. Add `case <-n.reconcileNow:` to the select; it runs a full reconcileOnce (or the transition pass) and re-arms the gate. … (Fix as corrected by the verifier.)
  - **Impact**: Per steady-state or warm-spare VM: assignment GETs fall from about 36 to about 6 a minute, and total signed requests and nonce transactions from about 44 to about 14 a minute (about 68% fewer). At a realistic 5-20 live VMs that saves about 2.5-10 req/s and about 150-600 small Postgres write transactions a minute on the VPS. This is helpful headroom but not a bottleneck today; …
  - **Tradeoffs**: Needs a control-plane change plus a node route. A lost wake-up falls back to the 10 s pass, so the worst-case start pickup goes from 2 s to 10 s when the callback fails. One more authenticated endpoint on the public listener; …
  - **Correctness**: The node still acts only on assignments it fetches with its signed GET, so the callback adds no trust. Existing nonce and timestamp replay protection applies to the callback. The one-goroutine invariant holds because the wake-up is read in the same select. transition_poll_test.go covers runtimeIsTransitioning; …
  - **Validate**: On the VPS, compare `SELECT count(*) FROM node_request_nonces` and pg_stat_statements calls for the nonce INSERT and ListAssignedRuntimes per minute, before and after. …
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)


### 5. Snapshots and Sia storage

- [ ] **OA-DEEP-5.1 Restore a same-VM restart from the encrypted snapshot this VM just uploaded**:
  - **Category**: Architectural (Caching)
  - **Severity**: Medium
  - **Evidence**: [blobstore_sia.go:240-251](backend/cmd/virtnoded/blobstore_sia.go:240), [blobstore_sia.go:325-380](backend/cmd/virtnoded/blobstore_sia.go:325), [main.go:2248-2250](backend/cmd/virtnoded/main.go:2248), [main.go:2065](backend/cmd/virtnoded/main.go:2065), [provisioning.go:563-571](backend/internal/store/provisioning.go:563), [blobstore_sia.go:240-244](backend/cmd/virtnoded/blobstore_sia.go:240) (+3 more). At stop the node writes the encrypted snapshot to sia-tmp/persist-*/snapshot.enc, uploads it, then `defer os.RemoveAll(workDir)` deletes it (blobstore_sia.go:244). After the manifest commit it also deletes the plaintext /data (main.go:2248). The account's VM stays up for PROVISIONER_RETIRE_AFTER (30 min) after last use, so the next start usually lands on the same VM. There, prepareSessionData (main.go:2065) calls siaBlobStore.restoreToDir, which always downloads the whole object from Sia hosts (objects.open, blobstore_sia.go:345) at the measured ~18.3 MiB/s before Android can start. Runs once per session start after an idle or user stop.
  - **Fix**: In persistFromDir, after validateBlobManifestForRuntime succeeds and before committed=true, move snapshot.enc to <RuntimeRoot>/_blobstore/sia-cache/<runtimeID>/<snapshotID>.enc (mode 0600, directory 0700) by renaming through a .tmp name. Then remove any other files in that directory. Skip the cache when the node's disk headroom would fall below the floor; that limit has to be passed into siaBlobStore. In restoreToDir, after the manifest validation and authentication checks, look for the cache file with size == manifest.TotalBytes. … (Fix as corrected by the verifier.)
  - **Impact**: Each warm restart (a start on the same VM inside the retire window after a user or idle stop) saves snapshot_size / ~18 MiB/s, plus the Sia connect round trips. Snapshots are compressed /data. A few hundred MiB is plausible for an Android 16 /data with a few apps, which means roughly 10-30 s saved per warm restart; a 1 GiB snapshot saves about 55 s. …
  - **Tradeoffs**: One extra compressed snapshot sits on the VM's 30 GiB encrypted data disk while the runtime is stopped. Some new code paths (cache invalidation on wipe/delete/prune).
  - **Correctness**: This adds no new exposure. The cached file is the same AES-CTR+HMAC ciphertext that the local-disk store already keeps on this disk, on a dm-crypt volume whose key is made inside the VM at boot, and it is useless without the runtime key, which is cleared at stop and re-delivered only through the attested handoff. …
  - **Validate**: From runtime logs/DB, measure the share of starts whose previous stop was on the same host_id within 30 min, and the restore duration (prepareSessionData timing) with and without the cache on a kept boot-test VM using a 256 MiB-1 GiB /data.
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (three-lens adversarial review)
  - **Merged**: also found as "Keep the encrypted snapshot on the VM so a restart on the same VM restores locally instead of downloading it from Sia"

- [ ] **OA-DEEP-5.2 Stream Sia restores through per-chunk verification instead of three disk passes**:
  - **Category**: Architectural (Latency)
  - **Severity**: Medium
  - **Evidence**: [blobstore_sia.go:345-379](backend/cmd/virtnoded/blobstore_sia.go:345), [blobstore.go:2295-2390](backend/cmd/virtnoded/blobstore.go:2295), [blobstore.go:303-309](backend/cmd/virtnoded/blobstore.go:303), [blobstore.go:2295-2380](backend/cmd/virtnoded/blobstore.go:2295), [blobstore_sia.go:240-283](backend/cmd/virtnoded/blobstore_sia.go:240), [blobstore_sia.go:354-379](backend/cmd/virtnoded/blobstore_sia.go:354). restoreToDir downloads the whole object into sia-tmp/restore-*/snapshot.enc, hashing each chunk as it goes (pass 1: network then disk write, blobstore_sia.go:360-375). restoreSnapshot then reads the whole file again for the HMAC (pass 2, blobstore.go:2344), seeks back, and reads it a third time through AES-CTR, gunzip and tar extraction into restoreDir (pass 3, blobstore.go:2354-2379). Nothing is extracted until the last byte has arrived. Runs once per session start that restores a snapshot, on the path before the container starts.
  - **Fix**: Before you build anything, measure. Add timestamps to siaBlobStore.restoreToDir around the download loop (lines 362-375) and around restoreSnapshot (line 379), then run it on a kept boot-test VM with a realistic Android /data snapshot (compressible, many small files) of 256 MiB and 1 GiB. Go ahead only if the restoreSnapshot share is a meaningful fraction of the total. If it is: for v3 manifests only, add restoreSnapshotStream(src io.Reader, totalBytes int64, chunks []blobChunk, dataDir string, key []byte). - verifiedChunkReader reads exactly chunk.Size bytes per chunk into a reusable buffer, checks the bytes against the authenticated SHA-256, and only then releases them. After the last chunk, a one-byte read must return io.EOF. … (Fix as corrected by the verifier.)
  - **Impact**: Likely 5-20% shorter restore, not 25-40%. The total becomes about max(download, extract) instead of their sum, and the mainnet test (18.3 MiB/s end to end, incompressible data) points to network time dominating. The local savings are one disk write of the compressed snapshot, one HMAC pass that mostly reads from page cache, and peak disk use lower by one compressed snapshot. …
  - **Tradeoffs**: More complex code on a security-sensitive path. Memory per in-flight chunk (one or two chunk buffers, up to 32 MiB with 16 MiB chunks). A corrupt snapshot is detected partway through extraction rather than before it (the result is still discarded).
  - **Correctness**: No plaintext is produced from unauthenticated ciphertext: every byte reaching the decryptor belongs to a chunk whose SHA-256 matches the manifest verified by verifyBlobManifestAuthentication with the runtime key. …
  - **Validate**: Time prepareSessionData on a kept boot-test VM (or with TestSiaIndexerIntegration against mainnet) for 64 MiB, 256 MiB and 1 GiB snapshots, splitting download time from extract time (log timestamps around objects.open, file close and extract end). …
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: PLAUSIBLE (one adversarial review)
  - **Merged**: also found as "Stream Sia restores instead of three passes over a temp file"; "Stream the Sia restore through chunk verification into decrypt and untar instead of three full passes"

- [ ] **OA-DEEP-5.3 Shrink each snapshot's Sia bytes (regenerable caches, gzip of APKs, 3x redundancy)**:
  - **Category**: Architectural (Cost)
  - **Severity**: Medium
  - **Evidence**: [blobstore_sia.go:246-283](backend/cmd/virtnoded/blobstore_sia.go:246), [blobstore_sia.go:628-645](backend/cmd/virtnoded/blobstore_sia.go:628), [docker-compose.yml:77-78](deploy/vps/docker-compose.yml:77), [blobstore.go:2226-2265](backend/cmd/virtnoded/blobstore.go:2226). persistFromDir calls writeSnapshotWithContext on the runtime's whole Android /data (RuntimeRoot/<id>/data). That tars every entry with no exclusions (snapshotTarWalker.addEntry has no skip list) and gzips it at the default level, then uploads with WithRedundancy(10, 20), i.e. SIA_DATA_SHARDS=10 / SIA_TOTAL_SHARDS=30 = 3x. /data includes content Android treats as disposable or regenerable: data/data/*/cache and code_cache (apps must tolerate their deletion), data/system/package_cache, and APKs under data/app (already deflate-compressed, so gzip spends CPU for no gain). This runs on every stop or save; …
  - **Verifier correction**: (a) persistFromDir begins at blobstore_sia.go:228; the cited 246-283 is its body. The 3x shard config is at blobstore_sia.go:613-614 and internal/config/config.go:205-211; put() at 628-645 only passes it through. …
  - **Fix**: 1) In snapshotTarWalker, skip whole entries for the ephemeral paths pruneEphemeralAndroidState already deletes (anr, system/dropbox, tombstones). Share one list between the two places. 2) For the regenerable directories data/<pkg>/cache, data/<pkg>/code_cache, user/<n>/<pkg>/{cache,code_cache}, user_de/<n>/<pkg>/{cache,code_cache} and system/package_cache, write the directory header (uid, gid and mode kept) but do not walk its children. Paths are relative to the snapshot root, which is Android /data. Add a blobstore_test.go round trip: the excluded directories come back empty with their uid, gid and mode; their siblings are intact; ephemeral directories are absent. Then validate app restore in boot-test.sh. … (Fix as corrected by the verifier.)
  - **Impact**: Not measured. Skipping caches and the ephemeral directories should cut logical snapshot bytes by perhaps 5-30% on actively used runtimes, mostly browser, maps and media caches. Sia upload and storage (3x of that), save time, restore time on the session-start path (18.3 MiB/s, so about 5.5 s saved per 100 MiB) and the user's billed storage fall by the same share. …
  - **Tradeoffs**: Excluding code_cache and package_cache means ART and PackageManager rebuild them after a restore, which costs some CPU and app-launch latency on first use (dalvik-cache and oat are deliberately not excluded for that reason). Lower redundancy lowers durability margin. …
  - **Correctness**: Encryption, the manifest HMAC and per-chunk hashes are unchanged and still apply to everything stored. Excluded paths are those Android explicitly documents as deletable by the system at any time. Covered by blobstore_test.go (tar round-trip, limits) and blobstore_sia_test.go. …
  - **Validate**: In a kept boot-test VM after typical use: `du -sh /srv/virtroid/runtimes/<id>/data`, `du -sch .../data/data/*/cache .../data/data/*/code_cache .../data/system/package_cache`, `du -sch .../data/app`. …
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-DEEP-5.4 Overlap snapshot compression with the Sia upload**:
  - **Category**: Architectural (Latency)
  - **Severity**: Low
  - **Evidence**: [blobstore_sia.go:245-286](backend/cmd/virtnoded/blobstore_sia.go:245), [blobstore.go:2226-2293](backend/cmd/virtnoded/blobstore.go:2226). persistFromDir first runs writeSnapshotWithContext to completion: tar -> gzip (default level, single thread) -> AES-CTR+HMAC -> file, then fsync, rename, directory fsync and stat (blobstore.go:2257-2292). Only then does it check the quota, re-open the file and stream it through chunkHasher into objects.put (blobstore_sia.go:253-286). Runs once per runtime stop. The measured save rate is 4.8 MiB/s.
  - **Fix**: Keep the current serial path as the fallback, and stream only when quota provably cannot be the limit. Before writing, walk dataDir once (Lstat only, no reads) and compute an upper bound on the encrypted size: sum over entries of (512-byte tar header, plus PAX headers for long names, plus each file size rounded up to 512), plus 1024 for the tar trailer; add gzip's worst-case stored-block overhead (5 bytes per 16 KiB block, plus 18) and the encryption header and MAC. Cap the bound at maxBlobSnapshotBytes. If objects.remaining(ctx) >= bound, stream. Otherwise run today's exact write -> check -> upload sequence, which keeps TestSiaBlobStoreRefusesFullQuotaAndFailedUpload's semantics. … (Fix as corrected by the verifier.)
  - **Impact**: Zero for snapshots of 40 MiB or less, one slab at the default 10-of-30, apart from the skipped fsync. Small for the 64 MiB case, likely under 1-2 s of about 13 s. For a /data of 256 MiB to 1 GiB, roughly the time to compress everything after the first slab: perhaps 5-25 s off saves of 1-3 min, about 10-15%, and only if the upload, not gzip, is the slower phase. …
  - **Tradeoffs**: The exact encrypted size is unknown until the end, so the quota check happens partly after the upload: an over-quota snapshot gets uploaded and then deleted. Error propagation through the pipe needs care. Retry still needs the tee'd staging file.
  - **Correctness**: The bytes, MACs and manifest are identical to today's. The container is stopped before persistence (main.go:2183-2187), and the source-changed checks in addRegularFileEntry still apply. boundedSnapshotWriter still caps the size. The committed/remove logic is unchanged. …
  - **Validate**: Instrument persistFromDir with timings for writeSnapshotWithContext versus objects.put on a kept VM with a 256 MiB-1 GiB /data, then compare total stop time before and after the change.
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: PLAUSIBLE (one adversarial review)

- [ ] **OA-DEEP-5.5 Stop rescanning the account's whole Sia event history on every stop**:
  - **Category**: Architectural (Network)
  - **Severity**: Low
  - **Evidence**: [blobstore_sia.go:426-471](backend/cmd/virtnoded/blobstore_sia.go:426), [blobstore_sia.go:696-722](backend/cmd/virtnoded/blobstore_sia.go:696), [blobstore.go:648-653](backend/cmd/virtnoded/blobstore.go:648). cleanupBlobStorage calls pruneRuntime for the retained store on every stop (blobstore.go:648-652). siaBlobStore.pruneRuntime goes to removeRuntimeObjects, which calls objects.list, and that pages ObjectEvents from an empty cursor in pages of siaListPageSize = 100 until a short page. indexd keeps a row per object forever, deletions included (indexd persist/postgres/init.sql: object_events 'not a FK since deletions need to hang around'), and every stop deletes the previous snapshot object, adding one tombstone per stop per account. deleteManifest of the previous generation, run just before, already removed that object by id and pruned slabs.
  - **Fix**: 1) Quick win, done separately: raise siaListPageSize from 100 to 500, the indexd api.MaxLimit. Keep a fallback to 100 if the indexer returns ErrInvalidLimit (400), in case a deployed indexd has a lower cap. This alone cuts round trips 5x. 2) Add to siaAccounts a per-account state map {swept bool; unconfirmed map[string]struct{}}, keyed by credentials.account() and guarded by a.mu. - In persistFromDir, after objects.put succeeds, add objectID to unconfirmed. - In deleteManifest and in removeRuntimeObjects, a successful objects.remove(id) (including NotFound) deletes id from unconfirmed. Any remove error sets swept=false. - In pruneRuntime, if swept is true and unconfirmed, minus keepSnapshotID's object, is empty, return nil. … (Fix as corrected by the verifier.)
  - **Impact**: Today, with tens to hundreds of stops per account, the scan is 1-3 indexer calls (well under a second) per stop. It grows by about 1 call per 100 stops, or per 500 at the max page size. After about 1000 stops it is roughly 1-2 s of cleanup per stop, plus O(history) indexed reads on the VPS's indexd Postgres. The page-size change gives 5x fewer calls at once. …
  - **Tradeoffs**: An orphan left by a previous process that crashed without a reboot is found only at the next process start. In-memory state is lost on restart, which is safe because the next run does a full scan.
  - **Correctness**: The orphan sources (failed remove, lost pin reply, crash) are either seen by this process, which marks the account dirty, or predate it, which the once-per-process scan covers. pruneRuntime's keep rule (SnapshotID and Namespace) is unchanged. …
  - **Validate**: Count ObjectEvents calls per stop (wrap sdkSiaObjects.list with a counter or log) and indexd request logs for the account. Compare an account with ~1000 historical snapshots before and after.
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)
  - **Merged**: also found as "Prune the previous Sia snapshot by its known ID instead of listing all object events on every save"

- [ ] **OA-DEEP-5.6 Retire the renterd blob store, its cleanup journal and compose profile**:
  - **Category**: Architectural (Dead code / Reuse)
  - **Severity**: Low
  - **Evidence**: [blobcleanup.go:1-199](backend/cmd/virtnoded/blobcleanup.go:1), [blobstore.go:187-201](backend/cmd/virtnoded/blobstore.go:187), [docker-compose.yml:171-178](deploy/vps/docker-compose.yml:171), [docker-compose.yml:378-455](deploy/vps/docker-compose.yml:378), [.env.example:94-110](deploy/vps/.env.example:94), [apply-local-release.sh:284-285](deploy/vps/apply-local-release.sh:284). blobcleanup.go is entirely renterdBlobStore methods (deleteManifestObjects, enqueuePendingDeletion, drainPendingDeletions and the journal I/O). They are called only from blobstore.go:1461 and 1786. The renterd store is built only when NODE_SIA_RENTERD_WORKER_URL is set (blobstore.go:187), which the runtime VM image never sets (deploy/aleph/nix/assets-example/node.env has no renterd variables, and NODE_BLOB_STORE_KIND is local-disk or sia-indexd). .env.example leaves it empty. Production snapshots go to Sia through indexd (blobstore_sia.go). …
  - **Verifier correction**: 1) The real consumer of NODE_SIA_RENTERD_* is not the runtime VM. It is the virtnoded container on the VPS itself (docker-compose.yml:141-178, NODE_ID mp-vps-storage). The cited lines 171-178 are that service's environment. …
  - **Fix**: 1) On the VPS, confirm renterd is inactive: VIRTROID_PROFILES has no renterd, NODE_SIA_RENTERD_WORKER_URL is empty in /srv .env, `docker ps -a --filter name=virtroid-renterd` shows nothing, and the virtnoded container has no _blobstore/pending-renterd-deletes.json. Check `SELECT count(*) FROM runtimes WHERE blob_store_kind='sia-renterd'` (deleted rows included), `SELECT provider,count(*) FROM account_storage GROUP BY 1`, and `SELECT blob_store_kind,storage_preflight_kind,count(*) FROM hosts GROUP BY 1,2`. 2) If renterd was ever funded, let its contracts expire and move the hot-wallet balance back to treasury. … (Fix as corrected by the verifier.)
  - **Impact**: If the renterd profile is disabled, which is likely given the placeholder default images and indexd being the chosen path, nothing changes at runtime. The gain is about 900 lines of node code plus a compose profile, scripts and one mounted secret path removed, and less maintenance and attack surface. …
  - **Tradeoffs**: Loses the fallback to a self-run renterd. indexd is the chosen path (memory: indexd live since 2026-10-15).
  - **Correctness**: Removal is safe only if no live runtime manifest has Store='sia-renterd' and no node's pending-renterd-deletes.json journal still holds entries; otherwise those objects can no longer be read or deleted. …
  - **Validate**: The two production checks above, plus `docker stats --no-stream virtroid-renterd virtroid-renterd-mysql` and the renterd wallet's spending history if it is running.
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: PLAUSIBLE (one adversarial review)
  - **Classification**: Dead Code · **Removal safety**: Needs Verification · **Reuse scope**: cross-service


### 6. Viewer and streaming (node, scrcpy server, Android viewer)

- [ ] **OA-DEEP-6.1 Declare the encoder's real 30 fps: at 60 fps C2SoftAvcEnc spends about half the requested bitrate and doubles the IDR interval**:
  - **Category**: Algorithmic (CPU)
  - **Severity**: Medium
  - **Evidence**: [ScreenEncoder.java:29-32](third_party/scrcpy-server/src/main/java/org/server/scrcpy/ScreenEncoder.java:29), [ScreenEncoder.java:65-79](third_party/scrcpy-server/src/main/java/org/server/scrcpy/ScreenEncoder.java:65), [main.go:2975-2984](backend/cmd/virtnoded/main.go:2975). ScreenEncoder declares `DEFAULT_FRAME_RATE = 60` and sets `KEY_FRAME_RATE` to it, with `KEY_I_FRAME_INTERVAL = 10` seconds and `KEY_REPEAT_PREVIOUS_FRAME_AFTER = 1e6 * 6 / frameRate` µs. virtnoded boots every runtime with `targetFPS := 30` (`androidboot.redroid_fps=30`), so the virtual display delivers at most 30 frames per second. This applies once per viewer session, but it shapes every encoded frame.
  - **Verifier correction**: The line numbers are right. Two claims are overstated. (1) "The pacing clock is the 20 ms poll timeout, not the AudioTrack's playback position": the loop is actually paced by back-pressure from WRITE_BLOCKING at line 177. …
  - **Fix**: Run the writer loop on the track's real depth, inside MicrophoneInjector.writeAudio(). 1) At the start of writeAudio(), on the writer thread, call try { Process.setThreadPriority(Process.THREAD_PRIORITY_URGENT_AUDIO); } catch (RuntimeException ignored) {}. 2) Keep a long framesWritten on the writer thread, counted in samples (bytes/2). Compute bufferedFrames = (int)(framesWritten - (audioTrack.getPlaybackHeadPosition() & 0xffffffffL)), clamped at 0 or above. 3) While not demanded, keep today's behaviour: block on writes of silence. Add a volatile boolean resetRequested. Set it in endInput() and wherever the monitor flips demand (lines 202-205). When the writer sees it, it goes back to PREBUFFERING. … (Diff: see OA-DEEP-6.1 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: On the quiet loopback it should cut the measured 4.9-8.0% loss (17-21 gaps of 20 ms per recording) to under 1%. It should also keep mic latency bounded at about 60-80 ms instead of drifting up to about 160 ms plus the track buffer before drops start. With real phone-to-VM network jitter the gain is likely larger. …
  - **Tradeoffs**: If the phone keeps requesting 4 Mbps, real bandwidth roughly doubles during motion, including through the HAProxy fallback relay; lower the request if that matters. A 30 fps declaration is wrong if targetFPS ever changes, which is why reading ro.boot.redroid_fps is preferable.
  - **Correctness**: Only encoder hints change; the protocol, client decoder and security model are untouched. No unit test covers ScreenEncoder. Verify in the boot-test VM (deploy/aleph/test/boot-test.sh keeps viewer logs) and with the vprobe touch-to-frame harness that first-frame latency is unchanged. …
  - **Validate**: During a continuous animation (for example a scrolling list) in a kept boot-test VM, count video bytes per second leaving scrcpy.sock, or log the sum of bufferInfo.size per second. Today it is expected to be about 2 Mbps at a 4 Mbps request; …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-DEEP-6.2 Keep the stream playing when the runtime's display rotates**:
  - **Category**: Architectural (Reliability)
  - **Severity**: High
  - **Evidence**: [Scrcpy.java:774-805](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:774), [Scrcpy.java:152-168](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:152), [Scrcpy.java:222-234](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:222), [Scrcpy.java:537-548](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:537), [ScrcpySessionHost.kt:151-155](android-client/app/src/main/java/io/virtroid/client/viewer/ScrcpySessionHost.kt:151), [SessionActivity.kt:316-341](android-client/app/src/main/java/io/virtroid/client/SessionActivity.kt:316) (+1 more). When a CONFIG packet arrives after the first video packet (first_time == false), the reader thread calls serviceCallbacks.loadNewRotation() and then spins in `while (!updateAvailable.get()) { Thread.sleep(100); }` (Scrcpy.java:784-791). updateAvailable is set only by setParms() and resume() (lines 166, 229), and those run only from ScrcpySessionHost.attachSurface(), which SessionActivity calls only from onSurfaceTextureAvailable (SessionActivity.kt:317-321). …
  - **Fix**: In Scrcpy.loop: - Replace the CONFIG/updateAvailable block with: `boolean reattached = updateAvailable.getAndSet(false)`. - If the packet is a CONFIG, always parse streamSettings from it. Then compute the stream's orientation from the SPS (a small exp-Golomb reader of pic_width_in_mbs, pic_height_in_map_units and frame_mbs_only, with the High-profile fields skipped correctly, plus unit tests on SPSs captured from C2SoftAvcEnc in both orientations). - If that orientation differs from the stored device size, publish the swapped device size through a volatile immutable holder and call serviceCallbacks.loadNewRotation(). … (Fix as corrected by the verifier.)
  - **Impact**: This is user-visible and happens every time. Every rotation of the runtime display freezes video and audio for the rest of the session: launching any landscape-locked app (most games, many video players' full-screen mode) or an encoder error retry. …
  - **Tradeoffs**: Parsing the SPS adds a little code. A server-sent size needs a protocol addition in third_party/scrcpy-server, plus a check for old servers.
  - **Correctness**: Reconfiguring on the same Surface is what the first CONFIG already does. The decoder is told the stream size, never the view size (see the comment at line 797). No security-relevant code changes. No test covers loop() today. …
  - **Validate**: In a kept boot-test VM, connect the phone, then in the runtime run `settings put system accelerometer_rotation 0; settings put system user_rotation 1` (or open a landscape-only app). …
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (three-lens adversarial review)

- [ ] **OA-DEEP-6.3 Add a jitter buffer to MicrophoneInjector instead of writing 20 ms of silence whenever a frame is late**:
  - **Category**: Architectural (Latency)
  - **Severity**: Medium
  - **Evidence**: [MicrophoneInjector.java:61](third_party/scrcpy-server/src/main/java/org/server/scrcpy/audio/MicrophoneInjector.java:61), [MicrophoneInjector.java:98-108](third_party/scrcpy-server/src/main/java/org/server/scrcpy/audio/MicrophoneInjector.java:98), [MicrophoneInjector.java:169-195](third_party/scrcpy-server/src/main/java/org/server/scrcpy/audio/MicrophoneInjector.java:169), [MicrophoneInjector.java:197-217](third_party/scrcpy-server/src/main/java/org/server/scrcpy/audio/MicrophoneInjector.java:197), [EventController.java:158-166](third_party/scrcpy-server/src/main/java/org/server/scrcpy/EventController.java:158). The writer thread runs every 20 ms for the whole session: `byte[] frame = demanded.get() ? frames.poll(20, TimeUnit.MILLISECONDS) : null; byte[] output = frame == null ? silence : frame;` and then writes it with `audioTrack.write(..., WRITE_BLOCKING)` (169-182). Frames come off an `ArrayBlockingQueue<>(8)` that drops the oldest frame when full (`if (!frames.offer(copy)) { frames.poll(); frames.offer(copy); }`, 103-107). The AudioTrack comes from `AudioPolicy.createAudioTrackSource`, which builds it at the minimum buffer size. Nothing measures how much audio the track already holds. …
  - **Verifier correction**: The line numbers are right. Corrections to the reasoning: (1) The measured 5-8% loss did not come from network jitter. The vmic test sent frames straight into scrcpy.sock with no network in the path. …
  - **Fix**: Do this in stages. Stage 1 (quick): in writeAudio, keep a running int count of frames written. While a recorder is active, wait for the next phone frame only as long as the track still holds more than ~10 ms of audio: wait = (queued - 480 frames) * 1000 / 48000 ms, at least 1 ms. Write silence only when that wait expires, which means a real underrun is imminent. Leave the idle path unchanged (it keeps writing silence with blocking writes). Optionally log counts of silence inserted while demanded and of overflow drops every 10 s. Re-run vmic/MicRec. … (Diff: see OA-DEEP-6.3 under Proposed Code Changes.) (Fix as corrected by the verifier.)
  - **Impact**: This only affects sessions where an app in the runtime records from the microphone, with audio enabled; it does not touch the control plane or cost. For those users, a 5-8% rate of audible 20 ms dropouts makes voice calls and voice notes sound choppy, which is a real quality defect on a feature the user ships. …
  - **Tradeoffs**: A small, bounded increase in microphone latency. Concealment by repetition can sound like a short echo on long gaps (limited to one frame). The change touches only the server's audio path; the phone protocol is unchanged, since TCP means no sequence numbers are needed.
  - **Correctness**: Only the in-runtime playout schedule of PCM the phone already sends changes; the audio policy, mix rules and capture presets are untouched, so security is unchanged. `hasMatchingRecorder` and `isInjectedSource` stay as they are, keeping MicrophoneInjectorTest valid. …
  - **Validate**: With the vmic/MicRec harness, record a known tone or chirp sent from the phone and count 20 ms zero gaps and total delay before and after. …
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (three-lens adversarial review)

- [ ] **OA-DEEP-6.4 Render the stream into a SurfaceView instead of a TextureView**:
  - **Category**: Architectural (Latency)
  - **Severity**: Medium
  - **Evidence**: [screen_session_viewer.xml:135-139](android-client/app/src/main/res/layout/screen_session_viewer.xml:135), [SessionActivity.kt:293-350](android-client/app/src/main/java/io/virtroid/client/SessionActivity.kt:293), [SessionActivity.kt:718-723](android-client/app/src/main/java/io/virtroid/client/SessionActivity.kt:718). The viewer surface is a TextureView (`<TextureView android:id="@+id/sessionSurfaceView">`). SessionActivity builds a Surface from its SurfaceTexture and the decoder renders into it for every frame (about 60 per second while the runtime screen changes).
  - **Fix**: Replace the TextureView with a SurfaceView that keeps the same id. In a SurfaceHolder.Callback: surfaceCreated(holder) calls attachOrConnectViewer(holder.surface, view.width, view.height); surfaceChanged does nothing; surfaceDestroyed calls disconnectViewer() when the session is ending or finishing, and otherwise sessionHost?.pauseRendering(), which must not return until the decoder has stopped using the surface. Delete the isOpaque call. Call surfaceView.setSecure(AppSettingsStore(this).blockScreenCapture) next to applyScreenCaptureProtection, and update it whenever that setting is reapplied. Keep the default z-order, without setZOrderOnTop, so the overlays stay above the video. Keep refitStream's layout params as they are. … (Fix as corrected by the verifier.)
  - **Impact**: About 1 vsync less latency from decode to display on every frame: roughly 8-16 ms at 60-120 Hz, and up to about 2 frames on some devices or when the UI thread is busy. That is roughly 5-15% of an estimated 80-200+ ms touch-to-photon path. …
  - **Tradeoffs**: SurfaceView cannot be animated or transformed like a normal view (this screen does not need that). Surface lifetime follows window visibility. Overlays must stay as sibling views above it.
  - **Correctness**: setSecure(true) on the SurfaceView keeps the screenshot protection. The decoder already handles Surface loss and re-attach through pause(), setParms() and resume(). No unit tests cover this. Check by hand: rotate, resize in multi-window, go back and return, and lock and unlock.
  - **Validate**: Use vprobe or a high-speed camera for touch-to-photon, or Perfetto with the FrameTimeline and SurfaceFlinger data sources. Compare the time from MediaCodec releaseOutputBuffer to the frame's present fence, TextureView against SurfaceView, on the same phone …
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: PLAUSIBLE (three-lens adversarial review)

- [ ] **OA-DEEP-6.5 Pause video work while the viewer is off-screen, and stop requesting key frames while paused**:
  - **Category**: Architectural (Cost)
  - **Severity**: Medium
  - **Evidence**: [SessionActivity.kt:376-379](android-client/app/src/main/java/io/virtroid/client/SessionActivity.kt:376), [SessionActivity.kt:668-675](android-client/app/src/main/java/io/virtroid/client/SessionActivity.kt:668), [SessionActivity.kt:329-338](android-client/app/src/main/java/io/virtroid/client/SessionActivity.kt:329), [Scrcpy.java:212-220](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:212), [Scrcpy.java:826-847](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:826), [VideoDecoder.java:37-40](android-client/app/src/main/java/org/client/scrcpy/decoder/VideoDecoder.java:37). Back calls navigateBackToApp(), which only brings MainActivity forward. The companion comment says Back leaves the stream running behind the runtime list. onStop() only persists the session. The camera-import activity and a locked phone also stop SessionActivity without touching the stream. TextureView keeps its SurfaceTexture until it is detached, so onSurfaceTextureDestroyed (the only pauseRendering() call) does not fire on stop. The reader keeps reading and decoding at full rate. If the decoder is paused (videoDecoder.stop() sets mWorker = null), decodeSample() returns false. …
  - **Fix**: Client (scrcpy, Scrcpy.java): - Add `private volatile boolean videoPaused` and promote waitKeyFrame to a `private volatile boolean` field. - pauseVideo(): set videoPaused = true, stop videoDecoder only, then enqueueCommand(VIDEO_PAUSE). - resumeVideo(): videoDecoder.start(), set updateAvailable = true and waitKeyFrame = true, set videoPaused = false, then enqueueCommand(VIDEO_RESUME). requestNewKeyFrame() as a fallback for old servers. - In loop(), at the top of the VIDEO branch, if videoPaused (or the decoder has no worker), `continue` without decoding or calling requestNewKeyFrame(). Keep streamSettings updated from CONFIG packets so the next configure uses current SPS/PPS. … (Fix as corrected by the verifier.)
  - **Impact**: With video or animation on the runtime screen, about 30 MB of mobile data per minute in the background (about 4 Mbps), bounded by the inactivity close: about 450 MB worst case at the default 15 min, about 1.8 GB at the 60-minute setting. Close to zero when the runtime screen is static. …
  - **Tradeoffs**: Returning to the viewer then costs one IDR round trip (a few hundred ms) before the picture is live again. A server protocol addition is needed, with old servers ignoring the unknown command.
  - **Correctness**: The resume path already asks for a key frame. Audio and microphone behaviour can stay unchanged. Session and attestation state are untouched, and the relay token is not reused. Unit-test the new CmdType values in CommandPacketTest (the client test and the server's org/server/scrcpy/model/CommandPacketTest.java).
  - **Validate**: With a video playing in the runtime, press Back to the runtime list for 60 s. Compare TrafficStats.getUidRxBytes deltas on the phone and encoder CPU on the VM (top or simpleperf in the kept boot-test VM) before and after. …
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-DEEP-6.6 Keep touches ahead of stale moves and microphone frames on the upstream queue**:
  - **Category**: Architectural (Concurrency)
  - **Severity**: Medium
  - **Evidence**: [Scrcpy.java:105-117](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:105), [Scrcpy.java:407-444](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:407), [Scrcpy.java:955-1018](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:955), [PhysicalMicrophoneBridge.java:112-127](android-client/app/src/main/java/org/client/scrcpy/audio/PhysicalMicrophoneBridge.java:112). All upstream traffic shares one single-thread executor with `new ArrayBlockingQueue<>(256)` and AbortPolicy: touch packets (one task and one flush per pointer per MotionEvent, so two TLS records for a two-finger move), key events, key-frame requests, and 20 ms microphone frames (50 per second, each flushed). When the queue is full, enqueueControl() returns false and the touch, including ACTION_UP, is silently dropped. A rejected mic frame throws in FrameSink.send, which stops the bridge.
  - **Fix**: Replace the executor queue with a small ordered outbox owned by one writer thread. Keep socketWriteLock, the expectedOutput check, CommandPacket/ControlPacket framing and TLS unchanged. (a) Outbox: one lock-guarded ArrayDeque<Entry> of control and command entries, and a separate ArrayDeque<byte[]> micFrames capped at about 5 frames (100 ms), which drops the oldest frame on overflow. (b) onTouchEvent builds one Entry per MotionEvent: all pointers' ControlPackets concatenated into one byte[], written with one write and one flush. The server's NewReceiveEvent reads length-framed packets back to back. (c) An ACTION_MOVE entry replaces the deque's tail only when the tail is also a MOVE entry the writer has not taken yet. … (Fix as corrected by the verifier.)
  - **Impact**: Matters only under uplink stalls. These happen mainly while the physical mic is streaming raw PCM, about 0.8 Mbps, on a weak cellular uplink. Then touch-to-frame latency is bounded to about one write instead of growing to seconds, mic latency is capped near 100 ms instead of about 5 s, and lost UP events and stuck pointers are removed. …
  - **Tradeoffs**: Intermediate move samples are skipped under congestion. That is the right trade for interaction, but gesture velocity seen by the runtime is slightly coarser. A little more code in Scrcpy.
  - **Correctness**: Ordering between DOWN, MOVE and UP for each pointer is preserved by draining pending moves before any non-move packet. The packet format is unchanged. Writes keep socketWriteLock and the expectedOutput check, and encryption is unchanged. …
  - **Validate**: Throttle the phone's uplink (Android emulator network shaping, or a shaping access point) to 500 kbps with the mic active. Log the queue size and the age of each touch packet at write time, and check for stuck touches after fast multi-finger gestures.
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: PLAUSIBLE (one adversarial review)

- [ ] **OA-DEEP-6.7 Read audio on its own thread so blocking AudioRecord reads and socket writes don't share the codec callback thread**:
  - **Category**: Architectural (Concurrency)
  - **Severity**: Low
  - **Evidence**: [AudioEncoder.java:71-78](third_party/scrcpy-server/src/main/java/org/server/scrcpy/AudioEncoder.java:71), [AudioEncoder.java:178-191](third_party/scrcpy-server/src/main/java/org/server/scrcpy/AudioEncoder.java:178), [AudioEncoder.java:194-233](third_party/scrcpy-server/src/main/java/org/server/scrcpy/AudioEncoder.java:194), [AudioRecordReader.java:31-33](third_party/scrcpy-server/src/main/java/org/server/scrcpy/audio/AudioRecordReader.java:31), [SynchronizedOutputStream.java:20-22](third_party/scrcpy-server/src/main/java/org/server/scrcpy/SynchronizedOutputStream.java:20). All MediaCodec callbacks run on one HandlerThread (`codec.setCallback(new EncoderCallback(...), new Handler(mediaCodecThread.getLooper()))`). `onInputBufferAvailable` calls `capture.read(buffer, bufferInfo)`, which is a blocking `AudioRecord.read` of 1024 samples, about 21 ms each. `onOutputBufferAvailable` on the same thread calls `outputStream.write(packet.toByteArray())`, which waits on SynchronizedOutputStream's monitor while the video thread pushes a frame into a 64 KiB Unix socket send buffer that blocks when the viewer link is congested. This runs per audio frame, about 47 times a second, for every session with audio.
  - **Fix**: For each codec iteration: create an ArrayBlockingQueue<Integer> inputIndices and an ArrayBlockingQueue<AudioPacket> outQueue (capacity about 8, roughly 170 ms). Callbacks only enqueue. onInputBufferAvailable calls inputIndices.offer(index). onOutputBufferAvailable copies the bytes, builds the AudioPacket, calls releaseOutputBuffer immediately, and offers the packet to outQueue. If outQueue is full and the packet is not CONFIG, it drops the oldest non-CONFIG packet (poll) and logs a counter. After codec.start(), start an "audio-reader" thread that loops while not interrupted: i = inputIndices.take(); buf = codec.getInputBuffer(i); r = capture.read(buf, info); if r <= 0 then end() and break; codec.queueInputBuffer(i, ...). … (Fix as corrected by the verifier.)
  - **Impact**: Audio latency drops by a near-constant ~21 ms, one AudioRecord read period, which is below normal lip-sync thresholds. Capture overruns, and the audible gaps they cause, are avoided during medium-length write stalls of about 100-300 ms on congested links. With sustained congestion audio is lost either way. No CPU change. …
  - **Tradeoffs**: One more thread. Under sustained congestion audio is still dropped, because it cannot be sent, but the drop happens in a controlled place (oldest encoded frame) instead of as a capture overrun.
  - **Correctness**: The wire format and the order of AAC packets are unchanged, since outputs are still written in callback order. The codec lifecycle needs care: queueInputBuffer after stop() throws IllegalStateException, which the reader should treat as the end of the stream (it maps to end(4) today). No unit tests cover AudioEncoder; …
  - **Validate**: Log the AudioRecord overrun count (`dumpsys media.audio_flinger` RecordThread overruns) and the time between consecutive AUDIO packet writes during a throttled session, before and after. …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-DEEP-6.8 Apply the planned Dalvik heap tuning: ReDroid's 6 GiB phone profile leaves per-process heap slack on a 3 GiB runtime**:
  - **Category**: Algorithmic (Memory)
  - **Severity**: Low
  - **Evidence**: [components.md:83](deploy/aosp/components.md:83), [lineage_redroid_x86_64.mk:32-33](deploy/aosp/device/virtroid/lineage_redroid_x86_64.mk:32), [main.go:2980-2989](backend/cmd/virtnoded/main.go:2980). components.md proposes "Dalvik heap settings: Match the runtime's memory limit (3 GiB today) instead of ReDroid's 6 GiB phone profile". No dalvik.vm.* property is set anywhere in device/virtroid, deploy/aosp/patches or virtnoded's container command line (repo-wide grep), so the profile inherited through device/redroid is what runs. The AOSP phone-xhdpi-6144 profile uses heaptargetutilization=0.5 and heapmaxfree=32m, against 0.75 and 8m in the 2048 profile; confirm these values on the build tree. Every Java process in the runtime (system_server, SystemUI, launcher, providers, the agent, user apps) grows its heap with this slack. …
  - **Verifier correction**: 1) The 6 GiB phone profile is inherited from device/redroid, an external project pinned by local_manifests/redroid.xml and not in the repo. Only components.md:83 asserts it, so the build tree has to confirm it. …
  - **Fix**: Experiment first without rebuilding the image. virtnoded already passes container command-line arguments as properties (personaOverrideProps), so append `dalvik.vm.heaptargetutilization=0.75`, `dalvik.vm.heapminfree=512k`, `dalvik.vm.heapmaxfree=8m` and `dalvik.vm.heapstartsize=8m` in a test build. Do NOT change dalvik.vm.heapgrowthlimit or heapsize: they set ActivityManager.getMemoryClass() and getLargeMemoryClass(), which apps can read, and they should stay consistent with the phone models personas claim. Measure; if it helps, bake the values into the image by patching device/redroid's heap inherit (patches/device/redroid) or by overriding there, since duplicate non-optional PRODUCT_VENDOR_PROPERTIES entries fail the build.
  - **Impact**: Unmeasured. Likely tens of MiB less peak resident memory, mostly in system_server, SystemUI and the foreground app, rather than hundreds of MiB. Idle cached apps keep little heap slack resident because of ART's region release and background trim. …
  - **Tradeoffs**: More GC cycles, which cost CPU on 2 vCPUs; measure jank during gestures with vprobe. Keeping growthlimit and heapsize unchanged avoids any change to the device profile apps can read.
  - **Correctness**: No functional change; the heap limits apps see stay the same. The persona and fingerprint model is preserved because the memory-class properties are untouched. Validate with deploy/aleph/test/boot-test.sh (it logs MemAvailable) and an app-launch soak.
  - **Validate**: In a kept boot-test VM, record `dumpsys meminfo` total PSS and per-process Java heap free after boot and after opening 5 apps, `dumpsys activity lmk` or lmkd kill counts over a scripted soak, and GC counts and time (`dumpsys gfxinfo`, ART's `-Xgc` logs or …
  - **Effort**: S · **Confidence**: Likely (measure first) · **Verification**: PLAUSIBLE (one adversarial review)

- [ ] **OA-DEEP-6.9 Compress the microphone upstream instead of sending raw PCM**:
  - **Category**: Architectural (Network)
  - **Severity**: Medium
  - **Evidence**: [PhysicalMicrophoneBridge.java:21-22](android-client/app/src/main/java/org/client/scrcpy/audio/PhysicalMicrophoneBridge.java:21), [PhysicalMicrophoneBridge.java:112-127](android-client/app/src/main/java/org/client/scrcpy/audio/PhysicalMicrophoneBridge.java:112), [Scrcpy.java:917-929](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:917), [MicrophoneInjector.java](third_party/scrcpy-server/src/main/java/org/server/scrcpy/audio/MicrophoneInjector.java). FRAME_BYTES = 1920 (20 ms, 48 kHz mono 16-bit) is sent uncompressed as a MICROPHONE_AUDIO command 50 times a second while a runtime app records. That is 96 kB/s, about 768 kbps plus framing, AES-GCM and TLS overhead.
  - **Fix**: Encode on the phone with MediaCodec: c2.android.opus.encoder on API 29 and later, otherwise AAC-ELD, both low-delay, in 20 ms frames. Add a MICROPHONE_CONFIG command carrying the codec and csd. Decode in MicrophoneInjector with MediaCodec inside the runtime before injection. Keep PCM as a negotiated fallback for old servers.
  - **Impact**: While a runtime app records, mic uplink falls from about 768 kbps (about 5.8 MB per minute, about 346 MB per hour plus TLS/GCM overhead) to about 24-32 kbps with Opus (about 0.2-0.25 MB per minute), a cut of over 95%. With AAC-ELD at 48-64 kbps it is about 92%. When no app is recording nothing changes, because capture is demand-gated. …
  - **Tradeoffs**: Codec delay of about 5-20 ms, small CPU cost on both ends (the VM's 2 vCPUs already carry the video encoder), and a protocol change in both the client and third_party/scrcpy-server.
  - **Correctness**: Still carried inside the viewer encryption, so the security model is unchanged. Note the known 5-8% mic drop issue (no jitter buffer) is separate and still needs its own fix. Extend MicrophoneInjectorTest and CommandPacketTest (server and client) for the new command.
  - **Validate**: TrafficStats.getUidTxBytes on the phone during a 60 s recording in the runtime: about 5.8 MB today, versus about 0.25-0.5 MB with Opus or AAC-ELD.
  - **Effort**: L · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-DEEP-6.10 Resolve the relay target in one control-plane round trip instead of route-then-target**:
  - **Category**: Architectural (Latency)
  - **Severity**: Low
  - **Evidence**: [relay_forward.go:28](backend/cmd/virtnoded/relay_forward.go:28), [main.go:1557](backend/cmd/virtnoded/main.go:1557), [main.go:1566](backend/cmd/virtnoded/main.go:1566), [api.go:3208](backend/internal/httpapi/api.go:3208), [store.go:5715](backend/internal/store/store.go:5715). Every relay connect runs two signed control-plane requests in sequence. handleRelaySession first calls n.fetchRelayRoute (GET /internal/sessions/{id}/relay-route, relay_forward.go:28-56). The handler runs SessionRelayHost plus GetHost and hostPublicEndpoint even when the host is the caller (api.go:3217-3232). Only after that response comes back does the node call fetchRelayTarget (GET .../relay, main.go:2391), which consumes the token (UPDATE ... relay_token_consumed_at = NOW(), store.go:5723). On a runtime VM the route answer is always "you", so the first round trip VM -> VPS -> Postgres -> VM is pure overhead. …
  - **Fix**: 1) Store: change ResolveSessionRelayTarget(ctx, sessionID, relayToken, hostID string) and add `AND r.host_id = $3` to the UPDATE, so a wrong-host call matches no row and leaves the token unconsumed. Update store_test.go:3358 and add a test that a wrong host gets ErrNoRows and the token stays unconsumed (SessionRelayHost still finds it). 2) API: sessionRelayTarget passes node.id. Keep the 403 check. On ErrNoRows return 404 as today (or optionally run SessionRelayHost and return 409 with today's relay-route body). 3) Advertise the capability before any consume. For example, add a field such as "relay_target_host_scoped": true to the heartbeat/registration response (or to /api/v1/meta), and have the node cache it. … (Fix as corrected by the verifier.)
  - **Impact**: Saves one VM-to-VPS round trip, plus one SELECT, one GetHost and a signature check on virtroidd, on every viewer connect to a runtime VM. That is roughly 20-150 ms, depending on the CRN-to-VPS distance, and more if the keep-alive connection has gone idle and needs a fresh TLS handshake. …
  - **Tradeoffs**: Touches store, API and node, and needs a compatibility rollout. The node image is measured and released through the image procedure.
  - **Correctness**: This is stricter than today: a token can only be consumed by its host node, which removes the reason for the pre-check. Token single-use, expiry and node request signing are unchanged. …
  - **Validate**: Log time from upgrade request to 101 in handleRelaySession, and the latency of each control-plane call (the telemetry transport already wraps n.controlPlane). Expect the 101 to arrive one control-plane RTT earlier.
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)

- [ ] **OA-DEEP-6.11 Let the phone pipeline its viewer hello behind the relay upgrade (and stop dropping hijacked buffered bytes)**:
  - **Category**: Architectural (Latency)
  - **Severity**: Low
  - **Evidence**: [main.go:1599](backend/cmd/virtnoded/main.go:1599), [main.go:1639](backend/cmd/virtnoded/main.go:1639), [Scrcpy.java:525](android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java:525), [ViewerEncryption.java:73](android-client/app/src/main/java/org/client/scrcpy/crypto/ViewerEncryption.java:73). Connect is strictly sequential: TCP, TLS, then performRelayHandshake (writes the GET/Upgrade and blocks reading the status line, Scrcpy.java:683-696), then ViewerEncryption.open writes the VRTENC2 hello and waits for the server key and nonce (ViewerEncryption.java:73-76), then sends the proof and waits for the runtime proof (79-81). The hello depends on nothing from the upgrade response. The server cannot accept pipelined bytes today: after Hijack, handleRelaySession copies from clientConn (main.go:1639) and never from rw.Reader, so anything the phone sent after its request headers would be silently lost. …
  - **Fix**: Server first, in an image release. In handleRelaySession (backend/cmd/virtnoded/main.go:1639), copy client to runtime from io.LimitReader(rw.Reader, maxRelayBytesPerDirection) instead of clientConn. Add a test that sends the upgrade request and a payload in one write and checks the payload reaches the viewer upstream. In the same or a later image, set viewerProtocol = 3 (main.go:109); the wire format stays V2, and 3 means the node accepts a pipelined hello. viewercrypt and virtroidd need no changes. … (Fix as corrected by the verifier.)
  - **Impact**: This saves one phone-to-node round trip per viewer connect on the direct node path, roughly 50-250 ms on mobile. The connect handshake goes from TCP + TLS + upgrade + hello + proof (about 5 RTTs) to 4. It barely matters for a cold first session start, which takes about a minute. It is worth having on reconnects. …
  - **Tradeoffs**: A protocol-order change that needs capability gating and an image release before the client change. On a rejected upgrade the client's ephemeral public key has been sent for nothing, which is harmless.
  - **Correctness**: The hello is an ephemeral ECDH public key that carries no secret. Proof, transcript and key derivation are unchanged, so the security model holds. If the upgrade fails, the server never forwards the buffered bytes. …
  - **Validate**: Time from socket connect to first stream header in Scrcpy.startConnection (debugLog phases), before and after, on a direct node path. The gain should equal the RelayLatencyProbe RTT.
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: CONFIRMED (one adversarial review)


### 7. Android client app

- [ ] **OA-DEEP-7.1 Extract the runtime start/wait helpers copied across three activities**:
  - **Category**: Architectural (Dead code / Reuse)
  - **Severity**: Low
  - **Evidence**: [MainActivity.kt:884](android-client/app/src/main/java/io/virtroid/client/MainActivity.kt:884), [MainActivity.kt:893](android-client/app/src/main/java/io/virtroid/client/MainActivity.kt:893), [MainActivity.kt:949](android-client/app/src/main/java/io/virtroid/client/MainActivity.kt:949), [MainActivity.kt:1373](android-client/app/src/main/java/io/virtroid/client/MainActivity.kt:1373), [ControlsActivity.kt:505](android-client/app/src/main/java/io/virtroid/client/ControlsActivity.kt:505), [ControlsActivity.kt:514](android-client/app/src/main/java/io/virtroid/client/ControlsActivity.kt:514) (+4 more). `diff` confirms these are byte-identical. terminalRuntimeStartReason in MainActivity:893-916 and ControlsActivity:514-537. requireBlobAccessKey in MainActivity:949-965, ControlsActivity:757-773 and NewRuntimeActivity:311. sanitizeRuntimeProgressMessage/runtimeProgressEvents in MainActivity:1365-1388 and NewRuntimeActivity:399-422; sanitize also compiles 3 Regex per call, once per log line per poll. The backoff runtimeWaitDelayMs/provisionWaitDelayMs (1 s/2 s/5 s) appears 3 times, and waitForRuntimeReady is implemented twice.
  - **Verifier correction**: Not all of it is byte-identical. terminalRuntimeStartReason, runtimeWaitDelayMs/provisionWaitDelayMs and sanitize/runtimeProgressEvents are identical. …
  - **Fix**: Add internal RuntimeStartFlow.kt containing: - runtimeWaitDelayMs(elapsedMs: Long): Long, with the 1 s / 2 s / 5 s schedule as a pure function. - terminalRuntimeStartReason(context: Context, state: RuntimeState): String? - sanitizeRuntimeProgressMessage(message: String): String?, using three private top-level precompiled Regex vals. - Context.runtimeProgressEvents(messages, fallback). - suspend fun AppCompatActivity.requireBlobAccessKey(identityPasswordStore, identityKeyManager, baseUrl, accountId, deviceId). - suspend fun pollRuntimeUntilConnectable(runtimeId, maxMs, context, fetch: suspend () -> RuntimeState, onState: suspend (RuntimeState) -> Unit, clock = System::currentTimeMillis, sleep = ::delay). Wire the activities as follows. … (Fix as corrected by the verifier.)
  - **Impact**: Maintainability only. It removes about 100-130 duplicated lines and puts the polling policy and sanitizing in one place. Runtime CPU, latency and cost do not change measurably: Regex compilation is microseconds per 1-5 s poll, a handful of times per session start.
  - **Tradeoffs**: An M-sized refactor across UI code paths, so it needs manual testing of start, restart (Controls) and create (NewRuntime).
  - **Correctness**: The extracted functions are pure or take the same inputs; behaviour is preserved by moving the code unchanged. Add unit tests (RuntimeHostProvisioningTest shows the pattern for injectable clock/sleep).
  - **Validate**: diff the function bodies (done: identical); after the refactor, the unit tests plus a manual start/restart/create on a debug build.
  - **Effort**: M · **Confidence**: Confirmed · **Verification**: CONFIRMED (one adversarial review)
  - **Classification**: Reuse Opportunity · **Removal safety**: Likely Safe · **Reuse scope**: module-wide


### 8. Infrastructure and CI

- [ ] **OA-DEEP-8.1 Take the runtime image's docker load off the cold-start critical path**:
  - **Category**: Infrastructure (Latency)
  - **Severity**: Medium
  - **Evidence**: [vm-init.sh:79-85](deploy/aleph/nix/vm-init.sh:79), [vm-init.sh:154-171](deploy/aleph/nix/vm-init.sh:154), [vm-init.sh:186-188](deploy/aleph/nix/vm-init.sh:186), [rootfs.nix:129](deploy/aleph/nix/rootfs.nix:129), [main.go:2558-2600](backend/cmd/virtnoded/main.go:2558), [main.go:2063-2098](backend/cmd/virtnoded/main.go:2063) (+6 more). Every VM boot runs these steps one after another: wait up to 60 s for a non-tentative global IPv6 address (vm-init.sh:79-85), load the firewall and Tor, start dockerd and poll `docker info` every second (154-161), then `docker load -i /usr/share/virtroid/runtime-image.tar` (170). The tar is the whole Android image stored uncompressed in the EROFS root (rootfs.nix:129). Per boot-test.sh:628-631 the LineageOS image takes about 4 GiB once Docker has stored and unpacked it. virtnoded starts only after the load finishes (186). …
  - **Verifier correction**: The code and the call order are as described. Corrections: - docker-compose.yml:69 defaults PROVISIONER_RETIRE_AFTER to 2h. The 30m retire window comes from the production .env, not the compose file. PROVISIONER_WARM_SPARES=0 at :65 is correct. …
  - **Fix**: Measure first: time the `docker load` on a real Aleph VM, for example with a `time` prefix through BOOT_TEST_SED or a log line in vm-init. If it is more than ~15 s, do the following. 1) In vm-init.sh, load the firewall and start Tor before the IPv6 wait, then start dockerd. Once `docker info` answers, start `( docker load -i ... >/dev/null && docker image inspect "$NODE_RUNTIME_IMAGE" >/dev/null && touch /run/virtroid-runtime-image.ready ) || { touch /run/virtroid-runtime-image.failed; kill -TERM $$; } &`. The mismatch or failure takes init down. Keep `wait -n "$node_pid" "$dockerd_pid"` unchanged, and do not add the loader's PID to it. 2) In virtnoded, add NODE_RUNTIME_IMAGE_READY_FILE. … (Fix as corrected by the verifier.)
  - **Impact**: About 3-8 s off a measured 108 s cold start (roughly 3-7%), and only on the first session after a VM is created. Close to zero for a brand-new account with no Sia snapshot, and less wherever the restore and the load contend for the dm-crypt disk. Warm sessions see no change. It is a smaller lever than the provisioner poll (17 s) or the Aleph create-to-attest step (44 s).
  - **Tradeoffs**: Makes boot concurrent (a background job plus a gate in virtnoded), so the gate needs a test. The node may heartbeat before it can start a runtime, so a start requested in that window waits in ensureImage instead of failing. …
  - **Correctness**: The security model is unchanged. The image still comes only from the measured root, vm-init still checks it against NODE_RUNTIME_IMAGE, and a failed load still powers the VM off. No container can be created before the ready file exists, because ensureImage is the only path to createContainer (main.go:1918 and 2096). …
  - **Validate**: Run the boot test with BOOT_TEST_SED='s|^docker load -i|time docker load -i|' to print the load's wall time on the console. Then compare provisioner-recorded time from VM create to runtime online for a runtime with a real Sia snapshot, before and after.
  - **Effort**: M · **Confidence**: Likely (measure first) · **Verification**: PLAUSIBLE (three-lens adversarial review)
  - **Merged**: also found as "Shorten the cold VM boot path: docker load and the per-boot AMD KDS fetch run serially before the first heartbeat"

## Validation Plan

Every task above has its own **Validate** line. The tasks below are the shared benchmarks and checks behind them. Record a baseline before changing an area.

### 1. Control-plane database
- [ ] **OA-VAL-1.1 Baseline query cost**: enable `pg_stat_statements` on the control-plane Postgres and capture calls, total time and mean time per statement over 24 h. Do it before and after OA-QUICK-1.x and OA-DEEP-1.x.
- [ ] **OA-VAL-1.2 Plans**: `EXPLAIN (ANALYZE, BUFFERS)` the reaper, retention, nonce and operator-overview queries on a production-sized copy (restore a nightly backup). Expect Seq Scan to become Index Scan where an index is added.
- [ ] **OA-VAL-1.3 Table growth**: track `pg_total_relation_size` and `n_live_tup` for `sessions`, `runtime_logs`, `security_events`, `runtime_notification_deliveries`, the nonce tables, `runtime_start_events` and `provisioned_vms` weekly. Also track backup size and duration.
- [ ] **OA-VAL-1.4 Correctness**: `go test -p 1 -count=1 ./internal/store/...` with `VIRTROID_TEST_DATABASE_URL`, covering `store_test.go`, `postgres_integration_test.go`, `billing_integration_test.go` and `provisioning_integration_test.go`. Add a test per new retention rule that a live row is never pruned.

### 2. Control-plane API, loops and console
- [ ] **OA-VAL-2.1 Request latency**: run `go test -bench` around the signed-request path (nonce insert) and `GET .../state`. In production, compare HAProxy `Tt`/`Tr` timings per route before and after.
- [ ] **OA-VAL-2.2 Timeouts**: send a sealed import and an F-Droid-heavy start that take more than 30 s through HAProxy. Confirm they complete after OA-QUICK-2.1 and fail before it.
- [ ] **OA-VAL-2.3 Notifications**: an integration test with a never-acked delivery followed by new ones (OA-DEEP-2.1). Measure DB queries per idle stream per minute (OA-QUICK-2.11).
- [ ] **OA-VAL-2.4 Console**: Lighthouse or DevTools transfer size for `/operator/` and the demo page before and after compression, ETag and re-encoding. A second load should be all 304s.
- [ ] **OA-VAL-2.5 Correctness**: run `api_test.go`, `provisioner_test.go`, `demoapi/api_test.go`, `fdroid_test.go` and `go test -race ./...`.

### 3. Provisioner, payments and VM cost
- [ ] **OA-VAL-3.1 VM-hours**: per day, Aleph VM-hours billed against VM-hours with a reporting node. A VM whose heartbeat is older than the silence threshold should be gone within one reconcile after OA-DEEP-3.1.
- [ ] **OA-VAL-3.2 Provisioning timeline**: log per-VM timestamps (requested, created, address known, unlocked, ready, first heartbeat). Compare p50 and p95 with one VM, and with two VMs where one CLI call is slow (OA-QUICK-3.4, OA-DEEP-3.3).
- [ ] **OA-VAL-3.3 External API volume**: count Aleph CLI runs and TronGrid requests per hour from the services' logs, before and after OA-QUICK-3.1 and 3.5-3.8 and OA-DEEP-3.2.
- [ ] **OA-VAL-3.4 Correctness**: run `reconcile_test.go`, `treasury_test.go` and `payments_test.go`. Add a deposit-crediting test to show no deposit is missed when the scan window or cadence changes.

### 4. Runtime node and session start
- [ ] **OA-VAL-4.1 Start timeline**: instrument one Start Session end to end: phone tap, start API, VM ready, runtime online, viewer prepared, first frame. Run 10 warm-VM starts and 5 cold starts per build, and report p50 and p95 per step.
- [ ] **OA-VAL-4.2 Node behaviour**: in a kept boot-test VM (`deploy/aleph/test/boot-test.sh` with `KEEP=1`), wedge adbd (`kill -STOP`) and confirm reconcile keeps running (OA-QUICK-4.1). Count status posts per minute (OA-QUICK-4.6).
- [ ] **OA-VAL-4.3 Correctness**: run `main_test.go`, `runtime_container_test.go`, `gnss_test.go`, `gnss_sky_test.go` and `persona_test.go`, plus a full boot test per image build.

### 5. Snapshots and Sia storage
- [ ] **OA-VAL-5.1 Throughput**: time save and restore for 64 MiB, 1 GiB and 4 GiB snapshots on a 2-vCPU VM against mainnet indexd. Baseline is 4.8 MiB/s save and 18.3 MiB/s restore. Record peak RSS, tmpfs use and data-disk bytes written (`/proc/<pid>/io`).
- [ ] **OA-VAL-5.2 Size and cost**: snapshot bytes before and after the exclusions (OA-QUICK-5.6, OA-DEEP-5.3), and Sia bytes stored per account.
- [ ] **OA-VAL-5.3 Correctness**: run `blobstore_test.go` and `blobstore_sia_test.go`. Add a round-trip test that hashes every restored file and its owner and mode against the source tree. Add a tampered-chunk test proving that streaming restore never writes unverified bytes (OA-DEEP-5.2).

### 6. Viewer and streaming
- [ ] **OA-VAL-6.1 Touch-to-frame**: run the vprobe harness at production max_size 1600 (decoded-stream first-change method). Use the settled medians for drawer, back and shade from the build-28 baseline: 155, 280 and 394 ms arrival.
- [ ] **OA-VAL-6.2 Phone side**: Perfetto trace of the viewer, from decoder input to output to display frame, with TextureView and with SurfaceView (OA-DEEP-6.4) and with low-latency decoding on and off (OA-QUICK-6.1). Run `dumpsys gfxinfo` and measure audio latency (OA-QUICK-6.3).
- [ ] **OA-VAL-6.3 Encoder**: in the runtime, use simpleperf on `media.swcodec` plus delivered bitrate and IDR spacing (ffprobe) at declared 60 vs 30 fps (OA-DEEP-6.1).
- [ ] **OA-VAL-6.4 Mic**: run the MicRec harness and count dropped 20 ms gaps before and after the jitter buffer (OA-DEEP-6.3).
- [ ] **OA-VAL-6.5 Rotation**: rotate the runtime display mid-stream and confirm video resumes within 1 s (OA-DEEP-6.2).
- [ ] **OA-VAL-6.6 Correctness**: run `viewercrypt/main_test.go` and the Android unit tests under `android-client/app/src/test`. Add a ViewerEncryption round-trip test with a reused Cipher (OA-QUICK-6.18).

### 7. Android client app
- [ ] **OA-VAL-7.1 Main thread**: turn on StrictMode in a debug build. Profile unlock, session import and log-heavy paths with the Android Studio profiler. There should be no PBKDF2, file or Keystore work on the main thread.
- [ ] **OA-VAL-7.2 Network and battery**: count signed requests per minute during a start and while backgrounded, before and after OA-QUICK-7.4, 7.5 and 7.6. Check notification stream reconnects after network loss (OA-QUICK-7.3).
- [ ] **OA-VAL-7.3 Size**: release APK size before and after OA-QUICK-7.14 (`apkanalyzer`).
- [ ] **OA-VAL-7.4 Correctness**: run `./gradlew :app:testDebugUnitTest :app:lintDebug`, then a manual pass over unlock, recovery, start, viewer, import and wallet on a test build.

### 8. Infrastructure and CI
- [ ] **OA-VAL-8.1 VM boot**: in a boot test, time from VM start to the first heartbeat, with `docker load` and data-disk setup each timed separately (OA-DEEP-8.1, OA-QUICK-8.3, OA-QUICK-8.4).
- [ ] **OA-VAL-8.2 VPS**: track `df` of the release and image directories over five releases (OA-QUICK-8.1), `docker stats` memory per container over a week (OA-QUICK-8.2), and Suricata healthcheck CPU (OA-QUICK-8.7).
- [ ] **OA-VAL-8.3 CI**: wall-clock per job over 10 runs before and after OA-QUICK-8.5 and OA-QUICK-8.6.

## Proposed Code Changes

These are unified diffs against c395011, one per quick win that has one. Each passes `git apply --check`. Apply one with `git apply`, then run that area's tests.

#### OA-QUICK-1.3 - Answer GetRuntimeState with one query, as ListRuntimeStates already does

```diff
--- a/backend/internal/store/store.go
+++ b/backend/internal/store/store.go
@@ -1736,52 +1736,36 @@ func (s *Store) GetRuntimeState(ctx context.Context, accountID, deviceID, runtimeID string) (RuntimeState, error) {
 	}
 
 	var runtime Runtime
-	err := s.db.QueryRowContext(ctx,
-		fmt.Sprintf(`SELECT %s FROM runtimes
-			 WHERE account_id = $1 AND id = $2 AND deleted_at IS NULL`, runtimeColumns),
-		accountID,
-		runtimeID,
-	).Scan(scanRuntimeDest(&runtime)...)
-	if err != nil {
-		if errors.Is(err, sql.ErrNoRows) {
-			return RuntimeState{}, ErrRuntimeNotFound
-		}
-		return RuntimeState{}, err
-	}
-
 	var currentDeviceSessionID sql.NullString
-	err = s.db.QueryRowContext(ctx,
-		`SELECT id
-		   FROM sessions
-		  WHERE runtime_id = $1
-		    AND device_id = $2
-		    AND status IN ('pending', 'active')
-		    AND expires_at > NOW()
-		  ORDER BY updated_at DESC
-		  LIMIT 1`,
-		runtimeID,
-		deviceID,
-	).Scan(&currentDeviceSessionID)
-	if err != nil && !errors.Is(err, sql.ErrNoRows) {
-		return RuntimeState{}, err
-	}
-
 	var hasActiveSession bool
 	var idleStopAt sql.NullTime
-	if err := s.db.QueryRowContext(ctx,
-		`SELECT EXISTS (
-		     SELECT 1
-		       FROM sessions
-		      WHERE runtime_id = r.id
-		        AND status IN ('pending', 'active')
-		        AND expires_at > NOW()
-		 ), `+idleStopAtSQL+`
-		   FROM runtimes AS r
-		  WHERE r.id = $1`,
-		runtimeID,
-	).Scan(&hasActiveSession, &idleStopAt); err != nil {
-		return RuntimeState{}, err
-	}
+	dest := scanRuntimeDest(&runtime)
+	dest = append(dest, &currentDeviceSessionID, &hasActiveSession, &idleStopAt)
+	err := s.db.QueryRowContext(ctx,
+		fmt.Sprintf(`SELECT %s,
+		           (SELECT s.id FROM sessions AS s
+		             WHERE s.runtime_id = r.id AND s.device_id = $3
+		               AND s.status IN ('pending', 'active') AND s.expires_at > NOW()
+		             ORDER BY s.updated_at DESC LIMIT 1) AS current_device_session_id,
+		           EXISTS (SELECT 1 FROM sessions AS live
+		             WHERE live.runtime_id = r.id AND live.status IN ('pending', 'active')
+		               AND live.expires_at > NOW()) AS has_active_session,
+		           `+idleStopAtSQL+` AS idle_stop_at
+		      FROM runtimes AS r
+		     WHERE r.account_id = $1 AND r.id = $2 AND r.deleted_at IS NULL`, runtimeColumnsWithAlias("r")),
+		accountID,
+		runtimeID,
+		deviceID,
+	).Scan(dest...)
+	if err != nil {
+		if errors.Is(err, sql.ErrNoRows) {
+			return RuntimeState{}, ErrRuntimeNotFound
+		}
+		return RuntimeState{}, err
+	}
 
 	state := buildRuntimeState(runtime, hasActiveSession, currentDeviceSessionID, idleStopAt)
 	return state, nil
```

#### OA-QUICK-1.4 - Remove duplicate balance and trial-seconds queries from the entitlement summary

```diff
--- a/backend/internal/store/store.go
+++ b/backend/internal/store/store.go
@@ -3027,10 +3027,11 @@ func (s *Store) GetAccountEntitlementSummary(ctx context.Context, accountID string) (AccountEntitlementSummary, error) {
 	}
 
 	var entitlement AccountEntitlement
+	var trialSecondsUsed int64
 	err := s.db.QueryRowContext(ctx,
 		`SELECT account_id, source, status, runtime_limit, active_runtime_limit,
 		        runtime_starts_per_day, storage_bytes_limit, trial_runtime_seconds,
-		        expires_at, created_at, updated_at
+		        expires_at, created_at, updated_at, trial_runtime_seconds_used
 		 FROM account_entitlements
 		 WHERE account_id = $1`,
 		accountID,
@@ -3046,6 +3047,7 @@ func (s *Store) GetAccountEntitlementSummary(ctx context.Context, accountID string) (AccountEntitlementSummary, error) {
 		&entitlement.ExpiresAt,
 		&entitlement.CreatedAt,
 		&entitlement.UpdatedAt,
+		&trialSecondsUsed,
 	)
 	if err != nil {
 		if errors.Is(err, sql.ErrNoRows) {
@@ -3087,10 +3089,6 @@ func (s *Store) GetAccountEntitlementSummary(ctx context.Context, accountID string) (AccountEntitlementSummary, error) {
 	).Scan(&summary.RuntimeStartsUsedToday); err != nil {
 		return AccountEntitlementSummary{}, err
 	}
-	trialSecondsUsed, err := trialRuntimeSecondsUsed(ctx, s.db, accountID)
-	if err != nil {
-		return AccountEntitlementSummary{}, err
-	}
 	summary.TrialRuntimeSecondsUsed = trialSecondsUsed
 	summary.TrialRuntimeSecondsRemaining = remainingInt64(int64(summary.TrialRuntimeSeconds), trialSecondsUsed)
 	storageBytesUsed, err := accountStorageBytesUsed(ctx, s.db, accountID)
@@ -3130,7 +3128,7 @@ func (s *Store) GetAccountEntitlementSummary(ctx context.Context, accountID string) (AccountEntitlementSummary, error) {
 		if s.pricing.Enabled() {
 			minimum := s.pricing.MinimumStartMicro()
 			summary.MinimumStartBalanceMicro = &minimum
-			if paidBalanceCheck(ctx, s.db, s.pricing, accountID, entitlement.Source, minimum) != nil {
+			if balance < minimum || balance <= 0 {
 				summary.blockStart(RuntimeBalanceInsufficientCode, ErrRuntimeBalance.Error())
 			}
 		}
```

#### OA-QUICK-1.6 - Keep pooled connections idle instead of closing all but 4

```diff
--- a/backend/internal/store/store.go
+++ b/backend/internal/store/store.go
@@ -881,8 +881,9 @@ func New(ctx context.Context, databaseURL string) (*Store, error) {
 	}
 
 	db.SetConnMaxLifetime(30 * time.Minute)
-	db.SetMaxIdleConns(4)
+	db.SetMaxIdleConns(12)
 	db.SetMaxOpenConns(12)
+	db.SetConnMaxIdleTime(5 * time.Minute)
 
 	if err := db.PingContext(ctx); err != nil {
 		return nil, err
```

#### OA-QUICK-1.9 - Look up deleted VMs by primary key in the per-minute reconcile instead of hashing all of them

```diff
--- a/backend/internal/store/provisioning.go
+++ b/backend/internal/store/provisioning.go
@@ -595,4 +595,8 @@
 		      WHERE deleted_at IS NULL
-		        AND (host_id IN (SELECT id FROM provisioned_vms WHERE state = 'deleted')
-		             OR blob_host_id IN (SELECT id FROM provisioned_vms WHERE state = 'deleted'))
+		        AND (host_id IS NOT NULL OR blob_host_id IS NOT NULL)
+		        -- Primary-key probes per live runtime, not a hash of every VM ever deleted.
+		        AND EXISTS (
+		            SELECT 1 FROM provisioned_vms v
+		             WHERE v.state = 'deleted' AND (v.id = runtimes.host_id OR v.id = runtimes.blob_host_id)
+		        )
 		 )
```

#### OA-QUICK-1.11 - Remove the unused Store.HostPublicKey

```diff
--- a/backend/internal/store/store.go
+++ b/backend/internal/store/store.go
@@ -4576,24 +4576,4 @@
 	return host, err
 }
 
-func (s *Store) HostPublicKey(ctx context.Context, hostID string) (string, error) {
-	hostID = strings.TrimSpace(hostID)
-	if hostID == "" {
-		return "", ErrHostNotFound
-	}
-
-	var publicKey string
-	err := s.db.QueryRowContext(ctx,
-		`SELECT public_key FROM hosts WHERE id = $1`,
-		hostID,
-	).Scan(&publicKey)
-	if err != nil {
-		if errors.Is(err, sql.ErrNoRows) {
-			return "", ErrHostNotFound
-		}
-		return "", err
-	}
-	return strings.TrimSpace(publicKey), nil
-}
-
 // ApproveOperator explicitly approves a new operator or reactivates a revoked
```

#### OA-QUICK-2.5 - Refresh the operator overview on a visibility-aware timer; today it is fetched once and labelled "Live"

```diff
--- a/operator-console/src/App.tsx
+++ b/operator-console/src/App.tsx
@@ -78,6 +78,8 @@ const systemNavigation = [
   { label: "Reports", icon: FileClock },
 ];
 
+const OVERVIEW_REFRESH_MS = 30_000;
+
 function VirtroidMark() {
   const logoId = `virtroid-${useId().replace(/:/g, "")}`;
 
@@ -733,7 +735,7 @@ function CommandCentre({
           <p>{overview.subline}</p>
           <div className="hero-meta">
             <span><StatusDot status={overviewStatus} /> {overview.fleet.ready}/{overview.fleet.total} nodes ready</span>
-            <span><Clock3 size={14} /> Updated just now</span>
+            <span><Clock3 size={14} /> Updated {new Date(overview.generatedAt).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" })}</span>
             <span className="preview-pill">{source === "preview-fixture" ? "Preview dataset" : "Operator API"}</span>
           </div>
         </div>
@@ -1503,6 +1505,40 @@ function App() {
     return () => controller.abort();
   }, []);
 
+  useEffect(() => {
+    if (!authenticated || !isLiveOperatorMode()) return;
+    let stopped = false;
+    let controller: AbortController | null = null;
+    let timer = 0;
+    const schedule = () => {
+      if (!stopped) timer = window.setTimeout(refresh, OVERVIEW_REFRESH_MS);
+    };
+    const refresh = async () => {
+      if (document.visibilityState !== "visible") return schedule();
+      controller = new AbortController();
+      try {
+        setResult(await getOverview(controller.signal));
+      } catch (reason) {
+        if (reason instanceof OperatorApiError && reason.status === 401) {
+          stopped = true;
+          setResult(null);
+          setAuthenticated(false);
+          return;
+        }
+        // Keep showing the last snapshot through a transient failure.
+      }
+      schedule();
+    };
+    schedule();
+    return () => {
+      stopped = true;
+      window.clearTimeout(timer);
+      controller?.abort();
+    };
+  }, [authenticated]);
+
   useEffect(() => {
     const media = window.matchMedia("(max-width: 760px)");
     const update = () => setCompact(media.matches);
```

#### OA-QUICK-2.6 - Compress the console's JS and CSS at the edge (276 KB JS and 55 KB CSS go out uncompressed)

```diff
--- a/deploy/vps/haproxy.cfg
+++ b/deploy/vps/haproxy.cfg
@@ -51,2 +51,5 @@
 backend virtroidd_api
+    # Static text only: never JSON or HTML, which can carry session data.
+    compression algo gzip
+    compression type text/css text/javascript application/javascript
     server virtroidd virtroidd:8080 check
```

#### OA-QUICK-2.7 - Give the metering and provisioning loops a per-iteration deadline

```diff
--- a/backend/cmd/virtroidd/main.go
+++ b/backend/cmd/virtroidd/main.go
@@ -198,6 +198,8 @@ func usageLoop(ctx context.Context, pg *store.Store) {
 	meter := func() {
 		runBackgroundIteration("usage metering", func() {
-			result, err := pg.MeterUsage(ctx)
+			meterCtx, cancel := context.WithTimeout(ctx, 50*time.Second)
+			defer cancel()
+			result, err := pg.MeterUsage(meterCtx)
 			if err != nil {
 				log.Printf("usage metering failed: %v", err)
 				return
@@ -239,6 +241,8 @@ func provisioningLoop(ctx context.Context, pg *store.Store, cfg config.ServerConfig) {
 	reconcile := func() {
 		runBackgroundIteration("provisioning", func() {
-			summary, err := pg.ReconcileProvisionedVMs(ctx, policy)
+			reconcileCtx, cancel := context.WithTimeout(ctx, 50*time.Second)
+			defer cancel()
+			summary, err := pg.ReconcileProvisionedVMs(reconcileCtx, policy)
 			if err != nil {
 				log.Printf("provisioning reconcile failed: %v", err)
 				return
```

#### OA-QUICK-2.8 - Skip unchanged rows (and batch) in the F-Droid catalog upsert

```diff
--- a/backend/internal/store/store.go
+++ b/backend/internal/store/store.go
@@ -2899,7 +2899,16 @@ func (s *Store) UpsertAppCatalogEntries(ctx context.Context, entries []AppCatalogEntry) (int, error) {
 			     enabled = TRUE,
 			     catalog_updated_at = EXCLUDED.catalog_updated_at,
 			     updated_at = NOW()
-			 WHERE EXCLUDED.version_code >= app_catalog.version_code`,
+			 WHERE EXCLUDED.version_code >= app_catalog.version_code
+			   AND (app_catalog.source, app_catalog.display_name, app_catalog.summary, app_catalog.icon_url,
+			        app_catalog.version_name, app_catalog.version_code, app_catalog.apk_url, app_catalog.apk_sha256,
+			        app_catalog.apk_size_bytes, app_catalog.min_sdk, app_catalog.native_code, app_catalog.license,
+			        app_catalog.categories_json, app_catalog.anti_features_json, app_catalog.recommended, app_catalog.enabled)
+			       IS DISTINCT FROM
+			       (EXCLUDED.source, EXCLUDED.display_name, EXCLUDED.summary, EXCLUDED.icon_url,
+			        EXCLUDED.version_name, EXCLUDED.version_code, EXCLUDED.apk_url, EXCLUDED.apk_sha256,
+			        EXCLUDED.apk_size_bytes, EXCLUDED.min_sdk, EXCLUDED.native_code, EXCLUDED.license,
+			        EXCLUDED.categories_json, EXCLUDED.anti_features_json, EXCLUDED.recommended, EXCLUDED.enabled)`,
 			packageName,
 			source,
 			displayName,
```

#### OA-QUICK-2.11 - Wait for a wake instead of re-querying the delivery queue on every 15 s notification-stream keepalive

```diff
--- a/backend/internal/httpapi/notifications.go
+++ b/backend/internal/httpapi/notifications.go
@@ -32,6 +32,9 @@ const (
 	notificationDeliveryTTL              = 7 * 24 * time.Hour
 	notificationStreamHeartbeat          = 15 * time.Second
 	notificationStreamBatchSize          = 20
+	// notificationStreamRecheckBeats re-reads the queue every 20 keepalives
+	// (5 min) as a safety net; enqueues and acks in this process wake it.
+	notificationStreamRecheckBeats = 20
 )
@@ -216,15 +219,23 @@ func (a *API) streamMyNotifications(w http.ResponseWriter, r *http.Request) {
 		}
 		flusher.Flush()
 
-		select {
-		case <-r.Context().Done():
-			return
-		case <-wake:
-		case <-ticker.C:
-			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
-				return
-			}
-			flusher.Flush()
-		}
+	wait:
+		for beats := 0; ; {
+			select {
+			case <-r.Context().Done():
+				return
+			case <-wake:
+				break wait
+			case <-ticker.C:
+				if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
+					return
+				}
+				flusher.Flush()
+				if beats++; beats >= notificationStreamRecheckBeats {
+					break wait
+				}
+			}
+		}
 	}
 }
```

#### OA-QUICK-2.13 - Bound the process-wide cache of pinned-node HTTP clients

```diff
--- a/backend/internal/httpapi/node_endpoint.go
+++ b/backend/internal/httpapi/node_endpoint.go
@@ -60,11 +60,26 @@ func (a *API) hostPublicEndpoint(ctx context.Context, host store.Host) (string, string, error) {
 	return validateNodePublicEndpoint(host.PublicAddr, host.TLSSPKISHA256, allowedRemote)
 }
 
-var pinnedNodeClients sync.Map // pin -> *http.Client
+// Clients for nodes reached by pinned TLS key. Most pins belong to VMs that
+// have since been retired, so the cache is capped and dropped when full.
+const maxPinnedNodeClients = 256
+
+var (
+	pinnedNodeClientsMu sync.Mutex
+	pinnedNodeClients   = map[string]*http.Client{}
+)
 
 func (a *API) pinnedNodeClient(pin string) *http.Client {
-	if client, ok := pinnedNodeClients.Load(pin); ok {
-		return client.(*http.Client)
+	pinnedNodeClientsMu.Lock()
+	defer pinnedNodeClientsMu.Unlock()
+	if client, ok := pinnedNodeClients[pin]; ok {
+		return client
+	}
+	if len(pinnedNodeClients) >= maxPinnedNodeClients {
+		for old, client := range pinnedNodeClients {
+			client.CloseIdleConnections()
+			delete(pinnedNodeClients, old)
+		}
 	}
 	client := &http.Client{
@@ -83,6 +98,6 @@ func (a *API) pinnedNodeClient(pin string) *http.Client {
 			},
 		},
 	}
-	actual, _ := pinnedNodeClients.LoadOrStore(pin, client)
-	return actual.(*http.Client)
+	pinnedNodeClients[pin] = client
+	return client
 }
```

#### OA-QUICK-2.15 - Remove the package max() that shadows the builtin and the unreachable 413 branch in forwardSealedRuntimeImport

```diff
--- a/backend/internal/httpapi/api.go
+++ b/backend/internal/httpapi/api.go
@@ -2184,11 +2184,6 @@ func (a *API) forwardSealedRuntimeImport(w http.ResponseWriter, r *http.Request, actor runtimeActor, runtimeID, kind, route string, maxBytes int64) {
 	body, err := io.ReadAll(r.Body)
 	if err != nil {
-		var maxBytesErr *http.MaxBytesError
-		if errors.As(err, &maxBytesErr) {
-			writeAPIError(w, http.StatusRequestEntityTooLarge, kind+"_too_large", "sealed "+kind+" is too large")
-			return
-		}
 		writeAPIError(w, http.StatusBadRequest, kind+"_read_failed", "could not read sealed "+kind)
 		return
 	}
@@ -3054,5 +3049,10 @@ func (a *API) requireRuntimeCapabilityRequest(w http.ResponseWriter, r *http.Request, runtimeID string) (runtimeActor, bool) {
 	body, err := io.ReadAll(r.Body)
 	if err != nil {
+		var maxBytesErr *http.MaxBytesError
+		if errors.As(err, &maxBytesErr) {
+			writeAPIError(w, http.StatusRequestEntityTooLarge, "request_body_too_large", "request body is too large")
+			return runtimeActor{}, false
+		}
 		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "read request body"})
 		return runtimeActor{}, false
 	}
@@ -3994,9 +3994,2 @@ func trimForStorage(value string, maxRunes int) string {
 	return string(runes[:maxRunes])
 }
-
-func max(a, b int) int {
-	if a > b {
-		return a
-	}
-	return b
-}
```

#### OA-QUICK-3.3 - Don't create an account's VM for a start the entitlement check will reject

```diff
--- a/backend/internal/store/store.go
+++ b/backend/internal/store/store.go
@@ func (s *Store) StartRuntimeOnHost(ctx context.Context, accountID, runtimeID, hostID string, freshIdentity bool) (Runtime, error) {
 	return s.startRuntime(ctx, accountID, runtimeID, strings.TrimSpace(hostID), freshIdentity)
 }
 
+// CheckRuntimeStartEntitlement reports, without changing anything, whether a
+// start of this runtime would be refused for entitlement, quota, trial or
+// balance. It mirrors startRuntime: an already-running or cleanup-pending
+// runtime is left to startRuntime. startRuntime stays authoritative.
+func (s *Store) CheckRuntimeStartEntitlement(ctx context.Context, accountID, runtimeID string) error {
+	tx, err := s.db.BeginTx(ctx, nil)
+	if err != nil {
+		return err
+	}
+	defer tx.Rollback()
+	var desiredState string
+	var cleanupPending bool
+	if err := tx.QueryRowContext(ctx,
+		`SELECT desired_state, cleanup_pending FROM runtimes
+		 WHERE account_id = $1 AND id = $2 AND deleted_at IS NULL AND desired_state <> 'deleted'`,
+		accountID, runtimeID,
+	).Scan(&desiredState, &cleanupPending); err != nil {
+		if errors.Is(err, sql.ErrNoRows) {
+			return ErrRuntimeNotFound
+		}
+		return err
+	}
+	if strings.EqualFold(strings.TrimSpace(desiredState), "running") || cleanupPending {
+		return nil
+	}
+	return ensureRuntimeStartEntitlementTX(ctx, tx, s.pricing, accountID, runtimeID)
+}
+
--- a/backend/internal/httpapi/api.go
+++ b/backend/internal/httpapi/api.go
@@ -1745,4 +1745,17 @@ func (a *API) createRuntimeBlobKeyLease(w http.ResponseWriter, r *http.Request) {
 	if errors.Is(err, store.ErrNoReadyHost) && (operation == "start" || operation == "wipe" || operation == "delete") {
+		if operation == "start" {
+			// Don't prepare a VM for a start that will be refused anyway.
+			// startRuntime re-checks under its row lock.
+			switch checkErr := a.store.CheckRuntimeStartEntitlement(r.Context(), actor.accountID, runtimeID); {
+			case errors.Is(checkErr, store.ErrRuntimeEntitlement),
+				errors.Is(checkErr, store.ErrRuntimeActiveQuota),
+				errors.Is(checkErr, store.ErrRuntimeStartQuota),
+				errors.Is(checkErr, store.ErrRuntimeTrialTimeQuota),
+				errors.Is(checkErr, store.ErrRuntimeBalance):
+				writeRuntimeMutationError(w, checkErr)
+				return
+			}
+		}
 		a.writeNoReadyHost(w, r, actor.accountID, err)
 		return
 	}
(Check the actual cleanup_pending column name in runtimeColumns before applying. writeRuntimeMutationError switches on the error with ==, and these are the same sentinel values, so the mapping matches.)
```

#### OA-QUICK-3.5 - Stop re-verifying and re-reporting the latest deposit on every scan, and stop the scan window moving backwards

```diff
--- a/backend/cmd/virtroid-payments/watch.go
+++ b/backend/cmd/virtroid-payments/watch.go
@@ -73,6 +73,9 @@ type watcher struct {
 	now       func() time.Time
 	scanned   map[string]time.Time
 	nextCheck map[string]time.Time
+	// reported holds transfers (tx ID and address) the control plane has
+	// recorded, so the scan overlap does not verify and report them again.
+	reported map[string]bool
 }
@@ -85,6 +88,7 @@ func newWatcher(wallet addressDeriver, control controlPlane, transfers transferSource, verifier transferVerifier) *watcher {
 		now:       time.Now,
 		scanned:   make(map[string]time.Time),
 		nextCheck: make(map[string]time.Time),
+		reported:  make(map[string]bool),
 	}
 }
@@ -143,6 +147,9 @@ func (w *watcher) checkAddress(ctx context.Context, watched watchedAddress, now time.Time) error {
 	}
 	for _, txID := range order {
+		if w.reported[txID+watched.Address] {
+			continue
+		}
 		blockTime, err := w.verifier.verifyTransfer(ctx, txID, watched.Address, totals[txID])
 		if err != nil {
 			return fmt.Errorf("verify %s: %w", txID, err)
@@ -160,7 +167,14 @@ func (w *watcher) checkAddress(ctx context.Context, watched watchedAddress, now time.Time) error {
 		if credited {
 			log.Printf("payments: credited %s to index %d (%d micro-USDT)", txID, watched.Index, totals[txID])
 		}
+		w.reported[txID+watched.Address] = true
 	}
-	w.scanned[watched.Address] = latest.Add(-scanOverlap)
+	// The window only moves forward: with nothing new it stays where it is
+	// rather than reaching an hour further back on every check.
+	if next := latest.Add(-scanOverlap); next.After(since) {
+		w.scanned[watched.Address] = next
+	} else {
+		w.scanned[watched.Address] = since
+	}
 	return nil
 }
```

#### OA-QUICK-3.6 - Fetch each compute node's executions list once per tick, not once per VM boot check

```diff
--- a/backend/cmd/virtroid-provisioner/progress.go
+++ b/backend/cmd/virtroid-provisioner/progress.go
@@ -24,13 +24,27 @@ type alephProgress struct {
 	client       *http.Client
 	mu           sync.Mutex
 	nodeURLs     map[string]string
+	// lists holds each compute node's executions briefly, so a tick that
+	// looks at several VMs on one node, or one VM twice, fetches it once.
+	lists map[string]cachedExecutions
 }
 
+type cachedExecutions struct {
+	at         time.Time
+	executions map[string]crnExecution
+}
+
+// executionsTTL is how long a compute node's executions list is reused. It
+// only gives port mappings and progress; boots are read live over TLS.
+const executionsTTL = 5 * time.Second
+
 func newAlephProgress(schedulerURL string) *alephProgress {
 	return &alephProgress{
 		schedulerURL: strings.TrimRight(schedulerURL, "/"),
 		client:       &http.Client{Timeout: 10 * time.Second},
 		nodeURLs:     map[string]string{},
+		lists:        map[string]cachedExecutions{},
 	}
 }
@@ -92,10 +106,19 @@ func (p *alephProgress) execution(ctx context.Context, itemHash string) (crnExecution, bool) {
 	if nodeURL == "" {
 		return crnExecution{}, false
 	}
-	var executions map[string]crnExecution
-	if err := p.getJSON(ctx, nodeURL+"/v2/about/executions/list", &executions); err != nil {
-		return crnExecution{}, false
+	p.mu.Lock()
+	cached, ok := p.lists[nodeURL]
+	p.mu.Unlock()
+	if !ok || time.Since(cached.at) > executionsTTL {
+		var executions map[string]crnExecution
+		if err := p.getJSON(ctx, nodeURL+"/v2/about/executions/list", &executions); err != nil {
+			return crnExecution{}, false
+		}
+		cached = cachedExecutions{at: time.Now(), executions: executions}
+		p.mu.Lock()
+		p.lists[nodeURL] = cached
+		p.mu.Unlock()
 	}
-	execution, ok := executions[itemHash]
+	execution, ok := cached.executions[itemHash]
 	return execution, ok
 }
```

#### OA-QUICK-3.7 - Bound `aleph instance list` with a short timeout instead of the CLI's 10-minute limit

```diff
--- a/backend/cmd/virtroid-provisioner/aleph.go
+++ b/backend/cmd/virtroid-provisioner/aleph.go
@@ -57,6 +57,10 @@
 // it is the expected confidential VM. Such a VM is deleted, never retried.
 var errAttestation = errors.New("attestation failed")
 
+// listTimeout bounds the instance listing, which normally takes seconds, so
+// one that hangs does not hold up every VM for the CLI's whole limit.
+const listTimeout = time.Minute
+
 // cliDriver drives Aleph's official `aleph` CLI, which builds and signs the
 // INSTANCE message, computes the SEV-SNP launch measurements from the runtime
 // bundle, and verifies the guest over attested TLS before sending secrets.
@@ -98,6 +102,8 @@
 }
 
 func (d cliDriver) List(ctx context.Context) ([]alephInstance, error) {
+	ctx, cancel := context.WithTimeout(ctx, listTimeout)
+	defer cancel()
 	if d.owner != "" {
 		// Instances deployed on the owner's behalf are listed under the owner.
 		out, err := d.runAs(ctx, "", "instance", "list", "--address", d.owner)
```

#### OA-QUICK-3.8 - Derive each deposit address once instead of re-deriving its private key every watch cycle

```diff
--- a/backend/cmd/virtroid-payments/watch.go
+++ b/backend/cmd/virtroid-payments/watch.go
@@ -73,6 +73,8 @@ type watcher struct {
 	now       func() time.Time
 	scanned   map[string]time.Time
 	nextCheck map[string]time.Time
+	// derived holds this seed's address at each index, derived once.
+	derived map[int64]string
 }
@@ -85,6 +87,7 @@ func newWatcher(wallet addressDeriver, control controlPlane, transfers transferSource, verifier transferVerifier) *watcher {
 		now:       time.Now,
 		scanned:   make(map[string]time.Time),
 		nextCheck: make(map[string]time.Time),
+		derived:   make(map[int64]string),
 	}
 }
@@ -99,7 +102,7 @@ func (w *watcher) cycle(ctx context.Context) error {
 			continue
 		}
 		// Every address users see must be one this seed can spend.
-		derived, err := w.wallet.Address(uint32(watched.Index))
+		derived, err := w.address(watched.Index)
 		if err != nil || derived != watched.Address {
 			log.Printf("payments: index %d: the control plane shows %q, this seed derives %q; check TRON_DEPOSIT_XPUB", watched.Index, watched.Address, derived)
 			continue
@@ -118,6 +121,19 @@ func (w *watcher) cycle(ctx context.Context) error {
 	return nil
 }
 
+// address is the seed's address at index. Deriving it makes the index's
+// private key, so it is done once per index.
+func (w *watcher) address(index int64) (string, error) {
+	if address, ok := w.derived[index]; ok {
+		return address, nil
+	}
+	address, err := w.wallet.Address(uint32(index))
+	if err == nil {
+		w.derived[index] = address
+	}
+	return address, err
+}
+
 func (w *watcher) checkAddress(ctx context.Context, watched watchedAddress, now time.Time) error {
```

#### OA-QUICK-3.10 - Request the account's VM when a runtime is created, so it boots while the user goes back to tap Start

```diff
--- a/backend/internal/httpapi/api.go
+++ b/backend/internal/httpapi/api.go
@@ -1597,6 +1597,19 @@ func (a *API) createMyRuntime(w http.ResponseWriter, r *http.Request) {
 		writeRuntimeMutationError(w, err)
 		return
 	}
+	// A new runtime is usually started next: ask for the account's VM now so
+	// it is booting while the user goes back to the list. Best effort.
+	if a.store != nil {
+		policy := a.provisioningPolicy()
+		if region, err := a.store.AccountProvisionedRegion(r.Context(), accountID, policy); err == nil && region != "" {
+			if summary, err := a.store.GetAccountEntitlementSummary(r.Context(), accountID); err == nil && summary.CanStartRuntime {
+				if _, err := a.store.EnsureAccountVM(r.Context(), accountID, region, policy); err != nil && !errors.Is(err, store.ErrProvisioningCapacity) {
+					log.Printf("prefetch the account's runtime VM failed: %v", err)
+				}
+			}
+		}
+	}
 
 	writeJSON(w, http.StatusCreated, runtime)
 }
```

#### OA-QUICK-4.1 - Bound every adb shell command so a wedged adbd cannot stall the single reconcile goroutine

```diff
--- a/backend/cmd/virtnoded/main.go
+++ b/backend/cmd/virtnoded/main.go
@@ -3331,8 +3331,16 @@
 	return err
 }
 
+// adbShellTimeout bounds one adb shell command. Its callers run on the single
+// reconcile goroutine, whose stops and snapshots a wedged adbd must not hold.
+const adbShellTimeout = 60 * time.Second
+
 func (n *nodeAgent) adbShellCapture(ctx context.Context, serial string, shellCmd string) (string, error) {
-	cmd := exec.CommandContext(ctx, n.cfg.ADBPath, adbShellArgs(serial, shellCmd)...)
+	shellCtx, cancel := context.WithTimeout(ctx, adbShellTimeout)
+	defer cancel()
+	cmd := exec.CommandContext(shellCtx, n.cfg.ADBPath, adbShellArgs(serial, shellCmd)...)
+	// Kill-then-wait must not block on a pipe a child process still holds.
+	cmd.WaitDelay = 5 * time.Second
 	output, err := cmd.CombinedOutput()
 	trimmed := strings.TrimSpace(string(output))
 	if err != nil {
```

#### OA-QUICK-4.2 - Cut serial round trips and duplicate probes from viewer prepare (session connect)

```diff
--- a/backend/cmd/virtnoded/main.go
+++ b/backend/cmd/virtnoded/main.go
@@ -210,4 +210,5 @@
-focus_line="$(dumpsys window 2>/dev/null | grep -m 1 "mCurrentFocus=Window" || true)"
-awake_line="$(dumpsys window 2>/dev/null | grep -m 1 "mAwake=true" || true)"
+window_lines="$(dumpsys window 2>/dev/null | grep -e "mCurrentFocus=Window" -e "mAwake=true" || true)"
+focus_line="$(echo "$window_lines" | grep -m 1 "mCurrentFocus=Window" || true)"
+awake_line="$(echo "$window_lines" | grep -m 1 "mAwake=true" || true)"
 echo "$focus_line"
 echo "$awake_line"
@@ -233,4 +234,5 @@
 sleep 1
-focus_line="$(dumpsys window 2>/dev/null | grep -m 1 "mCurrentFocus=Window" || true)"
-awake_line="$(dumpsys window 2>/dev/null | grep -m 1 "mAwake=true" || true)"
+window_lines="$(dumpsys window 2>/dev/null | grep -e "mCurrentFocus=Window" -e "mAwake=true" || true)"
+focus_line="$(echo "$window_lines" | grep -m 1 "mCurrentFocus=Window" || true)"
+awake_line="$(echo "$window_lines" | grep -m 1 "mAwake=true" || true)"
 echo "$focus_line"
 echo "$awake_line"
(The Go hunks for 2037/2041, 3107-3113, 3123, 3135 and the new appendRuntimeLogAsync helper are unchanged from the finding's diff.)
```

#### OA-QUICK-4.3 - Report the runtime online before the notification agent and selected-app installs, not after

```diff
--- a/backend/cmd/virtnoded/main.go
+++ b/backend/cmd/virtnoded/main.go
@@ -1987,16 +1987,6 @@ func (n *nodeAgent) ensureRuntimeRunning(ctx context.Context, runtime runtimeAssignment) error {
 				LastError:        stringPtr(""),
 			})
 		}
-		if n.shouldAttemptNotificationAgent(runtime.ID, time.Now()) {
-			agentErr := n.ensureNotificationAgent(ctx, runtime, inspect)
-			n.finishNotificationAgentAttempt(runtime.ID, agentErr == nil, time.Now())
-			if agentErr != nil && !errors.Is(agentErr, errNotificationKeyPending) {
-				// Notification forwarding is auxiliary. Keep the Android runtime usable
-				// and retry separately instead of blocking viewer readiness.
-				_ = n.appendRuntimeLog(ctx, runtime.ID, "node", "warn", fmt.Sprintf("Runtime notification forwarding is not ready yet: %v.", agentErr))
-				log.Printf("runtime %s notification agent deferred: %v", runtime.ID, agentErr)
-			}
-		}
 		transitioningOnline := !strings.EqualFold(runtime.Status, "running") || !strings.EqualFold(runtime.ConnectionStatus, "online")
 		if transitioningOnline {
 			interactive, detail, interactiveErr := n.ensureAndroidInteractive(ctx, containerName)
@@ -2014,13 +2004,6 @@ func (n *nodeAgent) ensureRuntimeRunning(ctx context.Context, runtime runtimeAssignment) error {
 				})
 			}
 		}
-		if installErr := n.ensureSelectedAppsInstalled(ctx, runtime, inspect); installErr != nil {
-			if errors.Is(installErr, errInstalledPackageMissing) {
-				cleanupErr := n.discardTaintedRuntime(ctx, runtime, containerName)
-				return errors.Join(fmt.Errorf("selected app package identity verification failed: %w", installErr), cleanupErr)
-			}
-			_ = n.appendRuntimeLog(ctx, runtime.ID, "node", "warn", fmt.Sprintf("Selected app install failed: %v.", installErr))
-		}
 		// Opens the feed again after a node restart; open already, nothing.
 		// The persona is the one the container started with.
 		if err := n.gnss.start(n.cfg.RuntimeRoot, runtime.ID, buildSessionPersona(runtime)); err != nil {
@@ -2041,10 +2024,32 @@ func (n *nodeAgent) ensureRuntimeRunning(ctx context.Context, runtime runtimeAssignment) error {
 				_ = n.appendRuntimeLog(ctx, runtime.ID, "node", "info", "Encrypted viewer bridge prewarmed.")
 			}
 		}
-		return n.reportRuntimeStatus(ctx, runtime, runtimeStatusUpdate{
+		if err := n.reportRuntimeStatus(ctx, runtime, runtimeStatusUpdate{
 			Status:           "running",
 			ConnectionStatus: "online",
 			ContainerName:    stringPtr(containerName),
 			ADBPort:          &adbPort,
-		})
+		}); err != nil {
+			return err
+		}
+		// Auxiliary setup runs once the user can connect, so a first start's
+		// installs no longer hold the session back. A tainted install still
+		// discards the runtime, and an open session with it.
+		if n.shouldAttemptNotificationAgent(runtime.ID, time.Now()) {
+			agentErr := n.ensureNotificationAgent(ctx, runtime, inspect)
+			n.finishNotificationAgentAttempt(runtime.ID, agentErr == nil, time.Now())
+			if agentErr != nil && !errors.Is(agentErr, errNotificationKeyPending) {
+				// Notification forwarding is auxiliary; retry on a later pass.
+				_ = n.appendRuntimeLog(ctx, runtime.ID, "node", "warn", fmt.Sprintf("Runtime notification forwarding is not ready yet: %v.", agentErr))
+				log.Printf("runtime %s notification agent deferred: %v", runtime.ID, agentErr)
+			}
+		}
+		if installErr := n.ensureSelectedAppsInstalled(ctx, runtime, inspect); installErr != nil {
+			if errors.Is(installErr, errInstalledPackageMissing) {
+				cleanupErr := n.discardTaintedRuntime(ctx, runtime, containerName)
+				return errors.Join(fmt.Errorf("selected app package identity verification failed: %w", installErr), cleanupErr)
+			}
+			_ = n.appendRuntimeLog(ctx, runtime.ID, "node", "warn", fmt.Sprintf("Selected app install failed: %v.", installErr))
+		}
+		return nil
 	}
```

#### OA-QUICK-4.4 - Back off on GNSS feed accept errors instead of spinning

```diff
--- a/backend/cmd/virtnoded/gnss.go
+++ b/backend/cmd/virtnoded/gnss.go
@@ -167,13 +167,21 @@ func (g *gnssFeeds) serve(feed *gnssFeed) {
 	defer close(feed.done)
 	var handlers sync.WaitGroup
 	defer handlers.Wait()
+	var backoff time.Duration
 	for {
 		conn, err := feed.listener.AcceptUnix()
 		if err != nil {
 			if errors.Is(err, net.ErrClosed) {
 				return
 			}
+			// Out of descriptors, say: wait rather than spin a vCPU the
+			// runtime's viewer needs.
+			backoff = min(max(2*backoff, 5*time.Millisecond), time.Second)
+			time.Sleep(backoff)
 			continue
 		}
+		backoff = 0
 		select {
 		case feed.clients <- struct{}{}:
 		default:
```

#### OA-QUICK-4.5 - Drop the write-only gnssSatellite.glonassChannel field

```diff
--- a/backend/cmd/virtnoded/gnss_sky.go
+++ b/backend/cmd/virtnoded/gnss_sky.go
@@ -255,7 +255,6 @@ type gnssSatellite struct {
 	elevation, azimuth float64
 	flags              int
 	toward             [3]float64
-	glonassChannel     int
 	// exactElevation orders signals for the cap: rounded, two would tie and
 	// swap places from one fix to the next.
 	exactElevation float64
@@ -300,7 +299,6 @@ func gnssSky(device gnssDevice, place gnssPlace, t time.Time, orbits []gnssOrbit) []gnssSatellite {
 				azimuth:        math.Round(azimuth*10) / 10,
 				flags:          flags,
 				toward:         toward,
-				glonassChannel: orbit.glonassChannel,
 				exactElevation: elevation,
 			})
 		}
```

#### OA-QUICK-4.7 - Poll the viewer's start at 200 ms instead of 1 s steps

```diff
--- a/backend/cmd/virtnoded/main.go
+++ b/backend/cmd/virtnoded/main.go
@@ -161,8 +161,7 @@
 SERVER_PID=$!
-for i in 1 2 3 4 5 6 7 8 9 10; do
-  if [ -S "$SCRCPY_SOCKET" ]; then
-    break
-  fi
-  sleep 1
-done
+i=0
+while [ "$i" -lt 50 ] && [ ! -S "$SCRCPY_SOCKET" ]; do
+  sleep 0.2
+  i=$((i+1))
+done
 if [ ! -S "$SCRCPY_SOCKET" ]; then
@@ -4542,13 +4541,13 @@
 			"setprop ctl.stop virtroid_viewer >/dev/null 2>&1 || true; "+
-			"for i in 1 2 3 4 5 6 7 8 9 10; do "+
+			"i=0; while [ $i -lt 50 ]; do "+
 			"svc=$(getprop init.svc.virtroid_viewer); "+
 			"[ \"$svc\" = \"stopped\" ] && break; "+
-			"sleep 1; "+
+			"sleep 0.2; i=$((i+1)); "+
 			"done; "+
 			"fi; "+
 			"setprop ctl.start virtroid_viewer; "+
-			"for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21 22 23 24 25 26 27 28 29 30; do "+
+			"i=0; while [ $i -lt 150 ]; do "+
 			"svc=$(getprop init.svc.virtroid_viewer); "+
 			"if [ \"$svc\" = \"running\" ] && [ -S %s ] && [ -s \"$public_key\" ]; then exit 0; fi; "+
-			"sleep 1; "+
+			"sleep 0.2; i=$((i+1)); "+
 			"done; "+
```

#### OA-QUICK-4.8 - Remove the unused viewer-launch, provisioning and helper code from virtnoded

```diff
--- a/backend/cmd/virtnoded/main.go
+++ b/backend/cmd/virtnoded/main.go
@@ -4431,10 +4431,3 @@
 }
 
-func (n *nodeAgent) adbLogcatCapture(ctx context.Context, serial string, lines int) (string, error) {
-	if lines <= 0 {
-		lines = 200
-	}
-	return n.adbShellCapture(ctx, serial, fmt.Sprintf("logcat -b all -d -t %d 2>/dev/null", lines))
-}
-
 func (n *nodeAgent) startViewerServer(runtimeID string, adbSerial string, maxSize int, bitRate int, audioEnabled bool) error {
@@ -4481,13 +4474,3 @@
 }
 
-func (n *nodeAgent) setContainerProp(ctx context.Context, containerName, key, value string) error {
-	_, err := n.execInContainerCaptureAny(ctx, containerName, "", nil, [][]string{
-		{"setprop", key, value},
-		{"/system/bin/setprop", key, value},
-		{"toybox", "setprop", key, value},
-		{"/system/bin/toybox", "setprop", key, value},
-	})
-	return err
-}
-
 func viewerServiceReuseListenerCondition() string {
@@ -5287,19 +5270,3 @@
 }
 
-func containerGateway(inspect dockerInspectResponse, preferredNetwork string) string {
-	if preferredNetwork = strings.TrimSpace(preferredNetwork); preferredNetwork != "" {
-		if network, ok := inspect.NetworkSettings.Networks[preferredNetwork]; ok {
-			if gateway := strings.TrimSpace(network.Gateway); gateway != "" {
-				return gateway
-			}
-		}
-	}
-	for _, network := range inspect.NetworkSettings.Networks {
-		if gateway := strings.TrimSpace(network.Gateway); gateway != "" {
-			return gateway
-		}
-	}
-	return ""
-}
-
 func defaultGatewayIP() string {
@@ -5392,17 +5359,3 @@
 func stringPtr(value string) *string {
 	return &value
 }
-
-func derefInt(value *int) int {
-	if value == nil {
-		return 0
-	}
-	return *value
-}
-
-func max(a, b int) int {
-	if a > b {
-		return a
-	}
-	return b
-}
```

#### OA-QUICK-5.2 - Stop staging whole snapshots in the VM's RAM-backed TMPDIR

```diff
--- a/backend/cmd/virtnoded/blobstore.go
+++ b/backend/cmd/virtnoded/blobstore.go
@@ -150,6 +150,7 @@ type blobPreflightCheck struct {
 type localBlobStore struct {
 	root           string
+	tempDir        string
 	chunkSize      int64
 	minFreeBytes   int64
 	minFreePercent int
@@ -173,6 +174,7 @@ type renterdBlobStore struct {
 	httpClient    *http.Client
 	cleanupPath   string
+	tempDir       string
 	cleanupMu     *sync.Mutex
 }
@@ -180,6 +182,7 @@ func (n *nodeAgent) blobStores() map[string]blobStore {
 		blobStoreLocal: &localBlobStore{
 			root:           filepath.Join(n.cfg.RuntimeRoot, "_blobstore", "local"),
+			tempDir:        filepath.Join(n.cfg.RuntimeRoot, "_blobstore", "staging"),
 			chunkSize:      blobChunkSize,
 			minFreeBytes:   n.cfg.MinFreeDiskBytes,
@@ -197,6 +200,7 @@ func (n *nodeAgent) blobStores() map[string]blobStore {
 			httpClient:    &http.Client{Timeout: 10 * time.Minute},
 			cleanupPath:   filepath.Join(n.cfg.RuntimeRoot, "_blobstore", "pending-renterd-deletes.json"),
+			tempDir:       filepath.Join(n.cfg.RuntimeRoot, "_blobstore", "staging"),
 			cleanupMu:     &n.blobCleanupMu,
 		}
@@ -966,6 +970,16 @@ func defaultBlobBucket(bucket string) string {
 	return bucket
 }
 
+// blobStagingDir is where a whole encrypted snapshot is staged. The VM's
+// TMPDIR is a RAM-backed tmpfs, so stores built by blobStores stage on the
+// runtime filesystem instead.
+func blobStagingDir(dir string) string {
+	if strings.TrimSpace(dir) == "" {
+		return os.TempDir()
+	}
+	return dir
+}
+
 func (s *localBlobStore) persistFromDir(ctx context.Context, runtimeID, dataDir string, masterKey []byte) (manifest *blobManifest, err error) {
@@ -976,7 +990,7 @@ func (s *localBlobStore) persistFromDir(
 	}
 
-	tempPath := filepath.Join(os.TempDir(), fmt.Sprintf("virtroid-%s-%d.enc", runtimeID, time.Now().UnixNano()))
+	tempPath := filepath.Join(blobStagingDir(s.tempDir), fmt.Sprintf("virtroid-%s-%d.enc", runtimeID, time.Now().UnixNano()))
 	defer os.Remove(tempPath)
@@ -1105,7 +1119,11 @@ func (s *localBlobStore) restoreToDir(
 	}
 
-	tempPath := filepath.Join(os.TempDir(), fmt.Sprintf("virtroid-restore-%s-%d.enc", runtimeID, time.Now().UnixNano()))
+	stagingDir := blobStagingDir(s.tempDir)
+	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
+		return err
+	}
+	tempPath := filepath.Join(stagingDir, fmt.Sprintf("virtroid-restore-%s-%d.enc", runtimeID, time.Now().UnixNano()))
 	defer os.Remove(tempPath)
@@ -1509,7 +1527,7 @@ func (s *renterdBlobStore) persistFromDir(
 	}
 
-	tempPath := filepath.Join(os.TempDir(), fmt.Sprintf("virtroid-%s-%d.enc", runtimeID, time.Now().UnixNano()))
+	tempPath := filepath.Join(blobStagingDir(s.tempDir), fmt.Sprintf("virtroid-%s-%d.enc", runtimeID, time.Now().UnixNano()))
 	defer os.Remove(tempPath)
@@ -1626,7 +1644,11 @@ func (s *renterdBlobStore) restoreToDir(
 	}
 
-	tempPath := filepath.Join(os.TempDir(), fmt.Sprintf("virtroid-restore-%s-%d.enc", runtimeID, time.Now().UnixNano()))
+	stagingDir := blobStagingDir(s.tempDir)
+	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
+		return err
+	}
+	tempPath := filepath.Join(stagingDir, fmt.Sprintf("virtroid-restore-%s-%d.enc", runtimeID, time.Now().UnixNano()))
 	defer os.Remove(tempPath)
```

#### OA-QUICK-5.3 - Stop archive/tar from looking up every Android uid in /etc/passwd

```diff
--- a/backend/cmd/virtnoded/blobstore.go
+++ b/backend/cmd/virtnoded/blobstore.go
@@ -2818,7 +2818,7 @@ func (w *snapshotTarWalker) addDirectoryEntry(sourceRoot *os.Root, relativePath, entryName string, lstatInfo fs.FileInfo, depth int) (resultErr error) {
 	if err != nil {
 		return fmt.Errorf("snapshot source path %q cannot be archived safely: %w", relativePath, err)
 	}
-	header, err := tar.FileInfoHeader(info, "")
+	header, err := tar.FileInfoHeader(snapshotTarInfo{info}, "")
 	if err == nil {
 		header.Name = archiveName + "/"
 		err = populateTarOwnership(header, info)
@@ -2864,7 +2864,7 @@ func (w *snapshotTarWalker) addRegularFileEntry(sourceRoot *os.Root, relativePath, entryName string, lstatInfo fs.FileInfo) error {
 	w.sourceBytes += info.Size()
 
-	header, err := tar.FileInfoHeader(info, "")
+	header, err := tar.FileInfoHeader(snapshotTarInfo{info}, "")
 	if err == nil {
 		header.Name = archiveName
 		err = populateTarOwnership(header, info)
 	}
@@ -3066,6 +3066,15 @@ func extractTarToRoot(reader *tar.Reader, root *os.Root) error {
 	return nil
 }
 
+// snapshotTarInfo gives archive/tar empty user and group names so it does
+// not look each entry's ids up in the VM's /etc/passwd and /etc/group:
+// Android's ids are not there, failed lookups are not cached, and a restore
+// applies only the numeric ids.
+type snapshotTarInfo struct{ fs.FileInfo }
+
+func (snapshotTarInfo) Uname() (string, error) { return "", nil }
+func (snapshotTarInfo) Gname() (string, error) { return "", nil }
+
 func populateTarOwnership(header *tar.Header, info fs.FileInfo) error {
 	stat, ok := info.Sys().(*syscall.Stat_t)
 	if !ok || stat == nil {
```

#### OA-QUICK-5.4 - Skip per-entry symlink walks and MkdirAll under directories the restore created

```diff
--- a/backend/cmd/virtnoded/blobstore.go
+++ b/backend/cmd/virtnoded/blobstore.go
@@ -2952,6 +2952,13 @@ func extractTarToRoot(reader *tar.Reader, root *os.Root) error {
 	fileCount := 0
 	seenPaths := make(map[string]string)
 	directories := make([]extractedDirectoryMetadata, 0)
+	// Directories this extraction made with Mkdir are plain directories, so
+	// entries directly under them need no symlink walk or MkdirAll.
+	created := map[string]struct{}{".": {}}
+	parentReady := func(name string) bool {
+		_, ok := created[path.Dir(name)]
+		return ok
+	}
 	for {
 		header, err := reader.Next()
 		if errors.Is(err, io.EOF) {
@@ -2977,11 +2984,13 @@ func extractTarToRoot(reader *tar.Reader, root *os.Root) error {
 		switch header.Typeflag {
 		case tar.TypeDir:
-			if err := ensureRootPathHasNoSymlinks(root, entryName, true); err != nil {
-				return err
-			}
-			if err := root.MkdirAll(path.Dir(entryName), 0o700); err != nil {
-				return fmt.Errorf("create parent for archive directory %q: %w", header.Name, err)
+			if !parentReady(entryName) {
+				if err := ensureRootPathHasNoSymlinks(root, entryName, true); err != nil {
+					return err
+				}
+				if err := root.MkdirAll(path.Dir(entryName), 0o700); err != nil {
+					return fmt.Errorf("create parent for archive directory %q: %w", header.Name, err)
+				}
 			}
 			if err := root.Mkdir(entryName, 0o700); err != nil {
 				if !errors.Is(err, fs.ErrExist) {
@@ -2994,6 +3003,8 @@ func extractTarToRoot(reader *tar.Reader, root *os.Root) error {
 				if !info.IsDir() {
 					return fmt.Errorf("archive directory %q collides with a non-directory", header.Name)
 				}
+			} else {
+				created[entryName] = struct{}{}
 			}
 			directories = append(directories, extractedDirectoryMetadata{
 				name:    entryName,
@@ -3008,11 +3019,13 @@ func extractTarToRoot(reader *tar.Reader, root *os.Root) error {
 			if header.Size < 0 || header.Size > maxRestoredSnapshotData-restoredBytes {
 				return fmt.Errorf("snapshot restored data exceeds maximum %d bytes", maxRestoredSnapshotData)
 			}
-			if err := ensureRootPathHasNoSymlinks(root, entryName, true); err != nil {
-				return err
-			}
-			if err := root.MkdirAll(path.Dir(entryName), 0o700); err != nil {
-				return fmt.Errorf("create parent for archive file %q: %w", header.Name, err)
+			if !parentReady(entryName) {
+				if err := ensureRootPathHasNoSymlinks(root, entryName, true); err != nil {
+					return err
+				}
+				if err := root.MkdirAll(path.Dir(entryName), 0o700); err != nil {
+					return fmt.Errorf("create parent for archive file %q: %w", header.Name, err)
+				}
 			}
 			file, err := root.OpenFile(entryName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
```

#### OA-QUICK-5.5 - Drop the fsync of a staging file every caller deletes

```diff
--- a/backend/cmd/virtnoded/blobstore.go
+++ b/backend/cmd/virtnoded/blobstore.go
@@ -2265,21 +2265,17 @@ func writeSnapshotWithContext(ctx context.Context, snapshotPath, dataDir string, masterKey []byte) (int64, error) {
 	if err := gzipWriter.Close(); err != nil {
 		return closeWithError(err)
 	}
 	if err := writer.Close(); err != nil {
 		return closeWithError(err)
 	}
-	if err := file.Sync(); err != nil {
-		return closeWithError(err)
-	}
+	// No fsync: every caller copies this staging file into its store (local
+	// chunks are synced there; Sia and renterd upload it) and then deletes it.
 	if err := file.Close(); err != nil {
 		return closeWithError(err)
 	}
 	if err := os.Rename(tempPath, snapshotPath); err != nil {
 		return 0, err
 	}
-	if err := syncDirectory(filepath.Dir(snapshotPath)); err != nil {
-		return 0, err
-	}
 
 	info, err := os.Stat(snapshotPath)
 	if err != nil {
```

#### OA-QUICK-5.6 - Leave anr, tombstones and system/dropbox out of snapshots

```diff
--- a/backend/cmd/virtnoded/blobstore.go
+++ b/backend/cmd/virtnoded/blobstore.go
@@ -369,17 +369,30 @@ func (n *nodeAgent) prepareSessionData(ctx context.Context, runtime runtimeAssignment) (bool, error) {
 	return directoryHasEntries(dataDir), nil
 }
 
+// ephemeralAndroidStateDirs hold crash and diagnostic dumps. Every restore
+// removes them, so snapshots leave them out instead of uploading them.
+var ephemeralAndroidStateDirs = []string{"anr", "system/dropbox", "tombstones"}
+
+func isEphemeralAndroidStateDir(relativePath string) bool {
+	for _, dir := range ephemeralAndroidStateDirs {
+		if relativePath == dir {
+			return true
+		}
+	}
+	return false
+}
+
 func pruneEphemeralAndroidState(dataDir string) error {
-	paths := []string{
-		filepath.Join(dataDir, "anr"),
-		filepath.Join(dataDir, "system", "dropbox"),
-		filepath.Join(dataDir, "tombstones"),
-	}
-
-	for _, target := range paths {
+	for _, dir := range ephemeralAndroidStateDirs {
+		target := filepath.Join(dataDir, filepath.FromSlash(dir))
 		if err := os.RemoveAll(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
 			return err
 		}
 	}
 	return nil
 }
@@ -2792,9 +2805,12 @@ func (w *snapshotTarWalker) addEntry(sourceRoot *os.Root, archivePrefix string, entry fs.DirEntry, depth int) error {
 	if !lstatInfo.IsDir() && !lstatInfo.Mode().IsRegular() {
 		return fmt.Errorf("snapshot source contains unsupported special file %q", relativePath)
 	}
 	if lstatInfo.IsDir() {
+		if isEphemeralAndroidStateDir(relativePath) {
+			return nil
+		}
 		return w.addDirectoryEntry(sourceRoot, relativePath, entryName, lstatInfo, depth)
 	}
 	return w.addRegularFileEntry(sourceRoot, relativePath, entryName, lstatInfo)
```

#### OA-QUICK-5.7 - Use 16 MiB verification chunks for Sia manifests

```diff
--- a/backend/cmd/virtnoded/blobstore_sia.go
+++ b/backend/cmd/virtnoded/blobstore_sia.go
@@ -131,8 +131,11 @@ type siaBlobStore struct {
 func (n *nodeAgent) siaStore() *siaBlobStore {
 	return &siaBlobStore{
-		tempDir:     filepath.Join(n.cfg.RuntimeRoot, "_blobstore", "sia-tmp"),
-		chunkSize:   blobChunkSize,
+		tempDir: filepath.Join(n.cfg.RuntimeRoot, "_blobstore", "sia-tmp"),
+		// One Sia object holds the snapshot; chunks are only the manifest's
+		// hash granularity and are streamed unbuffered, so the largest size
+		// validation accepts keeps manifests (and every poll) 4x smaller.
+		chunkSize:   maxBlobChunkSize,
 		accounts:    &n.siaAccounts,
 		credentials: n.fetchSiaCredentials,
 		connect:     connectSiaIndexer,
```

#### OA-QUICK-5.8 - Remove unused validateBlobManifest

```diff
--- a/backend/cmd/virtnoded/blobstore.go
+++ b/backend/cmd/virtnoded/blobstore.go
@@ -1167,10 +1167,6 @@ func (s *localBlobStore) deleteManifest(ctx context.Context, manifest *blobManifest) error {
 	return nil
 }
 
-func validateBlobManifest(manifest *blobManifest) error {
-	return validateBlobManifestForRuntime(manifest, "")
-}
-
 func validateBlobManifestForRuntime(manifest *blobManifest, runtimeID string) error {
 	if manifest == nil {
 		return errSnapshotMissing
```

#### OA-QUICK-5.9 - Use crypto/hkdf instead of the hand-rolled hkdfSHA256

```diff
--- a/backend/cmd/virtnoded/blobkey_envelope.go
+++ b/backend/cmd/virtnoded/blobkey_envelope.go
@@ -4,16 +4,15 @@ import (
 	"crypto/aes"
 	"crypto/cipher"
 	"crypto/ecdh"
 	"crypto/ecdsa"
 	"crypto/elliptic"
-	"crypto/hmac"
+	"crypto/hkdf"
 	"crypto/sha256"
 	"crypto/subtle"
 	"crypto/x509"
 	"encoding/base64"
 	"errors"
 	"fmt"
-	"hash"
 	"strings"
 	"time"
 )
@@ -183,24 +182,11 @@ func decodeEnvelopeBase64(value string) ([]byte, error) {
 }
 
 func hkdfSHA256(secret, salt, info []byte, length int) []byte {
-	prk := hmacDigest(sha256.New, salt, secret)
-	var output []byte
-	var previous []byte
-	counter := byte(1)
-	for len(output) < length {
-		mac := hmac.New(sha256.New, prk)
-		mac.Write(previous)
-		mac.Write(info)
-		mac.Write([]byte{counter})
-		previous = mac.Sum(nil)
-		output = append(output, previous...)
-		counter++
-	}
-	return output[:length]
-}
-
-func hmacDigest(newHash func() hash.Hash, key, payload []byte) []byte {
-	mac := hmac.New(newHash, key)
-	mac.Write(payload)
-	return mac.Sum(nil)
+	key, err := hkdf.Key(sha256.New, secret, salt, string(info), length)
+	if err != nil {
+		panic(err) // only for lengths above 255*32, which no caller asks for
+	}
+	return key
 }
```

#### OA-QUICK-6.1 - Request low-latency decoding on every decoder, with vendor keys and a fallback

```diff
--- a/android-client/app/src/main/java/org/client/scrcpy/decoder/VideoDecoder.java
+++ b/android-client/app/src/main/java/org/client/scrcpy/decoder/VideoDecoder.java
@@ -10,4 +10,5 @@
 import java.io.IOException;
 import java.nio.ByteBuffer;
+import java.util.Locale;
 import java.util.concurrent.atomic.AtomicBoolean;
 import java.util.concurrent.locks.ReentrantReadWriteLock;
@@ -115,18 +116,35 @@
 
-    private static void requestLowLatency(MediaCodec codec, MediaFormat format) {
-        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.M) {
-            // 0 = realtime priority.
-            format.setInteger(MediaFormat.KEY_PRIORITY, 0);
-        }
-        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
-            try {
-                MediaCodecInfo.CodecCapabilities capabilities =
-                        codec.getCodecInfo().getCapabilitiesForType(MediaFormat.MIMETYPE_VIDEO_AVC);
-                if (capabilities.isFeatureSupported(MediaCodecInfo.CodecCapabilities.FEATURE_LowLatency)) {
-                    format.setInteger(MediaFormat.KEY_LOW_LATENCY, 1);
-                }
-            } catch (IllegalArgumentException ignored) {
-            }
-        }
-    }
+    private static MediaFormat streamFormat(MediaCodec codec, int width, int height,
+                                            ByteBuffer csd0, ByteBuffer csd1, boolean extraTuning) {
+        MediaFormat format = MediaFormat.createVideoFormat(MediaFormat.MIMETYPE_VIDEO_AVC, width, height);
+        format.setByteBuffer("csd-0", csd0.duplicate());
+        format.setByteBuffer("csd-1", csd1.duplicate());
+        // 0 = realtime priority.
+        format.setInteger(MediaFormat.KEY_PRIORITY, 0);
+        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
+            boolean advertised = false;
+            try {
+                advertised = codec.getCodecInfo().getCapabilitiesForType(MediaFormat.MIMETYPE_VIDEO_AVC)
+                        .isFeatureSupported(MediaCodecInfo.CodecCapabilities.FEATURE_LowLatency);
+            } catch (IllegalArgumentException ignored) {
+            }
+            if (advertised || extraTuning) {
+                format.setInteger(MediaFormat.KEY_LOW_LATENCY, 1);
+            }
+        }
+        if (!extraTuning) {
+            return format;
+        }
+        // The stream has no B-frames: stop the decoder holding frames back for reordering.
+        String name = codec.getName().toLowerCase(Locale.ROOT);
+        if (name.contains("qcom") || name.contains("qti")) {
+            format.setInteger("vendor.qti-ext-dec-picture-order.enable", 1);
+            format.setInteger("vendor.qti-ext-dec-low-latency.enable", 1);
+        } else if (name.contains("exynos")) {
+            format.setInteger("vendor.rtc-ext-dec-low-latency.enable", 1);
+        } else if (name.contains("amlogic")) {
+            format.setInteger("vdec-lowlatency", 1);
+        }
+        return format;
+    }
 
@@ -154,13 +172,20 @@
                 mFirstFrameRendered.set(false);
-                MediaFormat format = MediaFormat.createVideoFormat(MediaFormat.MIMETYPE_VIDEO_AVC, width, height);
-                format.setByteBuffer("csd-0", csd0);
-                format.setByteBuffer("csd-1", csd1);
                 try {
                     mCodec = MediaCodec.createDecoderByType(MediaFormat.MIMETYPE_VIDEO_AVC);
                 } catch (IOException e) {
                     throw new RuntimeException("Failed to create codec", e);
                 }
-                requestLowLatency(mCodec, format);
-                mCodec.configure(format, surface, null, 0);
+                try {
+                    mCodec.configure(streamFormat(mCodec, width, height, csd0, csd1, true), surface, null, 0);
+                } catch (IllegalArgumentException | IllegalStateException rejected) {
+                    // A decoder that refuses a tuning key gets the format used before.
+                    releaseCodecLocked();
+                    try {
+                        mCodec = MediaCodec.createDecoderByType(MediaFormat.MIMETYPE_VIDEO_AVC);
+                    } catch (IOException e) {
+                        throw new RuntimeException("Failed to create codec", e);
+                    }
+                    mCodec.configure(streamFormat(mCodec, width, height, csd0, csd1, false), surface, null, 0);
+                }
                 mCodec.start();
                 mIsConfigured.set(true);
```

#### OA-QUICK-6.2 - Measure stream lateness on a monotonic clock, and give audio the same rolling baseline as video

```diff
--- a/android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java
+++ b/android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java
@@ -11,6 +11,7 @@
 import android.os.Binder;
 import android.os.Build;
 import android.os.IBinder;
+import android.os.SystemClock;
 import android.text.TextUtils;
 import android.util.Log;
 import android.view.MotionEvent;
@@ -92,6 +93,9 @@
     private volatile long streamBehindMs = -1;
     // A key frame further behind than this is skipped for a fresher one.
     private static final long LATE_KEY_FRAME_MS = 750;
+    // Audio further behind the quickest audio packet than this is dropped, so
+    // playback catches up after a stall; below it, packets are only jittering.
+    private static final long LATE_AUDIO_MS = 150;
 
     private final AtomicBoolean LetServceRunning = new AtomicBoolean(true);
     private ServiceCallbacks serviceCallbacks;
@@ -744,10 +748,12 @@
         // 由于网络传输存在延迟，丢弃数据包计数
         // The lowest arrival-minus-capture time seen: frames that met no queue.
         // It creeps up 10 ms a minute so the two devices' clocks may drift.
+        // Monotonic: a wall-clock step must not make every frame look late.
         long lastVideoOffset = Long.MAX_VALUE;
-        long offsetRaisedAt = System.currentTimeMillis();
+        long offsetRaisedAt = SystemClock.elapsedRealtime();
         streamBehindMs = -1;
-        long lastAudioOffset = 0;
+        long lastAudioOffset = Long.MAX_VALUE;
+        long audioOffsetRaisedAt = offsetRaisedAt;
 
         boolean waitKeyFrame = false;
 
@@ -809,7 +815,7 @@
                         } else {
                             // Log.e("Scrcpy", "videoPacket presentationTimeStamp ... " + videoPacket.presentationTimeStamp);
                             // 帧在 100 ms 以内
-                            long now = System.currentTimeMillis();
+                            long now = SystemClock.elapsedRealtime();
                             long offset = now - (videoPacket.presentationTimeStamp / 1000);
                             if (offset < lastVideoOffset) {
                                 lastVideoOffset = offset;
@@ -861,10 +867,16 @@
                             // need close stream
                             debugLog("Audio stream ended");
                         } else {
-                            if (lastAudioOffset == 0) {
-                                lastAudioOffset = System.currentTimeMillis() - (audioPacket.presentationTimeStamp / 1000);
+                            long now = SystemClock.elapsedRealtime();
+                            long offset = now - (audioPacket.presentationTimeStamp / 1000);
+                            if (offset < lastAudioOffset) {
+                                lastAudioOffset = offset;
+                                audioOffsetRaisedAt = now;
+                            } else if (now - audioOffsetRaisedAt >= 60_000) {
+                                lastAudioOffset += 10;
+                                audioOffsetRaisedAt = now;
                             }
-                            if (System.currentTimeMillis() - (lastAudioOffset + (audioPacket.presentationTimeStamp / 1000)) < delay) {
+                            if (offset - lastAudioOffset < Math.max(delay, LATE_AUDIO_MS)) {
                                 audioDecoder.decodeSample(packet, audioPacket.headLength(), packet.length - audioPacket.headLength(),
                                         0, audioPacket.flag.getFlag());
                             }
```

#### OA-QUICK-6.3 - Play runtime audio on a low-latency AudioTrack

```diff
--- a/android-client/app/src/main/java/org/client/scrcpy/decoder/AudioDecoder.java
+++ b/android-client/app/src/main/java/org/client/scrcpy/decoder/AudioDecoder.java
@@ -1,8 +1,8 @@
 package org.client.scrcpy.decoder;
 
+import android.media.AudioAttributes;
 import android.media.AudioFormat;
-import android.media.AudioManager;
 import android.media.AudioTrack;
 import android.media.MediaCodec;
 import android.media.MediaFormat;
@@ -34,6 +34,23 @@ public class AudioDecoder {
     private void initAudioTrack() {
         int bufferSizeInBytes = AudioTrack.getMinBufferSize(SAMPLE_RATE, AudioFormat.CHANNEL_OUT_STEREO, AudioFormat.ENCODING_PCM_16BIT);
-        audioTrack = new AudioTrack(AudioManager.STREAM_MUSIC, SAMPLE_RATE, AudioFormat.CHANNEL_OUT_STEREO, AudioFormat.ENCODING_PCM_16BIT,
-                bufferSizeInBytes, AudioTrack.MODE_STREAM);
+        // The fast mixer keeps sound in step with the picture, which is shown
+        // as soon as it is decoded. Two AAC frames (2 x 4096 bytes) absorb jitter.
+        audioTrack = new AudioTrack.Builder()
+                .setAudioAttributes(new AudioAttributes.Builder()
+                        .setUsage(AudioAttributes.USAGE_MEDIA)
+                        .setContentType(AudioAttributes.CONTENT_TYPE_UNKNOWN)
+                        .build())
+                .setAudioFormat(new AudioFormat.Builder()
+                        .setSampleRate(SAMPLE_RATE)
+                        .setChannelMask(AudioFormat.CHANNEL_OUT_STEREO)
+                        .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
+                        .build())
+                .setBufferSizeInBytes(Math.max(bufferSizeInBytes, 2 * 4096))
+                .setTransferMode(AudioTrack.MODE_STREAM)
+                .setPerformanceMode(AudioTrack.PERFORMANCE_MODE_LOW_LATENCY)
+                .build();
     }
```

#### OA-QUICK-6.5 - Dexpreopt the bundled F-Droid client instead of running it JIT-only on every fresh runtime

```diff
--- a/deploy/aosp/device/virtroid/Android.bp
+++ b/deploy/aosp/device/virtroid/Android.bp
@@ -11,7 +11,6 @@ android_app_import {
     // Installed exactly as signed: the build must not realign or re-sign it.
     preprocessed: true,
     product_specific: true,
-    dex_preopt: {
-        enabled: false,
-    },
+    // Compiled ahead of time like the image's other apps: the odex and vdex
+    // go beside the APK in oat/; the APK stays as F-Droid signed it.
 }
```

#### OA-QUICK-6.7 - Apply key-frame requests straight away instead of after the next output buffer

```diff
--- a/third_party/scrcpy-server/src/main/java/org/server/scrcpy/ScreenEncoder.java
+++ b/third_party/scrcpy-server/src/main/java/org/server/scrcpy/ScreenEncoder.java
@@ -36,4 +36,7 @@
     private final AtomicBoolean rotationChanged = new AtomicBoolean();
 
     private final AtomicBoolean requestKeyFrame = new AtomicBoolean(false);
+
+    // The codec now encoding, so the control thread can ask it for a key frame.
+    private volatile MediaCodec activeCodec;
 
@@ -122,3 +125,14 @@
     public void asyncRequestKeyFrame() {
+        MediaCodec codec = activeCodec;
+        if (codec != null) {
+            try {
+                Bundle b = new Bundle();
+                b.putInt(MediaCodec.PARAMETER_KEY_REQUEST_SYNC_FRAME, 0);
+                codec.setParameters(b);
+                return;
+            } catch (IllegalStateException e) {
+                // Being replaced: the encode loop asks the next codec.
+            }
+        }
         requestKeyFrame.set(true);
     }
@@ -191,5 +205,6 @@
                     surface = codec.createInputSurface();
                     capture.start(surface);
                     codec.start();
+                    activeCodec = codec;
 
                     alive = encode(codec, outputStream);
@@ -206,3 +221,4 @@
                 } finally {
                     Log.d("ScreenCapture", "帧处理 finally 退出了");
+                    activeCodec = null;
                     codec.stop();
```

#### OA-QUICK-6.9 - Stop starting LiveDisplay, Health and Profiles services that components.md cuts and nothing in the image drives

```diff
--- a/deploy/aosp/device/virtroid/overlay/lineage-sdk/lineage/res/res/values/config.xml
+++ b/deploy/aosp/device/virtroid/overlay/lineage-sdk/lineage/res/res/values/config.xml
@@ -1,14 +1,12 @@
 <?xml version="1.0" encoding="utf-8"?>
 <resources>
-    <!-- LineageOS's services without Trust. Its only screens are in
-         LineageParts, which components.md cuts, so the "Discover Trust"
-         notification it posted on every new runtime led nowhere. -->
+    <!-- LineageOS's services without Trust, Profiles, LiveDisplay or Health.
+         Trust's and Profiles' only screens are in LineageParts, which
+         components.md cuts; LiveDisplay and charging control have no display
+         hardware or battery to drive (components.md, Cut). -->
     <string-array name="config_externalLineageServices">
-        <item>org.lineageos.platform.internal.ProfileManagerService</item>
         <item>org.lineageos.platform.internal.LineageHardwareService</item>
-        <item>org.lineageos.platform.internal.display.LiveDisplayService</item>
         <item>org.lineageos.platform.internal.LineageSettingsService</item>
         <item>org.lineageos.platform.internal.LineageGlobalActionsService</item>
-        <item>org.lineageos.platform.internal.health.HealthInterfaceService</item>
     </string-array>
 </resources>
```

#### OA-QUICK-6.11 - Read captured photos and videos off the main thread

```diff
--- a/android-client/app/src/main/java/io/virtroid/client/SessionActivity.kt
+++ b/android-client/app/src/main/java/io/virtroid/client/SessionActivity.kt
@@ -501,6 +501,7 @@ class SessionActivity : AppCompatActivity() {
         lifecycleScope.launch {
             runCatching {
-                val bytes = candidate.readBytes()
+                // Up to 32 MiB: read it off the main thread the viewer draws on.
+                val bytes = withContext(Dispatchers.IO) { candidate.readBytes() }
                 if (video) {
                     api.importRuntimeVideo(
```

#### OA-QUICK-6.12 - Wait longer for a decoder input buffer before forcing a key frame

```diff
--- a/android-client/app/src/main/java/org/client/scrcpy/decoder/VideoDecoder.java
+++ b/android-client/app/src/main/java/org/client/scrcpy/decoder/VideoDecoder.java
@@ -16,5 +16,7 @@ public class VideoDecoder {
     // Bounded waits keep the feeder and the renderer from spinning while never
     // holding up codec reconfiguration for longer than one wait.
-    private static final long INPUT_TIMEOUT_US = 10_000L;
+    // A missed input buffer costs a key frame from the runtime's software
+    // encoder, so ride out short decoder stalls instead.
+    private static final long INPUT_TIMEOUT_US = 50_000L;
     private static final long OUTPUT_TIMEOUT_US = 10_000L;
```

#### OA-QUICK-6.13 - Fix the second finger's coordinates on pointer down and up

```diff
--- a/android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java
+++ b/android-client/app/src/main/java/org/client/scrcpy/Scrcpy.java
@@ -421,7 +421,8 @@ public class Scrcpy extends Service {
             case MotionEvent.ACTION_DOWN: // 第一个手指按下
             case MotionEvent.ACTION_POINTER_DOWN: // 中间的手指按下
             default:
-                sendTouchEvent(touch_event.getAction(), touch_event.getButtonState(), (int) (touch_event.getX() * realW / displayW), (int) (touch_event.getY() * realH / displayH), pointerId);
+                // The pointer that went down or up is at actionIndex, not index 0.
+                sendTouchEvent(touch_event.getAction(), touch_event.getButtonState(), (int) (touch_event.getX(actionIndex) * realW / displayW), (int) (touch_event.getY(actionIndex) * realH / displayH), pointerId);
                 break;
 
         }
```

#### OA-QUICK-6.16 - Start the first automatic reconnect at the initial delay, not double it

```diff
--- a/android-client/app/src/main/java/io/virtroid/client/SessionActivity.kt
+++ b/android-client/app/src/main/java/io/virtroid/client/SessionActivity.kt
@@ -179,6 +179,4 @@ class SessionActivity : AppCompatActivity() {
                 if (!endingSession) {
                     viewerSurfaceResumeJob?.cancel()
                     viewerSurfaceResumeJob = null
-                    viewerReconnectDelayMs =
-                        (viewerReconnectDelayMs * 2).coerceAtMost(VIEWER_RECONNECT_MAX_DELAY_MS)
                     appLogs.error("Session stream disconnected: $message", "session")
@@ -858,6 +856,10 @@ class SessionActivity : AppCompatActivity() {
         binding.connectionDot.setBackgroundResource(R.drawable.bg_dot_accent)
         VirtroidMotion.setStatusPulse(binding.connectionDot, active = true)
-        if (!endingSession && !sessionUnavailable && sessionHost == null && viewerSurface != null) {
-            retryViewerConnection(viewerReconnectDelayMs)
+        if (!endingSession && !sessionUnavailable && sessionHost == null && viewerSurface != null &&
+            viewerReconnectJob?.isActive != true
+        ) {
+            val delayMs = viewerReconnectDelayMs
+            viewerReconnectDelayMs = (delayMs * 2).coerceAtMost(VIEWER_RECONNECT_MAX_DELAY_MS)
+            retryViewerConnection(delayMs)
         }
     }
```

#### OA-QUICK-6.18 - Reuse one AES-GCM Cipher and fixed buffers per viewer stream on Android

```diff
--- a/android-client/app/src/main/java/org/client/scrcpy/crypto/ViewerEncryption.java
+++ b/android-client/app/src/main/java/org/client/scrcpy/crypto/ViewerEncryption.java
@@ -3,7 +3,6 @@
 import android.text.TextUtils;
 import android.util.Base64;
 
-import java.io.ByteArrayInputStream;
 import java.io.ByteArrayOutputStream;
 import java.io.EOFException;
 import java.io.IOException;
@@ -249,14 +248,19 @@
     private static byte[] readFully(InputStream input, int length) throws IOException {
         byte[] payload = new byte[length];
+        readFully(input, payload, length);
+        return payload;
+    }
+
+    private static void readFully(InputStream input, byte[] payload, int length) throws IOException {
         int offset = 0;
         while (offset < length) {
             int read = input.read(payload, offset, length - offset);
             if (read < 0) {
                 throw new EOFException();
             }
             offset += read;
         }
-        return payload;
     }
@@ -282,53 +286,66 @@
     private static final class EncryptedInputStream extends InputStream {
         private final InputStream input;
-        private final byte[] key;
-        private ByteArrayInputStream plaintext = new ByteArrayInputStream(new byte[0]);
+        private final SecretKeySpec key;
+        // One cipher and fixed buffers for the stream's life: video and audio
+        // arrive as a hundred or more frames a second.
+        private final Cipher cipher;
+        private final byte[] lengthBytes = new byte[4];
+        private final byte[] ciphertext = new byte[MAX_CIPHER_FRAME];
+        private final byte[] plaintext = new byte[MAX_PLAIN_FRAME];
+        private int position = 0;
+        private int limit = 0;
         private long sequence = 0;
 
-        EncryptedInputStream(InputStream input, byte[] key) {
+        EncryptedInputStream(InputStream input, byte[] key) throws GeneralSecurityException {
             this.input = input;
-            this.key = key;
+            this.key = new SecretKeySpec(key, "AES");
+            this.cipher = Cipher.getInstance("AES/GCM/NoPadding");
         }
 
         @Override
         public int read() throws IOException {
-            byte[] one = new byte[1];
-            int read = read(one, 0, 1);
-            return read < 0 ? -1 : one[0] & 0xff;
+            while (position == limit) {
+                readFrame();
+            }
+            return plaintext[position++] & 0xff;
         }
 
         @Override
         public int read(byte[] buffer, int offset, int length) throws IOException {
             if (length == 0) {
                 return 0;
             }
-            while (plaintext.available() == 0) {
+            while (position == limit) {
                 readFrame();
             }
-            return plaintext.read(buffer, offset, length);
+            int count = Math.min(length, limit - position);
+            System.arraycopy(plaintext, position, buffer, offset, count);
+            position += count;
+            return count;
         }
 
         @Override
         public int available() throws IOException {
-            return plaintext.available();
+            return limit - position;
         }
 
         private void readFrame() throws IOException {
-            byte[] lengthBytes = readFully(input, 4);
+            readFully(input, lengthBytes, 4);
             int frameLength = ((lengthBytes[0] & 0xff) << 24)
                 | ((lengthBytes[1] & 0xff) << 16)
                 | ((lengthBytes[2] & 0xff) << 8)
                 | (lengthBytes[3] & 0xff);
             if (frameLength <= 0 || frameLength > MAX_CIPHER_FRAME) {
                 throw new IOException("invalid encrypted frame length: " + frameLength);
             }
-            byte[] ciphertext = readFully(input, frameLength);
+            readFully(input, ciphertext, frameLength);
+            position = 0;
+            limit = 0;
             try {
-                Cipher cipher = Cipher.getInstance("AES/GCM/NoPadding");
-                cipher.init(Cipher.DECRYPT_MODE, new SecretKeySpec(key, "AES"), new GCMParameterSpec(128, nonce(sequence++)));
-                plaintext = new ByteArrayInputStream(cipher.doFinal(ciphertext));
+                cipher.init(Cipher.DECRYPT_MODE, key, new GCMParameterSpec(128, nonce(sequence++)));
+                limit = cipher.doFinal(ciphertext, 0, frameLength, plaintext, 0);
             } catch (GeneralSecurityException e) {
                 throw new IOException("decrypt viewer frame", e);
             }
         }
     }
 
     private static final class EncryptedOutputStream extends OutputStream {
         private final OutputStream output;
-        private final byte[] key;
+        private final SecretKeySpec key;
+        private final Cipher cipher;
+        private final byte[] frame = new byte[4 + MAX_CIPHER_FRAME];
         private long sequence = 0;
 
-        EncryptedOutputStream(OutputStream output, byte[] key) {
+        EncryptedOutputStream(OutputStream output, byte[] key) throws GeneralSecurityException {
             this.output = output;
-            this.key = key;
+            this.key = new SecretKeySpec(key, "AES");
+            this.cipher = Cipher.getInstance("AES/GCM/NoPadding");
         }
@@ -352,26 +369,20 @@
         public synchronized void write(byte[] buffer, int offset, int length) throws IOException {
             int written = 0;
             while (written < length) {
                 int chunk = Math.min(MAX_PLAIN_FRAME, length - written);
-                byte[] plaintext = Arrays.copyOfRange(buffer, offset + written, offset + written + chunk);
-                byte[] ciphertext;
+                int sealed;
                 try {
-                    Cipher cipher = Cipher.getInstance("AES/GCM/NoPadding");
-                    cipher.init(Cipher.ENCRYPT_MODE, new SecretKeySpec(key, "AES"), new GCMParameterSpec(128, nonce(sequence++)));
-                    ciphertext = cipher.doFinal(plaintext);
+                    cipher.init(Cipher.ENCRYPT_MODE, key, new GCMParameterSpec(128, nonce(sequence++)));
+                    sealed = cipher.doFinal(buffer, offset + written, chunk, frame, 4);
                 } catch (GeneralSecurityException e) {
                     throw new IOException("encrypt viewer frame", e);
                 }
                 // One write per frame: over TLS each write becomes its own
                 // record, so writing the length byte by byte cost five records.
-                byte[] frame = new byte[4 + ciphertext.length];
-                frame[0] = (byte) (ciphertext.length >>> 24);
-                frame[1] = (byte) (ciphertext.length >>> 16);
-                frame[2] = (byte) (ciphertext.length >>> 8);
-                frame[3] = (byte) ciphertext.length;
-                System.arraycopy(ciphertext, 0, frame, 4, ciphertext.length);
-                output.write(frame);
+                frame[0] = (byte) (sealed >>> 24);
+                frame[1] = (byte) (sealed >>> 16);
+                frame[2] = (byte) (sealed >>> 8);
+                frame[3] = (byte) sealed;
+                output.write(frame, 0, 4 + sealed);
                 written += chunk;
             }
         }
```

#### OA-QUICK-6.19 - Write each viewercrypt frame in one syscall from reusable buffers

```diff
--- a/backend/cmd/viewercrypt/main.go
+++ b/backend/cmd/viewercrypt/main.go
@@ -468,8 +468,14 @@ type encryptedConn struct {
 	writeAEAD cipher.AEAD
 	readSeq   uint64
 	writeSeq  uint64
-	readBuf   bytes.Buffer
+	// readFrame holds one ciphertext frame, decrypted in place; pending is
+	// the part of its plaintext Read has not returned yet.
+	readFrame []byte
+	pending   []byte
 	writeMu   sync.Mutex
+	// writeFrame is one length-prefixed ciphertext frame, sent in one write.
+	writeFrame []byte
 }
 
 func newEncryptedConn(conn net.Conn, readKey, writeKey []byte) *encryptedConn {
@@ -490,14 +496,16 @@ func newEncryptedConn(conn net.Conn, readKey, writeKey []byte) *encryptedConn {
 		panic(err)
 	}
 	return &encryptedConn{
-		Conn:      conn,
-		readAEAD:  readAEAD,
-		writeAEAD: writeAEAD,
+		Conn:       conn,
+		readAEAD:   readAEAD,
+		writeAEAD:  writeAEAD,
+		readFrame:  make([]byte, maxCipherFrame),
+		writeFrame: make([]byte, 0, 4+maxCipherFrame),
 	}
 }
 
 func (c *encryptedConn) Read(p []byte) (int, error) {
-	for c.readBuf.Len() == 0 {
+	for len(c.pending) == 0 {
 		var lengthBytes [4]byte
 		if _, err := io.ReadFull(c.Conn, lengthBytes[:]); err != nil {
 			return 0, err
@@ -506,18 +514,20 @@ func (c *encryptedConn) Read(p []byte) (int, error) {
 		if length <= 0 || length > maxCipherFrame {
 			return 0, fmt.Errorf("invalid encrypted frame length %d", length)
 		}
-		ciphertext := make([]byte, length)
+		ciphertext := c.readFrame[:length]
 		if _, err := io.ReadFull(c.Conn, ciphertext); err != nil {
 			return 0, err
 		}
-		plaintext, err := c.readAEAD.Open(nil, frameNonce(c.readSeq), ciphertext, nil)
+		plaintext, err := c.readAEAD.Open(ciphertext[:0], frameNonce(c.readSeq), ciphertext, nil)
 		if err != nil {
 			return 0, err
 		}
 		c.readSeq++
-		c.readBuf.Write(plaintext)
+		c.pending = plaintext
 	}
-	return c.readBuf.Read(p)
+	n := copy(p, c.pending)
+	c.pending = c.pending[n:]
+	return n, nil
 }
 
 func (c *encryptedConn) Write(p []byte) (int, error) {
@@ -530,16 +540,13 @@ func (c *encryptedConn) Write(p []byte) (int, error) {
 		if end > len(p) {
 			end = len(p)
 		}
-		ciphertext := c.writeAEAD.Seal(nil, frameNonce(c.writeSeq), p[written:end], nil)
+		// Length and ciphertext in one write: the node makes each read it gets
+		// into its own TLS record and TCP segment to the phone.
+		frame := c.writeAEAD.Seal(c.writeFrame[:4], frameNonce(c.writeSeq), p[written:end], nil)
 		c.writeSeq++
-
-		var lengthBytes [4]byte
-		binary.BigEndian.PutUint32(lengthBytes[:], uint32(len(ciphertext)))
-		if _, err := c.Conn.Write(lengthBytes[:]); err != nil {
-			return written, err
-		}
-		if _, err := c.Conn.Write(ciphertext); err != nil {
+		binary.BigEndian.PutUint32(frame[:4], uint32(len(frame)-4))
+		if _, err := c.Conn.Write(frame); err != nil {
 			return written, err
 		}
 		written = end
```

#### OA-QUICK-6.20 - Ship AMD's ARK/ASK chains in the image instead of fetching them from AMD KDS on every VM boot

```diff
--- a/backend/cmd/virtnoded/snp_attestation.go
+++ b/backend/cmd/virtnoded/snp_attestation.go
@@ -164,11 +164,18 @@ func fetchAMD(ctx context.Context, client *http.Client, url string) ([]byte, error) {
 
 // cachedAMD reads an AMD certificate from cacheDir, fetching it once. VCEKs
 // are fixed per chip and TCB, so the cache never goes stale.
-func cachedAMD(ctx context.Context, client *http.Client, cacheDir, name, url string) ([]byte, error) {
+// bundledDir, when set, holds AMD's public certificate chains shipped in the
+// measured image, so a boot need not wait on AMD's key service for them.
+func cachedAMD(ctx context.Context, client *http.Client, cacheDir, bundledDir, name, url string) ([]byte, error) {
 	path := filepath.Join(cacheDir, name)
 	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
 		return data, nil
 	}
+	if bundledDir != "" {
+		if data, err := os.ReadFile(filepath.Join(bundledDir, name)); err == nil && len(data) > 0 {
+			return data, nil
+		}
+	}
 	data, err := fetchAMD(ctx, client, url)
 	if err != nil {
 		return nil, err
@@ -182,11 +189,12 @@ func cachedAMD(ctx context.Context, client *http.Client, cacheDir, name, url string) ([]byte, error) {
 // attestationSource is where buildSNPAttestation gets reports and AMD
 // certificates; tests replace both.
 type attestationSource struct {
-	report   func(reportData [64]byte) ([]byte, error)
-	client   *http.Client
-	kdsBase  string
-	cacheDir string
-	product  string
+	report     func(reportData [64]byte) ([]byte, error)
+	client     *http.Client
+	kdsBase    string
+	cacheDir   string
+	bundledDir string
+	product    string
 }
@@ -221,7 +229,7 @@ func buildSNPReport(ctx context.Context, source attestationSource, reportData [64]byte) (snpAttestation, error) {
 	for _, candidate := range candidates {
 		url := vcekURL(source.kdsBase, candidate, report)
 		vcekName := fmt.Sprintf("vcek-%x.der", sha256.Sum256([]byte(url)))
-		vcek, err = cachedAMD(ctx, source.client, source.cacheDir, vcekName, url)
+		vcek, err = cachedAMD(ctx, source.client, source.cacheDir, "", vcekName, url)
 		if err == nil {
 			product = candidate
 			break
@@ -233,7 +241,7 @@ func buildSNPReport(ctx context.Context, source attestationSource, reportData [64]byte) (snpAttestation, error) {
 	if _, err := x509.ParseCertificate(vcek); err != nil {
 		return snpAttestation{}, fmt.Errorf("AMD KDS returned an invalid VCEK: %w", err)
 	}
-	chainPEM, err := cachedAMD(ctx, source.client, source.cacheDir, "cert-chain-"+strings.ToLower(product)+".pem",
+	chainPEM, err := cachedAMD(ctx, source.client, source.cacheDir, source.bundledDir, "cert-chain-"+strings.ToLower(product)+".pem",
 		source.kdsBase+"/"+product+"/cert_chain")
 	if err != nil {
 		return snpAttestation{}, fmt.Errorf("fetch AMD certificate chain: %w", err)
@@ -282,6 +290,7 @@ func (n *nodeAgent) attestNode(ctx context.Context, spkiDER []byte) {
 		kdsBase:  amdKDSBaseURL,
 		cacheDir: filepath.Join(n.cfg.TLSDir, "amd"),
+		bundledDir: "/usr/share/virtroid/amd",
 		product:  n.cfg.SNPProduct,
 	}
```

#### OA-QUICK-7.2 - Run the app-lock PIN/passphrase check (2x PBKDF2 210k) off the main thread

```diff
--- a/android-client/app/src/main/java/io/virtroid/client/UnlockActivity.kt
+++ b/android-client/app/src/main/java/io/virtroid/client/UnlockActivity.kt
@@ -16,6 +16,7 @@ import androidx.core.view.isInvisible
 import androidx.core.view.isVisible
 import androidx.core.view.updatePadding
+import androidx.lifecycle.lifecycleScope
 import io.virtroid.client.data.AppLogStore
 import io.virtroid.client.data.AppSettingsStore
 import io.virtroid.client.data.SessionStore
@@ -24,6 +25,9 @@ import io.virtroid.client.security.enableSecureWindow
 import io.virtroid.client.ui.Notice
 import io.virtroid.client.ui.VirtroidMotion
+import kotlinx.coroutines.Dispatchers
+import kotlinx.coroutines.launch
+import kotlinx.coroutines.withContext
 
 class UnlockActivity : AppCompatActivity() {
@@ -136,12 +140,19 @@ class UnlockActivity : AppCompatActivity() {
             if (showLockoutIfNeeded()) {
                 rejectPin()
                 return
             }
-            if (appLockStore.verify(pinBuffer.toString())) {
-                acceptPin()
-            } else {
-                rejectPin()
-                toast(getString(R.string.lock_invalid_pin))
-            }
+            // verify() runs two 210,000-iteration PBKDF2 derivations and opens the vault.
+            inputLocked = true
+            val pin = pinBuffer.toString()
+            lifecycleScope.launch {
+                val matches = withContext(Dispatchers.Default) { appLockStore.verify(pin) }
+                if (matches) {
+                    acceptPin()
+                } else {
+                    rejectPin()
+                    toast(getString(R.string.lock_invalid_pin))
+                }
+            }
         }
     }
@@ -172,13 +183,18 @@ class UnlockActivity : AppCompatActivity() {
         if (showLockoutIfNeeded()) {
             return
         }
-        if (appLockStore.verify(value)) {
-            launchMain()
-        } else {
-            VirtroidMotion.rejectHaptic(binding.passphraseInput)
-            VirtroidMotion.shake(binding.passphraseInput)
-            toast(getString(R.string.lock_invalid_passphrase))
-        }
+        binding.unlockButton.isEnabled = false
+        lifecycleScope.launch {
+            val matches = withContext(Dispatchers.Default) { appLockStore.verify(value) }
+            binding.unlockButton.isEnabled = true
+            if (matches) {
+                launchMain()
+            } else {
+                VirtroidMotion.rejectHaptic(binding.passphraseInput)
+                VirtroidMotion.shake(binding.passphraseInput)
+                toast(getString(R.string.lock_invalid_passphrase))
+            }
+        }
     }
```

#### OA-QUICK-7.3 - Give the notification SSE stream a read timeout matched to the server's 15 s keepalive

```diff
--- a/android-client/app/src/main/java/io/virtroid/client/push/NotificationRelayService.kt
+++ b/android-client/app/src/main/java/io/virtroid/client/push/NotificationRelayService.kt
@@ -466,6 +466,8 @@
         private val STREAM_CLIENT = OkHttpClient.Builder()
             .certificatePinner(TlsPins.certificatePinner())
             .connectTimeout(15, TimeUnit.SECONDS)
-            .readTimeout(0, TimeUnit.MILLISECONDS)
+            // The server writes ": keepalive" every 15 s (notificationStreamHeartbeat);
+            // 45 s of silence means a dead connection to replace.
+            .readTimeout(45, TimeUnit.SECONDS)
             .callTimeout(0, TimeUnit.MILLISECONDS)
             .build()
```

#### OA-QUICK-7.5 - Stop the runtime list polling the same state twice and serially during a start

```diff
--- a/android-client/app/src/main/java/io/virtroid/client/MainActivity.kt
+++ b/android-client/app/src/main/java/io/virtroid/client/MainActivity.kt
@@ -48,6 +48,8 @@ import io.virtroid.client.ui.VirtroidMotion
 import kotlinx.coroutines.CancellationException
 import kotlinx.coroutines.Job
+import kotlinx.coroutines.async
+import kotlinx.coroutines.coroutineScope
 import kotlinx.coroutines.delay
 import kotlinx.coroutines.isActive
 import kotlinx.coroutines.launch
@@ -212,8 +214,12 @@ class MainActivity : AppCompatActivity() {
         refreshJob = lifecycleScope.launch {
             runCatching {
                 if (showBusy) appLogs.info("Refreshing runtime list", "runtime")
-                val entitlement = api.getEntitlement(baseUrl, accountId, deviceId)
-                val runtimeStates = api.listRuntimeStates(baseUrl, accountId, deviceId)
+                // Two independent reads: one round trip instead of two.
+                val (entitlement, runtimeStates) = coroutineScope {
+                    val entitlement = async { api.getEntitlement(baseUrl, accountId, deviceId) }
+                    val states = api.listRuntimeStates(baseUrl, accountId, deviceId)
+                    entitlement.await() to states
+                }
                 runtimeStates.forEach { snapshotRollbackGuard.verifyAndRecord(accountId, it.runtime) }
                 val runtimes = runtimeStates.map { it.runtime }
                 val stateByRuntimeId = runtimeStates.associateBy { it.runtime.id }
@@ -988,7 +994,9 @@ class MainActivity : AppCompatActivity() {
         runtimePollJob = lifecycleScope.launch {
             while (isActive) {
                 delay(RUNTIME_POLL_DELAY_MS)
-                refreshRuntimes(showBusy = false)
+                // A connect in progress already polls this runtime every 1-5 s
+                // (waitForRuntimeReady) or retries its start every 5 s.
+                if (connectJob?.isActive != true) refreshRuntimes(showBusy = false)
             }
         }
```

#### OA-QUICK-7.6 - Skip relay re-registration work and duplicate service starts on every MainActivity resume

```diff
--- a/android-client/app/src/main/java/io/virtroid/client/push/NotificationRelayManager.kt
+++ b/android-client/app/src/main/java/io/virtroid/client/push/NotificationRelayManager.kt
@@ -31,13 +31,15 @@ class NotificationRelayManager(context: Context) {
         if (accountId.isBlank() || deviceId.isBlank() || !baseUrl.startsWith("https://")) return
 
         val identity = NotificationRelayIdentityStore.RelayIdentity(baseUrl, accountId, deviceId)
+        // Already registered in this process with this identity and these keys.
+        if (identity == previousIdentity && identity == registeredIdentity) return
         val identityChanged = previousIdentity != null && previousIdentity != identity
         val encryptionPublicKey = PushEncryptionKeyStore(appContext).publicKeyMaterial()
         val relayPublicKey = NotificationRelayKeyStore().publicKeyMaterial()
         val registrationKey = listOf(baseUrl, accountId, deviceId, encryptionPublicKey, relayPublicKey).joinToString("\u0000")
 
-        identityStore.save(baseUrl, accountId, deviceId)
-        if (startRelay) startService()
+        if (identity != previousIdentity) identityStore.save(baseUrl, accountId, deviceId)
+        if (startRelay && previousIdentity == null) startService()
         synchronized(registrationLock) {
             if (registeredKey == registrationKey || !registrationsInFlight.add(registrationKey)) return
         }
@@ -51,7 +53,10 @@ class NotificationRelayManager(context: Context) {
                 )
             }.onSuccess {
-                synchronized(registrationLock) { registeredKey = registrationKey }
+                synchronized(registrationLock) {
+                    registeredKey = registrationKey
+                    registeredIdentity = identity
+                }
                 if (identityChanged) NotificationRelayService.reconnect(appContext)
@@ -73,6 +78,7 @@ class NotificationRelayManager(context: Context) {
         synchronized(registrationLock) {
             registeredKey = null
+            registeredIdentity = null
             registrationsInFlight.clear()
         }
     }
@@ -89,5 +95,8 @@ class NotificationRelayManager(context: Context) {
         @Volatile
         var registeredKey: String? = null
+
+        @Volatile
+        var registeredIdentity: NotificationRelayIdentityStore.RelayIdentity? = null
     }
 }
```

#### OA-QUICK-7.7 - Honour the daily update-check throttle that already exists (checkDue is never called)

```diff
--- a/android-client/app/src/main/java/io/virtroid/client/update/UpdatePrompt.kt
+++ b/android-client/app/src/main/java/io/virtroid/client/update/UpdatePrompt.kt
@@ -20,11 +20,14 @@ import kotlinx.coroutines.launch
 object UpdatePrompt {
     fun check(activity: AppCompatActivity, quiet: Boolean) {
         val logs = AppLogStore.get(activity)
+        val updater = AppUpdater(activity)
+        // The quiet startup check runs once a day; one the user asks for runs now.
+        if (quiet && !updater.checkDue()) return
         if (!quiet) {
             Notice.show(activity, activity.getString(R.string.update_checking))
         }
         activity.lifecycleScope.launch {
-            val release = runCatching { AppUpdater(activity).newerRelease() }
+            val release = runCatching { updater.newerRelease() }
                 .onFailure { logs.warn("Update check failed: ${it.message}", "update") }
```

#### OA-QUICK-7.9 - Stop allocating Paths every frame in the home-screen logo animation

```diff
--- a/android-client/app/src/main/java/io/virtroid/client/ui/AnimatedVirtroidMarkView.kt
+++ b/android-client/app/src/main/java/io/virtroid/client/ui/AnimatedVirtroidMarkView.kt
@@ -82,4 +82,11 @@ class AnimatedVirtroidMarkView @JvmOverloads constructor(
     private val energyMeasure = PathMeasure(energy, false)
     private val glint = polygon(145f, 110f, 170f, 110f, 240f, 325f, 215f, 325f)
+    // Built once: onDraw runs on every animation frame.
+    private val upperHighlight = Path().apply { moveTo(158f, 159f); lineTo(269f, 159f); lineTo(269f, 191f) }
+    private val middleHighlight = Path().apply { moveTo(269f, 199f); lineTo(269f, 206f); lineTo(159f, 246f) }
+    private val lowerHighlight = Path().apply {
+        moveTo(163f, 258f); lineTo(271f, 216f); lineTo(272f, 255f); lineTo(166f, 262f)
+    }
+    private val energySegment = Path()
 
     private val screenShader = LinearGradient(
@@ -183,11 +190,6 @@ class AnimatedVirtroidMarkView @JvmOverloads constructor(
             strokePaint.color = primaryHighlight
             strokePaint.alpha = 153
             strokePaint.strokeWidth = 2f
-            val highlight = Path().apply {
-                moveTo(158f, 159f)
-                lineTo(269f, 159f)
-                lineTo(269f, 191f)
-            }
-            canvas.drawPath(highlight, strokePaint)
+            canvas.drawPath(upperHighlight, strokePaint)
         }
     }
@@ -198,11 +200,6 @@ class AnimatedVirtroidMarkView @JvmOverloads constructor(
             strokePaint.color = primaryHighlight
             strokePaint.alpha = 90
             strokePaint.strokeWidth = 1f
-            val highlight = Path().apply {
-                moveTo(269f, 199f)
-                lineTo(269f, 206f)
-                lineTo(159f, 246f)
-            }
-            canvas.drawPath(highlight, strokePaint)
+            canvas.drawPath(middleHighlight, strokePaint)
         }
     }
@@ -213,12 +210,6 @@ class AnimatedVirtroidMarkView @JvmOverloads constructor(
             strokePaint.color = primaryHighlight
             strokePaint.alpha = 100
             strokePaint.strokeWidth = 2f
-            val highlight = Path().apply {
-                moveTo(163f, 258f)
-                lineTo(271f, 216f)
-                lineTo(272f, 255f)
-                lineTo(166f, 262f)
-            }
-            canvas.drawPath(highlight, strokePaint)
+            canvas.drawPath(lowerHighlight, strokePaint)
             drawFill(canvas, lowerEdge, null, primaryShadow)
         }
@@ -234,5 +225,5 @@ class AnimatedVirtroidMarkView @JvmOverloads constructor(
     private fun drawEnergy(canvas: Canvas, scale: Float) {
         if (phase !in 0.23f..0.60f) return
         val local = ((phase - 0.23f) / 0.37f).coerceIn(0f, 1f)
-        val segment = Path()
+        val segment = energySegment.apply { reset() }
         val end = energyMeasure.length * local
```

#### OA-QUICK-7.11 - Avoid redundant Keystore lookups per signed request

```diff
--- a/android-client/app/src/main/java/io/virtroid/client/security/DeviceIdentityStore.kt
+++ b/android-client/app/src/main/java/io/virtroid/client/security/DeviceIdentityStore.kt
@@ -77,12 +77,13 @@ class DeviceIdentityStore {
         deviceId: String,
         body: ByteArray,
     ): Map<String, String> {
-        publicKeyMaterial()
         return signedRequestHeaders(privateKey(), SIGNATURE_CONTEXT, method, requestUri, accountId, deviceId, body)
     }
 
     private fun privateKey(): PrivateKey {
         val keyStore = KeyStore.getInstance(ANDROID_KEYSTORE).apply { load(null) }
-        return keyStore.getKey(KEY_ALIAS, null) as PrivateKey
+        (keyStore.getKey(KEY_ALIAS, null) as? PrivateKey)?.let { return it }
+        // First use: create the key exactly as publicKeyMaterial() does.
+        return KeystoreKeyPolicy.generateSigningKey(KEY_ALIAS).private
     }
```

#### OA-QUICK-7.13 - Delete unused API and key-derivation methods

```diff
--- a/android-client/app/src/main/java/io/virtroid/client/security/IdentityPasswordStore.kt
+++ b/android-client/app/src/main/java/io/virtroid/client/security/IdentityPasswordStore.kt
@@ -79,11 +79,6 @@ class IdentityPasswordStore(context: Context) {
         )
     }
 
-    fun unlock(accountId: String, deviceId: String, password: String): String {
-        val blobAccessKey = IdentityCrypto.deriveBlobAccessKey(accountId, deviceId, password)
-        return cacheBlobAccessKey(accountId, deviceId, blobAccessKey)
-    }
-
     fun cacheBlobAccessKey(accountId: String, deviceId: String, blobAccessKey: String): String {
```

#### OA-QUICK-7.14 - Enable resource shrinking and keep only English resources in release

```diff
--- a/android-client/app/build.gradle.kts
+++ b/android-client/app/build.gradle.kts
@@ -77,6 +77,7 @@ android {
 
         release {
             isMinifyEnabled = true
+            isShrinkResources = true
             if (releaseSigningConfigured) {
                 signingConfig = signingConfigs.getByName("release")
             }
@@ -96,6 +97,11 @@ android {
     buildFeatures {
         viewBinding = true
         buildConfig = true
     }
+
+    // The app's strings are English only; libraries' other translations only bloat resources.arsc.
+    androidResources {
+        localeFilters += "en"
+    }
 }
```

#### OA-QUICK-8.1 - Prune old release bundles and backend images on the VPS

```diff
--- a/deploy/vps/release-on-vps.sh
+++ b/deploy/vps/release-on-vps.sh
@@ -140,4 +140,27 @@ VIRTROID_PROFILES="${profiles}" \
 trap - EXIT HUP INT TERM
 cleanup_stage
 
+# Keep the bundles and backend images of the newest five releases (rollback
+# targets; an older one is rebuilt from source if it is ever needed again).
+# Cleanup never fails a release that has already been applied.
+prune_old_release_artifacts() {
+  local old_sha tag
+  find "${artifact_root}" -mindepth 1 -maxdepth 1 -type d -regextype posix-extended \
+    -regex '.*/[0-9a-f]{40}' -printf '%T@ %f\n' | sort -rn | tail -n +6 |
+    while read -r _ old_sha; do
+      [ "${old_sha}" = "${source_sha}" ] && continue
+      find "${artifact_root}/${old_sha}" -xdev -depth -delete ||
+        printf 'warning: could not remove old bundle %s\n' "${old_sha}" >&2
+    done
+  docker image ls --format '{{.Repository}}:{{.Tag}}' virtroid-backend | while read -r tag; do
+    [[ "${tag}" =~ ^virtroid-backend:release-([0-9a-f]{40})$ ]] || continue
+    [ -d "${artifact_root}/${BASH_REMATCH[1]}" ] && continue
+    # Refused while any container, running or stopped, still uses it.
+    docker image rm "${tag}" >/dev/null 2>&1 || true
+  done
+  docker builder prune -f --filter until=168h >/dev/null 2>&1 || true
+}
+prune_old_release_artifacts || printf 'warning: release artifact cleanup did not finish\n' >&2
+
 printf 'VPS-local release completed source=%s bundle=%s\n' "${source_sha}" "${bundle_dir}"
```

#### OA-QUICK-8.2 - Fit container memory limits to the VPS and size indexd from measured use

```diff
--- a/deploy/vps/docker-compose.yml
+++ b/deploy/vps/docker-compose.yml
@@ -12,6 +12,9 @@ services:
     volumes:
       - postgres-data:/var/lib/postgresql
     mem_limit: "${POSTGRES_MEMORY_LIMIT:-1g}"
+    # The control plane's state: keep it out of the OOM killer's first picks.
+    mem_reservation: "${POSTGRES_MEMORY_RESERVATION:-512m}"
+    oom_score_adj: -500
     cpus: "${POSTGRES_CPU_LIMIT:-2.0}"
     pids_limit: ${POSTGRES_PIDS_LIMIT:-256}
```

#### OA-QUICK-8.3 - Keep Docker on the classic overlay2 store in the VM so docker load writes the image once

```diff
--- a/deploy/aleph/nix/rootfs.nix
+++ b/deploy/aleph/nix/rootfs.nix
@@ -126,6 +126,11 @@ pkgs.runCommand "virtroid-rootfs.erofs" {
   install -m 0755 ${vmInit} sbin/init
   install -m 0600 ${assets}/node.env etc/virtroid/node.env
   install -m 0644 ${torrc} etc/tor/torrc
+  # Docker's classic overlay2 store: `docker load` unpacks each layer once,
+  # where the containerd image store also keeps every layer tar as a blob.
+  mkdir -p etc/docker
+  printf '{"storage-driver":"overlay2","features":{"containerd-snapshotter":false}}\n' \
+    > etc/docker/daemon.json
   install -m 0644 ${runtimeImageTar} usr/share/virtroid/runtime-image.tar
   # The image this root carries is the only one the node may run, and its
   # Android release is the one personas claim.
```

#### OA-QUICK-8.6 - Turn on Gradle's build cache and parallel execution in the Android CI job

```diff
--- a/.github/workflows/ci.yml
+++ b/.github/workflows/ci.yml
@@ -108,7 +108,7 @@ jobs:
 
       - name: Unit tests, lint, debug build, and release manifest gate
         run: >-
-          ./gradlew --no-daemon
+          ./gradlew --no-daemon --build-cache --parallel
           :app:testDebugUnitTest
           :app:lintDebug
           :app:lintRelease
```

#### OA-DEEP-6.1 - Declare the encoder's real 30 fps: at 60 fps C2SoftAvcEnc spends about half the requested bitrate and doubles the IDR interval

```diff
--- a/third_party/scrcpy-server/src/main/java/org/server/scrcpy/ScreenEncoder.java
+++ b/third_party/scrcpy-server/src/main/java/org/server/scrcpy/ScreenEncoder.java
@@ -26,10 +26,13 @@
 
 public class ScreenEncoder implements Device.RotationListener {
 
-    private static final int DEFAULT_FRAME_RATE = 60; // fps
+    // The runtime's display rate: virtnoded boots the container with
+    // androidboot.redroid_fps=30. C2SoftAvcEnc budgets bits per frame and
+    // counts the key-frame interval in frames from this value.
+    private static final int DEFAULT_FRAME_RATE = 30; // fps
     private static final int DEFAULT_I_FRAME_INTERVAL = 10; // seconds
 
-    private static final int REPEAT_FRAME_DELAY = 6; // repeat after 6 frames
+    private static final long REPEAT_FRAME_DELAY_US = 100_000; // repeat the last frame after 100 ms
 
     private static final int MICROSECONDS_IN_ONE_SECOND = 1_000_000;
 
@@ -74,6 +77,6 @@
         }
 
         // display the very first frame, and recover from bad quality when no new frames
-        format.setLong(MediaFormat.KEY_REPEAT_PREVIOUS_FRAME_AFTER, MICROSECONDS_IN_ONE_SECOND * REPEAT_FRAME_DELAY / frameRate); // µs
+        format.setLong(MediaFormat.KEY_REPEAT_PREVIOUS_FRAME_AFTER, REPEAT_FRAME_DELAY_US); // µs
         return format;
     }
```

#### OA-DEEP-6.3 - Add a jitter buffer to MicrophoneInjector instead of writing 20 ms of silence whenever a frame is late

```diff
--- a/third_party/scrcpy-server/src/main/java/org/server/scrcpy/audio/MicrophoneInjector.java
+++ b/third_party/scrcpy-server/src/main/java/org/server/scrcpy/audio/MicrophoneInjector.java
@@ -45,6 +45,8 @@
     private static final int RULE_MATCH_ATTRIBUTE_CAPTURE_PRESET = 2;
     private static final int MIX_ROLE_INJECTOR = 1;
     private static final int ROUTE_FLAG_LOOP_BACK = 2;
     private static final int AUDIO_POLICY_REGISTER_SUCCESS = 0;
+    // Insert silence only when the track holds less than this much unplayed audio (10 ms).
+    private static final int UNDERRUN_GUARD_FRAMES = SAMPLE_RATE / 100;
 
@@ -169,9 +171,20 @@
     private void writeAudio() {
         byte[] silence = new byte[FRAME_BYTES];
+        int framesWritten = 0; // int on purpose: wraps together with getPlaybackHeadPosition()
         while (running.get()) {
             try {
-                byte[] frame = demanded.get() ? frames.poll(20, TimeUnit.MILLISECONDS) : null;
+                byte[] frame = null;
+                if (demanded.get()) {
+                    // Wait for the phone's next frame while the track still has audio to play,
+                    // instead of inserting 20 ms of silence whenever a frame is a little late.
+                    int queued = framesWritten - audioTrack.getPlaybackHeadPosition();
+                    long waitMs = Math.max(1L,
+                            (long) (queued - UNDERRUN_GUARD_FRAMES) * 1000L / SAMPLE_RATE);
+                    frame = frames.poll(waitMs, TimeUnit.MILLISECONDS);
+                }
                 byte[] output = frame == null ? silence : frame;
                 int offset = 0;
                 while (running.get() && offset < output.length) {
                     int written = audioTrack.write(output, offset, output.length - offset, AudioTrack.WRITE_BLOCKING);
                     if (written < 0) {
                         throw new IllegalStateException("AudioTrack write failed: " + written);
                     }
                     offset += written;
+                    framesWritten += written / 2; // mono PCM 16-bit
                 }
```

## Commands

Check that a proposed diff applies, then apply it (paste one diff block into `change.diff`):

```bash
git apply --check change.diff
```

```bash
git apply change.diff
```

Backend unit, race and vet, as CI runs them, from `backend/` (the integration tests need a Postgres, as in CI):

```bash
cd backend && VIRTROID_TEST_DATABASE_URL='postgres://virtroid:ci-postgres-password@127.0.0.1:5432/virtroid?sslmode=disable' go test -p 1 -count=1 ./...
```

```bash
cd backend && go test -p 1 -race -count=1 ./... && go vet ./... && go build ./cmd/...
```

Go benchmarks and a CPU profile for one package (example: the snapshot code):

```bash
cd backend && go test -run '^$' -bench . -benchmem -cpuprofile cpu.out ./cmd/virtnoded && go tool pprof -top cpu.out
```

Android unit tests and lint, as CI runs them:

```bash
cd android-client && ./gradlew --no-daemon :app:testDebugUnitTest :app:lintDebug
```

Operator console type check and build:

```bash
cd operator-console && npm ci && npm run build
```

Deployment static checks, as CI runs them:

```bash
bash deploy/vps/test-env-safety.sh && bash deploy/vps/test-compose-config.sh
```

Runtime VM image inputs, as CI builds them:

```bash
nix --extra-experimental-features 'nix-command flakes' build --no-link --print-build-logs "git+file://$PWD?dir=deploy/aleph/nix#virtroid-node"
```

Query baselines on the control-plane Postgres (OA-VAL-1.1), run on the VPS from the deployment directory with its .env. `pg_stat_statements` must be in `shared_preload_libraries`:

```bash
docker compose -f deploy/vps/docker-compose.yml exec postgres psql -U virtroid -d virtroid -c "SELECT calls, round(total_exec_time) AS total_ms, round(mean_exec_time::numeric, 2) AS mean_ms, left(query, 120) FROM pg_stat_statements ORDER BY total_exec_time DESC LIMIT 25"
```

## Quality Assurance Task Checklist

- [x] All relevant optimization categories have been inspected. Not covered: the planned gap round on upgrade-boot cost, runtime composition and the VM memory budget.
- [x] Each finding includes evidence, severity, a concrete fix and an impact estimate.
- [x] Quick wins are separated from deeper optimizations by implementation effort.
- [x] Tradeoffs and risks are documented for every recommendation.
- [x] A validation plan with benchmarks and metrics exists.
- [x] Correctness is addressed for every proposed optimization: each task has a Correctness line, and every task was reviewed for fix safety.
- [x] Recommendations are prioritized by ROI (severity over effort) within each area.
- [x] Dead code and reuse opportunities are classified with removal safety ratings.
- [x] All included diffs pass `git apply --check` at c395011.
