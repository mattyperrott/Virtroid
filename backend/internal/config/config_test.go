package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRuntimeImportSpoolSettings(t *testing.T) {
	t.Setenv("RUNTIME_IMPORT_SPOOL_DIR", "/var/spool/imports")
	t.Setenv("RUNTIME_IMPORT_SPOOL_MAX_BYTES", "2048")
	cfg := LoadServer()
	if cfg.RuntimeImportSpoolDir != "/var/spool/imports" || cfg.RuntimeImportSpoolMaxBytes != 2048 {
		t.Fatalf("spool settings = %q, %d", cfg.RuntimeImportSpoolDir, cfg.RuntimeImportSpoolMaxBytes)
	}
	for _, invalid := range []string{"", "-1", "0", "lots"} {
		t.Setenv("RUNTIME_IMPORT_SPOOL_MAX_BYTES", invalid)
		if got := LoadServer().RuntimeImportSpoolMaxBytes; got != defaultRuntimeImportSpoolMaxBytes {
			t.Fatalf("spool limit for %q = %d, want the default", invalid, got)
		}
	}
}

func TestBootstrapAndNodeAdvertiseDefaultsFailClosedInProduction(t *testing.T) {
	t.Setenv("APP_ENV", "production")
	t.Setenv("BOOTSTRAP_ENABLED", "")
	t.Setenv("BOOTSTRAP_REQUIRE_INVITE", "")
	t.Setenv("NODE_DEVELOPMENT_ENROLLMENT_ENABLED", "true")
	t.Setenv("NODE_ALLOWED_ADVERTISE_ADDRS", " virtnoded, node.internal,virtnoded ")

	cfg := LoadServer()
	if !cfg.BootstrapEnabled {
		t.Fatal("bootstrap endpoint disabled by default in production")
	}
	if !cfg.BootstrapRequireInvite {
		t.Fatal("anonymous bootstrap enabled by default in production")
	}
	if !cfg.BootstrapAutoIssueInvite {
		t.Fatal("automatic one-time bootstrap invitation disabled by default in production")
	}
	if cfg.NodeDevelopmentEnrollmentEnabled {
		t.Fatal("development node enrollment enabled in production")
	}
	if len(cfg.NodeAllowedAdvertiseAddrs) != 2 || cfg.NodeAllowedAdvertiseAddrs[0] != "virtnoded" || cfg.NodeAllowedAdvertiseAddrs[1] != "node.internal" {
		t.Fatalf("NodeAllowedAdvertiseAddrs = %#v, want trimmed unique entries", cfg.NodeAllowedAdvertiseAddrs)
	}
}

func TestNodeDevelopmentEnrollmentDefaultsToDevelopmentOnly(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	t.Setenv("NODE_DEVELOPMENT_ENROLLMENT_ENABLED", "")
	if cfg := LoadServer(); !cfg.NodeDevelopmentEnrollmentEnabled {
		t.Fatal("development node enrollment disabled by default in development")
	}

	t.Setenv("NODE_DEVELOPMENT_ENROLLMENT_ENABLED", "false")
	if cfg := LoadServer(); cfg.NodeDevelopmentEnrollmentEnabled {
		t.Fatal("development node enrollment ignored explicit opt-out")
	}
}

func TestNodeRegistrationSecretNeverFallsBackToCallbackSharedSecret(t *testing.T) {
	t.Setenv("NODE_SHARED_SECRET", "callback-secret")
	t.Setenv("NODE_REGISTRATION_SECRET", "")
	if cfg := LoadServer(); cfg.NodeRegistrationSecret != "" {
		t.Fatalf("server registration secret = %q, want no shared-secret fallback", cfg.NodeRegistrationSecret)
	}
	if cfg := LoadNode(); cfg.RegistrationSecret != "" {
		t.Fatalf("node registration secret = %q, want no shared-secret fallback", cfg.RegistrationSecret)
	}

	t.Setenv("NODE_REGISTRATION_SECRET", "  explicit-development-secret  ")
	if cfg := LoadServer(); cfg.NodeRegistrationSecret != "explicit-development-secret" {
		t.Fatalf("server registration secret = %q, want explicit trimmed value", cfg.NodeRegistrationSecret)
	}
	if cfg := LoadNode(); cfg.RegistrationSecret != "explicit-development-secret" {
		t.Fatalf("node registration secret = %q, want explicit trimmed value", cfg.RegistrationSecret)
	}
}

func TestBootstrapDefaultsToInviteGatedProductionAndHonorsOverride(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	t.Setenv("BOOTSTRAP_ENABLED", "")
	t.Setenv("BOOTSTRAP_REQUIRE_INVITE", "")
	t.Setenv("BOOTSTRAP_AUTO_ISSUE_INVITE", "")
	if cfg := LoadServer(); !cfg.BootstrapEnabled || !cfg.BootstrapRequireInvite {
		t.Fatal("bootstrap did not default to an enabled, invite-gated endpoint in development")
	}
	if cfg := LoadServer(); !cfg.BootstrapAutoIssueInvite {
		t.Fatal("bootstrap did not default to automatic invitation issuance")
	}

	t.Setenv("APP_ENV", "production")
	t.Setenv("BOOTSTRAP_ENABLED", "")
	t.Setenv("BOOTSTRAP_REQUIRE_INVITE", "false")
	if cfg := LoadServer(); !cfg.BootstrapEnabled || !cfg.BootstrapRequireInvite {
		t.Fatal("production bootstrap did not enforce an enabled, invite-gated endpoint")
	}

	t.Setenv("APP_ENV", "development")
	t.Setenv("BOOTSTRAP_ENABLED", "false")
	if cfg := LoadServer(); cfg.BootstrapEnabled {
		t.Fatal("bootstrap did not honor explicit development opt-out")
	}

	t.Setenv("BOOTSTRAP_ENABLED", "true")
	t.Setenv("BOOTSTRAP_REQUIRE_INVITE", "false")
	t.Setenv("BOOTSTRAP_AUTO_ISSUE_INVITE", "false")
	if cfg := LoadServer(); cfg.BootstrapRequireInvite {
		t.Fatal("development bootstrap invite requirement did not honor explicit opt-out")
	}
	if cfg := LoadServer(); cfg.BootstrapAutoIssueInvite {
		t.Fatal("development automatic invitation issuance did not honor explicit opt-out")
	}
}

func TestRuntimeLogRetentionDefaultsAndOverride(t *testing.T) {
	t.Setenv("RUNTIME_LOG_RETENTION", "")
	if cfg := LoadServer(); cfg.RuntimeLogRetention != 30*24*time.Hour {
		t.Fatalf("RuntimeLogRetention = %s, want 720h", cfg.RuntimeLogRetention)
	}

	t.Setenv("RUNTIME_LOG_RETENTION", "168h")
	if cfg := LoadServer(); cfg.RuntimeLogRetention != 7*24*time.Hour {
		t.Fatalf("RuntimeLogRetention = %s, want 168h", cfg.RuntimeLogRetention)
	}
}

func TestAppCatalogSyncFollowsTheSignedIndexByDefault(t *testing.T) {
	t.Setenv("APP_CATALOG_SYNC_ENABLED", "")
	t.Setenv("APP_CATALOG_SYNC_INTERVAL", "")
	t.Setenv("APP_CATALOG_SYNC_MAX_APPS", "")
	cfg := LoadServer()
	if !cfg.AppCatalogSyncEnabled || cfg.AppCatalogSyncInterval != time.Hour || cfg.AppCatalogSyncMaxApps != 10000 {
		t.Fatalf("sync enabled=%v interval=%s max=%d, want on, hourly, 10000", cfg.AppCatalogSyncEnabled, cfg.AppCatalogSyncInterval, cfg.AppCatalogSyncMaxApps)
	}

	t.Setenv("APP_CATALOG_SYNC_ENABLED", "false")
	if cfg := LoadServer(); cfg.AppCatalogSyncEnabled {
		t.Fatal("app catalog sync ignored an explicit opt-out")
	}
}

func TestRuntimeNotificationRateLimitDefaultsAndFailsSafe(t *testing.T) {
	t.Setenv("RUNTIME_NOTIFICATION_RATE_LIMIT_PER_MINUTE", "")
	if got := LoadServer().RuntimeNotificationRateLimit; got != 120 {
		t.Fatalf("default runtime notification rate limit = %d, want 120", got)
	}

	t.Setenv("RUNTIME_NOTIFICATION_RATE_LIMIT_PER_MINUTE", "45")
	if got := LoadServer().RuntimeNotificationRateLimit; got != 45 {
		t.Fatalf("configured runtime notification rate limit = %d, want 45", got)
	}

	t.Setenv("RUNTIME_NOTIFICATION_RATE_LIMIT_PER_MINUTE", "0")
	if got := LoadServer().RuntimeNotificationRateLimit; got != 120 {
		t.Fatalf("unsafe runtime notification rate limit = %d, want safe default", got)
	}
}

func TestRenterdPasswordLoadsFromMountedSecretFile(t *testing.T) {
	secretPath := filepath.Join(t.TempDir(), "renterd-api-password")
	if err := os.WriteFile(secretPath, []byte("file-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NODE_SIA_RENTERD_PASSWORD_FILE", secretPath)
	t.Setenv("NODE_SIA_RENTERD_PASSWORD", "environment-secret")

	if cfg := LoadNode(); cfg.RenterdPassword != "file-secret" {
		t.Fatalf("RenterdPassword = %q, want mounted file value", cfg.RenterdPassword)
	}
}

func TestRenterdPasswordFileFailsClosed(t *testing.T) {
	t.Setenv("NODE_SIA_RENTERD_PASSWORD_FILE", filepath.Join(t.TempDir(), "missing"))
	t.Setenv("NODE_SIA_RENTERD_PASSWORD", "environment-secret")

	if cfg := LoadNode(); cfg.RenterdPassword != "" {
		t.Fatalf("RenterdPassword = %q, want no environment fallback for a configured missing secret file", cfg.RenterdPassword)
	}
}

func TestNodeDefaultAppsCanBeNone(t *testing.T) {
	t.Setenv("NODE_DEFAULT_APP_PACKAGES", "")
	os.Unsetenv("NODE_DEFAULT_APP_PACKAGES")
	if got := LoadNode().DefaultAppPackages; len(got) != 1 || got[0] != "org.fdroid.basic" {
		t.Fatalf("unset: DefaultAppPackages = %q, want [org.fdroid.basic]", got)
	}

	// An image with its own app store sets it empty.
	t.Setenv("NODE_DEFAULT_APP_PACKAGES", "")
	if got := LoadNode().DefaultAppPackages; len(got) != 0 {
		t.Fatalf("empty: DefaultAppPackages = %q, want none", got)
	}

	t.Setenv("NODE_DEFAULT_APP_PACKAGES", "org.example.a, org.example.b,org.example.a")
	if got := LoadNode().DefaultAppPackages; len(got) != 2 || got[0] != "org.example.a" || got[1] != "org.example.b" {
		t.Fatalf("list: DefaultAppPackages = %q, want [org.example.a org.example.b]", got)
	}
}

func TestNodeDiskHeadroomDefaultsAndOverrides(t *testing.T) {
	t.Setenv("NODE_MIN_FREE_DISK_BYTES", "")
	t.Setenv("NODE_MIN_FREE_DISK_PERCENT", "")
	cfg := LoadNode()
	if cfg.MinFreeDiskBytes != 10<<30 {
		t.Fatalf("MinFreeDiskBytes = %d, want %d", cfg.MinFreeDiskBytes, int64(10<<30))
	}
	if cfg.MinFreeDiskPercent != 5 {
		t.Fatalf("MinFreeDiskPercent = %d, want 5", cfg.MinFreeDiskPercent)
	}

	t.Setenv("NODE_MIN_FREE_DISK_BYTES", "21474836480")
	t.Setenv("NODE_MIN_FREE_DISK_PERCENT", "8")
	cfg = LoadNode()
	if cfg.MinFreeDiskBytes != 20<<30 {
		t.Fatalf("MinFreeDiskBytes = %d, want %d", cfg.MinFreeDiskBytes, int64(20<<30))
	}
	if cfg.MinFreeDiskPercent != 8 {
		t.Fatalf("MinFreeDiskPercent = %d, want 8", cfg.MinFreeDiskPercent)
	}
}

func TestNodeDiskHeadroomInvalidValuesFailToSafeDefaults(t *testing.T) {
	for _, test := range []struct {
		name    string
		bytes   string
		percent string
	}{
		{name: "negative", bytes: "-1", percent: "-1"},
		{name: "overflow", bytes: "9223372036854775808", percent: "101"},
		{name: "malformed", bytes: "ten-gib", percent: "five"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("NODE_MIN_FREE_DISK_BYTES", test.bytes)
			t.Setenv("NODE_MIN_FREE_DISK_PERCENT", test.percent)
			cfg := LoadNode()
			if cfg.MinFreeDiskBytes != 10<<30 || cfg.MinFreeDiskPercent != 5 {
				t.Fatalf(
					"disk headroom = %d bytes/%d percent, want safe defaults",
					cfg.MinFreeDiskBytes,
					cfg.MinFreeDiskPercent,
				)
			}
		})
	}
}

func TestTrialVMSettings(t *testing.T) {
	t.Setenv("PROVISIONER_MAX_VMS", "1000")
	cfg := LoadServer()
	if cfg.ProvisionerTrialMaxVMs != defaultProvisionerTrialMaxVMs || cfg.ProvisionerTrialVMsPerSourceHour != defaultProvisionerTrialVMsPerSourceHour {
		t.Fatalf("defaults = %d, %d", cfg.ProvisionerTrialMaxVMs, cfg.ProvisionerTrialVMsPerSourceHour)
	}
	t.Setenv("PROVISIONER_TRIAL_MAX_VMS", "40")
	t.Setenv("PROVISIONER_TRIAL_VMS_PER_SOURCE_HOUR", "0")
	cfg = LoadServer()
	if cfg.ProvisionerTrialMaxVMs != 40 || cfg.ProvisionerTrialVMsPerSourceHour != 0 {
		t.Fatalf("set = %d, %d", cfg.ProvisionerTrialMaxVMs, cfg.ProvisionerTrialVMsPerSourceHour)
	}
	t.Setenv("PROVISIONER_TRIAL_MAX_VMS", "0")
	if got := LoadServer().ProvisionerTrialMaxVMs; got != 0 {
		t.Fatalf("closed trials = %d", got)
	}
	for _, invalid := range []string{"-1", "lots"} {
		t.Setenv("PROVISIONER_TRIAL_MAX_VMS", invalid)
		t.Setenv("PROVISIONER_TRIAL_VMS_PER_SOURCE_HOUR", invalid)
		cfg = LoadServer()
		if cfg.ProvisionerTrialMaxVMs != defaultProvisionerTrialMaxVMs || cfg.ProvisionerTrialVMsPerSourceHour != defaultProvisionerTrialVMsPerSourceHour {
			t.Fatalf("for %q = %d, %d, want the defaults", invalid, cfg.ProvisionerTrialMaxVMs, cfg.ProvisionerTrialVMsPerSourceHour)
		}
	}

	// However it's set, half the VMs stay for paying accounts, trials' data
	// removal included: a quarter of them, rounded up, for trials.
	t.Setenv("PROVISIONER_TRIAL_MAX_VMS", "500")
	for maxVMs, want := range map[string]int{"0": 0, "1": 1, "4": 1, "5": 2, "20": 5, "1000": 250} {
		t.Setenv("PROVISIONER_MAX_VMS", maxVMs)
		if got := LoadServer().ProvisionerTrialMaxVMs; got != want {
			t.Fatalf("trial VMs of %s = %d, want %d", maxVMs, got, want)
		}
	}
}

func TestPaymentsMinPaidDepositDefaultsAndOverride(t *testing.T) {
	t.Setenv("PAYMENTS_MIN_PAID_DEPOSIT_USDT", "")
	if cfg := LoadServer(); cfg.PaymentsMinPaidDepositMicro != 10_000_000 {
		t.Fatalf("PaymentsMinPaidDepositMicro = %d, want 10 USDT", cfg.PaymentsMinPaidDepositMicro)
	}
	t.Setenv("PAYMENTS_MIN_PAID_DEPOSIT_USDT", "25")
	if cfg := LoadServer(); cfg.PaymentsMinPaidDepositMicro != 25_000_000 {
		t.Fatalf("PaymentsMinPaidDepositMicro = %d, want 25 USDT", cfg.PaymentsMinPaidDepositMicro)
	}
	// 0 lets any deposit end a trial.
	t.Setenv("PAYMENTS_MIN_PAID_DEPOSIT_USDT", "0")
	if cfg := LoadServer(); cfg.PaymentsMinPaidDepositMicro != 0 {
		t.Fatalf("PaymentsMinPaidDepositMicro = %d, want 0", cfg.PaymentsMinPaidDepositMicro)
	}
	for _, invalid := range []string{"-1", "ten", "1000001"} {
		t.Setenv("PAYMENTS_MIN_PAID_DEPOSIT_USDT", invalid)
		if cfg := LoadServer(); cfg.PaymentsMinPaidDepositMicro != 10_000_000 {
			t.Fatalf("PAYMENTS_MIN_PAID_DEPOSIT_USDT=%q gives %d, want the 10 USDT default", invalid, cfg.PaymentsMinPaidDepositMicro)
		}
	}
}
