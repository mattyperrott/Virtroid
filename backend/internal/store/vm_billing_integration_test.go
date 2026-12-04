package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

// 3.6 USDT per hour is 1000 millionths a second, so charges read as seconds.
var vmTestPricing = Pricing{RuntimeHourMicro: 3_600_000, StorageGiBMonthMicro: 0}

func (f *trialVMFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.st.db.ExecContext(f.ctx, query, args...); err != nil {
		f.t.Fatalf("exec: %v", err)
	}
}

func (f *trialVMFixture) source(accountID string) string {
	f.t.Helper()
	var source string
	if err := f.st.db.QueryRowContext(f.ctx,
		`SELECT source FROM account_entitlements WHERE account_id = $1`, accountID,
	).Scan(&source); err != nil {
		f.t.Fatalf("read source: %v", err)
	}
	return source
}

func (f *trialVMFixture) balance(accountID string) int64 {
	f.t.Helper()
	balance, err := accountBalance(f.ctx, f.st.db, accountID)
	if err != nil {
		f.t.Fatalf("read balance: %v", err)
	}
	return balance
}

// charged is what accountID was charged under ledger references like pattern.
func (f *trialVMFixture) charged(accountID, pattern string) int64 {
	f.t.Helper()
	var total int64
	if err := f.st.db.QueryRowContext(f.ctx,
		`SELECT COALESCE(-SUM(amount_micro), 0) FROM account_ledger
		  WHERE account_id = $1 AND kind = 'runtime' AND reference LIKE $2`,
		accountID, pattern,
	).Scan(&total); err != nil {
		f.t.Fatalf("read charges: %v", err)
	}
	return total
}

func (f *trialVMFixture) meter() UsageResult {
	f.t.Helper()
	result, err := f.st.MeterUsage(f.ctx)
	if err != nil {
		f.t.Fatalf("meter usage: %v", err)
	}
	return result
}

// readyVM gives accountID a ready VM with a host row, as a booted one has.
func (f *trialVMFixture) readyVM(accountID string) ProvisionedVM {
	f.t.Helper()
	vm := f.mustEnsure(accountID, VMRequest{})
	f.t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		_, _ = f.st.db.ExecContext(cleanupCtx, `DELETE FROM runtimes WHERE host_id = $1 OR blob_host_id = $1`, vm.ID)
		_, _ = f.st.db.ExecContext(cleanupCtx, `DELETE FROM hosts WHERE id = $1`, vm.ID)
	})
	f.exec(`UPDATE provisioned_vms SET state = 'ready', ready_at = NOW() WHERE id = $1`, vm.ID)
	f.exec(`INSERT INTO hosts (id, name, advertise_addr) VALUES ($1, $1, 'http://[2001:db8::1]:8080')`, vm.ID)
	return vm
}

// runOn makes runtimeID run on hostID since minutes ago, billed from then.
func (f *trialVMFixture) runOn(runtimeID, hostID string, minutes int) {
	f.t.Helper()
	f.exec(`UPDATE runtimes
	           SET host_id = $2, desired_state = 'running', status = 'running', connection_status = 'online',
	               started_at = NOW() - make_interval(mins => $3), billed_through = NULL
	         WHERE id = $1`,
		runtimeID, hostID, minutes)
}

func near(got, want, tolerance int64) bool { return got >= want-tolerance && got <= want+tolerance }

func TestPostgresDepositsEndATrialOnlyOnceTheyReachTheMinimum(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	f, _ := newTrialVMFixture(t, ctx)
	f.st.SetPricing(vmTestPricing)
	f.policy.TrialMaxVMs = 1000

	// Smaller deposits are credited and add up, but the account stays on its
	// trial, with the trial's limits and no charges.
	account := f.account("trial")
	f.deposit(account, 4_000_000)
	f.deposit(account, DefaultPaidDepositMinimumMicro-4_000_001)
	if source := f.source(account); source != "trial" {
		t.Fatalf("source after deposits one millionth short = %q, want trial", source)
	}
	wallet, err := f.st.AccountWallet(ctx, account)
	if err != nil {
		t.Fatalf("open wallet: %v", err)
	}
	if wallet.Plan != "trial" || wallet.BalanceMicro != DefaultPaidDepositMinimumMicro-1 ||
		wallet.DepositedMicro != DefaultPaidDepositMinimumMicro-1 || wallet.PaidDepositMinimumMicro != DefaultPaidDepositMinimumMicro ||
		wallet.TrialSecondsLeft != 3600 {
		t.Fatalf("wallet short of the minimum = %+v", wallet)
	}
	summary, err := f.st.GetAccountEntitlementSummary(ctx, account)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if summary.RuntimeLimit != 1 {
		t.Fatalf("trial limits lifted below the minimum: %+v", summary)
	}
	// A trial's VM costs it nothing.
	vm := f.readyVM(account)
	f.exec(`UPDATE provisioned_vms SET billed_through = NOW() - INTERVAL '1 hour' WHERE id = $1`, vm.ID)
	f.meter()
	if got := f.charged(account, "%"); got != 0 {
		t.Fatalf("trial account charged %d", got)
	}

	// The deposit that reaches it ends the trial, lifts its limits and starts
	// charging from then: not for the VM's time while it was a trial.
	f.exec(`UPDATE provisioned_vms SET billed_through = NOW() - INTERVAL '1 hour' WHERE id = $1`, vm.ID)
	f.deposit(account, 1)
	if source := f.source(account); source != "paid" {
		t.Fatalf("source at the minimum = %q, want paid", source)
	}
	summary, err = f.st.GetAccountEntitlementSummary(ctx, account)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if summary.RuntimeLimit != PaidRuntimeLimit || summary.StorageBytesLimit != PaidStorageBytesLimit {
		t.Fatalf("limits at the minimum = %+v", summary)
	}
	f.meter()
	if got := f.charged(account, "vm:%"); got > 5_000 {
		t.Fatalf("the VM's trial time was charged: %d", got)
	}

	// Paid accounts stay paid, however little they deposit.
	paid := f.account("paid")
	f.deposit(paid, 1)
	if source := f.source(paid); source != "paid" {
		t.Fatalf("paid account after a small deposit = %q", source)
	}

	// The minimum is configurable.
	f.st.SetPaidDepositMinimum(2_000_000)
	small := f.account("trial")
	f.deposit(small, 1_999_999)
	if source := f.source(small); source != "trial" {
		t.Fatalf("source below a 2 USDT minimum = %q", source)
	}
	f.deposit(small, 1)
	if source := f.source(small); source != "paid" {
		t.Fatalf("source at a 2 USDT minimum = %q", source)
	}
}

func TestPostgresPaidAccountsPayForTheirVMTime(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	f, _ := newTrialVMFixture(t, ctx)
	f.st.SetPricing(vmTestPricing)
	f.policy.TrialMaxVMs = 1000

	account := f.account("trial")
	f.deposit(account, 100_000_000)

	// A VM Aleph hasn't accepted yet costs nothing, and that time is never
	// charged later.
	vm := f.mustEnsure(account, VMRequest{})
	f.exec(`UPDATE provisioned_vms SET billed_through = NOW() - INTERVAL '20 minutes' WHERE id = $1`, vm.ID)
	f.meter()
	if got := f.charged(account, "%"); got != 0 {
		t.Fatalf("a requested VM was charged %d", got)
	}

	// Once it exists, every hour of it is charged into one entry per hour,
	// with a runtime running on it or not. Here 90 minutes, as if the
	// control plane had been down that long.
	f.exec(`UPDATE provisioned_vms SET state = 'ready', ready_at = NOW() WHERE id = $1`, vm.ID)
	f.exec(`INSERT INTO hosts (id, name, advertise_addr) VALUES ($1, $1, 'http://[2001:db8::1]:8080')`, vm.ID)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		_, _ = f.st.db.ExecContext(cleanupCtx, `DELETE FROM runtimes WHERE host_id = $1`, vm.ID)
		_, _ = f.st.db.ExecContext(cleanupCtx, `DELETE FROM hosts WHERE id = $1`, vm.ID)
	})
	runtime := f.runtime(account, false)
	f.runOn(runtime, vm.ID, 90)
	f.exec(`UPDATE provisioned_vms SET billed_through = NOW() - INTERVAL '90 minutes' WHERE id = $1`, vm.ID)
	result := f.meter()
	if got := f.charged(account, "vm:"+vm.ID+":%"); !near(got, 5_400_000, 10_000) {
		t.Fatalf("90 minutes of VM charged %d, want about 5400000", got)
	}
	if result.VMCharges < 2 {
		t.Fatalf("VM charges = %d, want one per hour touched", result.VMCharges)
	}
	// The runtime on it costs nothing more.
	if got := f.charged(account, "runtime:%"); got != 0 {
		t.Fatalf("a runtime on the account's VM was charged %d as well", got)
	}
	var entries int
	if err := f.st.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM account_ledger WHERE account_id = $1 AND reference LIKE 'vm:%'`, account,
	).Scan(&entries); err != nil || entries < 2 || entries > 3 {
		t.Fatalf("VM ledger entries = %d err=%v, want one per hour", entries, err)
	}

	// Passing again, or after a restart, charges each moment once.
	before := f.charged(account, "vm:%")
	f.meter()
	f.meter()
	if got := f.charged(account, "vm:%") - before; got > 5_000 {
		t.Fatalf("passing again charged %d more", got)
	}

	// A runtime on a node that isn't the account's own VM is charged by the
	// minute, as before.
	shared := "ci-shared-" + vm.ID
	f.exec(`INSERT INTO hosts (id, name, advertise_addr) VALUES ($1, $1, 'http://[2001:db8::2]:8080')`, shared)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		_, _ = f.st.db.ExecContext(cleanupCtx, `DELETE FROM runtimes WHERE host_id = $1`, shared)
		_, _ = f.st.db.ExecContext(cleanupCtx, `DELETE FROM hosts WHERE id = $1`, shared)
	})
	elsewhere := f.account("trial")
	f.deposit(elsewhere, 100_000_000)
	elsewhereRuntime := f.runtime(elsewhere, false)
	f.runOn(elsewhereRuntime, shared, 10)
	f.meter()
	if got := f.charged(elsewhere, "runtime:"+elsewhereRuntime+":%"); !near(got, 600_000, 10_000) {
		t.Fatalf("10 minutes on a shared node charged %d, want about 600000", got)
	}

	// A deleted VM is charged up to its deletion and then no more.
	f.exec(`UPDATE runtimes SET host_id = NULL, desired_state = 'stopped', status = 'stopped', started_at = NULL WHERE id = $1`, runtime)
	f.exec(`UPDATE provisioned_vms
	           SET state = 'deleted', desired = 'absent', deleted_at = NOW() - INTERVAL '10 minutes',
	               billed_through = NOW() - INTERVAL '40 minutes'
	         WHERE id = $1`, vm.ID)
	before = f.charged(account, "vm:%")
	f.meter()
	if got := f.charged(account, "vm:%") - before; !near(got, 1_800_000, 10_000) {
		t.Fatalf("a deleted VM's last 30 minutes charged %d, want about 1800000", got)
	}
	before = f.charged(account, "vm:%")
	f.meter()
	if got := f.charged(account, "vm:%") - before; got != 0 {
		t.Fatalf("a deleted VM was charged %d after its deletion", got)
	}

	// A spare is charged from when the account claims it, not from when it
	// was made.
	spareID, err := newProvisionedVMID()
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO provisioned_vms (id, region, state, requested_at, billed_through)
	        VALUES ($1, $2, 'ready', NOW() - INTERVAL '2 hours', NOW() - INTERVAL '2 hours')`, spareID, f.region)
	if claimed := f.mustEnsure(account, VMRequest{}); claimed.ID != spareID {
		t.Fatalf("claimed %q, want the spare %q", claimed.ID, spareID)
	}
	f.meter()
	if got := f.charged(account, "vm:"+spareID+":%"); got > 5_000 {
		t.Fatalf("a spare's time before it was claimed charged %d", got)
	}

	// Operator accounts are never charged.
	operator := f.account("operator")
	operatorVM := f.readyVM(operator)
	f.exec(`UPDATE provisioned_vms SET billed_through = NOW() - INTERVAL '1 hour' WHERE id = $1`, operatorVM.ID)
	f.meter()
	if got := f.charged(operator, "%"); got != 0 {
		t.Fatalf("operator account charged %d", got)
	}
}

func TestPostgresAPaidAccountWithoutBalanceLosesItsVM(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	f, _ := newTrialVMFixture(t, ctx)
	f.st.SetPricing(vmTestPricing)
	f.policy.TrialMaxVMs = 1000
	desired := func(id string) (string, string) {
		t.Helper()
		vm, err := f.st.ProvisionedVM(ctx, id)
		if err != nil {
			t.Fatalf("read VM: %v", err)
		}
		return vm.Desired, vm.RetireReason
	}

	account := f.account("trial")
	f.deposit(account, DefaultPaidDepositMinimumMicro)
	vm := f.readyVM(account)
	runtime := f.runtime(account, true)
	f.runOn(runtime, vm.ID, 1)
	funded := f.account("trial")
	f.deposit(funded, DefaultPaidDepositMinimumMicro)
	fundedVM := f.readyVM(funded)
	trial := f.account("trial")
	trialVM := f.readyVM(trial)
	f.spend(trial, 1)

	// While there is balance, nothing happens.
	f.meter()
	if got, _ := desired(vm.ID); got != "present" {
		t.Fatalf("a funded account's VM is %s", got)
	}

	// The balance runs out: the runtime is stopped first, and the VM stays
	// while the runtime is still on it, saving.
	f.spend(account, f.balance(account))
	result := f.meter()
	if !slices.Contains(result.StoppedRuntimeIDs, runtime) {
		t.Fatalf("runtime without balance not stopped: %+v", result)
	}
	if got, _ := desired(vm.ID); got != "present" {
		t.Fatalf("the VM was retired while its runtime was saving: %s", got)
	}
	// Once the node reports it stopped and saved (to Sia), the VM goes.
	f.exec(`UPDATE runtimes SET host_id = NULL, blob_host_id = NULL, status = 'stopped', connection_status = 'offline' WHERE id = $1`, runtime)
	result = f.meter()
	if got, reason := desired(vm.ID); got != "absent" || reason != "unfunded" || !slices.Contains(result.RetiredVMIDs, vm.ID) {
		t.Fatalf("VM without balance = %s (%s), retired %v; want absent (unfunded)", got, reason, result.RetiredVMIDs)
	}
	// A funded paid account and a trial (whatever its balance) keep theirs.
	if got, _ := desired(fundedVM.ID); got != "present" {
		t.Fatalf("a funded account's VM is %s", got)
	}
	if got, _ := desired(trialVM.ID); got != "present" {
		t.Fatalf("a trial's VM is %s", got)
	}

	// A deletion the account asks for without balance gets a VM and finishes
	// before that VM goes too.
	f.deleteVM(vm.ID)
	f.exec(`UPDATE runtimes SET desired_state = 'deleted', status = 'deleting' WHERE id = $1`, runtime)
	cleanupVM := f.mustEnsure(account, VMRequest{CleanupRuntimeID: runtime})
	f.meter()
	if got, _ := desired(cleanupVM.ID); got != "present" {
		t.Fatalf("the VM a deletion waits for is %s", got)
	}
	f.exec(`UPDATE runtimes SET deleted_at = NOW(), status = 'deleted' WHERE id = $1`, runtime)
	f.meter()
	if got, reason := desired(cleanupVM.ID); got != "absent" || reason != "unfunded" {
		t.Fatalf("the deletion's VM after it finished = %s (%s)", got, reason)
	}

	// A snapshot kept only on the VM's own disk keeps the VM: retiring it
	// would destroy the only copy.
	local := f.account("trial")
	f.deposit(local, DefaultPaidDepositMinimumMicro)
	localVM := f.readyVM(local)
	localRuntime := f.runtime(local, false)
	f.exec(`UPDATE runtimes SET blob_host_id = $2, blob_store_kind = 'local-disk', blob_manifest_json = '{"version":3,"generation":1,"total_bytes":1}' WHERE id = $1`,
		localRuntime, localVM.ID)
	f.spend(local, f.balance(local))
	f.meter()
	if got, _ := desired(localVM.ID); got != "present" {
		t.Fatalf("a VM holding the only copy of a snapshot is %s", got)
	}
}
