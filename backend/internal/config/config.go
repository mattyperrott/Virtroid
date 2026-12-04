package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const defaultRuntimeImportSpoolMaxBytes int64 = 1 << 30

const (
	defaultProvisionerTrialMaxVMs           = 10
	defaultProvisionerTrialVMsPerSourceHour = 3
)

type ServerConfig struct {
	AppEnv                           string
	BindAddr                         string
	DatabaseURL                      string
	PublicBaseURL                    string
	PublicRelayURL                   string
	ControlPlaneCallbackPrivateKey   string
	NodeRegistrationSecret           string
	NodeDevelopmentEnrollmentEnabled bool
	NodeAllowedAdvertiseAddrs        []string
	// NodeAllowedRemoteAddrs lists the IPs of remote nodes that serve their own
	// public TLS endpoint. Empty means no remote nodes are accepted.
	NodeAllowedRemoteAddrs          []string
	BootstrapEnabled                bool
	BootstrapRequireInvite          bool
	BootstrapAutoIssueInvite        bool
	BootstrapRateLimitPerMinute     int
	BootstrapMaxBodyBytes           int64
	TrustProxyHeaders               bool
	SecurityEventRateLimitPerMinute int
	SecurityEventRetention          time.Duration
	RuntimeLogRetention             time.Duration
	SessionReaperInterval           time.Duration
	ActiveSessionTimeout            time.Duration
	// AppCatalogSyncEnabled follows F-Droid's signed index (on by default).
	AppCatalogSyncEnabled        bool
	AppCatalogSyncInterval       time.Duration
	AppCatalogSyncMaxApps        int
	RuntimeNotificationRateLimit int
	// RuntimeImportSpoolDir holds sealed imports on their way to a VM, at most
	// RuntimeImportSpoolMaxBytes of them at once.
	RuntimeImportSpoolDir           string
	RuntimeImportSpoolMaxBytes      int64
	OperatorConsoleEnabled          bool
	OperatorConsoleToken            string
	OperatorSessionTTL              time.Duration
	OperatorLoginRateLimitPerMinute int
	ReleaseSourceSHA                string
	ReleaseSchemaVersion            string
	ReleaseDeploymentTreeSHA256     string
	// Provisioning of dedicated runtime VMs on Aleph Cloud. ProvisionerMaxVMs
	// of 0 turns it off; the provisioner authenticates with ProvisionerPublicKey.
	ProvisionerPublicKey string
	ProvisionedRegions   []string
	ProvisionerMaxVMs    int
	// ProvisionerTrialMaxVMs is how many of those free trial accounts may hold;
	// the rest are kept for paying accounts. ProvisionerTrialVMsPerSourceHour
	// is how many new ones one source address may ask for (0 = no limit).
	ProvisionerTrialMaxVMs           int
	ProvisionerTrialVMsPerSourceHour int
	ProvisionerWarmSpares            int
	ProvisionerSetupTimeout          time.Duration
	ProvisionerRetireAfter           time.Duration
	// ProvisionerNodeSilentAfter retires a ready VM whose node has not
	// reported for this long (0 = never).
	ProvisionerNodeSilentAfter time.Duration
	// RuntimeAndroidVersion is the Android the deployed runtime VM image runs
	// (android-14 or android-16); runtimes are labelled with it.
	RuntimeAndroidVersion string
	// SNPMeasurementsPath is the signed list of approved runtime VM launch
	// measurements, served to phones as is.
	SNPMeasurementsPath string
	// Sia storage of runtime snapshots. SiaIndexerAppURL is the indexer's
	// application API as nodes reach it; empty leaves Sia storage off. Every
	// account's keys on the indexer derive from SiaKeySecret.
	SiaIndexerAppURL        string
	SiaIndexerAdminURL      string
	SiaIndexerAdminPassword string
	SiaKeySecret            string
	SiaQuota                string
	SiaMaxPinnedBytes       int64
	SiaFundTargetBytes      int64
	SiaDataShards           int
	SiaTotalShards          int
	// USDT (TRC20) wallets: the extended public key deposit addresses derive
	// from, and the key the payments service signs its reports with. Empty
	// TronDepositXPub leaves wallets off.
	TronDepositXPub   string
	PaymentsPublicKey string
	// PaymentsMaxDepositMicro is the largest single deposit credited without
	// the operator: a larger one is held and the operator told.
	PaymentsMaxDepositMicro int64
	// PaymentsMinPaidDepositMicro is how much an account's deposits must add
	// up to before its trial ends and it pays for use. Smaller deposits are
	// credited and count toward it.
	PaymentsMinPaidDepositMicro int64
	// What paid accounts are charged, in millionths of a USDT: per hour of
	// the account's runtime VM (or of a runtime running on a shared node),
	// and per GiB of stored runtime data per 30 days.
	RuntimePriceHourMicro     int64
	StoragePriceGiBMonthMicro int64
	// What one runtime VM costs per hour on Aleph, in millionths of a US
	// dollar; the operator console estimates VM spending with it.
	RuntimeVMCostHourMicro int64
}

const (
	// 0.10 USDT per runtime hour and 0.05 USDT per GiB-month until the
	// operator sets prices.
	defaultRuntimePriceHourMicro     int64 = 100_000
	defaultStoragePriceGiBMonthMicro int64 = 50_000
	// A 2 vCPU, 4 GiB confidential VM: 2 Aleph compute units, about $0.057.
	defaultRuntimeVMCostHourMicro int64 = 57_000
	maxPriceMicro                 int64 = 1_000_000_000
)

type NodeConfig struct {
	NodeID                string
	NodeName              string
	BindAddr              string
	RelayPort             int
	ControlPlaneURL       string
	PublicControlPlaneURL string
	AdvertiseAddr         string
	// PublicAddr is the IP:port where phones and the control plane reach this
	// node directly over TLS. Empty keeps the node behind the local edge.
	PublicAddr    string
	PublicTLSBind string
	TLSDir        string
	// Region limits which accounts' runtimes are placed on this node.
	Region string
	// SNPAttestation is "auto", "required", or "off": whether the node proves
	// its TLS key lives in an AMD SEV-SNP VM. SNPProduct overrides the EPYC
	// generation read from the report.
	SNPAttestation       string
	SNPReportRoot        string
	SNPProduct           string
	ADBPath              string
	ADBHost              string
	BlobStoreKind        string
	RenterdWorkerURL     string
	RenterdPassword      string
	RenterdBucket        string
	RenterdWalletAddress string
	RenterdMinShards     int
	RenterdTotalShards   int
	RenterdContractSet   string
	DockerNetworkName    string
	// AgentOnHost is set when the node runs on the VM itself rather than in
	// a container: it reaches each runtime's bridge without joining it.
	AgentOnHost bool
	// TorEgress is set when the VM runs a Tor client and a firewall that
	// sends the traffic of runtimes using it there and nowhere else.
	TorEgress                     bool
	TorControlSocket              string
	ControlPlaneCallbackPublicKey string
	RegistrationSecret            string
	PrivateKey                    string
	AppAPKDir                     string
	AppManifestPath               string
	DefaultAppPackages            []string
	NotificationAgentEnabled      bool
	NotificationAgentAPKPath      string
	NotificationAgentAPKSHA256    string
	ViewerCryptPath               string
	HeartbeatInterval             time.Duration
	ReconcileInterval             time.Duration
	TransitionPollInterval        time.Duration
	BlobPreflightInterval         time.Duration
	RuntimeRoot                   string
	MinFreeDiskBytes              int64
	MinFreeDiskPercent            int
}

func LoadServer() ServerConfig {
	appEnv := envOrDefault("APP_ENV", "development")
	developmentEnrollmentEnabled := parseEnvBool("NODE_DEVELOPMENT_ENROLLMENT_ENABLED", strings.EqualFold(appEnv, "development"))
	if !strings.EqualFold(appEnv, "development") {
		// Shared-secret node enrollment is a local-development convenience only.
		// Production authorization always comes from the approved-node registry.
		developmentEnrollmentEnabled = false
	}
	bootstrapRequireInvite := parseEnvBool("BOOTSTRAP_REQUIRE_INVITE", true)
	if !strings.EqualFold(appEnv, "development") {
		// Production identity creation is never anonymous, even if an unsafe
		// environment override bypasses the deployment-script validation.
		bootstrapRequireInvite = true
	}
	bootstrapRateLimit, err := parseEnvInt("BOOTSTRAP_RATE_LIMIT_PER_MINUTE", 5)
	if err != nil {
		bootstrapRateLimit = 5
	}
	bootstrapMaxBodyBytes, err := parseEnvInt("BOOTSTRAP_MAX_BODY_BYTES", 32768)
	if err != nil {
		bootstrapMaxBodyBytes = 32768
	}
	securityEventRateLimit, err := parseEnvInt("SECURITY_EVENT_RATE_LIMIT_PER_MINUTE", 120)
	if err != nil {
		securityEventRateLimit = 120
	}
	securityEventRetention := parseEnvDuration("SECURITY_EVENT_RETENTION", 7*24*time.Hour)
	runtimeNotificationRateLimit, err := parseEnvInt("RUNTIME_NOTIFICATION_RATE_LIMIT_PER_MINUTE", 120)
	if err != nil || runtimeNotificationRateLimit <= 0 {
		runtimeNotificationRateLimit = 120
	}
	runtimeLogRetention := parseEnvDuration("RUNTIME_LOG_RETENTION", 30*24*time.Hour)
	sessionReaperInterval := parseEnvDuration("SESSION_REAPER_INTERVAL", 30*time.Second)
	activeSessionTimeout := parseEnvDuration("ACTIVE_SESSION_TIMEOUT", 2*time.Minute)
	appCatalogSyncInterval := parseEnvDuration("APP_CATALOG_SYNC_INTERVAL", time.Hour)
	appCatalogSyncMaxApps, err := parseEnvInt("APP_CATALOG_SYNC_MAX_APPS", 10000)
	if err != nil {
		appCatalogSyncMaxApps = 10000
	}
	operatorLoginRateLimit, err := parseEnvInt("OPERATOR_LOGIN_RATE_LIMIT_PER_MINUTE", 5)
	if err != nil || operatorLoginRateLimit <= 0 {
		operatorLoginRateLimit = 5
	}
	siaMaxPinnedBytes, err := parseEnvInt64("SIA_MAX_PINNED_BYTES", 64<<30)
	if err != nil {
		siaMaxPinnedBytes = 64 << 30
	}
	siaFundTargetBytes, err := parseEnvInt64("SIA_FUND_TARGET_BYTES", 1<<30)
	if err != nil {
		siaFundTargetBytes = 1 << 30
	}
	siaDataShards, err := parseEnvInt("SIA_DATA_SHARDS", 10)
	if err != nil {
		siaDataShards = 10
	}
	siaTotalShards, err := parseEnvInt("SIA_TOTAL_SHARDS", 30)
	if err != nil {
		siaTotalShards = 30
	}
	runtimePriceHourMicro, err := parseEnvInt64("RUNTIME_PRICE_PER_HOUR_MICRO", defaultRuntimePriceHourMicro)
	if err != nil || runtimePriceHourMicro < 0 || runtimePriceHourMicro > maxPriceMicro {
		runtimePriceHourMicro = defaultRuntimePriceHourMicro
	}
	storagePriceGiBMonthMicro, err := parseEnvInt64("STORAGE_PRICE_PER_GIB_MONTH_MICRO", defaultStoragePriceGiBMonthMicro)
	if err != nil || storagePriceGiBMonthMicro < 0 || storagePriceGiBMonthMicro > maxPriceMicro {
		storagePriceGiBMonthMicro = defaultStoragePriceGiBMonthMicro
	}
	runtimeVMCostHourMicro, err := parseEnvInt64("RUNTIME_VM_COST_PER_HOUR_MICRO", defaultRuntimeVMCostHourMicro)
	if err != nil || runtimeVMCostHourMicro < 0 || runtimeVMCostHourMicro > maxPriceMicro {
		runtimeVMCostHourMicro = defaultRuntimeVMCostHourMicro
	}
	provisionerMaxVMs, err := parseEnvInt("PROVISIONER_MAX_VMS", 0)
	if err != nil || provisionerMaxVMs < 0 {
		provisionerMaxVMs = 0
	}
	provisionerTrialMaxVMs, err := parseEnvInt("PROVISIONER_TRIAL_MAX_VMS", defaultProvisionerTrialMaxVMs)
	if err != nil || provisionerTrialMaxVMs < 0 {
		provisionerTrialMaxVMs = defaultProvisionerTrialMaxVMs
	}
	// Trials may hold a quarter of the VMs at most and removing their data as
	// much again, so at least half always stays for paying accounts.
	provisionerTrialMaxVMs = min(provisionerTrialMaxVMs, (provisionerMaxVMs+3)/4)
	provisionerTrialVMsPerSourceHour, err := parseEnvInt("PROVISIONER_TRIAL_VMS_PER_SOURCE_HOUR", defaultProvisionerTrialVMsPerSourceHour)
	if err != nil || provisionerTrialVMsPerSourceHour < 0 {
		provisionerTrialVMsPerSourceHour = defaultProvisionerTrialVMsPerSourceHour
	}
	provisionerWarmSpares, err := parseEnvInt("PROVISIONER_WARM_SPARES", 0)
	if err != nil || provisionerWarmSpares < 0 {
		provisionerWarmSpares = 0
	}
	paymentsMaxDepositUSDT, err := parseEnvInt64("PAYMENTS_MAX_DEPOSIT_USDT", DefaultPaymentsMaxDepositUSDT)
	if err != nil || paymentsMaxDepositUSDT <= 0 || paymentsMaxDepositUSDT > 1_000_000 {
		paymentsMaxDepositUSDT = DefaultPaymentsMaxDepositUSDT
	}
	paymentsMinPaidDepositUSDT, err := parseEnvInt64("PAYMENTS_MIN_PAID_DEPOSIT_USDT", DefaultPaymentsMinPaidDepositUSDT)
	if err != nil || paymentsMinPaidDepositUSDT < 0 || paymentsMinPaidDepositUSDT > 1_000_000 {
		paymentsMinPaidDepositUSDT = DefaultPaymentsMinPaidDepositUSDT
	}
	runtimeImportSpoolMaxBytes, err := parseEnvInt64("RUNTIME_IMPORT_SPOOL_MAX_BYTES", defaultRuntimeImportSpoolMaxBytes)
	if err != nil || runtimeImportSpoolMaxBytes <= 0 {
		runtimeImportSpoolMaxBytes = defaultRuntimeImportSpoolMaxBytes
	}

	return ServerConfig{
		AppEnv:                           appEnv,
		BindAddr:                         envOrDefault("BIND_ADDR", ":8080"),
		DatabaseURL:                      envOrDefault("DATABASE_URL", "postgres://virtroid:virtroid@127.0.0.1:5432/virtroid?sslmode=disable"),
		PublicBaseURL:                    envOrDefault("PUBLIC_BASE_URL", "http://127.0.0.1:8080"),
		PublicRelayURL:                   os.Getenv("PUBLIC_RELAY_URL"),
		ControlPlaneCallbackPrivateKey:   strings.TrimSpace(os.Getenv("CONTROL_PLANE_CALLBACK_PRIVATE_KEY_B64")),
		NodeRegistrationSecret:           strings.TrimSpace(os.Getenv("NODE_REGISTRATION_SECRET")),
		NodeDevelopmentEnrollmentEnabled: developmentEnrollmentEnabled,
		NodeAllowedAdvertiseAddrs:        parseEnvCSV("NODE_ALLOWED_ADVERTISE_ADDRS", ""),
		NodeAllowedRemoteAddrs:           parseEnvCSV("NODE_ALLOWED_REMOTE_ADDRS", ""),
		BootstrapEnabled:                 parseEnvBool("BOOTSTRAP_ENABLED", true),
		BootstrapRequireInvite:           bootstrapRequireInvite,
		BootstrapAutoIssueInvite:         parseEnvBool("BOOTSTRAP_AUTO_ISSUE_INVITE", true),
		BootstrapRateLimitPerMinute:      bootstrapRateLimit,
		BootstrapMaxBodyBytes:            int64(bootstrapMaxBodyBytes),
		TrustProxyHeaders:                parseEnvBool("TRUST_PROXY_HEADERS", false),
		SecurityEventRateLimitPerMinute:  securityEventRateLimit,
		SecurityEventRetention:           securityEventRetention,
		RuntimeLogRetention:              runtimeLogRetention,
		SessionReaperInterval:            sessionReaperInterval,
		ActiveSessionTimeout:             activeSessionTimeout,
		AppCatalogSyncEnabled:            parseEnvBool("APP_CATALOG_SYNC_ENABLED", true),
		AppCatalogSyncInterval:           appCatalogSyncInterval,
		AppCatalogSyncMaxApps:            appCatalogSyncMaxApps,
		RuntimeNotificationRateLimit:     runtimeNotificationRateLimit,
		RuntimeImportSpoolDir:            envOrDefault("RUNTIME_IMPORT_SPOOL_DIR", filepath.Join(os.TempDir(), "virtroid-imports")),
		RuntimeImportSpoolMaxBytes:       runtimeImportSpoolMaxBytes,
		OperatorConsoleEnabled:           parseEnvBool("OPERATOR_CONSOLE_ENABLED", false),
		OperatorConsoleToken:             secretFileOrEnv("OPERATOR_CONSOLE_TOKEN_FILE", "OPERATOR_CONSOLE_TOKEN"),
		OperatorSessionTTL:               parseEnvDuration("OPERATOR_SESSION_TTL", 8*time.Hour),
		OperatorLoginRateLimitPerMinute:  operatorLoginRateLimit,
		ReleaseSourceSHA:                 strings.TrimSpace(os.Getenv("VIRTROID_SOURCE_SHA")),
		ReleaseSchemaVersion:             strings.TrimSpace(os.Getenv("VIRTROID_SCHEMA_VERSION")),
		ReleaseDeploymentTreeSHA256:      strings.TrimSpace(os.Getenv("VIRTROID_DEPLOYMENT_TREE_SHA256")),
		ProvisionerPublicKey:             strings.TrimSpace(os.Getenv("PROVISIONER_PUBLIC_KEY")),
		ProvisionedRegions:               parseEnvCSV("PROVISIONED_REGIONS", ""),
		ProvisionerMaxVMs:                provisionerMaxVMs,
		ProvisionerTrialMaxVMs:           provisionerTrialMaxVMs,
		ProvisionerTrialVMsPerSourceHour: provisionerTrialVMsPerSourceHour,
		ProvisionerWarmSpares:            provisionerWarmSpares,
		ProvisionerSetupTimeout:          parseEnvDuration("PROVISIONER_SETUP_TIMEOUT", 30*time.Minute),
		RuntimeAndroidVersion:            envOrDefault("RUNTIME_ANDROID_VERSION", "android-14"),
		ProvisionerRetireAfter:           parseEnvDuration("PROVISIONER_RETIRE_AFTER", 2*time.Hour),
		ProvisionerNodeSilentAfter:       parseEnvDuration("PROVISIONER_NODE_SILENT_AFTER", time.Hour),
		SNPMeasurementsPath:              strings.TrimSpace(os.Getenv("SNP_MEASUREMENTS_PATH")),
		SiaIndexerAppURL:                 strings.TrimSpace(os.Getenv("SIA_INDEXER_APP_URL")),
		SiaIndexerAdminURL:               envOrDefault("SIA_INDEXER_ADMIN_URL", "http://indexd:9980/api"),
		SiaIndexerAdminPassword:          secretFileOrEnv("SIA_INDEXER_ADMIN_PASSWORD_FILE", "SIA_INDEXER_ADMIN_PASSWORD"),
		SiaKeySecret:                     secretFileOrEnv("SIA_KEY_SECRET_FILE", "SIA_KEY_SECRET"),
		SiaQuota:                         envOrDefault("SIA_QUOTA", "virtroid"),
		SiaMaxPinnedBytes:                siaMaxPinnedBytes,
		SiaFundTargetBytes:               siaFundTargetBytes,
		SiaDataShards:                    siaDataShards,
		SiaTotalShards:                   siaTotalShards,
		TronDepositXPub:                  strings.TrimSpace(os.Getenv("TRON_DEPOSIT_XPUB")),
		PaymentsPublicKey:                strings.TrimSpace(os.Getenv("PAYMENTS_PUBLIC_KEY")),
		PaymentsMaxDepositMicro:          paymentsMaxDepositUSDT * 1_000_000,
		PaymentsMinPaidDepositMicro:      paymentsMinPaidDepositUSDT * 1_000_000,
		RuntimePriceHourMicro:            runtimePriceHourMicro,
		StoragePriceGiBMonthMicro:        storagePriceGiBMonthMicro,
		RuntimeVMCostHourMicro:           runtimeVMCostHourMicro,
	}
}

func LoadNode() NodeConfig {
	hostname, _ := os.Hostname()
	defaultHeartbeat, _ := time.ParseDuration("30s")
	defaultReconcile, _ := time.ParseDuration("10s")
	defaultBlobPreflight, _ := time.ParseDuration("5m")
	const defaultMinFreeDiskBytes int64 = 10 << 30
	const defaultMinFreeDiskPercent = 5

	heartbeatInterval, err := time.ParseDuration(envOrDefault("NODE_HEARTBEAT_INTERVAL", "30s"))
	if err != nil {
		heartbeatInterval = defaultHeartbeat
	}

	reconcileInterval, err := time.ParseDuration(envOrDefault("NODE_RECONCILE_INTERVAL", "10s"))
	if err != nil {
		reconcileInterval = defaultReconcile
	}
	// Runtimes that are starting or stopping are re-checked on this shorter
	// interval so start requests and finished boots are noticed promptly. 0 disables.
	defaultTransitionPoll, _ := time.ParseDuration("2s")
	transitionPollInterval, err := time.ParseDuration(envOrDefault("NODE_TRANSITION_POLL_INTERVAL", "2s"))
	if err != nil || transitionPollInterval < 0 {
		transitionPollInterval = defaultTransitionPoll
	}
	blobPreflightInterval, err := time.ParseDuration(envOrDefault("NODE_BLOB_PREFLIGHT_INTERVAL", "5m"))
	if err != nil {
		blobPreflightInterval = defaultBlobPreflight
	}

	relayPort, err := parseEnvInt("NODE_RELAY_PORT", 8090)
	if err != nil {
		relayPort = 8090
	}
	renterdMinShards, err := parseEnvInt("NODE_SIA_RENTERD_MIN_SHARDS", 0)
	if err != nil {
		renterdMinShards = 0
	}
	renterdTotalShards, err := parseEnvInt("NODE_SIA_RENTERD_TOTAL_SHARDS", 0)
	if err != nil {
		renterdTotalShards = 0
	}
	minFreeDiskBytes, err := parseEnvInt64("NODE_MIN_FREE_DISK_BYTES", defaultMinFreeDiskBytes)
	if err != nil || minFreeDiskBytes < 0 {
		minFreeDiskBytes = defaultMinFreeDiskBytes
	}
	minFreeDiskPercent, err := parseEnvInt("NODE_MIN_FREE_DISK_PERCENT", defaultMinFreeDiskPercent)
	if err != nil || minFreeDiskPercent < 0 || minFreeDiskPercent > 100 {
		minFreeDiskPercent = defaultMinFreeDiskPercent
	}
	return NodeConfig{
		NodeID:                        envOrDefault("NODE_ID", hostname),
		NodeName:                      envOrDefault("NODE_NAME", hostname),
		BindAddr:                      envOrDefault("NODE_BIND_ADDR", ":8090"),
		RelayPort:                     relayPort,
		ControlPlaneURL:               envOrDefault("CONTROL_PLANE_URL", "http://127.0.0.1:8080"),
		PublicControlPlaneURL:         envOrDefault("NODE_PUBLIC_CONTROL_PLANE_URL", ""),
		AdvertiseAddr:                 envOrDefault("NODE_ADVERTISE_ADDR", hostname),
		PublicAddr:                    strings.TrimSpace(os.Getenv("NODE_PUBLIC_ADDR")),
		PublicTLSBind:                 envOrDefault("NODE_PUBLIC_TLS_BIND", ":8443"),
		TLSDir:                        envOrDefault("NODE_TLS_DIR", "/srv/virtroid/node-tls"),
		SNPAttestation:                envOrDefault("NODE_SNP_ATTESTATION", "auto"),
		SNPReportRoot:                 strings.TrimSpace(os.Getenv("NODE_SNP_REPORT_ROOT")),
		SNPProduct:                    strings.TrimSpace(os.Getenv("NODE_SNP_PRODUCT")),
		Region:                        strings.ToLower(strings.TrimSpace(os.Getenv("NODE_REGION"))),
		ADBPath:                       envOrDefault("NODE_ADB_PATH", "adb"),
		ADBHost:                       envOrDefault("NODE_ADB_HOST", ""),
		BlobStoreKind:                 envOrDefault("NODE_BLOB_STORE_KIND", "local-disk"),
		RenterdWorkerURL:              envOrDefault("NODE_SIA_RENTERD_WORKER_URL", ""),
		RenterdPassword:               secretFileOrEnv("NODE_SIA_RENTERD_PASSWORD_FILE", "NODE_SIA_RENTERD_PASSWORD"),
		RenterdBucket:                 envOrDefault("NODE_SIA_RENTERD_BUCKET", "virtroid"),
		RenterdWalletAddress:          strings.TrimSpace(os.Getenv("NODE_SIA_RENTERD_WALLET_ADDRESS")),
		RenterdMinShards:              renterdMinShards,
		RenterdTotalShards:            renterdTotalShards,
		RenterdContractSet:            envOrDefault("NODE_SIA_RENTERD_CONTRACT_SET", ""),
		DockerNetworkName:             envOrDefault("NODE_DOCKER_NETWORK", ""),
		AgentOnHost:                   parseEnvBool("NODE_AGENT_ON_HOST", false),
		TorEgress:                     parseEnvBool("NODE_TOR_EGRESS", false),
		TorControlSocket:              envOrDefault("NODE_TOR_CONTROL_SOCKET", "/run/tor/control"),
		ControlPlaneCallbackPublicKey: strings.TrimSpace(os.Getenv("CONTROL_PLANE_CALLBACK_PUBLIC_KEY_B64")),
		RegistrationSecret:            strings.TrimSpace(os.Getenv("NODE_REGISTRATION_SECRET")),
		PrivateKey:                    os.Getenv("NODE_PRIVATE_KEY_B64"),
		AppAPKDir:                     envOrDefault("NODE_APP_APK_DIR", "/srv/virtroid/apks"),
		AppManifestPath:               envOrDefault("NODE_APP_MANIFEST_PATH", "/srv/virtroid/apks/manifest.json"),
		DefaultAppPackages:            parseEnvCSV("NODE_DEFAULT_APP_PACKAGES", "org.fdroid.basic"),
		NotificationAgentEnabled:      parseEnvBool("NODE_NOTIFICATION_AGENT_ENABLED", true),
		NotificationAgentAPKPath:      envOrDefault("NODE_NOTIFICATION_AGENT_APK_PATH", "/srv/virtroid/apks/virtroid-runtime-agent.apk"),
		NotificationAgentAPKSHA256:    strings.TrimSpace(os.Getenv("NODE_NOTIFICATION_AGENT_APK_SHA256")),
		ViewerCryptPath:               envOrDefault("NODE_VIEWER_CRYPT_PATH", "/usr/local/bin/virtroid-viewercrypt"),
		HeartbeatInterval:             heartbeatInterval,
		ReconcileInterval:             reconcileInterval,
		TransitionPollInterval:        transitionPollInterval,
		BlobPreflightInterval:         blobPreflightInterval,
		RuntimeRoot:                   envOrDefault("NODE_RUNTIME_ROOT", "/srv/virtroid/runtimes"),
		MinFreeDiskBytes:              minFreeDiskBytes,
		MinFreeDiskPercent:            minFreeDiskPercent,
	}
}

func secretFileOrEnv(fileKey, valueKey string) string {
	path := strings.TrimSpace(os.Getenv(fileKey))
	if path == "" {
		return os.Getenv(valueKey)
	}
	value, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(value))
}

// DefaultPaymentsMaxDepositUSDT is the largest deposit credited without the
// operator when PAYMENTS_MAX_DEPOSIT_USDT is unset.
const DefaultPaymentsMaxDepositUSDT = 2000

// DefaultPaymentsMinPaidDepositUSDT is how much an account's deposits must add
// up to before its trial ends when PAYMENTS_MIN_PAID_DEPOSIT_USDT is unset.
// 0 lets any deposit end it.
const DefaultPaymentsMinPaidDepositUSDT = 10

func envOrDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func parseEnvInt(key string, fallback int) (int, error) {
	value := envOrDefault(key, "")
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return fallback, err
	}
	return parsed, nil
}

func parseEnvInt64(key string, fallback int64) (int64, error) {
	value := envOrDefault(key, "")
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return fallback, err
	}
	return parsed, nil
}

func parseEnvBool(key string, fallback bool) bool {
	value := envOrDefault(key, "")
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return fallback
	}
	return parsed
}

func parseEnvDuration(key string, fallback time.Duration) time.Duration {
	value := envOrDefault(key, "")
	if value == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

// parseEnvCSV splits key's comma-separated value, or fallback when key is
// unset. Set but empty, key is an empty list.
func parseEnvCSV(key, fallback string) []string {
	value, ok := os.LookupEnv(key)
	if !ok {
		value = fallback
	}
	if value == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, part := range parts {
		item := strings.TrimSpace(part)
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	return out
}
