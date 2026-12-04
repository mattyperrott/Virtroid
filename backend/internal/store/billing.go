package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"time"
)

// ErrRuntimeBalance means a paid account's USDT balance cannot cover starting
// or using a runtime.
var ErrRuntimeBalance = errors.New("the account's USDT balance is too low")

// RuntimeBalanceInsufficientCode is the API code for ErrRuntimeBalance.
const RuntimeBalanceInsufficientCode = "runtime_balance_insufficient"

// Pricing is what paid accounts are charged, in millionths of a USDT. Zero
// prices leave charging off.
//
// RuntimeHourMicro is charged per hour of the account's own runtime VM, from
// when it is asked for until it is deleted, since that is what it costs to
// keep; a runtime running on that VM costs nothing more. A runtime on a node
// that is not one of the account's own VMs is charged the same price per
// hour it runs.
type Pricing struct {
	RuntimeHourMicro     int64
	StorageGiBMonthMicro int64
}

// Enabled reports whether paid accounts are charged.
func (p Pricing) Enabled() bool {
	return p.RuntimeHourMicro > 0 || p.StorageGiBMonthMicro > 0
}

// MinimumStartMicro is the balance a paid account needs to start a runtime:
// ten minutes of runtime or VM time.
func (p Pricing) MinimumStartMicro() int64 {
	return p.RuntimeHourMicro / 6
}

// UnfundedBelowMicro is the balance under which a paid account cannot start
// a runtime. Its balance would pay for a new VM for less than ten minutes,
// and a wipe or deletion asks for one without that check, so such an account
// shares the free trials' VMs. MeterUsage retires the VM of an account whose
// balance is used up. Zero while charging is off, when every paid account
// counts as funded.
func (p Pricing) UnfundedBelowMicro() int64 {
	if !p.Enabled() {
		return 0
	}
	return max(p.MinimumStartMicro(), 1)
}

// SetPricing sets what paid accounts are charged. Call it before serving.
func (s *Store) SetPricing(pricing Pricing) {
	s.pricing = pricing
}

// UsageResult is what one metering pass did.
type UsageResult struct {
	RuntimeCharges    int
	VMCharges         int
	StorageCharges    int
	TrialSeconds      int64
	StoppedRuntimeIDs []string
	// RetiredVMIDs are VMs retired because their account's balance is used up.
	RetiredVMIDs []string
}

// MeterUsage runs every minute. It adds the time trial accounts' runtimes ran
// to their trial, charges paid accounts for their VMs' time, the time of
// runtimes on other nodes and each day's storage, queues stops for runtimes
// whose trial hour or balance is used up, and retires the VMs of paid
// accounts whose balance is used up. Time is counted from where the last pass
// stopped, and charges accumulate into one ledger entry per runtime or VM and
// UTC hour and one per account and UTC month for storage, so passing again,
// or twice at once, never counts anything twice.
func (s *Store) MeterUsage(ctx context.Context) (UsageResult, error) {
	var result UsageResult
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()

	if result.RuntimeCharges, result.TrialSeconds, err = meterRuntimeTimeTX(ctx, tx, s.pricing.RuntimeHourMicro); err != nil {
		return result, fmt.Errorf("meter runtime time: %w", err)
	}
	if result.VMCharges, err = meterVMTimeTX(ctx, tx, s.pricing.RuntimeHourMicro); err != nil {
		return result, fmt.Errorf("meter VM time: %w", err)
	}
	if s.pricing.Enabled() {
		if result.StorageCharges, err = chargeStorageTX(ctx, tx, s.pricing.StorageGiBMonthMicro); err != nil {
			return result, fmt.Errorf("charge storage: %w", err)
		}
	}
	trialOver, err := queueRuntimeStopsTX(ctx, tx,
		`SELECT r.id
		   FROM runtimes r
		   JOIN account_entitlements e ON e.account_id = r.account_id
		  WHERE e.source = 'trial'
		    AND r.deleted_at IS NULL
		    AND r.desired_state = 'running'
		    AND e.trial_runtime_seconds_used >= e.trial_runtime_seconds
		    FOR UPDATE OF r SKIP LOCKED`,
		"trial runtime time used up",
		"Runtime stop queued because the trial's hour of running time is used up.",
	)
	if err != nil {
		return result, fmt.Errorf("stop runtimes out of trial time: %w", err)
	}
	result.StoppedRuntimeIDs = trialOver
	if s.pricing.Enabled() {
		withoutBalance, err := queueRuntimeStopsTX(ctx, tx,
			`SELECT r.id
			   FROM runtimes r
			   JOIN account_entitlements e ON e.account_id = r.account_id
			  WHERE e.source = 'paid'
			    AND r.deleted_at IS NULL
			    AND r.desired_state = 'running'
			    AND (SELECT COALESCE(SUM(l.amount_micro), 0) FROM account_ledger l WHERE l.account_id = r.account_id) <= 0
			    FOR UPDATE OF r SKIP LOCKED`,
			"USDT balance used up",
			"Runtime stop queued because the account's USDT balance is used up.",
		)
		if err != nil {
			return result, fmt.Errorf("stop runtimes without balance: %w", err)
		}
		result.StoppedRuntimeIDs = append(result.StoppedRuntimeIDs, withoutBalance...)
		if result.RetiredVMIDs, err = retireUnfundedVMsTX(ctx, tx); err != nil {
			return result, fmt.Errorf("retire VMs without balance: %w", err)
		}
	}
	return result, tx.Commit()
}

// retireUnfundedVMsTX retires the VMs of paid accounts whose balance is used
// up, once nothing of the account still needs them: the stops queued above
// first finish, saving the runtimes' data, and a wipe or deletion the account
// asked for runs to its end (it is charged like any other VM time). A
// runtime's snapshot stored only on the VM's own disk keeps it too, as with
// unused VMs, since retiring it would destroy the only copy. A VM another
// transaction holds is left for the next pass rather than waited for.
func retireUnfundedVMsTX(ctx context.Context, tx *sql.Tx) ([]string, error) {
	return queryStringColumnTX(ctx, tx,
		`WITH unfunded AS (
		     SELECT p.id FROM provisioned_vms p
		  WHERE p.desired = 'present' AND p.account_id IS NOT NULL
		    AND EXISTS (
		        SELECT 1 FROM account_entitlements e
		         WHERE e.account_id = p.account_id AND LOWER(TRIM(e.source)) = 'paid'
		    )
		    AND (SELECT COALESCE(SUM(l.amount_micro), 0) FROM account_ledger l WHERE l.account_id = p.account_id) <= 0
		    AND NOT EXISTS (
		        SELECT 1 FROM runtimes r
		         WHERE r.deleted_at IS NULL
		           AND (r.host_id = p.id OR r.blob_host_id = p.id
		                OR (r.account_id = p.account_id
		                    AND (r.desired_state IN ('running', 'deleted') OR r.wipe_requested)))
		    )
		    FOR UPDATE OF p SKIP LOCKED
		 )
		 UPDATE provisioned_vms p
		    SET desired = 'absent', retire_reason = 'unfunded'
		   FROM unfunded u
		  WHERE p.id = u.id
		  RETURNING p.id`,
	)
}

// meterVMTimeTX charges each paid account's VMs for the time since the last
// pass, or since the VM was asked for or handed to the account, until it is
// deleted. A VM Aleph has not yet accepted (still requested) costs nothing
// and isn't charged. A VM's time while its account is on a trial, or is an
// operator's, is passed over and never charged later.
func meterVMTimeTX(ctx context.Context, tx *sql.Tx, hourMicro int64) (int, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT p.id, p.account_id::text,
		        COALESCE(LOWER(TRIM(e.source)), '') = 'paid' AND a.id IS NOT NULL AND a.deleted_at IS NULL,
		        p.state, p.billed_through, LEAST(NOW(), COALESCE(p.deleted_at, NOW()))
		   FROM provisioned_vms p
		   LEFT JOIN accounts a ON a.id = p.account_id
		   LEFT JOIN account_entitlements e ON e.account_id = p.account_id
		  WHERE p.account_id IS NOT NULL
		    AND (p.deleted_at IS NULL OR p.billed_through < p.deleted_at)
		    FOR UPDATE OF p SKIP LOCKED`,
	)
	if err != nil {
		return 0, err
	}
	type due struct {
		vmID, accountID, state string
		paid                   bool
		since, until           time.Time
	}
	var vms []due
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.vmID, &d.accountID, &d.paid, &d.state, &d.since, &d.until); err != nil {
			rows.Close()
			return 0, err
		}
		vms = append(vms, d)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}

	charges := 0
	for _, d := range vms {
		if !d.until.After(d.since) {
			continue
		}
		if d.paid && d.state != ProvisionedVMRequested {
			for _, part := range splitByHour(d.since, d.until) {
				amount := mulDivRound(part.duration.Microseconds(), hourMicro, time.Hour.Microseconds())
				if amount <= 0 {
					continue
				}
				reference := "vm:" + d.vmID + ":" + part.start.Format("2006-01-02T15")
				if err := addUsageChargeTX(ctx, tx, d.accountID, "runtime", reference, amount); err != nil {
					return charges, err
				}
				charges++
			}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE provisioned_vms SET billed_through = $2 WHERE id = $1`,
			d.vmID, d.until,
		); err != nil {
			return charges, err
		}
	}
	return charges, nil
}

// meterRuntimeTimeTX counts the time each running runtime of a trial or paid
// account ran since the last pass or its start: into the trial for a trial
// account, as a charge for a paid one. Only time the node reports the runtime
// running counts; booting, or being down in error or on a lost node, does not.
// A paid account's runtime on one of its provisioned VMs is not charged: the
// VM's time is (meterVMTimeTX).
func meterRuntimeTimeTX(ctx context.Context, tx *sql.Tx, hourMicro int64) (int, int64, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT r.id::text, r.account_id::text, e.source, r.status,
		        GREATEST(COALESCE(r.billed_through, r.started_at), r.started_at), NOW(),
		        EXISTS (SELECT 1 FROM provisioned_vms p WHERE p.id = r.host_id)
		   FROM runtimes r
		   JOIN account_entitlements e ON e.account_id = r.account_id
		  WHERE e.source IN ('trial', 'paid')
		    AND r.deleted_at IS NULL
		    AND r.desired_state = 'running'
		    AND r.started_at IS NOT NULL
		    FOR UPDATE OF r SKIP LOCKED`,
	)
	if err != nil {
		return 0, 0, err
	}
	type due struct {
		runtimeID, accountID, source, status string
		since, now                           time.Time
		onVM                                 bool
	}
	var runtimes []due
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.runtimeID, &d.accountID, &d.source, &d.status, &d.since, &d.now, &d.onVM); err != nil {
			rows.Close()
			return 0, 0, err
		}
		runtimes = append(runtimes, d)
	}
	if err := rows.Close(); err != nil {
		return 0, 0, err
	}

	charges := 0
	var trialSeconds int64
	for _, d := range runtimes {
		if d.status == "running" && d.now.After(d.since) {
			switch d.source {
			case "trial":
				seconds := int64(math.Round(d.now.Sub(d.since).Seconds()))
				if _, err := tx.ExecContext(ctx,
					`UPDATE account_entitlements
					    SET trial_runtime_seconds_used = trial_runtime_seconds_used + $2, updated_at = NOW()
					  WHERE account_id = $1`,
					d.accountID, seconds,
				); err != nil {
					return charges, trialSeconds, err
				}
				trialSeconds += seconds
			case "paid":
				if d.onVM {
					break
				}
				for _, part := range splitByHour(d.since, d.now) {
					amount := mulDivRound(part.duration.Microseconds(), hourMicro, time.Hour.Microseconds())
					if amount <= 0 {
						continue
					}
					reference := "runtime:" + d.runtimeID + ":" + part.start.Format("2006-01-02T15")
					if err := addUsageChargeTX(ctx, tx, d.accountID, "runtime", reference, amount); err != nil {
						return charges, trialSeconds, err
					}
					charges++
				}
			}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE runtimes SET billed_through = $2 WHERE id = $1`,
			d.runtimeID, d.now,
		); err != nil {
			return charges, trialSeconds, err
		}
	}
	return charges, trialSeconds, nil
}

// chargeStorageTX charges each paid account once per UTC day for the
// encrypted runtime data it stores at that moment. A month's daily charges
// add up in one ledger entry.
func chargeStorageTX(ctx context.Context, tx *sql.Tx, gibMonthMicro int64) (int, error) {
	if gibMonthMicro <= 0 {
		return 0, nil
	}
	var month string
	if err := tx.QueryRowContext(ctx, `SELECT to_char(NOW() AT TIME ZONE 'UTC', 'YYYY-MM')`).Scan(&month); err != nil {
		return 0, err
	}
	accountIDs, err := queryStringColumnTX(ctx, tx,
		`SELECT a.id::text
		   FROM accounts a
		   JOIN account_entitlements e ON e.account_id = a.id
		  WHERE e.source = 'paid'
		    AND a.deleted_at IS NULL
		    AND (a.storage_billed_on IS NULL OR a.storage_billed_on < (NOW() AT TIME ZONE 'UTC')::date)
		    FOR UPDATE OF a SKIP LOCKED`,
	)
	if err != nil {
		return 0, err
	}
	charges := 0
	for _, accountID := range accountIDs {
		used, err := accountStorageBytesUsed(ctx, tx, accountID)
		if err != nil {
			return charges, err
		}
		// A month is taken as 30 days.
		if amount := mulDivRound(used, gibMonthMicro, (1<<30)*30); amount > 0 {
			if err := addUsageChargeTX(ctx, tx, accountID, "storage", "storage:"+month, amount); err != nil {
				return charges, err
			}
			charges++
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE accounts SET storage_billed_on = (NOW() AT TIME ZONE 'UTC')::date WHERE id = $1`,
			accountID,
		); err != nil {
			return charges, err
		}
	}
	return charges, nil
}

func addUsageChargeTX(ctx context.Context, tx *sql.Tx, accountID, kind, reference string, amount int64) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO account_ledger (account_id, kind, amount_micro, reference)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT (account_id, reference) WHERE kind IN ('runtime', 'storage')
		 DO UPDATE SET amount_micro = account_ledger.amount_micro + EXCLUDED.amount_micro`,
		accountID, kind, -amount, reference,
	)
	return err
}

// queueRuntimeStopsTX queues a stop for the runtimes candidates selects, closes
// their sessions and says why in their logs. Their stored data is kept.
func queueRuntimeStopsTX(ctx context.Context, tx *sql.Tx, candidates, sessionReason, logMessage string) ([]string, error) {
	runtimeIDs, err := queryStringColumnTX(ctx, tx,
		`WITH candidates AS (`+candidates+`)
		 UPDATE runtimes r
		    SET status = CASE WHEN r.host_id IS NULL THEN 'stopped' ELSE 'stopping' END,
		        desired_state = 'stopped',
		        operation_generation = r.operation_generation + 1,
		        connection_status = CASE WHEN r.host_id IS NULL THEN 'offline' ELSE 'disconnecting' END,
		        started_at = NULL,
		        last_error = NULL,
		        updated_at = NOW()
		   FROM candidates c
		  WHERE r.id = c.id
		  RETURNING r.id::text`,
	)
	if err != nil {
		return nil, err
	}
	for _, runtimeID := range runtimeIDs {
		if err := closeRuntimeSessionsTX(ctx, tx, runtimeID, sessionReason); err != nil {
			return nil, err
		}
		if err := appendRuntimeLogTX(ctx, tx, runtimeID, "system", "warn", logMessage); err != nil {
			return nil, err
		}
		if _, err := revokeRuntimeCapabilitiesForRuntimeTX(ctx, tx, runtimeID); err != nil {
			return nil, err
		}
	}
	return runtimeIDs, nil
}

// paidBalanceCheck returns ErrRuntimeBalance when a paid account's balance is
// below minimum. Other accounts, and any account while charging is off, pass.
func paidBalanceCheck(ctx context.Context, queryer queryRowContexter, pricing Pricing, accountID, source string, minimum int64) error {
	if !pricing.Enabled() || !strings.EqualFold(strings.TrimSpace(source), "paid") {
		return nil
	}
	balance, err := accountBalance(ctx, queryer, accountID)
	if err != nil {
		return err
	}
	if balance < minimum || balance <= 0 {
		return ErrRuntimeBalance
	}
	return nil
}

func accountBalance(ctx context.Context, queryer queryRowContexter, accountID string) (int64, error) {
	var balance int64
	err := queryer.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(amount_micro), 0) FROM account_ledger WHERE account_id = $1`,
		strings.TrimSpace(accountID),
	).Scan(&balance)
	return balance, err
}

type hourPart struct {
	start    time.Time
	duration time.Duration
}

// splitByHour splits [from, to) at UTC hour boundaries.
func splitByHour(from, to time.Time) []hourPart {
	from, to = from.UTC(), to.UTC()
	var parts []hourPart
	for from.Before(to) {
		hour := from.Truncate(time.Hour)
		end := hour.Add(time.Hour)
		if end.After(to) {
			end = to
		}
		parts = append(parts, hourPart{start: hour, duration: end.Sub(from)})
		from = end
	}
	return parts
}

// mulDivRound returns a*b/c rounded half up, for non-negative a and b and
// positive c, without overflowing on the way.
func mulDivRound(a, b, c int64) int64 {
	if a <= 0 || b <= 0 || c <= 0 {
		return 0
	}
	product := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	product.Add(product, big.NewInt(c/2))
	quotient := product.Quo(product, big.NewInt(c))
	if !quotient.IsInt64() {
		return 0
	}
	return quotient.Int64()
}
