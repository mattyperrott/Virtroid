package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"virtroid/backend/internal/nodeauth"
)

type fakeControlPlane struct {
	vms     []provisionedVM
	reports []struct {
		vmID   string
		report vmReport
	}
}

func (f *fakeControlPlane) Work(context.Context) ([]provisionedVM, error) { return f.vms, nil }

func (f *fakeControlPlane) Report(_ context.Context, vmID string, report vmReport) error {
	f.reports = append(f.reports, struct {
		vmID   string
		report vmReport
	}{vmID, report})
	return nil
}

func (f *fakeControlPlane) last(t *testing.T) vmReport {
	t.Helper()
	if len(f.reports) == 0 {
		t.Fatal("no report was sent")
	}
	return f.reports[len(f.reports)-1].report
}

type fakeAleph struct {
	instances []alephInstance
	created   []createSpec
	unlocked  []unlockSpec
	deleted   []string
	unlockErr error
	createErr error
	deleteErr error
}

func (f *fakeAleph) List(context.Context) ([]alephInstance, error) { return f.instances, nil }

func (f *fakeAleph) Create(_ context.Context, spec createSpec) (string, error) {
	f.created = append(f.created, spec)
	if f.createErr != nil {
		return "", f.createErr
	}
	return strings.Repeat("e", 64), nil
}

func (f *fakeAleph) Unlock(_ context.Context, spec unlockSpec) error {
	f.unlocked = append(f.unlocked, spec)
	return f.unlockErr
}

func (f *fakeAleph) Delete(_ context.Context, itemHash string) error {
	f.deleted = append(f.deleted, itemHash)
	return f.deleteErr
}

var (
	crnA = strings.Repeat("a", 64)
	crnB = strings.Repeat("b", 64)
	hash = strings.Repeat("c", 64)
)

func testReconciler(t *testing.T, cp *fakeControlPlane, aleph *fakeAleph) *reconciler {
	t.Helper()
	return newReconciler(provisionerConfig{
		VMControlPlaneURL: "https://virtroid.example",
		StateDir:          t.TempDir(),
		Runtime:           strings.Repeat("1", 64),
		Image:             strings.Repeat("2", 64),
		VCPUs:             2,
		MemoryMiB:         4096,
		DiskMiB:           4096,
		DataMiB:           30720,
		PassphraseFile:    "/run/secrets/luks",
		RegionCRNs: map[string][]crnTarget{
			"snp-eu": {{Hash: crnA, AMDProduct: "Genoa"}, {Hash: crnB, AMDProduct: "Turin"}},
		},
	}, cp, aleph)
}

func TestRequestedVMIsCreatedOnTheLeastLoadedNode(t *testing.T) {
	cp := &fakeControlPlane{vms: []provisionedVM{{ID: "pvm-1", Region: "snp-eu", State: vmStateRequested, Desired: "present"}}}
	aleph := &fakeAleph{instances: []alephInstance{{ItemHash: strings.Repeat("d", 64), Name: "someone-else", NodeHash: crnA}}}
	r := testReconciler(t, cp, aleph)
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.created) != 1 {
		t.Fatalf("created %d instances, want 1", len(aleph.created))
	}
	spec := aleph.created[0]
	if spec.Name != "virtroid-pvm-1" || spec.CRNHash != crnB || spec.Runtime != r.cfg.Runtime || spec.Image != r.cfg.Image || spec.DataMiB != 30720 {
		t.Fatalf("create spec = %+v", spec)
	}
	if got := cp.last(t); got.State != vmStateCreating || got.ItemHash != strings.Repeat("e", 64) || got.CRNHash != crnB {
		t.Fatalf("report = %+v", got)
	}

	// The report did not land and the listing lags: no second instance.
	cp.reports = nil
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.created) != 1 || cp.last(t).State != vmStateCreating {
		t.Fatalf("second pass created=%d report=%+v", len(aleph.created), cp.last(t))
	}
}

func TestRequestedVMAdoptsAnInstanceCreatedBeforeARestart(t *testing.T) {
	cp := &fakeControlPlane{vms: []provisionedVM{{ID: "pvm-1", Region: "snp-eu", State: vmStateRequested, Desired: "present"}}}
	aleph := &fakeAleph{instances: []alephInstance{{ItemHash: hash, Name: "virtroid-pvm-1", NodeHash: crnA}}}
	if err := testReconciler(t, cp, aleph).runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.created) != 0 {
		t.Fatal("created a second instance for the same VM")
	}
	if got := cp.last(t); got.State != vmStateCreating || got.ItemHash != hash {
		t.Fatalf("report = %+v", got)
	}
}

func TestRestartAfterCreateAdoptsTheInstanceBeforeItIsListed(t *testing.T) {
	cp := &fakeControlPlane{vms: []provisionedVM{{ID: "pvm-1", Region: "snp-eu", State: vmStateRequested, Desired: "present"}}}
	aleph := &fakeAleph{}
	r := testReconciler(t, cp, aleph)
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	// The process stops before its report lands; Aleph does not list the
	// instance yet. The restarted provisioner must not create another.
	cp.reports = nil
	restarted := newReconciler(r.cfg, cp, aleph)
	if err := restarted.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.created) != 1 {
		t.Fatalf("created %d instances across a restart, want 1", len(aleph.created))
	}
	if got := cp.last(t); got.State != vmStateCreating || got.ItemHash != strings.Repeat("e", 64) || got.CRNHash != crnA {
		t.Fatalf("report = %+v", got)
	}
}

func TestCreateWithUnknownOutcomeWaitsForTheListing(t *testing.T) {
	cp := &fakeControlPlane{vms: []provisionedVM{{ID: "pvm-1", Region: "snp-eu", State: vmStateRequested, Desired: "present"}}}
	// The CLI fails after it may already have submitted the message.
	aleph := &fakeAleph{createErr: errors.New("aleph instance create: exit status 1: allocation timed out")}
	r := testReconciler(t, cp, aleph)
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return now }
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	aleph.createErr = nil
	restarted := newReconciler(r.cfg, cp, aleph)
	restarted.now = func() time.Time { return now.Add(createSettles - time.Second) }
	if err := restarted.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.created) != 1 {
		t.Fatalf("created again %d times while the first create could still appear", len(aleph.created)-1)
	}

	// It appears under the VM's name: adopted, not created again.
	aleph.instances = []alephInstance{{ItemHash: hash, Name: "virtroid-pvm-1", NodeHash: crnA}}
	if err := restarted.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := cp.last(t); len(aleph.created) != 1 || got.State != vmStateCreating || got.ItemHash != hash {
		t.Fatalf("created=%d report=%+v", len(aleph.created), got)
	}
}

func TestCreateThatNeverAppearsIsRetriedAfterItSettles(t *testing.T) {
	cp := &fakeControlPlane{vms: []provisionedVM{{ID: "pvm-1", Region: "snp-eu", State: vmStateRequested, Desired: "present"}}}
	aleph := &fakeAleph{createErr: errors.New("aleph instance create: exit status 1: insufficient credits")}
	r := testReconciler(t, cp, aleph)
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return now }
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	aleph.createErr = nil
	now = now.Add(createSettles)
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := cp.last(t); len(aleph.created) != 2 || got.State != vmStateCreating || got.ItemHash != strings.Repeat("e", 64) {
		t.Fatalf("created=%d report=%+v", len(aleph.created), got)
	}
}

func TestSecondInstanceUnderAVMsNameIsDeleted(t *testing.T) {
	duplicate := strings.Repeat("8", 64)
	cp := &fakeControlPlane{vms: []provisionedVM{{ID: "pvm-1", Region: "snp-eu", State: vmStateCreating, Desired: "present", ItemHash: hash, CRNHash: crnA}}}
	aleph := &fakeAleph{instances: []alephInstance{
		{ItemHash: hash, Name: "virtroid-pvm-1", NodeHash: crnA},
		{ItemHash: duplicate, Name: "virtroid-pvm-1", NodeHash: crnB, IPv6: "2001:db8:3100:1781::99"},
	}}
	if err := testReconciler(t, cp, aleph).runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.deleted) != 1 || aleph.deleted[0] != duplicate {
		t.Fatalf("deleted = %v, want only the duplicate", aleph.deleted)
	}
	if len(cp.reports) != 0 {
		t.Fatalf("took the duplicate's address for the VM: %+v", cp.reports)
	}
}

func TestFailedDeleteIsNotReportedDone(t *testing.T) {
	cp := &fakeControlPlane{vms: []provisionedVM{{ID: "pvm-1", Region: "snp-eu", State: "ready", Desired: "absent", ItemHash: hash, CRNHash: crnA}}}
	aleph := &fakeAleph{
		instances: []alephInstance{{ItemHash: hash, Name: "virtroid-pvm-1", NodeHash: crnA}},
		deleteErr: errors.New("aleph message forget: exit status 1: network unreachable"),
	}
	r := testReconciler(t, cp, aleph)
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(cp.reports) != 0 {
		t.Fatalf("reported a failed delete: %+v", cp.reports)
	}
	aleph.deleteErr = nil
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.deleted) != 2 {
		t.Fatalf("did not retry the delete: %v", aleph.deleted)
	}
}

func TestRegionWithoutNodesFailsTheVM(t *testing.T) {
	cp := &fakeControlPlane{vms: []provisionedVM{{ID: "pvm-1", Region: "snp-us", State: vmStateRequested, Desired: "present"}}}
	aleph := &fakeAleph{}
	if err := testReconciler(t, cp, aleph).runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := cp.last(t); got.Failure == "" || len(aleph.created) != 0 {
		t.Fatalf("report = %+v created=%d", got, len(aleph.created))
	}
}

func TestCreatingVMWaitsForItsAddressThenGetsANodeKey(t *testing.T) {
	cp := &fakeControlPlane{vms: []provisionedVM{{ID: "pvm-1", Region: "snp-eu", State: vmStateCreating, Desired: "present", ItemHash: hash, CRNHash: crnA}}}
	aleph := &fakeAleph{instances: []alephInstance{{ItemHash: hash, Name: "virtroid-pvm-1", NodeHash: crnA}}}
	r := testReconciler(t, cp, aleph)
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(cp.reports) != 0 {
		t.Fatalf("reported before the VM had an address: %+v", cp.reports)
	}

	aleph.instances[0].IPv6 = "2001:db8:3100:1781::10"
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := cp.last(t)
	if got.State != vmStateUnlocking || got.PublicIP != "2001:db8:3100:1781::10" {
		t.Fatalf("report = %+v", got)
	}
	if _, _, err := nodeauth.NormalizePublicKey(got.NodePublicKey); err != nil {
		t.Fatalf("reported node key is not a P-256 public key: %v", err)
	}
	info, err := os.Stat(r.nodeKeyPath("pvm-1"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("node key file mode = %v err=%v, want 0600", info.Mode().Perm(), err)
	}
	if _, again, _ := r.nodeKey("pvm-1"); again != got.NodePublicKey {
		t.Fatal("the node key changed between calls")
	}
}

// A key file that is empty or doesn't parse is never replaced: the control
// plane may already hold its public key and the VM the key itself. Whether
// the VM was about to report its key, be unlocked, or be unlocked again
// after a restart, it is retired instead, and nothing is sent with the key.
func TestALostNodeKeyRetiresTheVMAndIsNotReplaced(t *testing.T) {
	for _, contents := range []string{"", "\n", "  \n", "not a key\n"} {
		cp := &fakeControlPlane{vms: []provisionedVM{
			{ID: "pvm-1", Region: "snp-eu", State: vmStateCreating, Desired: "present", ItemHash: hash, CRNHash: crnA},
			{ID: "pvm-2", Region: "snp-eu", State: vmStateUnlocking, Desired: "present", ItemHash: strings.Repeat("d", 64), CRNHash: crnA},
			{ID: "pvm-3", Region: "snp-eu", State: vmStateReady, Desired: "present", ItemHash: strings.Repeat("e", 64), CRNHash: crnA,
				PublicIP: "2001:db8:3100:1781::30"},
		}}
		aleph := &fakeAleph{instances: []alephInstance{
			{ItemHash: hash, Name: "virtroid-pvm-1", NodeHash: crnA, IPv6: "2001:db8:3100:1781::10"},
			{ItemHash: strings.Repeat("d", 64), Name: "virtroid-pvm-2", NodeHash: crnA},
			{ItemHash: strings.Repeat("e", 64), Name: "virtroid-pvm-3", NodeHash: crnA},
		}}
		r := testReconciler(t, cp, aleph)
		r.boots = &fakeBoots{current: "boot-2"}
		if err := r.saveUnlockedBoot("pvm-3", "boot-1"); err != nil {
			t.Fatal(err)
		}
		ids := []string{"pvm-1", "pvm-2", "pvm-3"}
		for _, id := range ids {
			if err := os.WriteFile(r.nodeKeyPath(id), []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := r.nodeKey("pvm-1"); !errors.Is(err, errNodeKeyLost) {
			t.Fatalf("key file %q: err = %v, want errNodeKeyLost", contents, err)
		}
		if err := r.runOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(aleph.unlocked) != 0 {
			t.Fatalf("key file %q: %d unlocks, want none", contents, len(aleph.unlocked))
		}
		retired := map[string]bool{}
		for _, sent := range cp.reports {
			if sent.report.State != "" || sent.report.NodePublicKey != "" {
				t.Fatalf("key file %q: report %+v for %s moved the VM on", contents, sent.report, sent.vmID)
			}
			if strings.Contains(sent.report.Failure, errNodeKeyLost.Error()) {
				retired[sent.vmID] = true
			}
		}
		for _, id := range ids {
			if !retired[id] {
				t.Fatalf("key file %q: %s was not retired; reports %+v", contents, id, cp.reports)
			}
			if data, err := os.ReadFile(r.nodeKeyPath(id)); err != nil || string(data) != contents {
				t.Fatalf("key file %q for %s became %q (err %v), want it left as it was", contents, id, data, err)
			}
		}
	}
}

func TestANewNodeKeyIsWrittenWholeOrNotAtAll(t *testing.T) {
	r := testReconciler(t, &fakeControlPlane{}, &fakeAleph{})
	privateKey, publicKey, err := r.nodeKey("pvm-1")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Dir(r.nodeKeyPath("pvm-1")))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(r.nodeKeyPath("pvm-1")) {
		t.Fatalf("key directory holds %v, want only the key", entries)
	}
	if again, againPublic, err := r.nodeKey("pvm-1"); err != nil || again != privateKey || againPublic != publicKey {
		t.Fatalf("read back key changed (err %v)", err)
	}
}

func TestUnlockingVMReceivesItsSecretsOnlyThroughTheCLI(t *testing.T) {
	cp := &fakeControlPlane{vms: []provisionedVM{{ID: "pvm-1", Region: "snp-eu", State: vmStateUnlocking, Desired: "present", ItemHash: hash, CRNHash: crnB}}}
	aleph := &fakeAleph{unlockErr: errors.New("connection refused")}
	r := testReconciler(t, cp, aleph)
	clock := time.Unix(1_700_000_000, 0)
	r.now = func() time.Time { return clock }

	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.unlocked) != 1 || len(cp.reports) != 1 || cp.reports[0].report.State != "" || cp.reports[0].report.Progress == "" {
		t.Fatalf("transient failure: unlocks=%d reports=%+v, want only a progress note", len(aleph.unlocked), cp.reports)
	}
	spec := aleph.unlocked[0]
	privateKey, _, _ := r.nodeKey("pvm-1")
	if spec.AMDProduct != "Turin" || spec.PassphraseFile != "/run/secrets/luks" ||
		spec.Secrets["virtroid_node_id"] != "pvm-1" || spec.Secrets["virtroid_node_key"] != privateKey ||
		spec.Secrets["virtroid_region"] != "snp-eu" || spec.Secrets["virtroid_control_plane"] != "https://virtroid.example" {
		t.Fatalf("unlock spec = %+v", spec)
	}
	// The VM makes its own disk key at boot; none is sent or kept here.
	if _, sent := spec.Secrets["virtroid_data_key"]; sent {
		t.Fatal("a disk key was sent to the VM")
	}

	// Retries are spaced out.
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.unlocked) != 1 {
		t.Fatal("retried the unlock immediately")
	}

	clock = clock.Add(unlockRetryEvery)
	aleph.unlockErr = nil
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := cp.last(t); got.State != vmStateBooting {
		t.Fatalf("report = %+v, want booting", got)
	}
}

func TestFailedAttestationRetiresTheVM(t *testing.T) {
	cp := &fakeControlPlane{vms: []provisionedVM{{ID: "pvm-1", Region: "snp-eu", State: vmStateUnlocking, Desired: "present", ItemHash: hash, CRNHash: crnA}}}
	aleph := &fakeAleph{unlockErr: fmt.Errorf("%w: launch measurement does not match", errAttestation)}
	if err := testReconciler(t, cp, aleph).runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := cp.last(t); got.Failure == "" || got.State != "" {
		t.Fatalf("report = %+v, want a failure", got)
	}
}

func TestCLIUnlockKeepsSensitiveDiagnosticsPrivate(t *testing.T) {
	script := filepath.Join(t.TempDir(), "aleph")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
printf '%s\n' "$*" >&2
exit 1
`), 0o755); err != nil {
		t.Fatal(err)
	}
	driver := cliDriver{bin: script, timeout: 10 * time.Second}
	spec := unlockSpec{PassphraseFile: "/fake/passphrase", Secrets: map[string]string{"virtroid_node_key": "fake-private-key"}}
	for _, test := range []struct {
		name     string
		itemHash string
		want     string
	}{
		{"retry", hash, "aleph instance unlock failed: exit status 1"},
		{"retire", "launch measurement mismatch", errAttestation.Error()},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec.ItemHash = test.itemHash
			if err := driver.Unlock(context.Background(), spec); err == nil || err.Error() != test.want {
				t.Fatalf("Unlock error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestRetiredVMIsDeletedAndItsKeyRemoved(t *testing.T) {
	cp := &fakeControlPlane{vms: []provisionedVM{{ID: "pvm-1", Region: "snp-eu", State: "ready", Desired: "absent", ItemHash: hash, CRNHash: crnA}}}
	aleph := &fakeAleph{instances: []alephInstance{{ItemHash: hash, Name: "virtroid-pvm-1", NodeHash: crnA}}}
	r := testReconciler(t, cp, aleph)
	if _, _, err := r.nodeKey("pvm-1"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.legacyDataKeyPath("pvm-1"), []byte("old key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.saveCreate("pvm-1", createRecord{CRNHash: crnA, SubmittedAt: time.Now(), ItemHash: hash}); err != nil {
		t.Fatal(err)
	}
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.deleted) != 1 || aleph.deleted[0] != hash {
		t.Fatalf("deleted = %v", aleph.deleted)
	}
	// Still listed: not reported deleted, keys kept, no second FORGET yet.
	if len(cp.reports) != 0 {
		t.Fatalf("reported before the instance left the listing: %+v", cp.reports)
	}
	if _, err := os.Stat(r.nodeKeyPath("pvm-1")); err != nil {
		t.Fatalf("node key removed while the instance is still listed: %v", err)
	}
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.deleted) != 1 || len(cp.reports) != 0 {
		t.Fatalf("second pass deleted=%v reports=%+v", aleph.deleted, cp.reports)
	}

	aleph.instances = nil
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.deleted) != 1 {
		t.Fatalf("forgot again an instance that just left the listing: %v", aleph.deleted)
	}
	if got := cp.last(t); got.State != vmStateDeleted {
		t.Fatalf("report = %+v", got)
	}
	if _, err := os.Stat(r.nodeKeyPath("pvm-1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("node key still on disk: %v", err)
	}
	if _, err := os.Stat(r.legacyDataKeyPath("pvm-1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an old disk key is still on disk: %v", err)
	}
	if _, err := os.Stat(r.createPath("pvm-1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("create record still on disk: %v", err)
	}
}

func TestOrphanInstancesAreDeleted(t *testing.T) {
	cp := &fakeControlPlane{}
	orphan := strings.Repeat("9", 64)
	aleph := &fakeAleph{instances: []alephInstance{
		{ItemHash: orphan, Name: "virtroid-pvm-gone"},
		{ItemHash: hash, Name: "my-own-test-vm"},
	}}
	if err := testReconciler(t, cp, aleph).runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.deleted) != 1 || aleph.deleted[0] != orphan {
		t.Fatalf("deleted = %v, want only the orphan", aleph.deleted)
	}
}

func TestCLIDriverArguments(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	script := filepath.Join(dir, "aleph")
	// The stub records its argv and answers like the real CLI's --json mode.
	if err := os.WriteFile(script, []byte(`#!/bin/sh
printf '%s\n' "$*" >> "`+argsFile+`"
case "$*" in
  *"instance list"*) echo '[{"item_hash":"`+hash+`","name":"virtroid-pvm-1","owner":"0xabc","node_hash":"`+crnA+`","ipv6":"2001:db8:3100:1781::10","ipv4":null}]' ;;
  *"instance create"*) echo '{"item_hash":"`+hash+`","type":"INSTANCE"}'; echo '{"ready":false}' ;;
  *"instance unlock"*) echo "error: launch measurement mismatch" >&2; exit 1 ;;
  *"instance delete"*) echo '{"item_hash":"`+strings.Repeat("f", 64)+`","type":"FORGET"}' ;;
esac
`), 0o755); err != nil {
		t.Fatal(err)
	}
	driver := cliDriver{bin: script, account: "provisioner", timeout: 10 * time.Second}
	ctx := context.Background()

	instances, err := driver.List(ctx)
	if err != nil || len(instances) != 1 || instances[0].IPv6 != "2001:db8:3100:1781::10" || instances[0].NodeHash != crnA {
		t.Fatalf("list = %+v err=%v", instances, err)
	}
	itemHash, err := driver.Create(ctx, createSpec{Name: "virtroid-pvm-1", CRNHash: crnA, Runtime: "r", Image: "i", VCPUs: 2, MemoryMiB: 4096, DiskMiB: 4096, DataMiB: 30720})
	if err != nil || itemHash != hash {
		t.Fatalf("create = %q err=%v", itemHash, err)
	}
	err = driver.Unlock(ctx, unlockSpec{ItemHash: hash, CRNHash: crnA, AMDProduct: "Genoa", PassphraseFile: "/p", Secrets: map[string]string{"b": "2", "a": "1"}})
	if !errors.Is(err, errAttestation) {
		t.Fatalf("unlock error = %v, want errAttestation", err)
	}
	if err := driver.Delete(ctx, hash); err != nil {
		t.Fatal(err)
	}

	recorded, _ := os.ReadFile(argsFile)
	lines := strings.Split(strings.TrimSpace(string(recorded)), "\n")
	want := []string{
		"--json instance list --address provisioner",
		"--json instance create virtroid-pvm-1 --confidential --tee sev-snp --runtime r --image i --vcpus 2 --memory 4096MiB --disk-size 4096MiB --persistent-volume name=virtroid-data,mount=/srv/virtroid,size=30720MiB,persistence=host --crn " + crnA + " --account provisioner",
		"--json instance unlock " + hash + " --crn " + crnA + " --amd-product Genoa --passphrase-file /p --secret a=1 --secret b=2 --account provisioner",
		"--json instance delete " + hash + " --yes --reason Virtroid runtime VM retired --account provisioner",
	}
	if len(lines) != len(want) {
		t.Fatalf("argv lines = %q", lines)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Errorf("call %d argv =\n  %s\nwant\n  %s", i, lines[i], want[i])
		}
	}
}

func TestParsers(t *testing.T) {
	if got := vmAddress("2001:db8:3100:1781::/64"); got != "" {
		t.Fatalf("subnet accepted as VM address: %q", got)
	}
	if got := vmAddress("2001:DB8:3100:1781::10"); got != "2001:db8:3100:1781::10" {
		t.Fatalf("vmAddress = %q", got)
	}
	for message, fatal := range map[string]bool{
		"error: launch measurement does not match the pinned value":         true,
		"SEV-SNP certificate chain or report signature verification failed": true,
		"failed to fetch VCEK certificate from AMD KDS: 429":                false,
		"error sending request: connection refused":                         false,
		"secret injection failed: something unexpected":                     false,
		"attestation report from VMPL 3 - only VMPL 0-1 are accepted":       true,
		"instance abc is still pending; try again in a few seconds":         false,
	} {
		if isAttestationFailure(message) != fatal {
			t.Errorf("isAttestationFailure(%q) = %v, want %v", message, !fatal, fatal)
		}
	}
	regions, err := parseRegionCRNs("snp-eu=" + crnA + "@Turin," + crnB + "; snp-us=" + hash)
	if err != nil || len(regions["snp-eu"]) != 2 || regions["snp-eu"][0].AMDProduct != "Turin" ||
		regions["snp-eu"][1].AMDProduct != "Genoa" || regions["snp-us"][0].Hash != hash {
		t.Fatalf("parseRegionCRNs = %+v err=%v", regions, err)
	}
	for _, bad := range []string{"", "snp-eu=nothex", "=" + crnA, "snp-eu=" + crnA + "@Zen9", "snp-eu=" + crnA + "@Milan"} {
		if _, err := parseRegionCRNs(bad); err == nil {
			t.Errorf("parseRegionCRNs(%q) accepted", bad)
		}
	}
}

func TestCLIDriverDeploysOnTheOwnersBehalf(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	script := filepath.Join(dir, "aleph")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
printf '%s\n' "$*" >> "`+argsFile+`"
case "$*" in
  *"instance list"*) echo '[]' ;;
  *"instance create"*) echo '{"item_hash":"`+hash+`"}' ;;
  *"message forget"*) echo '{"item_hash":"`+strings.Repeat("f", 64)+`","type":"FORGET"}' ;;
esac
`), 0o755); err != nil {
		t.Fatal(err)
	}
	owner := "0x00000000000000000000000000000000000000aa"
	driver := cliDriver{bin: script, account: "provisioner", owner: owner, timeout: 10 * time.Second}
	ctx := context.Background()
	if _, err := driver.List(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := driver.Create(ctx, createSpec{Name: "virtroid-pvm-1", CRNHash: crnA, Runtime: "r", Image: "i", VCPUs: 2, MemoryMiB: 4096, DiskMiB: 4096, DataMiB: 30720}); err != nil {
		t.Fatal(err)
	}
	if err := driver.Delete(ctx, hash); err != nil {
		t.Fatal(err)
	}
	recorded, _ := os.ReadFile(argsFile)
	lines := strings.Split(strings.TrimSpace(string(recorded)), "\n")
	want := []string{
		"--json instance list --address " + owner,
		"--json instance create virtroid-pvm-1 --confidential --tee sev-snp --runtime r --image i --vcpus 2 --memory 4096MiB --disk-size 4096MiB --persistent-volume name=virtroid-data,mount=/srv/virtroid,size=30720MiB,persistence=host --crn " + crnA + " --on-behalf-of " + owner + " --account provisioner",
		"--json message forget " + hash + " --yes --on-behalf-of " + owner + " --reason Virtroid runtime VM retired --account provisioner",
	}
	if len(lines) != len(want) {
		t.Fatalf("argv lines = %q", lines)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Errorf("call %d argv =\n  %s\nwant\n  %s", i, lines[i], want[i])
		}
	}
	if isEVMAddress("0x123") || !isEVMAddress(owner) {
		t.Fatal("isEVMAddress")
	}
}

type fakeProgress struct{ note string }

func (f *fakeProgress) Progress(context.Context, string) string { return f.note }

func TestCreatingVMReportsProgressOnlyWhenItChanges(t *testing.T) {
	cp := &fakeControlPlane{vms: []provisionedVM{{ID: "pvm-1", Region: "snp-eu", State: vmStateCreating, Desired: "present", ItemHash: hash, CRNHash: crnA}}}
	aleph := &fakeAleph{instances: []alephInstance{{ItemHash: hash, Name: "virtroid-pvm-1", NodeHash: crnA}}}
	r := testReconciler(t, cp, aleph)
	progress := &fakeProgress{note: "Downloading the system image"}
	r.progress = progress
	for i := 0; i < 3; i++ {
		if err := r.runOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	progress.note = "Booting and checking the system image"
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(cp.reports) != 2 || cp.reports[0].report.Progress != "Downloading the system image" ||
		cp.reports[1].report.Progress != "Booting and checking the system image" || cp.reports[1].report.State != "" {
		t.Fatalf("reports = %+v, want two progress notes", cp.reports)
	}
}

func TestComputeNodeStatusDescriptions(t *testing.T) {
	text := func(raw string) string {
		var execution crnExecution
		if err := json.Unmarshal([]byte(raw), &execution); err != nil {
			t.Fatal(err)
		}
		return execution.describe()
	}
	for raw, want := range map[string]string{
		`{"allocation":{"state":"downloading"},"status":{}}`:                                  "Downloading the system image",
		`{"allocation":{"state":"started"},"status":{"preparing_at":"x"}}`:                    "Preparing its disks",
		`{"allocation":{},"status":{"preparing_at":"x","prepared_at":"x","starting_at":"x"}}`: "Booting and checking the system image",
		`{"running":true,"allocation":{},"status":{"started_at":"x"}}`:                        "Booted; waiting for its network address",
	} {
		if got := text(raw); got != want {
			t.Errorf("describe(%s) = %q, want %q", raw, got, want)
		}
	}
	if got := text(`{"allocation":{"state":"downloading","attempts":1,"error":"disk full"},"status":{}}`); !strings.Contains(got, "attempt 2") || !strings.Contains(got, "disk full") {
		t.Errorf("error description = %q", got)
	}
}

// fakeBoots reports the VM's current boot; next, when set, is what the VM
// shows on later reads (a restart during an unlock).
type fakeBoots struct {
	current string
	next    string
	reads   int
}

func (f *fakeBoots) BootIdentity(context.Context, string, string) (string, error) {
	f.reads++
	identity := f.current
	if f.next != "" {
		f.current, f.next = f.next, ""
	}
	if identity == "" {
		return "", errors.New("unreachable")
	}
	return identity, nil
}

func bootingVM(state string) *fakeControlPlane {
	return &fakeControlPlane{vms: []provisionedVM{{ID: "pvm-1", Region: "snp-eu", State: state, Desired: "present",
		ItemHash: hash, CRNHash: crnA, PublicIP: "2001:db8:3100:1781::10"}}}
}

func TestRestartedVMIsUnlockedAgain(t *testing.T) {
	cp := bootingVM(vmStateUnlocking)
	aleph := &fakeAleph{instances: []alephInstance{{ItemHash: hash, Name: "virtroid-pvm-1", NodeHash: crnA}}}
	boots := &fakeBoots{current: "boot-1"}
	clock := time.Unix(1_800_000_000, 0)
	r := testReconciler(t, cp, aleph)
	r.boots = boots
	r.now = func() time.Time { return clock }
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if recorded, _ := r.unlockedBoot("pvm-1"); recorded != "boot-1" || cp.last(t).State != vmStateBooting {
		t.Fatalf("recorded boot %q after report %+v", recorded, cp.last(t))
	}

	// Same boot: nothing to do.
	cp.vms[0].State = vmStateBooting
	clock = clock.Add(bootCheckEvery)
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.unlocked) != 1 {
		t.Fatalf("unlocked %d times without a restart", len(aleph.unlocked))
	}

	// The VM restarted: unlock it again, with the same secrets.
	boots.current = "boot-2"
	clock = clock.Add(bootCheckEvery)
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.unlocked) != 2 || aleph.unlocked[1].Secrets["virtroid_node_key"] != aleph.unlocked[0].Secrets["virtroid_node_key"] {
		t.Fatalf("unlocks after a restart = %d", len(aleph.unlocked))
	}
	if recorded, _ := r.unlockedBoot("pvm-1"); recorded != "boot-2" {
		t.Fatalf("recorded boot = %q, want boot-2", recorded)
	}
	if got := cp.last(t); got.Progress == "" || got.State != "" {
		t.Fatalf("report after the restart = %+v", got)
	}

	// Checks are paced.
	boots.current = "boot-3"
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.unlocked) != 2 {
		t.Fatal("checked again before bootCheckEvery")
	}
}

func TestUnlockThatRacesARestartIsRepeated(t *testing.T) {
	cp := bootingVM(vmStateUnlocking)
	aleph := &fakeAleph{instances: []alephInstance{{ItemHash: hash, Name: "virtroid-pvm-1", NodeHash: crnA}}}
	boots := &fakeBoots{current: "boot-1", next: "boot-2"}
	clock := time.Unix(1_800_000_000, 0)
	r := testReconciler(t, cp, aleph)
	r.boots = boots
	r.now = func() time.Time { return clock }
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if recorded, _ := r.unlockedBoot("pvm-1"); recorded != "" {
		t.Fatalf("recorded %q although the VM restarted during the unlock", recorded)
	}
	cp.vms[0].State = vmStateBooting
	clock = clock.Add(bootCheckEvery)
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.unlocked) != 2 {
		t.Fatalf("unlocked %d times, want a second unlock of the new boot", len(aleph.unlocked))
	}
	if recorded, _ := r.unlockedBoot("pvm-1"); recorded != "boot-2" {
		t.Fatalf("recorded boot = %q, want boot-2", recorded)
	}
}

func TestVMThatKeepsRestartingIsRetired(t *testing.T) {
	cp := bootingVM(vmStateBooting)
	aleph := &fakeAleph{instances: []alephInstance{{ItemHash: hash, Name: "virtroid-pvm-1", NodeHash: crnA}}}
	boots := &fakeBoots{}
	clock := time.Unix(1_800_000_000, 0)
	r := testReconciler(t, cp, aleph)
	r.boots = boots
	r.now = func() time.Time { return clock }
	if err := r.saveUnlockedBoot("pvm-1", "boot-0"); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= maxRestartsBeforeReady; i++ {
		boots.current = fmt.Sprintf("boot-%d", i)
		clock = clock.Add(bootCheckEvery)
		if err := r.runOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := cp.last(t); got.Failure != "" {
			t.Fatalf("retired after %d restarts", i)
		}
	}
	if len(aleph.unlocked) != maxRestartsBeforeReady {
		t.Fatalf("unlocked %d times, want %d", len(aleph.unlocked), maxRestartsBeforeReady)
	}
	boots.current = "boot-next"
	clock = clock.Add(bootCheckEvery)
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := cp.last(t); !strings.Contains(got.Failure, "restarted") {
		t.Fatalf("report = %+v, want a failure", got)
	}
	if len(aleph.unlocked) != maxRestartsBeforeReady {
		t.Fatal("unlocked a VM it retired")
	}
}

func TestReadyVMWithoutARecordedBootIsNotUnlockedAgain(t *testing.T) {
	cp := bootingVM(vmStateReady)
	aleph := &fakeAleph{instances: []alephInstance{{ItemHash: hash, Name: "virtroid-pvm-1", NodeHash: crnA}}}
	r := testReconciler(t, cp, aleph)
	seen := r.now().Add(-30 * time.Second)
	cp.vms[0].NodeSeenAt = &seen
	r.boots = &fakeBoots{current: "boot-1"}
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if recorded, _ := r.unlockedBoot("pvm-1"); recorded != "boot-1" || len(aleph.unlocked) != 0 {
		t.Fatalf("recorded %q, unlocked %d times", recorded, len(aleph.unlocked))
	}
}

// The provisioner lost its boot record, and the ready VM's node has gone
// quiet: it may have restarted and be waiting, so it is unlocked again.
func TestQuietReadyVMWithoutARecordedBootIsUnlockedAgain(t *testing.T) {
	cp := bootingVM(vmStateReady)
	aleph := &fakeAleph{instances: []alephInstance{{ItemHash: hash, Name: "virtroid-pvm-1", NodeHash: crnA}}}
	r := testReconciler(t, cp, aleph)
	seen := r.now().Add(-10 * time.Minute)
	cp.vms[0].NodeSeenAt = &seen
	r.boots = &fakeBoots{current: "boot-2"}
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.unlocked) != 1 {
		t.Fatalf("unlocked %d times, want 1", len(aleph.unlocked))
	}
}

func TestUnreachableAgentIsLeftAlone(t *testing.T) {
	cp := bootingVM(vmStateBooting)
	aleph := &fakeAleph{instances: []alephInstance{{ItemHash: hash, Name: "virtroid-pvm-1", NodeHash: crnA}}}
	r := testReconciler(t, cp, aleph)
	r.boots = &fakeBoots{}
	if err := r.saveUnlockedBoot("pvm-1", "boot-1"); err != nil {
		t.Fatal(err)
	}
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.unlocked) != 0 || len(cp.reports) != 0 {
		t.Fatalf("acted on an unreadable boot: unlocked=%d reports=%+v", len(aleph.unlocked), cp.reports)
	}
}

func TestComputeNodeAgentAddress(t *testing.T) {
	var execution crnExecution
	if err := json.Unmarshal([]byte(`{"networking":{"host_ipv4":"192.0.2.7","mapped_ports":{"22":{"host":40026,"tcp":true},"8443":{"host":40027,"tcp":true}}}}`), &execution); err != nil {
		t.Fatal(err)
	}
	port := execution.Networking.MappedPorts["8443"]
	if execution.Networking.HostIPv4 != "192.0.2.7" || port.Host != 40027 {
		t.Fatalf("networking = %+v", execution.Networking)
	}
}

func TestDeleteThatSubmitsNothingFails(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "aleph")
	// The real CLI's answer to an unconfirmed forget: exit 0, nothing sent.
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho Aborted. >&2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, owner := range []string{"", "0x00000000000000000000000000000000000000aa"} {
		driver := cliDriver{bin: script, account: "provisioner", owner: owner, timeout: 10 * time.Second}
		if err := driver.Delete(context.Background(), hash); err == nil {
			t.Errorf("owner=%q: a delete that submitted nothing succeeded", owner)
		}
	}
}

func TestDeletedOrphanIsNotForgottenAgainWhileStillListed(t *testing.T) {
	orphan := strings.Repeat("9", 64)
	cp := &fakeControlPlane{}
	aleph := &fakeAleph{instances: []alephInstance{{ItemHash: orphan, Name: "virtroid-pvm-gone", NodeHash: crnA}}}
	clock := time.Unix(1_800_000_000, 0)
	r := testReconciler(t, cp, aleph)
	r.now = func() time.Time { return clock }
	for i := 0; i < 3; i++ {
		if err := r.runOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(10 * time.Second)
	}
	if len(aleph.deleted) != 1 {
		t.Fatalf("deleted %d times while the listing lagged, want 1", len(aleph.deleted))
	}
	clock = clock.Add(forgetSettles)
	if err := r.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(aleph.deleted) != 2 {
		t.Fatalf("deleted %d times, want a retry once the FORGET should have settled", len(aleph.deleted))
	}
}
