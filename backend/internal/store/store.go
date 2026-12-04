package store

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"

	"virtroid/backend/internal/nodeauth"
)

//go:embed schema.sql
var schemaSQL string

const runtimeColumns = `id, account_id, name, status, desired_state, connection_status, host_id, persona_version, active_persona_json, android_image, android_version, width_px, height_px, density_dpi, audio_enabled, camera_mode, file_mode, blob_auto_snapshot, blob_retain_days, blob_store_kind, blob_manifest_json, blob_host_id, blob_last_snapshot_at, started_at, load_average, container_name, adb_port, viewer_port, wipe_requested, cleanup_pending, operation_generation, last_error, deleted_at, created_at, updated_at, blob_generation_floor, idle_timeout_seconds, egress_mode, region_sealed, identity_reset_persona_version`

const (
	// "Virtroid" encoded as a positive signed 64-bit integer. PostgreSQL holds
	// this transaction-scoped advisory lock while schema changes are applied.
	schemaMigrationLockKey     int64 = 0x56697274726f6964
	currentSchemaVersion       int64 = 2026102102
	schemaVersionLabel               = "fresh app device IDs 2026-10-21"
	runtimeLogRetentionRows          = 2000
	runtimeLogSourceRunes            = 64
	runtimeLogLevelRunes             = 32
	runtimeLogMessageRunes           = 4096
	maxStoredBlobManifestBytes       = 2 << 20
	maxStoredBlobSnapshotBytes       = 16 << 30
)

const (
	defaultAndroidImage        = "redroid/redroid:14.0.0_64only-latest"
	automaticBootstrapActor    = "virtroidd:auto-provision"
	automaticBootstrapTTL      = time.Minute
	viewerPortStart            = 46000
	viewerPortEnd              = 46099
	sessionAttachTTL           = 2 * time.Minute
	runtimeCapabilityTTL       = 24 * time.Hour
	idleRuntimeLastActivitySQL = "GREATEST(COALESCE(ls.last_session_at, r.started_at, r.created_at), COALESCE(r.started_at, r.created_at))"
	// idleStopAtSQL is when ReapStaleSessions stops runtime r: its last
	// viewer activity plus its inactivity period, while it runs and no viewer
	// has heartbeated in the last two minutes; otherwise NULL.
	idleStopAtSQL = `CASE WHEN r.desired_state = 'running'
	                   AND r.status IN ('starting', 'running', 'error')
	                   AND NOT EXISTS (
	                       SELECT 1 FROM sessions viewer
	                        WHERE viewer.runtime_id = r.id
	                          AND ((viewer.status = 'pending' AND viewer.expires_at > NOW())
	                               OR (viewer.status = 'active' AND viewer.expires_at > NOW()
	                                   AND COALESCE(viewer.last_client_heartbeat_at, viewer.updated_at, viewer.created_at) >= NOW() - INTERVAL '2 minutes')))
	              THEN GREATEST(COALESCE((SELECT MAX(viewed.updated_at) FROM sessions viewed WHERE viewed.runtime_id = r.id), r.started_at, r.created_at),
	                            COALESCE(r.started_at, r.created_at))
	                   + make_interval(secs => r.idle_timeout_seconds)
	         END`
	// Keep this aligned with the Android client's MAX_CATALOG_ITEMS bound so a
	// valid server response is never rejected solely because of cardinality.
	catalogResponseLimit        = 250
	accountRecoveryChallengeTTL = 10 * time.Minute
)

// runtimeAndroidImages are the Android versions runtime VM images have
// carried, with the image a runtime's label names. A VM image holds a single
// Android image, so every runtime is labelled with the deployed one; clients
// may still send either.
var runtimeAndroidImages = map[string]string{
	"android-14": defaultAndroidImage,
	// With Google's ARM translation added in the VM image
	// (deploy/aleph/build-runtime-image.sh).
	"android-16": "redroid/redroid:16.0.0_64only-250627",
}

const defaultRuntimeAndroidVersion = "android-14"

type Store struct {
	db      *sql.DB
	pricing Pricing
	// paidDepositMinimumMicro is how much an account's deposits must add up
	// to before its trial ends and it pays for use.
	paidDepositMinimumMicro int64
	// newAccountRegion is the runtime region new accounts start in.
	newAccountRegion string
	// runtimeAndroidVersion is the Android the deployed runtime VM image runs.
	runtimeAndroidVersion string
}

var (
	ErrNoReadyHost                = errors.New("no redroid-capable host available")
	ErrDeviceNotFound             = errors.New("device not found")
	ErrLastActiveDevice           = errors.New("the last active device cannot be revoked; delete the account instead")
	ErrRuntimeNotFound            = errors.New("runtime not found")
	ErrRuntimeNotReady            = errors.New("runtime is not ready for sessions")
	ErrRuntimeMediaSettingsActive = errors.New("runtime media settings can only be changed while the runtime is stopped")
	ErrSessionNotFound            = errors.New("session not found")
	ErrSessionAlreadyActive       = errors.New("runtime already has an active session")
	ErrIdentityNotFound           = errors.New("identity password is not configured for this device")
	ErrIdentityAlreadySet         = errors.New("identity password is already configured for this device")
	ErrIdentityAuthFailed         = errors.New("identity authentication failed")
	ErrIdentityKeyRequired        = errors.New("blob access key is required")
	ErrDeviceRequestReplay        = errors.New("device request nonce has already been used")
	ErrNodeRequestReplay          = errors.New("node request nonce has already been used")
	ErrHostNotFound               = errors.New("host not found")
	ErrRuntimeEntitlement         = errors.New("runtime entitlement is required")
	ErrRuntimeQuota               = errors.New("runtime quota exceeded")
	ErrRuntimeActiveQuota         = errors.New("active runtime quota exceeded")
	ErrRuntimeStartQuota          = errors.New("runtime start quota exceeded")
	ErrRuntimeTrialTimeQuota      = errors.New("trial runtime time quota exceeded")
	ErrRuntimeStorageQuota        = errors.New("runtime storage quota exceeded")
	ErrRuntimeSnapshotRollback    = errors.New("runtime snapshot generation is not monotonic")
	ErrRuntimeProfile             = errors.New("runtime profile is not allowed")
	ErrRuntimeIdleTimeout         = errors.New("runtime inactivity period is not one of the offered choices")
	ErrRuntimeEgressActive        = errors.New("runtime egress can only be changed while the runtime is stopped")
	ErrRuntimeEgressMode          = errors.New("runtime egress mode must be direct or tor")
	ErrRuntimeRegion              = errors.New("runtime region must be sealed by the phone")
	ErrSecurityEventRateLimit     = errors.New("security event rate limit exceeded")
	ErrAccountNotFound            = errors.New("account not found")
	ErrRuntimeBlobOwner           = errors.New("runtime local snapshot owner is unknown")
	ErrRuntimeCleanupPending      = errors.New("runtime cleanup is still pending")
	ErrRuntimeObservationStale    = errors.New("runtime observation generation is stale")
	ErrRuntimeBlobKeyHandoff      = errors.New("runtime blob-key handoff is not available")
	ErrRuntimeCapability          = errors.New("runtime capability is invalid or expired")
	ErrRuntimeCapabilityReplay    = errors.New("runtime capability nonce has already been used")
	ErrApprovedNodeNotFound       = errors.New("approved node not found")
	ErrApprovedNodeExists         = errors.New("approved node already exists with a different key")
	ErrApprovedNodeRevoked        = errors.New("approved node is revoked")
	ErrNodeOperatorNotFound       = errors.New("node operator not found")
	ErrNodeOperatorRevoked        = errors.New("node operator is revoked")
	ErrNodeKeyRotationOverlap     = errors.New("node key rotation overlap is outside the allowed range")
	ErrNodeKeyAlreadyActive       = errors.New("node key is already active")
	ErrBootstrapInviteInvalid     = errors.New("bootstrap invitation is invalid, expired, or already used")
	ErrBootstrapInvalid           = errors.New("bootstrap request is invalid")
	ErrBootstrapIdentityExists    = errors.New("an account or device with this id already exists")
	ErrRecoveryNotConfigured      = errors.New("account recovery is not configured")
	ErrRecoveryAlreadyConfigured  = errors.New("account recovery is already configured")
	ErrRecoveryChallengeInvalid   = errors.New("account recovery challenge is invalid, expired, or already used")
	ErrRecoveryDeviceExists       = errors.New("the recovery device is already enrolled")
	ErrRecoveryLoginFailed        = errors.New("the identity password is incorrect")
	ErrRecoveryLoginRequired      = errors.New("this account's recovery needs the login key from its identity password")
	ErrRecoveryLocked             = errors.New("too many wrong identity passwords; recovery is paused for an hour")
	ErrRecoveryUpgradeRequired    = errors.New("this account's recovery must first be upgraded from a phone still signed in to it")
	ErrRecoveryDowngrade          = errors.New("account recovery cannot go back to an older version")
	ErrNotificationSubscription   = errors.New("notification subscription is invalid")
	ErrNotificationDelivery       = errors.New("notification delivery is invalid")
	ErrNotificationAgent          = errors.New("runtime notification agent is not authorized")
)

const MaxNodeKeyRotationOverlap = 24 * time.Hour

const (
	RuntimeEntitlementRequiredCode  = "runtime_entitlement_required"
	RuntimeQuotaExceededCode        = "runtime_quota_exceeded"
	ActiveRuntimeQuotaExceededCode  = "active_runtime_quota_exceeded"
	RuntimeStartQuotaExceededCode   = "runtime_start_quota_exceeded"
	RuntimeTrialTimeExceededCode    = "runtime_trial_time_exceeded"
	RuntimeStorageQuotaExceededCode = "runtime_storage_quota_exceeded"
	RuntimeSnapshotRollbackCode     = "runtime_snapshot_rollback"
	RuntimeProfileNotAllowedCode    = "runtime_profile_not_allowed"
	NoReadyHostCode                 = "no_ready_host"
	RuntimeBlobOwnerCode            = "runtime_blob_owner_unknown"
	RuntimeCleanupPendingCode       = "runtime_cleanup_pending"
	RuntimeNotReadyCode             = "runtime_not_ready"
	RuntimeMediaSettingsActiveCode  = "runtime_media_settings_active"
)

type BootstrapResult struct {
	Account Account  `json:"account"`
	Device  Device   `json:"device"`
	Runtime *Runtime `json:"runtime,omitempty"`
}

type BootstrapInvitation struct {
	ID                string     `json:"id"`
	Label             string     `json:"label"`
	CreatedBy         string     `json:"created_by"`
	ExpiresAt         time.Time  `json:"expires_at"`
	ConsumedAt        *time.Time `json:"consumed_at,omitempty"`
	ConsumedAccountID *string    `json:"consumed_account_id,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
}

type Account struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
}

const (
	AccountRecoveryVersion           = 2
	AccountRecoveryKDFAlgorithm      = "PBKDF2_HMAC_SHA256_V2"
	AccountRecoveryEnvelopeAlgorithm = "AES_GCM_256_V1"
	AccountRecoveryMinIterations     = 600_000
	AccountRecoveryMaxIterations     = 2_000_000
	// Version 3: Argon2id, with a login key the server checks before it hands
	// out the envelope.
	AccountRecoveryArgonVersion      = 3
	AccountRecoveryArgonKDFAlgorithm = "ARGON2ID_V3"
	AccountRecoveryArgonMinPasses    = 3
	AccountRecoveryArgonMaxPasses    = 10
	AccountRecoveryArgonMinMemoryKiB = 64 << 10
	AccountRecoveryArgonMaxMemoryKiB = 256 << 10
	// After this many wrong login keys in a row, recovery waits this long.
	accountRecoveryMaxFailedAuth = 10
	accountRecoveryAuthLockout   = time.Hour
)

type AccountRecoveryCredential struct {
	AccountID          string `json:"account_id"`
	Version            int    `json:"version"`
	KDFAlgorithm       string `json:"kdf_algorithm"`
	KDFSalt            string `json:"kdf_salt"`
	KDFIterations      int    `json:"kdf_iterations"`
	EnvelopeAlgorithm  string `json:"envelope_algorithm"`
	EnvelopeIV         string `json:"envelope_iv"`
	EnvelopeCiphertext string `json:"envelope_ciphertext"`
	RecoveryPublicKey  string `json:"recovery_public_key"`
	BlobKeyVerifier    string `json:"blob_key_verifier"`
	KDFMemoryKiB       int    `json:"kdf_memory_kib,omitempty"`
	// AuthVerifier is a hash of the version 3 login key. Phones send it when
	// they register or rewrap; the server never sends it back.
	AuthVerifier string    `json:"auth_verifier,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// WithoutAuthVerifier is the credential as sent to phones.
func (c AccountRecoveryCredential) WithoutAuthVerifier() AccountRecoveryCredential {
	c.AuthVerifier = ""
	return c
}

// AccountRecoveryParameters is what a recovering phone needs to derive its
// keys from the password before it may fetch the envelope.
type AccountRecoveryParameters struct {
	Version       int    `json:"version"`
	KDFAlgorithm  string `json:"kdf_algorithm"`
	KDFSalt       string `json:"kdf_salt,omitempty"`
	KDFIterations int    `json:"kdf_iterations,omitempty"`
	KDFMemoryKiB  int    `json:"kdf_memory_kib,omitempty"`
}

type AccountRecoveryChallenge struct {
	ID              string     `json:"id"`
	AccountID       string     `json:"account_id"`
	DeviceID        string     `json:"device_id"`
	DeviceName      string     `json:"device_name"`
	DevicePublicKey string     `json:"device_public_key"`
	Nonce           string     `json:"nonce"`
	ExpiresAt       time.Time  `json:"expires_at"`
	ConsumedAt      *time.Time `json:"consumed_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
}

type AccountStorage struct {
	AccountID             string     `json:"account_id"`
	Provider              string     `json:"provider"`
	FundingModel          string     `json:"funding_model"`
	WalletAddress         *string    `json:"wallet_address,omitempty"`
	FundingAddress        *string    `json:"funding_address,omitempty"`
	EncryptedSeedBlob     *string    `json:"encrypted_seed_blob,omitempty"`
	SeedEncryptionHint    *string    `json:"seed_encryption_hint,omitempty"`
	Status                string     `json:"status"`
	LastPreflightStatus   *string    `json:"last_preflight_status,omitempty"`
	LastPreflightJSON     *string    `json:"last_preflight_json,omitempty"`
	LastPreflightAt       *time.Time `json:"last_preflight_at,omitempty"`
	EncryptedSeedBackedUp bool       `json:"encrypted_seed_backed_up"`
	CreatedAt             time.Time  `json:"created_at"`
	UpdatedAt             time.Time  `json:"updated_at"`
}

type AccountEntitlement struct {
	AccountID           string     `json:"account_id"`
	Source              string     `json:"source"`
	Status              string     `json:"status"`
	RuntimeLimit        int        `json:"runtime_limit"`
	ActiveRuntimeLimit  int        `json:"active_runtime_limit"`
	RuntimeStartsPerDay int        `json:"runtime_starts_per_day"`
	StorageBytesLimit   int64      `json:"storage_bytes_limit"`
	TrialRuntimeSeconds int        `json:"trial_runtime_seconds"`
	ExpiresAt           *time.Time `json:"expires_at,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
}

type AccountEntitlementSummary struct {
	AccountID                    string     `json:"account_id"`
	Source                       string     `json:"source"`
	Status                       string     `json:"status"`
	RuntimeLimit                 int        `json:"runtime_limit"`
	RuntimeCount                 int        `json:"runtime_count"`
	RuntimeRemaining             int        `json:"runtime_remaining"`
	ActiveRuntimeLimit           int        `json:"active_runtime_limit"`
	ActiveRuntimeCount           int        `json:"active_runtime_count"`
	ActiveRuntimeRemaining       int        `json:"active_runtime_remaining"`
	RuntimeStartsPerDay          int        `json:"runtime_starts_per_day"`
	RuntimeStartsUsedToday       int        `json:"runtime_starts_used_today"`
	RuntimeStartsRemainingToday  int        `json:"runtime_starts_remaining_today"`
	StorageBytesLimit            int64      `json:"storage_bytes_limit"`
	StorageBytesUsed             int64      `json:"storage_bytes_used"`
	StorageBytesRemaining        int64      `json:"storage_bytes_remaining"`
	TrialRuntimeSeconds          int        `json:"trial_runtime_seconds"`
	TrialRuntimeSecondsUsed      int64      `json:"trial_runtime_seconds_used"`
	TrialRuntimeSecondsRemaining int64      `json:"trial_runtime_seconds_remaining"`
	ExpiresAt                    *time.Time `json:"expires_at,omitempty"`
	// A paid account's USDT balance and what starting a runtime needs, in
	// millionths of a USDT.
	BalanceMicro               *int64 `json:"balance_micro,omitempty"`
	MinimumStartBalanceMicro   *int64 `json:"minimum_start_balance_micro,omitempty"`
	CanCreateRuntime           bool   `json:"can_create_runtime"`
	CanStartRuntime            bool   `json:"can_start_runtime"`
	CreateRuntimeBlockedCode   string `json:"create_runtime_blocked_code,omitempty"`
	CreateRuntimeBlockedReason string `json:"create_runtime_blocked_reason,omitempty"`
	StartRuntimeBlockedCode    string `json:"start_runtime_blocked_code,omitempty"`
	StartRuntimeBlockedReason  string `json:"start_runtime_blocked_reason,omitempty"`
}

type AppCatalogEntry struct {
	PackageName      string    `json:"package_name"`
	Source           string    `json:"source"`
	DisplayName      string    `json:"display_name"`
	Summary          string    `json:"summary"`
	IconURL          string    `json:"icon_url,omitempty"`
	VersionName      string    `json:"version_name"`
	VersionCode      int64     `json:"version_code"`
	APKURL           string    `json:"apk_url,omitempty"`
	APKSHA256        string    `json:"apk_sha256,omitempty"`
	APKSizeBytes     int64     `json:"apk_size_bytes"`
	MinSDK           int       `json:"min_sdk"`
	NativeCode       string    `json:"native_code,omitempty"`
	License          string    `json:"license,omitempty"`
	CategoriesJSON   string    `json:"categories_json"`
	AntiFeaturesJSON string    `json:"anti_features_json"`
	Recommended      bool      `json:"recommended"`
	Selected         bool      `json:"selected"`
	CatalogUpdatedAt time.Time `json:"catalog_updated_at"`
	// SelectedAt is when a runtime's selection of the app was made; a node
	// installs an app again only for a newer selection.
	SelectedAt *time.Time `json:"selected_at,omitempty"`
}

type Device struct {
	ID              string     `json:"id"`
	AccountID       string     `json:"account_id"`
	Name            string     `json:"name"`
	PublicKey       string     `json:"public_key"`
	BlobKeyVerifier *string    `json:"-"`
	CreatedAt       time.Time  `json:"created_at"`
	LastSeenAt      *time.Time `json:"last_seen_at,omitempty"`
	RevokedAt       *time.Time `json:"revoked_at,omitempty"`
}

type DeviceNotificationSubscription struct {
	DeviceID            string
	AccountID           string
	EncryptionPublicKey string
	// RelayPublicKey signs only the notification stream and its
	// acknowledgements, so the phone can reconnect while locked. Optional.
	RelayPublicKey  string
	CreatedAt       time.Time
	UpdatedAt       time.Time
	LastConnectedAt *time.Time
}

type RuntimeNotificationDelivery struct {
	ID                 string
	RuntimeID          string
	EventID            string
	DeviceID           string
	EnvelopeCiphertext string
	CreatedAt          time.Time
	ExpiresAt          time.Time
}

type SecurityNoticeDelivery struct {
	ID                 string
	NodeID             string
	EventID            string
	DeviceID           string
	EnvelopeCiphertext string
	CreatedAt          time.Time
	ExpiresAt          time.Time
}

type RuntimeNotificationTarget struct {
	AccountID   string
	RuntimeID   string
	RuntimeName string
	// Confidential is set when the runtime runs on an attested VM, whose
	// agent always seals what it sends.
	Confidential bool
}

type Runtime struct {
	ID                 string     `json:"id"`
	AccountID          string     `json:"account_id"`
	Name               string     `json:"name"`
	Status             string     `json:"status"`
	DesiredState       string     `json:"desired_state"`
	ConnectionStatus   string     `json:"connection_status"`
	HostID             *string    `json:"host_id,omitempty"`
	PersonaVersion     int        `json:"persona_version"`
	ActivePersonaJSON  *string    `json:"active_persona_json,omitempty"`
	AndroidImage       string     `json:"android_image"`
	AndroidVersion     string     `json:"android_version"`
	WidthPx            int        `json:"width_px"`
	HeightPx           int        `json:"height_px"`
	DensityDpi         int        `json:"density_dpi"`
	AudioEnabled       bool       `json:"audio_enabled"`
	CameraMode         string     `json:"camera_mode"`
	FileMode           string     `json:"file_mode"`
	BlobAutoSnapshot   bool       `json:"blob_auto_snapshot"`
	BlobRetainDays     int        `json:"blob_retain_days"`
	BlobStoreKind      *string    `json:"blob_store_kind,omitempty"`
	BlobManifestJSON   *string    `json:"blob_manifest_json,omitempty"`
	BlobHostID         *string    `json:"-"`
	BlobLastSnapshotAt *time.Time `json:"blob_last_snapshot_at,omitempty"`
	// BlobGenerationFloor counts the snapshot generations this runtime lost
	// (with a deleted VM, or wiped). Snapshot numbering restarts at 1 after
	// a loss; floor + generation keeps rising, so phones compare that.
	BlobGenerationFloor int64 `json:"blob_generation_floor"`
	// IdleTimeoutSeconds is how long the runtime keeps running with no viewer
	// open before it is stopped and saved.
	IdleTimeoutSeconds int `json:"idle_timeout_seconds"`
	// EgressMode is where the runtime's own traffic leaves its VM: "direct",
	// or "tor" through the VM's Tor client. The viewer link is direct either way.
	EgressMode string `json:"egress_mode"`
	// RegionSealed is the runtime's region (location and timezone), sealed by
	// the account's phones for the runtime's VM. The control plane only
	// stores and relays it.
	RegionSealed *string `json:"region_sealed,omitempty"`
	// IdentityResetPersonaVersion is the persona version whose start gives
	// the runtime's apps new device IDs (ANDROID_ID): set by a start asking
	// for a fresh identity, so later starts keep the IDs.
	IdentityResetPersonaVersion *int              `json:"identity_reset_persona_version,omitempty"`
	StorageBytesLimit           *int64            `json:"storage_bytes_limit,omitempty"`
	StorageBytesUsed            *int64            `json:"storage_bytes_used,omitempty"`
	StartedAt                   *time.Time        `json:"started_at,omitempty"`
	LoadAverage                 *float64          `json:"load_average,omitempty"`
	ContainerName               *string           `json:"container_name,omitempty"`
	ADBPort                     *int              `json:"adb_port,omitempty"`
	ViewerPort                  *int              `json:"viewer_port,omitempty"`
	WipeRequested               bool              `json:"wipe_requested"`
	CleanupPending              bool              `json:"cleanup_pending"`
	OperationGeneration         int64             `json:"operation_generation"`
	LastError                   *string           `json:"last_error,omitempty"`
	SelectedApps                []AppCatalogEntry `json:"selected_apps,omitempty"`
	DeletedAt                   *time.Time        `json:"deleted_at,omitempty"`
	CreatedAt                   time.Time         `json:"created_at"`
	UpdatedAt                   time.Time         `json:"updated_at"`
}

type RuntimeLogEntry struct {
	ID        int64     `json:"id"`
	RuntimeID string    `json:"runtime_id"`
	Source    string    `json:"source"`
	Level     string    `json:"level"`
	Message   string    `json:"message"`
	CreatedAt time.Time `json:"created_at"`
	// RepeatCount is how many times the line came in a row; CreatedAt is
	// the first and LastSeenAt the latest when it is more than one.
	RepeatCount int        `json:"repeat_count"`
	LastSeenAt  *time.Time `json:"last_seen_at,omitempty"`
}

type RuntimeCapability struct {
	ID         string     `json:"id"`
	AccountID  string     `json:"account_id"`
	RuntimeID  string     `json:"runtime_id"`
	PublicKey  string     `json:"-"`
	Scopes     string     `json:"scopes"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

type SecurityEventInput struct {
	NodeID    string
	Source    string
	Rule      string
	Priority  string
	Output    string
	Tags      []string
	EventJSON string
	EventTime *time.Time
}

type CreateRuntimeInput struct {
	Name             string
	AndroidImage     string
	AndroidVersion   string
	WidthPx          int
	HeightPx         int
	DensityDpi       int
	AudioEnabled     bool
	AudioEnabledSet  bool
	CameraMode       string
	FileMode         string
	BlobAutoSnapshot bool
	BlobRetainDays   int
	// AppPackages are catalog apps to install on the runtime's first start.
	AppPackages []string
	// IdleTimeoutSeconds is one of RuntimeIdleTimeouts; zero means the default.
	IdleTimeoutSeconds int
	// EgressMode is "direct" (the default) or "tor".
	EgressMode string
}

type UpdateRuntimeInput struct {
	Name             *string
	AndroidImage     *string
	AndroidVersion   *string
	WidthPx          *int
	HeightPx         *int
	DensityDpi       *int
	AudioEnabled     *bool
	CameraMode       *string
	FileMode         *string
	BlobAutoSnapshot *bool
	BlobRetainDays   *int
	// IdleTimeoutSeconds, when set, must be one of RuntimeIdleTimeouts.
	IdleTimeoutSeconds *int
	// EgressMode, when set, is "direct" or "tor"; only while stopped.
	EgressMode *string
	// RegionSealed, when set, replaces the sealed region; "" clears it. It
	// can change while the runtime runs.
	RegionSealed *string
}

type UpdateAccountStorageInput struct {
	Provider           string
	FundingModel       string
	WalletAddress      *string
	EncryptedSeedBlob  *string
	SeedEncryptionHint *string
	Status             string
}

type Host struct {
	ID                     string     `json:"id"`
	Name                   string     `json:"name"`
	AdvertiseAddr          string     `json:"advertise_addr"`
	RelayPort              int        `json:"relay_port"`
	DockerSocket           bool       `json:"docker_socket"`
	Binder                 bool       `json:"binder"`
	AudioStreaming         bool       `json:"audio_streaming"`
	FileImport             bool       `json:"file_import"`
	CameraPassthrough      bool       `json:"camera_passthrough"`
	CameraSlots            int        `json:"camera_slots"`
	PublicKey              string     `json:"public_key,omitempty"`
	BlobStoreKind          string     `json:"blob_store_kind"`
	StoragePreflightKind   *string    `json:"storage_preflight_kind,omitempty"`
	StoragePreflightStatus *string    `json:"storage_preflight_status,omitempty"`
	StoragePreflightJSON   *string    `json:"storage_preflight_json,omitempty"`
	StoragePreflightAt     *time.Time `json:"storage_preflight_at,omitempty"`
	StorageWalletAddress   *string    `json:"storage_wallet_address,omitempty"`
	PublicAddr             string     `json:"public_addr,omitempty"`
	TLSSPKISHA256          string     `json:"tls_spki_sha256,omitempty"`
	Region                 string     `json:"region"`
	CreatedAt              time.Time  `json:"created_at"`
	UpdatedAt              time.Time  `json:"updated_at"`
	LastHeartbeatAt        time.Time  `json:"last_heartbeat_at"`
}

type HostHeartbeat struct {
	ID                     string
	Name                   string
	AdvertiseAddr          string
	RelayPort              int
	DockerSocket           bool
	Binder                 bool
	AudioStreaming         bool
	FileImport             bool
	CameraPassthrough      bool
	CameraSlots            int
	PublicKey              string
	BlobStoreKind          string
	StoragePreflightKind   string
	StoragePreflightStatus string
	StoragePreflightJSON   string
	StoragePreflightAt     *time.Time
	StorageWalletAddress   string
	PublicAddr             string
	TLSSPKISHA256          string
	Region                 string
}

type NodeReadiness struct {
	Ready         bool `json:"ready"`
	ObservedNodes int  `json:"observed_nodes"`
	ApprovedNodes int  `json:"approved_nodes"`
	ReadyNodes    int  `json:"ready_nodes"`
	StaleNodes    int  `json:"stale_nodes"`
}

type ApprovedNodeKey struct {
	NodeID            string     `json:"node_id"`
	KeyVersion        int64      `json:"key_version"`
	PublicKey         string     `json:"public_key,omitempty"`
	FingerprintSHA256 string     `json:"fingerprint_sha256"`
	State             string     `json:"state"`
	ValidFrom         time.Time  `json:"valid_from"`
	ValidUntil        *time.Time `json:"valid_until,omitempty"`
	RetiredAt         *time.Time `json:"retired_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
}

type ApprovedNode struct {
	NodeID           string            `json:"node_id"`
	OperatorID       string            `json:"operator_id"`
	OperatorName     string            `json:"operator_name"`
	OperatorStatus   string            `json:"operator_status"`
	Status           string            `json:"status"`
	ActiveKeyVersion int64             `json:"active_key_version"`
	ApprovedAt       time.Time         `json:"approved_at"`
	RevokedAt        *time.Time        `json:"revoked_at,omitempty"`
	CreatedAt        time.Time         `json:"created_at"`
	UpdatedAt        time.Time         `json:"updated_at"`
	Keys             []ApprovedNodeKey `json:"keys"`
}

type NodeOperator struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Status     string     `json:"status"`
	ApprovedAt time.Time  `json:"approved_at"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

type ApproveOperatorInput struct {
	OperatorID string
	Name       string
	Actor      string
	Reason     string
}

type RevokeOperatorInput struct {
	OperatorID string
	Actor      string
	Reason     string
}

type ApproveNodeInput struct {
	NodeID       string
	OperatorID   string
	OperatorName string
	PublicKey    string
	Actor        string
	Reason       string
}

type RotateNodeKeyInput struct {
	NodeID    string
	PublicKey string
	Overlap   time.Duration
	Actor     string
	Reason    string
}

type RevokeNodeInput struct {
	NodeID string
	Actor  string
	Reason string
}

// ValidateApproveOperatorInput performs every input-only operator approval
// check without accessing the database.
func ValidateApproveOperatorInput(input ApproveOperatorInput) error {
	if _, err := normalizeRegistryID(input.OperatorID, "operator id"); err != nil {
		return err
	}
	if boundedRegistryText(input.Actor, 256) == "" {
		return errors.New("operator approval actor is required")
	}
	if boundedRegistryText(input.Reason, 1024) == "" {
		return errors.New("operator approval reason is required")
	}
	return nil
}

// ValidateRevokeOperatorInput performs every input-only operator revocation
// check without accessing the database.
func ValidateRevokeOperatorInput(input RevokeOperatorInput) error {
	if _, err := normalizeRegistryID(input.OperatorID, "operator id"); err != nil {
		return err
	}
	if boundedRegistryText(input.Actor, 256) == "" {
		return errors.New("operator revocation actor is required")
	}
	if boundedRegistryText(input.Reason, 1024) == "" {
		return errors.New("operator revocation reason is required")
	}
	return nil
}

// ValidateNodeRegistryID validates a node identifier without accessing the
// database. Administrative callers use it before opening a connection or
// applying schema migrations.
func ValidateNodeRegistryID(nodeID string) error {
	_, err := normalizeRegistryID(nodeID, "node id")
	return err
}

// ValidateApproveNodeInput performs every input-only approval check without
// accessing the database. Store methods repeat these checks at the trust
// boundary; this helper lets administrative tooling fail before migration.
func ValidateApproveNodeInput(input ApproveNodeInput) error {
	if _, err := normalizeRegistryID(input.NodeID, "node id"); err != nil {
		return err
	}
	if _, err := normalizeRegistryID(input.OperatorID, "operator id"); err != nil {
		return err
	}
	if boundedRegistryText(input.Actor, 256) == "" {
		return errors.New("approval actor is required")
	}
	if _, _, err := nodeauth.NormalizePublicKey(input.PublicKey); err != nil {
		return fmt.Errorf("normalize node public key: %w", err)
	}
	return nil
}

// ValidateRotateNodeKeyInput performs every input-only rotation check without
// accessing the database.
func ValidateRotateNodeKeyInput(input RotateNodeKeyInput) error {
	if _, err := normalizeRegistryID(input.NodeID, "node id"); err != nil {
		return err
	}
	if input.Overlap < 0 || input.Overlap > MaxNodeKeyRotationOverlap {
		return ErrNodeKeyRotationOverlap
	}
	if boundedRegistryText(input.Actor, 256) == "" {
		return errors.New("rotation actor is required")
	}
	if _, _, err := nodeauth.NormalizePublicKey(input.PublicKey); err != nil {
		return fmt.Errorf("normalize node public key: %w", err)
	}
	return nil
}

// ValidateRevokeNodeInput performs every input-only revocation check without
// accessing the database.
func ValidateRevokeNodeInput(input RevokeNodeInput) error {
	if _, err := normalizeRegistryID(input.NodeID, "node id"); err != nil {
		return err
	}
	if boundedRegistryText(input.Actor, 256) == "" {
		return errors.New("revocation actor is required")
	}
	if boundedRegistryText(input.Reason, 1024) == "" {
		return errors.New("revocation reason is required")
	}
	return nil
}

type RuntimeObservation struct {
	HostID              string
	Status              string
	ConnectionStatus    string
	ContainerName       *string
	ADBPort             *int
	LastError           *string
	BlobStoreKind       *string
	BlobManifestJSON    *string
	BlobLastSnapshotAt  *time.Time
	LoadAverage         *float64
	ClearWipeRequested  bool
	ActivePersonaJSON   *string
	ClearActivePersona  bool
	ClearBlobManifest   bool
	CleanupComplete     bool
	OperationGeneration int64
	Deleted             bool
}

type RuntimeBlobKeyHandoff struct {
	AccountID       string
	RuntimeID       string
	HostID          string
	Operation       string
	LeaseID         string
	EnvelopeJSON    string
	BlobKeyVerifier string
	ExpiresAt       time.Time
}

type Session struct {
	ID                    string     `json:"id"`
	RuntimeID             string     `json:"runtime_id"`
	DeviceID              string     `json:"-"`
	CapabilityID          *string    `json:"-"`
	Status                string     `json:"status"`
	RelayToken            string     `json:"relay_token,omitempty"`
	CreatedAt             time.Time  `json:"created_at"`
	UpdatedAt             time.Time  `json:"updated_at"`
	LastClientHeartbeatAt *time.Time `json:"last_client_heartbeat_at,omitempty"`
	EndedAt               *time.Time `json:"ended_at,omitempty"`
	EndReason             *string    `json:"end_reason,omitempty"`
	ExpiresAt             time.Time  `json:"expires_at"`
}

type SessionState struct {
	Session         Session `json:"session"`
	Runtime         Runtime `json:"runtime"`
	EffectiveStatus string  `json:"effective_status"`
	IsExpired       bool    `json:"is_expired"`
	RuntimeReady    bool    `json:"runtime_ready"`
	CanResume       bool    `json:"can_resume"`
}

type RuntimeState struct {
	Runtime Runtime `json:"runtime"`
	// IdleStopAt is when the runtime is stopped for inactivity if no viewer
	// opens it first; nil while a viewer is open or the runtime is not running.
	IdleStopAt              *time.Time `json:"idle_stop_at,omitempty"`
	CurrentDeviceSessionID  *string    `json:"current_device_session_id,omitempty"`
	EffectiveState          string     `json:"effective_state"`
	RuntimeReady            bool       `json:"runtime_ready"`
	HasActiveSession        bool       `json:"has_active_session"`
	HasCurrentDeviceSession bool       `json:"has_current_device_session"`
	CanConnect              bool       `json:"can_connect"`
	CanStart                bool       `json:"can_start"`
	CanStop                 bool       `json:"can_stop"`
	CanWipe                 bool       `json:"can_wipe"`
	CanDelete               bool       `json:"can_delete"`
	IsBusy                  bool       `json:"is_busy"`
	BlockedReason           string     `json:"blocked_reason,omitempty"`
}

type SessionRelayTarget struct {
	SessionID  string `json:"session_id"`
	RuntimeID  string `json:"runtime_id"`
	DeviceID   string `json:"-"`
	HostID     string `json:"host_id"`
	ViewerPort int    `json:"viewer_port"`
}

type SessionReapResult struct {
	ExpiredPendingSessions        int      `json:"expired_pending_sessions"`
	StaleActiveSessions           int      `json:"stale_active_sessions"`
	RevokedRuntimeCapabilities    int      `json:"revoked_runtime_capabilities"`
	PrunedRuntimeCapabilityNonces int      `json:"pruned_runtime_capability_nonces"`
	PrunedBlobKeyHandoffs         int      `json:"pruned_blob_key_handoffs"`
	StoppedRuntimeIDs             []string `json:"stopped_runtime_ids"`
}

type ActiveRuntimeSessionSummary struct {
	SessionID             string     `json:"session_id"`
	RuntimeID             string     `json:"runtime_id"`
	RuntimeName           string     `json:"runtime_name"`
	Status                string     `json:"status"`
	CreatedAt             time.Time  `json:"created_at"`
	UpdatedAt             time.Time  `json:"updated_at"`
	ExpiresAt             time.Time  `json:"expires_at"`
	LastClientHeartbeatAt *time.Time `json:"last_client_heartbeat_at,omitempty"`
	CapabilityID          *string    `json:"capability_id,omitempty"`
	CapabilityExpiresAt   *time.Time `json:"capability_expires_at,omitempty"`
	CapabilityLastUsedAt  *time.Time `json:"capability_last_used_at,omitempty"`
}

type ActiveRuntimeCapabilitySummary struct {
	ID          string     `json:"id"`
	RuntimeID   string     `json:"runtime_id"`
	RuntimeName string     `json:"runtime_name"`
	Scopes      string     `json:"scopes"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	ExpiresAt   time.Time  `json:"expires_at"`
	LastUsedAt  *time.Time `json:"last_used_at,omitempty"`
}

func New(ctx context.Context, databaseURL string) (*Store, error) {
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return nil, err
	}

	db.SetConnMaxLifetime(30 * time.Minute)
	db.SetMaxIdleConns(4)
	db.SetMaxOpenConns(12)

	if err := db.PingContext(ctx); err != nil {
		return nil, err
	}

	return &Store{db: db, paidDepositMinimumMicro: DefaultPaidDepositMinimumMicro}, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

func (s *Store) EnsureSchema(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin schema migration: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, schemaMigrationLockKey); err != nil {
		return fmt.Errorf("lock schema migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version BIGINT PRIMARY KEY,
			description TEXT NOT NULL,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)
	`); err != nil {
		return fmt.Errorf("create schema migration ledger: %w", err)
	}

	var newestVersion int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&newestVersion); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if newestVersion > currentSchemaVersion {
		return fmt.Errorf("database schema version %d is newer than binary version %d", newestVersion, currentSchemaVersion)
	}

	if _, err := tx.ExecContext(ctx, schemaSQL); err != nil {
		return fmt.Errorf("apply schema version %d: %w", currentSchemaVersion, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO schema_migrations (version, description)
		VALUES ($1, $2)
		ON CONFLICT (version) DO NOTHING
	`, currentSchemaVersion, schemaVersionLabel); err != nil {
		return fmt.Errorf("record schema version %d: %w", currentSchemaVersion, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit schema version %d: %w", currentSchemaVersion, err)
	}
	return nil
}

func (s *Store) BootstrapAccount(ctx context.Context, deviceName, publicKey string, defaults CreateRuntimeInput) (BootstrapResult, error) {
	return s.BootstrapAccountWithIdentity(ctx, "", "", deviceName, publicKey, defaults)
}

func (s *Store) BootstrapAccountWithIdentity(
	ctx context.Context,
	accountID string,
	deviceID string,
	deviceName string,
	publicKey string,
	defaults CreateRuntimeInput,
) (BootstrapResult, error) {
	return s.bootstrapAccountWithIdentity(ctx, accountID, deviceID, deviceName, publicKey, nil, false, defaults)
}

func (s *Store) BootstrapAccountWithInvitation(
	ctx context.Context,
	accountID string,
	deviceID string,
	deviceName string,
	publicKey string,
	invitationTokenSHA256 []byte,
	defaults CreateRuntimeInput,
) (BootstrapResult, error) {
	if len(invitationTokenSHA256) != sha256.Size {
		return BootstrapResult{}, ErrBootstrapInviteInvalid
	}
	tokenDigest := append([]byte(nil), invitationTokenSHA256...)
	return s.bootstrapAccountWithIdentity(ctx, accountID, deviceID, deviceName, publicKey, tokenDigest, false, defaults)
}

// BootstrapAccountWithAutomaticInvitation mints a one-time invitation inside
// the account transaction, binds it to the signed device identity, and consumes
// it before commit. The plaintext credential never leaves the server process or
// becomes user-visible.
func (s *Store) BootstrapAccountWithAutomaticInvitation(
	ctx context.Context,
	accountID string,
	deviceID string,
	deviceName string,
	publicKey string,
	defaults CreateRuntimeInput,
) (BootstrapResult, error) {
	randomToken := make([]byte, 32)
	if _, err := rand.Read(randomToken); err != nil {
		return BootstrapResult{}, fmt.Errorf("generate automatic bootstrap invitation: %w", err)
	}
	tokenDigest := sha256.Sum256(randomToken)
	return s.bootstrapAccountWithIdentity(ctx, accountID, deviceID, deviceName, publicKey, tokenDigest[:], true, defaults)
}

func (s *Store) bootstrapAccountWithIdentity(
	ctx context.Context,
	accountID string,
	deviceID string,
	deviceName string,
	publicKey string,
	invitationTokenSHA256 []byte,
	issueInvitation bool,
	_ CreateRuntimeInput,
) (BootstrapResult, error) {
	if strings.TrimSpace(deviceName) == "" {
		return BootstrapResult{}, fmt.Errorf("%w: device name is required", ErrBootstrapInvalid)
	}
	if strings.TrimSpace(publicKey) == "" {
		return BootstrapResult{}, fmt.Errorf("%w: device public key is required", ErrBootstrapInvalid)
	}

	accountID, err := normalizeBootstrapUUID(accountID, "account id")
	if err != nil {
		return BootstrapResult{}, err
	}
	deviceID, err = normalizeBootstrapUUID(deviceID, "device id")
	if err != nil {
		return BootstrapResult{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return BootstrapResult{}, err
	}
	defer tx.Rollback()

	var result BootstrapResult
	var invitationID string
	if invitationTokenSHA256 != nil {
		if issueInvitation {
			invitationID = uuid.NewString()
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO bootstrap_invitations (id, token_sha256, label, created_by, expires_at)
				VALUES ($1, $2, $3, $4, $5)
			`, invitationID, invitationTokenSHA256, "device:"+deviceID, automaticBootstrapActor, time.Now().UTC().Add(automaticBootstrapTTL)); err != nil {
				return BootstrapResult{}, err
			}
		} else {
			if err := tx.QueryRowContext(ctx, `
				SELECT id
				FROM bootstrap_invitations
				WHERE token_sha256 = $1
				  AND consumed_at IS NULL
				  AND expires_at > NOW()
				FOR UPDATE
			`, invitationTokenSHA256).Scan(&invitationID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return BootstrapResult{}, ErrBootstrapInviteInvalid
				}
				return BootstrapResult{}, err
			}
		}
	}

	if err := tx.QueryRowContext(ctx,
		`INSERT INTO accounts (id, runtime_region) VALUES ($1, $2) RETURNING id, created_at`,
		accountID, s.newAccountRegion,
	).Scan(&result.Account.ID, &result.Account.CreatedAt); err != nil {
		if isUniqueViolation(err) {
			return BootstrapResult{}, ErrBootstrapIdentityExists
		}
		return BootstrapResult{}, err
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO account_entitlements (account_id)
			 VALUES ($1)
			 ON CONFLICT (account_id) DO NOTHING`,
		accountID,
	); err != nil {
		return BootstrapResult{}, err
	}

	if err := tx.QueryRowContext(ctx,
		`INSERT INTO devices (id, account_id, name, public_key) VALUES ($1, $2, $3, $4)
		 RETURNING id, account_id, name, public_key, blob_key_verifier, created_at, last_seen_at`,
		deviceID, accountID, strings.TrimSpace(deviceName), strings.TrimSpace(publicKey),
	).Scan(
		&result.Device.ID,
		&result.Device.AccountID,
		&result.Device.Name,
		&result.Device.PublicKey,
		&result.Device.BlobKeyVerifier,
		&result.Device.CreatedAt,
		&result.Device.LastSeenAt,
	); err != nil {
		if isUniqueViolation(err) {
			return BootstrapResult{}, ErrBootstrapIdentityExists
		}
		return BootstrapResult{}, err
	}

	if invitationID != "" {
		consumed, err := tx.ExecContext(ctx, `
			UPDATE bootstrap_invitations
			SET consumed_at = NOW(),
			    consumed_account_id = $1
			WHERE id = $2
			  AND consumed_at IS NULL
			  AND expires_at > NOW()
		`, accountID, invitationID)
		if err != nil {
			return BootstrapResult{}, err
		}
		consumedRows, err := consumed.RowsAffected()
		if err != nil {
			return BootstrapResult{}, err
		}
		if consumedRows != 1 {
			return BootstrapResult{}, ErrBootstrapInviteInvalid
		}
	}

	if err := tx.Commit(); err != nil {
		return BootstrapResult{}, err
	}

	return result, nil
}

func (s *Store) CreateBootstrapInvitation(
	ctx context.Context,
	tokenSHA256 []byte,
	label string,
	createdBy string,
	expiresAt time.Time,
) (BootstrapInvitation, error) {
	label = strings.TrimSpace(label)
	createdBy = strings.TrimSpace(createdBy)
	if len(tokenSHA256) != sha256.Size {
		return BootstrapInvitation{}, errors.New("bootstrap invitation token digest must be 32 bytes")
	}
	if createdBy == "" {
		return BootstrapInvitation{}, errors.New("bootstrap invitation actor is required")
	}
	if len([]rune(createdBy)) > 128 {
		return BootstrapInvitation{}, errors.New("bootstrap invitation actor is too long")
	}
	if len([]rune(label)) > 128 {
		return BootstrapInvitation{}, errors.New("bootstrap invitation label is too long")
	}
	expiresAt = expiresAt.UTC()
	if !expiresAt.After(time.Now().UTC()) {
		return BootstrapInvitation{}, errors.New("bootstrap invitation expiry must be in the future")
	}

	invitation := BootstrapInvitation{
		ID:        uuid.NewString(),
		Label:     label,
		CreatedBy: createdBy,
		ExpiresAt: expiresAt,
	}
	if err := s.db.QueryRowContext(ctx, `
		INSERT INTO bootstrap_invitations (id, token_sha256, label, created_by, expires_at)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING created_at
	`, invitation.ID, tokenSHA256, invitation.Label, invitation.CreatedBy, invitation.ExpiresAt).Scan(&invitation.CreatedAt); err != nil {
		return BootstrapInvitation{}, err
	}
	return invitation, nil
}

func normalizeBootstrapUUID(value string, field string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return uuid.NewString(), nil
	}
	parsed, err := uuid.Parse(value)
	if err != nil {
		return "", fmt.Errorf("%w: %s must be a valid uuid", ErrBootstrapInvalid, field)
	}
	return parsed.String(), nil
}

// validUUIDs reports whether every value is a UUID in its canonical
// 36-character form. IDs from a request are checked before they meet a uuid
// column: Postgres refuses text that isn't one, and that refusal surfaced as
// a server error instead of the "not found" such an ID really is.
func validUUIDs(values ...string) bool {
	for _, value := range values {
		if len(value) != 36 {
			return false
		}
		if _, err := uuid.Parse(value); err != nil {
			return false
		}
	}
	return true
}

// isUniqueViolation reports whether err is Postgres refusing a duplicate key.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func (s *Store) DeleteAccount(ctx context.Context, accountID string) error {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return ErrAccountNotFound
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var foundAccountID string
	if err := tx.QueryRowContext(ctx,
		`SELECT id FROM accounts WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`,
		accountID,
	).Scan(&foundAccountID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAccountNotFound
		}
		return err
	}

	rows, err := tx.QueryContext(ctx,
		`UPDATE runtimes
		 SET host_id = COALESCE(host_id, blob_host_id),
		     operation_generation = CASE
		         WHEN desired_state = 'deleted' THEN operation_generation
		         ELSE operation_generation + 1
		     END,
		     status = CASE
		         WHEN COALESCE(host_id, blob_host_id) IS NULL
		          AND NULLIF(TRIM(COALESCE(blob_manifest_json, '')), '') IS NULL THEN 'deleted'
		         ELSE 'deleting'
		     END,
		     desired_state = 'deleted',
		     connection_status = 'offline',
		     started_at = NULL,
		     container_name = CASE WHEN COALESCE(host_id, blob_host_id) IS NULL THEN NULL ELSE container_name END,
		     adb_port = CASE WHEN COALESCE(host_id, blob_host_id) IS NULL THEN NULL ELSE adb_port END,
		     viewer_port = CASE WHEN COALESCE(host_id, blob_host_id) IS NULL THEN NULL ELSE viewer_port END,
		     deleted_at = CASE
		         WHEN COALESCE(host_id, blob_host_id) IS NULL
		          AND NULLIF(TRIM(COALESCE(blob_manifest_json, '')), '') IS NULL THEN NOW()
		         ELSE deleted_at
		     END,
		     updated_at = NOW()
		 WHERE account_id = $1
		   AND deleted_at IS NULL
		 RETURNING id, host_id`,
		accountID,
	)
	if err != nil {
		return err
	}

	var queuedRuntimeIDs []string
	for rows.Next() {
		var runtimeID string
		var hostID sql.NullString
		if err := rows.Scan(&runtimeID, &hostID); err != nil {
			rows.Close()
			return err
		}
		if hostID.Valid && strings.TrimSpace(hostID.String) != "" {
			queuedRuntimeIDs = append(queuedRuntimeIDs, runtimeID)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	for _, runtimeID := range queuedRuntimeIDs {
		if err := appendRuntimeLogTX(ctx, tx, runtimeID, "system", "warn", "Account deletion requested; runtime cleanup queued."); err != nil {
			return err
		}
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM device_request_nonces WHERE account_id = $1`, accountID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM devices WHERE account_id = $1`, accountID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM account_storage WHERE account_id = $1`, accountID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM account_entitlements WHERE account_id = $1`, accountID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE accounts SET deleted_at = NOW() WHERE id = $1 AND deleted_at IS NULL`, accountID); err != nil {
		return err
	}
	if err := deleteAccountIfRuntimeCleanupDoneTX(ctx, tx, accountID); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}

func (s *Store) ListDevices(ctx context.Context, accountID string) ([]Device, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return []Device{}, nil
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT d.id, d.account_id, d.name, d.public_key, d.blob_key_verifier, d.created_at, d.last_seen_at, d.revoked_at
		 FROM devices d
		 JOIN accounts a ON a.id = d.account_id
		 WHERE d.account_id = $1
		   AND a.deleted_at IS NULL
		   AND d.revoked_at IS NULL
		 ORDER BY COALESCE(d.last_seen_at, d.created_at) DESC, d.created_at DESC`,
		accountID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var devices []Device
	for rows.Next() {
		var device Device
		if err := rows.Scan(
			&device.ID,
			&device.AccountID,
			&device.Name,
			&device.PublicKey,
			&device.BlobKeyVerifier,
			&device.CreatedAt,
			&device.LastSeenAt,
			&device.RevokedAt,
		); err != nil {
			return nil, err
		}
		devices = append(devices, device)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if devices == nil {
		return []Device{}, nil
	}
	return devices, nil
}

func (s *Store) RevokeDevice(ctx context.Context, accountID, targetDeviceID string) (Device, []string, error) {
	accountID = strings.TrimSpace(accountID)
	targetDeviceID = strings.TrimSpace(targetDeviceID)
	if accountID == "" || targetDeviceID == "" {
		return Device{}, nil, ErrDeviceNotFound
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Device{}, nil, err
	}
	defer tx.Rollback()

	var lockedAccountID string
	if err := tx.QueryRowContext(ctx,
		`SELECT id
		   FROM accounts
		  WHERE id = $1
		    AND deleted_at IS NULL
		  FOR UPDATE`,
		accountID,
	).Scan(&lockedAccountID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Device{}, nil, ErrDeviceNotFound
		}
		return Device{}, nil, err
	}

	var lockedDeviceID string
	if err := tx.QueryRowContext(ctx,
		`SELECT id
		   FROM devices
		  WHERE account_id = $1
		    AND id = $2
		    AND revoked_at IS NULL
		  FOR UPDATE`,
		accountID,
		targetDeviceID,
	).Scan(&lockedDeviceID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Device{}, nil, ErrDeviceNotFound
		}
		return Device{}, nil, err
	}

	var activeDeviceCount int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*)
		   FROM devices
		  WHERE account_id = $1
		    AND revoked_at IS NULL`,
		accountID,
	).Scan(&activeDeviceCount); err != nil {
		return Device{}, nil, err
	}
	if activeDeviceCount <= 1 {
		return Device{}, nil, ErrLastActiveDevice
	}

	var device Device
	if err := tx.QueryRowContext(ctx,
		`UPDATE devices d
		 SET revoked_at = NOW(),
		     last_seen_at = NOW()
		 FROM accounts a
		 WHERE d.account_id = $1
		   AND d.id = $2
		   AND d.account_id = a.id
		   AND a.deleted_at IS NULL
		   AND d.revoked_at IS NULL
		 RETURNING d.id, d.account_id, d.name, d.public_key, d.blob_key_verifier, d.created_at, d.last_seen_at, d.revoked_at`,
		accountID,
		targetDeviceID,
	).Scan(
		&device.ID,
		&device.AccountID,
		&device.Name,
		&device.PublicKey,
		&device.BlobKeyVerifier,
		&device.CreatedAt,
		&device.LastSeenAt,
		&device.RevokedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Device{}, nil, ErrDeviceNotFound
		}
		return Device{}, nil, err
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM device_request_nonces WHERE account_id = $1 AND device_id = $2`,
		accountID,
		targetDeviceID,
	); err != nil {
		return Device{}, nil, err
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE runtime_capabilities
		    SET revoked_at = NOW(),
		        updated_at = NOW()
		  WHERE account_id = $1
		    AND revoked_at IS NULL`,
		accountID,
	); err != nil {
		return Device{}, nil, err
	}

	rows, err := tx.QueryContext(ctx,
		`WITH account_caps AS (
		     SELECT id FROM runtime_capabilities WHERE account_id = $1
		 ),
		 revoked_sessions AS (
		     UPDATE sessions AS s
		        SET status = 'revoked',
		            updated_at = NOW(),
		            ended_at = NOW(),
		            end_reason = 'device revoked'
		       FROM runtimes AS runtime_owner
		      WHERE (s.device_id = $2 OR s.capability_id IN (SELECT id FROM account_caps))
		        AND runtime_owner.id = s.runtime_id
		        AND runtime_owner.account_id = $1
		        AND s.status IN ('pending', 'active')
		      RETURNING s.runtime_id
		 ),
		 candidate_runtimes AS (
		     SELECT DISTINCT r.id
		       FROM runtimes r
		       JOIN revoked_sessions s ON s.runtime_id = r.id
		      WHERE r.account_id = $1
		        AND r.deleted_at IS NULL
		        AND r.desired_state = 'running'
		        AND NOT EXISTS (
		            SELECT 1
		              FROM sessions live
		             WHERE live.runtime_id = r.id
		               AND live.device_id IS NOT NULL
		               AND live.device_id <> $2
		               AND live.status IN ('pending', 'active')
		               AND live.expires_at > NOW()
		        )
		 ),
		 updated AS (
		     UPDATE runtimes r
		        SET status = CASE WHEN r.host_id IS NULL THEN 'stopped' ELSE 'stopping' END,
		            desired_state = 'stopped',
		            operation_generation = r.operation_generation + 1,
		            connection_status = CASE WHEN r.host_id IS NULL THEN 'offline' ELSE 'disconnecting' END,
		            started_at = NULL,
		            last_error = NULL,
		            updated_at = NOW()
		       FROM candidate_runtimes c
		      WHERE r.id = c.id
		      RETURNING r.id
		 )
		 SELECT id FROM updated`,
		accountID,
		targetDeviceID,
	)
	if err != nil {
		return Device{}, nil, err
	}
	var stoppedRuntimeIDs []string
	for rows.Next() {
		var runtimeID string
		if err := rows.Scan(&runtimeID); err != nil {
			rows.Close()
			return Device{}, nil, err
		}
		stoppedRuntimeIDs = append(stoppedRuntimeIDs, runtimeID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return Device{}, nil, err
	}
	if err := rows.Close(); err != nil {
		return Device{}, nil, err
	}

	for _, runtimeID := range stoppedRuntimeIDs {
		if err := appendRuntimeLogTX(ctx, tx, runtimeID, "system", "warn", "Runtime stop queued because a linked device was revoked."); err != nil {
			return Device{}, nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return Device{}, nil, err
	}
	return device, stoppedRuntimeIDs, nil
}

func deleteAccountIfRuntimeCleanupDoneTX(ctx context.Context, tx *sql.Tx, accountID string) error {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return nil
	}

	var deletedAt sql.NullTime
	if err := tx.QueryRowContext(ctx,
		`SELECT deleted_at FROM accounts WHERE id = $1`,
		accountID,
	).Scan(&deletedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if !deletedAt.Valid {
		return nil
	}

	var remaining int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM runtimes WHERE account_id = $1 AND deleted_at IS NULL`,
		accountID,
	).Scan(&remaining); err != nil {
		return err
	}
	if remaining > 0 {
		return nil
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM accounts WHERE id = $1 AND deleted_at IS NOT NULL`,
		accountID,
	); err != nil {
		return err
	}
	return nil
}

func (s *Store) CreateRuntime(ctx context.Context, accountID string, input CreateRuntimeInput) (Runtime, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return Runtime{}, errors.New("account id is required")
	}

	input, err := normalizedCreateInput(input, s.deployedAndroidVersion())
	if err != nil {
		return Runtime{}, err
	}
	runtimeID := uuid.NewString()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Runtime{}, err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM accounts WHERE id = $1 AND deleted_at IS NULL`, accountID); err != nil {
		return Runtime{}, err
	}
	if err := ensureRuntimeCreateEntitlementTX(ctx, tx, accountID); err != nil {
		return Runtime{}, err
	}
	var runtime Runtime
	if err := tx.QueryRowContext(ctx,
		fmt.Sprintf(`INSERT INTO runtimes (
			id, account_id, name, status, desired_state, connection_status, android_image, android_version,
			width_px, height_px, density_dpi, audio_enabled, camera_mode, file_mode, blob_auto_snapshot, blob_retain_days,
			idle_timeout_seconds, egress_mode
		) VALUES ($1, $2, $3, 'stopped', 'stopped', 'offline', $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
		RETURNING %s`, runtimeColumns),
		runtimeID,
		accountID,
		input.Name,
		input.AndroidImage,
		input.AndroidVersion,
		input.WidthPx,
		input.HeightPx,
		input.DensityDpi,
		input.AudioEnabled,
		input.CameraMode,
		input.FileMode,
		input.BlobAutoSnapshot,
		input.BlobRetainDays,
		input.IdleTimeoutSeconds,
		input.EgressMode,
	).Scan(scanRuntimeDest(&runtime)...); err != nil {
		return Runtime{}, err
	}

	if len(input.AppPackages) > 0 {
		if err := replaceRuntimeAppSelectionsTX(ctx, tx, runtime.ID, input.AppPackages); err != nil {
			return Runtime{}, err
		}
	}
	if err := appendRuntimeLogTX(ctx, tx, runtime.ID, "user", "info", "Runtime profile created. A fresh container will be assigned when a session starts."); err != nil {
		return Runtime{}, err
	}

	if err := tx.Commit(); err != nil {
		return Runtime{}, err
	}

	return runtime, nil
}

func (s *Store) ListRuntimes(ctx context.Context, accountID string) ([]Runtime, error) {
	rows, err := s.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT %s FROM runtimes
		 WHERE account_id = $1
		   AND deleted_at IS NULL
		 ORDER BY created_at DESC`, runtimeColumns),
		accountID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var runtimes []Runtime
	for rows.Next() {
		var runtime Runtime
		if err := rows.Scan(scanRuntimeDest(&runtime)...); err != nil {
			return nil, err
		}
		runtimes = append(runtimes, runtime)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}
	if runtimes == nil {
		return []Runtime{}, nil
	}
	return runtimes, nil
}

func (s *Store) ListRuntimeStates(ctx context.Context, accountID, deviceID string) ([]RuntimeState, error) {
	accountID = strings.TrimSpace(accountID)
	deviceID = strings.TrimSpace(deviceID)
	if accountID == "" || deviceID == "" {
		return []RuntimeState{}, nil
	}

	rows, err := s.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT %s,
		           (
		               SELECT s.id
		                 FROM sessions AS s
		                WHERE s.runtime_id = r.id
		                  AND s.device_id = $2
		                  AND s.status IN ('pending', 'active')
		                  AND s.expires_at > NOW()
		                ORDER BY s.updated_at DESC
		                LIMIT 1
		           ) AS current_device_session_id,
		           EXISTS (
		               SELECT 1
		                 FROM sessions AS live
		                WHERE live.runtime_id = r.id
		                  AND live.status IN ('pending', 'active')
		                  AND live.expires_at > NOW()
		           ) AS has_active_session,
		           `+idleStopAtSQL+` AS idle_stop_at
		      FROM runtimes AS r
		     WHERE r.account_id = $1
		       AND r.deleted_at IS NULL
		     ORDER BY r.created_at DESC`, runtimeColumnsWithAlias("r")),
		accountID,
		deviceID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var states []RuntimeState
	for rows.Next() {
		var runtime Runtime
		var currentDeviceSessionID sql.NullString
		var hasActiveSession bool
		var idleStopAt sql.NullTime
		dest := scanRuntimeDest(&runtime)
		dest = append(dest, &currentDeviceSessionID, &hasActiveSession, &idleStopAt)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		states = append(states, buildRuntimeState(runtime, hasActiveSession, currentDeviceSessionID, idleStopAt))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if states == nil {
		return []RuntimeState{}, nil
	}
	return states, nil
}

func (s *Store) GetRuntime(ctx context.Context, accountID, runtimeID string) (Runtime, error) {
	var runtime Runtime
	err := s.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT %s FROM runtimes
			 WHERE account_id = $1 AND id = $2 AND deleted_at IS NULL`, runtimeColumns),
		accountID,
		runtimeID,
	).Scan(scanRuntimeDest(&runtime)...)
	if errors.Is(err, sql.ErrNoRows) {
		return Runtime{}, ErrRuntimeNotFound
	}
	return runtime, err
}

func (s *Store) GetRuntimeState(ctx context.Context, accountID, deviceID, runtimeID string) (RuntimeState, error) {
	accountID = strings.TrimSpace(accountID)
	deviceID = strings.TrimSpace(deviceID)
	runtimeID = strings.TrimSpace(runtimeID)
	if accountID == "" || deviceID == "" || runtimeID == "" {
		return RuntimeState{}, ErrRuntimeNotFound
	}

	var runtime Runtime
	err := s.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT %s FROM runtimes
			 WHERE account_id = $1 AND id = $2 AND deleted_at IS NULL`, runtimeColumns),
		accountID,
		runtimeID,
	).Scan(scanRuntimeDest(&runtime)...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RuntimeState{}, ErrRuntimeNotFound
		}
		return RuntimeState{}, err
	}

	var currentDeviceSessionID sql.NullString
	err = s.db.QueryRowContext(ctx,
		`SELECT id
		   FROM sessions
		  WHERE runtime_id = $1
		    AND device_id = $2
		    AND status IN ('pending', 'active')
		    AND expires_at > NOW()
		  ORDER BY updated_at DESC
		  LIMIT 1`,
		runtimeID,
		deviceID,
	).Scan(&currentDeviceSessionID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return RuntimeState{}, err
	}

	var hasActiveSession bool
	var idleStopAt sql.NullTime
	if err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (
		     SELECT 1
		       FROM sessions
		      WHERE runtime_id = r.id
		        AND status IN ('pending', 'active')
		        AND expires_at > NOW()
		 ), `+idleStopAtSQL+`
		   FROM runtimes AS r
		  WHERE r.id = $1`,
		runtimeID,
	).Scan(&hasActiveSession, &idleStopAt); err != nil {
		return RuntimeState{}, err
	}

	state := buildRuntimeState(runtime, hasActiveSession, currentDeviceSessionID, idleStopAt)
	return state, nil
}

func (s *Store) UpdateRuntimeSettings(ctx context.Context, accountID, runtimeID string, input UpdateRuntimeInput) (Runtime, error) {
	current, err := s.GetRuntime(ctx, accountID, runtimeID)
	if err != nil {
		return Runtime{}, err
	}

	if input.Name != nil {
		current.Name = defaultString(*input.Name, current.Name)
	}
	if input.AndroidImage != nil {
		if err := validateClientAndroidImage(*input.AndroidImage); err != nil {
			return Runtime{}, err
		}
	}
	if input.AndroidVersion != nil {
		if err := validateClientAndroidVersion(*input.AndroidVersion); err != nil {
			return Runtime{}, err
		}
	}
	current.AndroidVersion = s.deployedAndroidVersion()
	current.AndroidImage = runtimeAndroidImages[current.AndroidVersion]
	if input.WidthPx != nil && *input.WidthPx > 0 {
		current.WidthPx = *input.WidthPx
	}
	if input.HeightPx != nil && *input.HeightPx > 0 {
		current.HeightPx = *input.HeightPx
	}
	if input.DensityDpi != nil && *input.DensityDpi > 0 {
		current.DensityDpi = *input.DensityDpi
	}
	mediaSettingsChanged :=
		(input.AudioEnabled != nil && *input.AudioEnabled != current.AudioEnabled) ||
			(input.CameraMode != nil && normalizeChoice(*input.CameraMode, current.CameraMode, "disabled", "photo-import") != current.CameraMode) ||
			(input.FileMode != nil && normalizeChoice(*input.FileMode, current.FileMode, "upload-only", "download-only", "bidirectional") != current.FileMode)
	if mediaSettingsChanged && !strings.EqualFold(strings.TrimSpace(current.DesiredState), "stopped") {
		return Runtime{}, ErrRuntimeMediaSettingsActive
	}
	if input.EgressMode != nil {
		egressMode, err := normalizeEgressMode(*input.EgressMode)
		if err != nil {
			return Runtime{}, err
		}
		// The runtime's network is built for its mode when it starts.
		if egressMode != current.EgressMode && !strings.EqualFold(strings.TrimSpace(current.DesiredState), "stopped") {
			return Runtime{}, ErrRuntimeEgressActive
		}
		current.EgressMode = egressMode
	}
	if input.RegionSealed != nil {
		regionSealed := strings.TrimSpace(*input.RegionSealed)
		if regionSealed == "" {
			current.RegionSealed = nil
		} else {
			if !validRegionSealed(regionSealed) {
				return Runtime{}, ErrRuntimeRegion
			}
			current.RegionSealed = &regionSealed
		}
	}
	if input.AudioEnabled != nil {
		current.AudioEnabled = *input.AudioEnabled
	}
	if input.CameraMode != nil {
		current.CameraMode = normalizeChoice(*input.CameraMode, current.CameraMode, "disabled", "photo-import")
	}
	if input.FileMode != nil {
		current.FileMode = normalizeChoice(*input.FileMode, current.FileMode, "upload-only", "download-only", "bidirectional")
	}
	if input.BlobAutoSnapshot != nil {
		current.BlobAutoSnapshot = *input.BlobAutoSnapshot
	}
	if input.BlobRetainDays != nil && *input.BlobRetainDays > 0 {
		current.BlobRetainDays = *input.BlobRetainDays
	}
	if input.IdleTimeoutSeconds != nil {
		if !validRuntimeIdleTimeout(*input.IdleTimeoutSeconds) {
			return Runtime{}, ErrRuntimeIdleTimeout
		}
		current.IdleTimeoutSeconds = *input.IdleTimeoutSeconds
	}
	if err := validateRuntimeProfile(CreateRuntimeInput{
		Name:             current.Name,
		AndroidImage:     current.AndroidImage,
		AndroidVersion:   current.AndroidVersion,
		WidthPx:          current.WidthPx,
		HeightPx:         current.HeightPx,
		DensityDpi:       current.DensityDpi,
		AudioEnabled:     current.AudioEnabled,
		CameraMode:       current.CameraMode,
		FileMode:         current.FileMode,
		BlobAutoSnapshot: current.BlobAutoSnapshot,
		BlobRetainDays:   current.BlobRetainDays,
	}); err != nil {
		return Runtime{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Runtime{}, err
	}
	defer tx.Rollback()

	var runtime Runtime
	if err := tx.QueryRowContext(ctx,
		fmt.Sprintf(`UPDATE runtimes
		 SET name = $3,
		     android_image = $4,
		     android_version = $5,
		     width_px = $6,
		     height_px = $7,
		     density_dpi = $8,
		     audio_enabled = $9,
		     camera_mode = $10,
		     file_mode = $11,
		     blob_auto_snapshot = $12,
		     blob_retain_days = $13,
		     idle_timeout_seconds = $14,
		     egress_mode = $15,
		     region_sealed = $16,
		     updated_at = NOW()
		 WHERE account_id = $1 AND id = $2 AND deleted_at IS NULL AND desired_state <> 'deleted'
		 RETURNING %s`, runtimeColumns),
		accountID,
		runtimeID,
		current.Name,
		current.AndroidImage,
		current.AndroidVersion,
		current.WidthPx,
		current.HeightPx,
		current.DensityDpi,
		current.AudioEnabled,
		current.CameraMode,
		current.FileMode,
		current.BlobAutoSnapshot,
		current.BlobRetainDays,
		current.IdleTimeoutSeconds,
		current.EgressMode,
		current.RegionSealed,
	).Scan(scanRuntimeDest(&runtime)...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Runtime{}, ErrRuntimeNotFound
		}
		return Runtime{}, err
	}

	message := fmt.Sprintf(
		"Settings updated. image=%s version=%s display=%dx%d@%ddpi camera=%s files=%s snapshots=%t/%dd egress=%s region=%s",
		runtime.AndroidImage,
		runtime.AndroidVersion,
		runtime.WidthPx,
		runtime.HeightPx,
		runtime.DensityDpi,
		runtime.CameraMode,
		runtime.FileMode,
		runtime.BlobAutoSnapshot,
		runtime.BlobRetainDays,
		runtime.EgressMode,
		map[bool]string{true: "sealed", false: "off"}[runtime.RegionSealed != nil],
	)
	if err := appendRuntimeLogTX(ctx, tx, runtime.ID, "user", "info", message); err != nil {
		return Runtime{}, err
	}

	if err := tx.Commit(); err != nil {
		return Runtime{}, err
	}

	return runtime, nil
}

func (s *Store) DeleteRuntime(ctx context.Context, accountID, runtimeID string) (Runtime, error) {
	return s.deleteRuntime(ctx, accountID, runtimeID, "")
}

func (s *Store) DeleteRuntimeOnHost(ctx context.Context, accountID, runtimeID, hostID string) (Runtime, error) {
	return s.deleteRuntime(ctx, accountID, runtimeID, strings.TrimSpace(hostID))
}

func (s *Store) deleteRuntime(ctx context.Context, accountID, runtimeID, hostID string) (Runtime, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Runtime{}, err
	}
	defer tx.Rollback()

	var runtime Runtime
	if err := tx.QueryRowContext(ctx,
		fmt.Sprintf(`UPDATE runtimes
		 SET host_id = COALESCE(host_id, NULLIF($3, '')),
		     operation_generation = CASE
		         WHEN desired_state = 'deleted' THEN operation_generation
		         ELSE operation_generation + 1
		     END,
		     status = CASE
		         WHEN COALESCE(host_id, NULLIF($3, '')) IS NULL THEN 'deleted'
		         ELSE 'deleting'
		     END,
		     desired_state = 'deleted',
		     connection_status = 'offline',
		     started_at = NULL,
		     active_persona_json = CASE
		         WHEN COALESCE(host_id, NULLIF($3, '')) IS NULL THEN NULL
		         ELSE active_persona_json
		     END,
		     blob_store_kind = CASE
		         WHEN COALESCE(host_id, NULLIF($3, '')) IS NULL THEN NULL
		         ELSE blob_store_kind
		     END,
			     blob_manifest_json = CASE
			         WHEN COALESCE(host_id, NULLIF($3, '')) IS NULL THEN NULL
			         ELSE blob_manifest_json
			     END,
			     blob_host_id = CASE
			         WHEN COALESCE(host_id, NULLIF($3, '')) IS NULL THEN NULL
			         ELSE blob_host_id
			     END,
			     wipe_requested = FALSE,
		     container_name = CASE
		         WHEN COALESCE(host_id, NULLIF($3, '')) IS NULL THEN NULL
		         ELSE container_name
		     END,
		     adb_port = CASE
		         WHEN COALESCE(host_id, NULLIF($3, '')) IS NULL THEN NULL
		         ELSE adb_port
		     END,
		     viewer_port = CASE
		         WHEN COALESCE(host_id, NULLIF($3, '')) IS NULL THEN NULL
		         ELSE viewer_port
		     END,
		     deleted_at = CASE
		         WHEN COALESCE(host_id, NULLIF($3, '')) IS NULL THEN NOW()
		         ELSE deleted_at
		     END,
		     updated_at = NOW()
		 WHERE account_id = $1
			   AND id = $2
			   AND deleted_at IS NULL
			   AND (
			       $3 = ''
			       OR host_id = $3
			       OR (
			           host_id IS NULL
			           AND (
			               blob_host_id = $3
			               OR (
			                   blob_host_id IS NULL
			                   AND (
			                       NULLIF(TRIM(COALESCE(blob_manifest_json, '')), '') IS NULL
			                       OR COALESCE(NULLIF(TRIM(blob_store_kind), ''), 'local-disk') <> 'local-disk'
			                   )
			               )
			           )
			       )
			   )
			 RETURNING %s`, runtimeColumns),
		accountID,
		runtimeID,
		hostID,
	).Scan(scanRuntimeDest(&runtime)...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Runtime{}, ErrRuntimeNotFound
		}
		return Runtime{}, err
	}

	if runtime.HostID == nil {
		if err := tx.QueryRowContext(ctx,
			fmt.Sprintf(`UPDATE runtimes
			 SET status = 'deleted',
			     deleted_at = NOW(),
			     container_name = NULL,
			     adb_port = NULL,
			     viewer_port = NULL,
			     started_at = NULL,
			     updated_at = NOW()
			 WHERE id = $1
			 RETURNING %s`, runtimeColumns),
			runtime.ID,
		).Scan(scanRuntimeDest(&runtime)...); err != nil {
			return Runtime{}, err
		}
	}

	if err := closeRuntimeSessionsTX(ctx, tx, runtime.ID, "runtime deleted"); err != nil {
		return Runtime{}, err
	}
	if _, err := revokeRuntimeCapabilitiesForRuntimeTX(ctx, tx, runtime.ID); err != nil {
		return Runtime{}, err
	}

	if err := appendRuntimeLogTX(ctx, tx, runtime.ID, "user", "warn", "Runtime scheduled for deletion."); err != nil {
		return Runtime{}, err
	}

	if err := tx.Commit(); err != nil {
		return Runtime{}, err
	}

	return runtime, nil
}

func (s *Store) RegisterDeviceBlobKeyVerifier(
	ctx context.Context,
	accountID string,
	deviceID string,
	blobKeyVerifier string,
) error {
	return s.setDeviceBlobKeyVerifier(ctx, accountID, deviceID, blobKeyVerifier, "", false)
}

func (s *Store) ChangeDeviceBlobKeyVerifier(
	ctx context.Context,
	accountID string,
	deviceID string,
	blobKeyVerifier string,
	currentBlobKeyVerifier string,
) error {
	return s.setDeviceBlobKeyVerifier(ctx, accountID, deviceID, blobKeyVerifier, currentBlobKeyVerifier, true)
}

func (s *Store) setDeviceBlobKeyVerifier(
	ctx context.Context,
	accountID string,
	deviceID string,
	blobKeyVerifier string,
	currentBlobKeyVerifier string,
	requireCurrentVerifier bool,
) error {
	verifier, err := normalizeBlobKeyVerifier(blobKeyVerifier)
	if err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var storedVerifier sql.NullString
	if err := tx.QueryRowContext(ctx,
		`SELECT blob_key_verifier
		 FROM devices
		 WHERE account_id = $1 AND id = $2
		   AND revoked_at IS NULL
		 FOR UPDATE`,
		accountID,
		deviceID,
	).Scan(&storedVerifier); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDeviceNotFound
		}
		return err
	}

	if storedVerifier.Valid && strings.TrimSpace(storedVerifier.String) != "" {
		if !requireCurrentVerifier {
			return ErrIdentityAlreadySet
		}
		stored, err := normalizeBlobKeyVerifier(storedVerifier.String)
		if err != nil {
			return ErrIdentityAuthFailed
		}
		current, err := normalizeBlobKeyVerifier(currentBlobKeyVerifier)
		if err != nil {
			return err
		}
		if subtle.ConstantTimeCompare([]byte(current), []byte(stored)) != 1 {
			return ErrIdentityAuthFailed
		}
	} else if requireCurrentVerifier {
		return ErrIdentityNotFound
	}

	result, err := tx.ExecContext(ctx,
		`UPDATE devices
		 SET blob_key_verifier = $3,
		     last_seen_at = NOW()
		 WHERE account_id = $1 AND id = $2
		   AND revoked_at IS NULL`,
		accountID,
		deviceID,
		verifier,
	)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return ErrDeviceNotFound
	}
	return tx.Commit()
}

func ValidateAccountRecoveryCredential(input AccountRecoveryCredential) (AccountRecoveryCredential, error) {
	input.AccountID = strings.TrimSpace(input.AccountID)
	input.KDFAlgorithm = strings.TrimSpace(input.KDFAlgorithm)
	input.KDFSalt = strings.TrimSpace(input.KDFSalt)
	input.EnvelopeAlgorithm = strings.TrimSpace(input.EnvelopeAlgorithm)
	input.EnvelopeIV = strings.TrimSpace(input.EnvelopeIV)
	input.EnvelopeCiphertext = strings.TrimSpace(input.EnvelopeCiphertext)
	input.RecoveryPublicKey = strings.TrimSpace(input.RecoveryPublicKey)
	input.AuthVerifier = strings.TrimSpace(input.AuthVerifier)
	if input.EnvelopeAlgorithm != AccountRecoveryEnvelopeAlgorithm {
		return AccountRecoveryCredential{}, errors.New("unsupported account recovery credential")
	}
	switch {
	case input.Version == AccountRecoveryVersion && input.KDFAlgorithm == AccountRecoveryKDFAlgorithm:
		if input.KDFIterations < AccountRecoveryMinIterations || input.KDFIterations > AccountRecoveryMaxIterations {
			return AccountRecoveryCredential{}, errors.New("account recovery KDF iterations are outside the allowed range")
		}
		if input.KDFMemoryKiB != 0 || input.AuthVerifier != "" {
			return AccountRecoveryCredential{}, errors.New("a version 2 account recovery credential has no login key")
		}
	case input.Version == AccountRecoveryArgonVersion && input.KDFAlgorithm == AccountRecoveryArgonKDFAlgorithm:
		if input.KDFIterations < AccountRecoveryArgonMinPasses || input.KDFIterations > AccountRecoveryArgonMaxPasses ||
			input.KDFMemoryKiB < AccountRecoveryArgonMinMemoryKiB || input.KDFMemoryKiB > AccountRecoveryArgonMaxMemoryKiB {
			return AccountRecoveryCredential{}, errors.New("account recovery Argon2id cost is outside the allowed range")
		}
		if err := validateRecoveryBase64URL(input.AuthVerifier, 32, 32, "login key verifier"); err != nil {
			return AccountRecoveryCredential{}, err
		}
	default:
		return AccountRecoveryCredential{}, errors.New("unsupported account recovery credential")
	}
	if err := validateRecoveryBase64URL(input.KDFSalt, 32, 32, "KDF salt"); err != nil {
		return AccountRecoveryCredential{}, err
	}
	if err := validateRecoveryBase64URL(input.EnvelopeIV, 12, 12, "envelope IV"); err != nil {
		return AccountRecoveryCredential{}, err
	}
	if err := validateRecoveryBase64URL(input.EnvelopeCiphertext, 64, 4096, "envelope ciphertext"); err != nil {
		return AccountRecoveryCredential{}, err
	}
	publicKeyDER, err := base64.StdEncoding.DecodeString(input.RecoveryPublicKey)
	if err != nil || len(publicKeyDER) < 64 || len(publicKeyDER) > 512 {
		return AccountRecoveryCredential{}, errors.New("account recovery public key is invalid")
	}
	parsedPublicKey, err := x509.ParsePKIXPublicKey(publicKeyDER)
	recoveryPublicKey, ok := parsedPublicKey.(*ecdsa.PublicKey)
	if err != nil || !ok || recoveryPublicKey.Curve.Params().Name != "P-256" {
		return AccountRecoveryCredential{}, errors.New("account recovery public key must be P-256")
	}
	input.BlobKeyVerifier, err = normalizeBlobKeyVerifier(input.BlobKeyVerifier)
	if err != nil {
		return AccountRecoveryCredential{}, err
	}
	return input, nil
}

func validateRecoveryBase64URL(value string, minBytes, maxBytes int, label string) error {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil || len(raw) < minBytes || len(raw) > maxBytes {
		return fmt.Errorf("account recovery %s is invalid", label)
	}
	return nil
}

func (s *Store) RegisterAccountRecoveryCredential(
	ctx context.Context,
	accountID string,
	deviceID string,
	input AccountRecoveryCredential,
) (AccountRecoveryCredential, error) {
	accountID = strings.TrimSpace(accountID)
	deviceID = strings.TrimSpace(deviceID)
	input.AccountID = accountID
	validated, err := ValidateAccountRecoveryCredential(input)
	if err != nil {
		return AccountRecoveryCredential{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AccountRecoveryCredential{}, err
	}
	defer tx.Rollback()

	var storedVerifier sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT blob_key_verifier
		  FROM devices
		 WHERE account_id = $1 AND id = $2 AND revoked_at IS NULL
		 FOR UPDATE
	`, accountID, deviceID).Scan(&storedVerifier); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AccountRecoveryCredential{}, ErrDeviceNotFound
		}
		return AccountRecoveryCredential{}, err
	}
	if !storedVerifier.Valid || strings.TrimSpace(storedVerifier.String) == "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE devices
			   SET blob_key_verifier = $3,
			       last_seen_at = NOW()
			 WHERE account_id = $1 AND id = $2 AND revoked_at IS NULL
		`, accountID, deviceID, validated.BlobKeyVerifier); err != nil {
			return AccountRecoveryCredential{}, err
		}
	} else {
		currentVerifier, err := normalizeBlobKeyVerifier(storedVerifier.String)
		if err != nil || subtle.ConstantTimeCompare([]byte(currentVerifier), []byte(validated.BlobKeyVerifier)) != 1 {
			return AccountRecoveryCredential{}, ErrIdentityAuthFailed
		}
	}

	var created AccountRecoveryCredential
	err = scanAccountRecoveryCredential(tx.QueryRowContext(ctx, `
		INSERT INTO account_recovery_credentials (
			account_id, version, kdf_algorithm, kdf_salt, kdf_iterations,
			envelope_algorithm, envelope_iv, envelope_ciphertext,
			recovery_public_key, blob_key_verifier, kdf_memory_kib, auth_verifier
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
		ON CONFLICT (account_id) DO NOTHING
		RETURNING `+accountRecoveryCredentialColumns+`
	`, accountID, validated.Version, validated.KDFAlgorithm, validated.KDFSalt,
		validated.KDFIterations, validated.EnvelopeAlgorithm, validated.EnvelopeIV,
		validated.EnvelopeCiphertext, validated.RecoveryPublicKey, validated.BlobKeyVerifier,
		validated.KDFMemoryKiB, validated.AuthVerifier), &created)
	if err == nil {
		if err := tx.Commit(); err != nil {
			return AccountRecoveryCredential{}, err
		}
		return created, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return AccountRecoveryCredential{}, err
	}

	existing, err := getAccountRecoveryCredentialTX(ctx, tx, accountID)
	if err != nil {
		return AccountRecoveryCredential{}, err
	}
	if !sameAccountRecoveryCredential(existing, validated) {
		return AccountRecoveryCredential{}, ErrRecoveryAlreadyConfigured
	}
	if err := tx.Commit(); err != nil {
		return AccountRecoveryCredential{}, err
	}
	return existing, nil
}

func sameAccountRecoveryCredential(left, right AccountRecoveryCredential) bool {
	return left.AccountID == right.AccountID && left.Version == right.Version &&
		left.KDFAlgorithm == right.KDFAlgorithm && left.KDFSalt == right.KDFSalt &&
		left.KDFIterations == right.KDFIterations && left.EnvelopeAlgorithm == right.EnvelopeAlgorithm &&
		left.EnvelopeIV == right.EnvelopeIV && left.EnvelopeCiphertext == right.EnvelopeCiphertext &&
		left.RecoveryPublicKey == right.RecoveryPublicKey && left.BlobKeyVerifier == right.BlobKeyVerifier &&
		left.KDFMemoryKiB == right.KDFMemoryKiB && left.AuthVerifier == right.AuthVerifier
}

const accountRecoveryCredentialColumns = `account_id, version, kdf_algorithm, kdf_salt, kdf_iterations,
		       envelope_algorithm, envelope_iv, envelope_ciphertext,
		       recovery_public_key, blob_key_verifier, created_at, updated_at,
		       kdf_memory_kib, auth_verifier`

func scanAccountRecoveryCredential(row interface{ Scan(...any) error }, destination *AccountRecoveryCredential) error {
	if destination == nil {
		return errors.New("account recovery credential scan destination is required")
	}
	return row.Scan(
		&destination.AccountID,
		&destination.Version,
		&destination.KDFAlgorithm,
		&destination.KDFSalt,
		&destination.KDFIterations,
		&destination.EnvelopeAlgorithm,
		&destination.EnvelopeIV,
		&destination.EnvelopeCiphertext,
		&destination.RecoveryPublicKey,
		&destination.BlobKeyVerifier,
		&destination.CreatedAt,
		&destination.UpdatedAt,
		&destination.KDFMemoryKiB,
		&destination.AuthVerifier,
	)
}

// RewrapAccountRecoveryCredential replaces the account's recovery envelope
// with the same keys wrapped under a new identity password: the request must
// come from a linked device and carry the same recovery public key and blob
// key verifier, so only the password-derived salt, IV and ciphertext change.
// Callers check the old password first, by a signature from the recovery key.
func (s *Store) RewrapAccountRecoveryCredential(
	ctx context.Context,
	accountID string,
	deviceID string,
	input AccountRecoveryCredential,
) (AccountRecoveryCredential, error) {
	accountID = strings.TrimSpace(accountID)
	deviceID = strings.TrimSpace(deviceID)
	input.AccountID = accountID
	validated, err := ValidateAccountRecoveryCredential(input)
	if err != nil {
		return AccountRecoveryCredential{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AccountRecoveryCredential{}, err
	}
	defer tx.Rollback()

	var linked bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM devices WHERE account_id = $1 AND id = $2 AND revoked_at IS NULL)`,
		accountID, deviceID,
	).Scan(&linked); err != nil {
		return AccountRecoveryCredential{}, err
	}
	if !linked {
		return AccountRecoveryCredential{}, ErrDeviceNotFound
	}
	var current AccountRecoveryCredential
	if err := scanAccountRecoveryCredential(tx.QueryRowContext(ctx, `
		SELECT `+accountRecoveryCredentialColumns+`
		  FROM account_recovery_credentials
		 WHERE account_id = $1
		 FOR UPDATE
	`, accountID), &current); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AccountRecoveryCredential{}, ErrRecoveryNotConfigured
		}
		return AccountRecoveryCredential{}, err
	}
	if subtle.ConstantTimeCompare([]byte(current.RecoveryPublicKey), []byte(validated.RecoveryPublicKey)) != 1 ||
		subtle.ConstantTimeCompare([]byte(current.BlobKeyVerifier), []byte(validated.BlobKeyVerifier)) != 1 {
		return AccountRecoveryCredential{}, ErrIdentityAuthFailed
	}
	if validated.Version < current.Version {
		return AccountRecoveryCredential{}, ErrRecoveryDowngrade
	}

	var updated AccountRecoveryCredential
	if err := scanAccountRecoveryCredential(tx.QueryRowContext(ctx, `
		UPDATE account_recovery_credentials
		   SET version = $2, kdf_algorithm = $3, kdf_salt = $4, kdf_iterations = $5,
		       envelope_algorithm = $6, envelope_iv = $7, envelope_ciphertext = $8,
		       kdf_memory_kib = $9, auth_verifier = $10,
		       failed_auth_attempts = 0, auth_locked_until = NULL,
		       updated_at = NOW()
		 WHERE account_id = $1
		 RETURNING `+accountRecoveryCredentialColumns+`
	`, accountID, validated.Version, validated.KDFAlgorithm, validated.KDFSalt, validated.KDFIterations,
		validated.EnvelopeAlgorithm, validated.EnvelopeIV, validated.EnvelopeCiphertext,
		validated.KDFMemoryKiB, validated.AuthVerifier), &updated); err != nil {
		return AccountRecoveryCredential{}, err
	}
	return updated, tx.Commit()
}

func (s *Store) GetAccountRecoveryCredential(ctx context.Context, accountID string) (AccountRecoveryCredential, error) {
	return getAccountRecoveryCredentialQuery(ctx, s.db, strings.TrimSpace(accountID))
}

type recoveryCredentialQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func getAccountRecoveryCredentialTX(ctx context.Context, tx *sql.Tx, accountID string) (AccountRecoveryCredential, error) {
	return getAccountRecoveryCredentialQuery(ctx, tx, accountID)
}

func getAccountRecoveryCredentialQuery(
	ctx context.Context,
	queryer recoveryCredentialQueryer,
	accountID string,
) (AccountRecoveryCredential, error) {
	var credential AccountRecoveryCredential
	err := scanAccountRecoveryCredential(queryer.QueryRowContext(ctx, `
		SELECT `+accountRecoveryCredentialColumns+`
		  FROM account_recovery_credentials
		 WHERE account_id = $1
	`, strings.TrimSpace(accountID)), &credential)
	if errors.Is(err, sql.ErrNoRows) {
		return AccountRecoveryCredential{}, ErrRecoveryNotConfigured
	}
	return credential, err
}

func (s *Store) CreateAccountRecoveryChallenge(
	ctx context.Context,
	accountID string,
	deviceID string,
	deviceName string,
	devicePublicKey string,
	authKey []byte,
) (AccountRecoveryCredential, AccountRecoveryChallenge, error) {
	accountID = strings.TrimSpace(accountID)
	deviceID = strings.TrimSpace(deviceID)
	deviceName = strings.TrimSpace(deviceName)
	devicePublicKey = strings.TrimSpace(devicePublicKey)
	if accountID == "" || deviceID == "" || deviceName == "" || devicePublicKey == "" {
		return AccountRecoveryCredential{}, AccountRecoveryChallenge{}, errors.New("complete recovery device identity is required")
	}
	if _, err := uuid.Parse(accountID); err != nil {
		return AccountRecoveryCredential{}, AccountRecoveryChallenge{}, ErrRecoveryNotConfigured
	}
	if _, err := uuid.Parse(deviceID); err != nil {
		return AccountRecoveryCredential{}, AccountRecoveryChallenge{}, errors.New("recovery device id is invalid")
	}
	if len([]rune(deviceName)) > 120 || len(devicePublicKey) > 2048 {
		return AccountRecoveryCredential{}, AccountRecoveryChallenge{}, errors.New("recovery device identity is too large")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AccountRecoveryCredential{}, AccountRecoveryChallenge{}, err
	}
	defer tx.Rollback()
	credential, err := getAccountRecoveryCredentialForUpdate(ctx, tx, accountID)
	if err != nil {
		return AccountRecoveryCredential{}, AccountRecoveryChallenge{}, err
	}
	// The envelope this returns can be tested against password guesses
	// offline, so it goes out only once the login key has proved the
	// password, which version 2 has no way to do. A phone still signed in
	// upgrades a version 2 credential on its next unlock.
	if credential.Version < AccountRecoveryArgonVersion {
		return AccountRecoveryCredential{}, AccountRecoveryChallenge{}, ErrRecoveryUpgradeRequired
	}
	if len(authKey) == 0 {
		return AccountRecoveryCredential{}, AccountRecoveryChallenge{}, ErrRecoveryLoginRequired
	}
	if err := checkRecoveryLoginKey(ctx, tx, credential, authKey); err != nil {
		if errors.Is(err, ErrRecoveryLoginFailed) {
			// The failure count must stick even though nothing else does.
			if commitErr := tx.Commit(); commitErr != nil {
				return AccountRecoveryCredential{}, AccountRecoveryChallenge{}, commitErr
			}
		}
		return AccountRecoveryCredential{}, AccountRecoveryChallenge{}, err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM devices WHERE id = $1)`, deviceID).Scan(&exists); err != nil {
		return AccountRecoveryCredential{}, AccountRecoveryChallenge{}, err
	}
	if exists {
		return AccountRecoveryCredential{}, AccountRecoveryChallenge{}, ErrRecoveryDeviceExists
	}

	nonceBytes := make([]byte, 32)
	if _, err := rand.Read(nonceBytes); err != nil {
		return AccountRecoveryCredential{}, AccountRecoveryChallenge{}, err
	}
	challenge := AccountRecoveryChallenge{
		ID:              uuid.NewString(),
		AccountID:       accountID,
		DeviceID:        deviceID,
		DeviceName:      deviceName,
		DevicePublicKey: devicePublicKey,
		Nonce:           base64.RawURLEncoding.EncodeToString(nonceBytes),
		ExpiresAt:       time.Now().UTC().Add(accountRecoveryChallengeTTL),
	}
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO account_recovery_challenges (
			id, account_id, device_id, device_name, device_public_key, nonce, expires_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7)
		RETURNING created_at
	`, challenge.ID, challenge.AccountID, challenge.DeviceID, challenge.DeviceName,
		challenge.DevicePublicKey, challenge.Nonce, challenge.ExpiresAt).Scan(&challenge.CreatedAt); err != nil {
		return AccountRecoveryCredential{}, AccountRecoveryChallenge{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM account_recovery_challenges
		 WHERE account_id = $1 AND (expires_at <= NOW() OR consumed_at IS NOT NULL)
	`, accountID); err != nil {
		return AccountRecoveryCredential{}, AccountRecoveryChallenge{}, err
	}
	if err := tx.Commit(); err != nil {
		return AccountRecoveryCredential{}, AccountRecoveryChallenge{}, err
	}
	return credential, challenge, nil
}

// AccountRecoveryParameters returns what a recovering phone derives its keys
// with; for version 2 credentials, only the version.
func (s *Store) AccountRecoveryParameters(ctx context.Context, accountID string) (AccountRecoveryParameters, error) {
	if _, err := uuid.Parse(strings.TrimSpace(accountID)); err != nil {
		return AccountRecoveryParameters{}, ErrRecoveryNotConfigured
	}
	credential, err := s.GetAccountRecoveryCredential(ctx, accountID)
	if err != nil {
		return AccountRecoveryParameters{}, err
	}
	if credential.Version < AccountRecoveryArgonVersion {
		return AccountRecoveryParameters{}, ErrRecoveryUpgradeRequired
	}
	return AccountRecoveryParameters{
		Version:       credential.Version,
		KDFAlgorithm:  credential.KDFAlgorithm,
		KDFSalt:       credential.KDFSalt,
		KDFIterations: credential.KDFIterations,
		KDFMemoryKiB:  credential.KDFMemoryKiB,
	}, nil
}

func getAccountRecoveryCredentialForUpdate(ctx context.Context, tx *sql.Tx, accountID string) (AccountRecoveryCredential, error) {
	var credential AccountRecoveryCredential
	err := scanAccountRecoveryCredential(tx.QueryRowContext(ctx, `
		SELECT `+accountRecoveryCredentialColumns+`
		  FROM account_recovery_credentials
		 WHERE account_id = $1
		 FOR UPDATE
	`, strings.TrimSpace(accountID)), &credential)
	if errors.Is(err, sql.ErrNoRows) {
		return AccountRecoveryCredential{}, ErrRecoveryNotConfigured
	}
	return credential, err
}

// RecoveryLoginKeyVerifier is the stored form of a version 3 login key.
func RecoveryLoginKeyVerifier(authKey []byte) string {
	digest := sha256.Sum256(append([]byte("VIRTROID-ACCOUNT-RECOVERY-LOGIN-V3\n"), authKey...))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

// checkRecoveryLoginKey compares a login key with the account's, counting
// failures and, after too many in a row, refusing every attempt for a while.
func checkRecoveryLoginKey(ctx context.Context, tx *sql.Tx, credential AccountRecoveryCredential, authKey []byte) error {
	var failures int
	var lockedUntil sql.NullTime
	if err := tx.QueryRowContext(ctx, `
		SELECT failed_auth_attempts, auth_locked_until FROM account_recovery_credentials WHERE account_id = $1
	`, credential.AccountID).Scan(&failures, &lockedUntil); err != nil {
		return err
	}
	if lockedUntil.Valid && lockedUntil.Time.After(time.Now().UTC()) {
		return ErrRecoveryLocked
	}
	if len(authKey) == 32 && subtle.ConstantTimeCompare(
		[]byte(RecoveryLoginKeyVerifier(authKey)), []byte(credential.AuthVerifier)) == 1 {
		_, err := tx.ExecContext(ctx, `
			UPDATE account_recovery_credentials SET failed_auth_attempts = 0, auth_locked_until = NULL
			 WHERE account_id = $1
		`, credential.AccountID)
		return err
	}
	failures++
	var lock any
	if failures >= accountRecoveryMaxFailedAuth {
		failures = 0
		lock = time.Now().UTC().Add(accountRecoveryAuthLockout)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE account_recovery_credentials SET failed_auth_attempts = $2, auth_locked_until = $3
		 WHERE account_id = $1
	`, credential.AccountID, failures, lock); err != nil {
		return err
	}
	return ErrRecoveryLoginFailed
}

func (s *Store) GetAccountRecoveryChallenge(ctx context.Context, challengeID string) (AccountRecoveryChallenge, error) {
	var challenge AccountRecoveryChallenge
	var consumedAt sql.NullTime
	err := s.db.QueryRowContext(ctx, `
		SELECT id, account_id, device_id, device_name, device_public_key,
		       nonce, expires_at, consumed_at, created_at
		  FROM account_recovery_challenges
		 WHERE id = $1
	`, strings.TrimSpace(challengeID)).Scan(
		&challenge.ID, &challenge.AccountID, &challenge.DeviceID, &challenge.DeviceName,
		&challenge.DevicePublicKey, &challenge.Nonce, &challenge.ExpiresAt, &consumedAt, &challenge.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AccountRecoveryChallenge{}, ErrRecoveryChallengeInvalid
		}
		return AccountRecoveryChallenge{}, err
	}
	if consumedAt.Valid {
		challenge.ConsumedAt = &consumedAt.Time
	}
	if challenge.ConsumedAt != nil || !challenge.ExpiresAt.After(time.Now().UTC()) {
		return AccountRecoveryChallenge{}, ErrRecoveryChallengeInvalid
	}
	return challenge, nil
}

func (s *Store) CompleteAccountRecoveryEnrollment(
	ctx context.Context,
	challengeID string,
) (Account, Device, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Account{}, Device{}, err
	}
	defer tx.Rollback()

	var challenge AccountRecoveryChallenge
	var consumedAt sql.NullTime
	if err := tx.QueryRowContext(ctx, `
		SELECT id, account_id, device_id, device_name, device_public_key,
		       nonce, expires_at, consumed_at, created_at
		  FROM account_recovery_challenges
		 WHERE id = $1
		 FOR UPDATE
	`, strings.TrimSpace(challengeID)).Scan(
		&challenge.ID, &challenge.AccountID, &challenge.DeviceID, &challenge.DeviceName,
		&challenge.DevicePublicKey, &challenge.Nonce, &challenge.ExpiresAt, &consumedAt, &challenge.CreatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Account{}, Device{}, ErrRecoveryChallengeInvalid
		}
		return Account{}, Device{}, err
	}
	if consumedAt.Valid || !challenge.ExpiresAt.After(time.Now().UTC()) {
		return Account{}, Device{}, ErrRecoveryChallengeInvalid
	}

	credential, err := getAccountRecoveryCredentialTX(ctx, tx, challenge.AccountID)
	if err != nil {
		return Account{}, Device{}, err
	}
	var account Account
	if err := tx.QueryRowContext(ctx, `SELECT id, created_at FROM accounts WHERE id = $1`, challenge.AccountID).Scan(
		&account.ID, &account.CreatedAt,
	); err != nil {
		return Account{}, Device{}, err
	}
	var device Device
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO devices (id, account_id, name, public_key, blob_key_verifier, last_seen_at)
		VALUES ($1,$2,$3,$4,$5,NOW())
		RETURNING id, account_id, name, public_key, blob_key_verifier, created_at, last_seen_at, revoked_at
	`, challenge.DeviceID, challenge.AccountID, challenge.DeviceName, challenge.DevicePublicKey,
		credential.BlobKeyVerifier).Scan(
		&device.ID, &device.AccountID, &device.Name, &device.PublicKey, &device.BlobKeyVerifier,
		&device.CreatedAt, &device.LastSeenAt, &device.RevokedAt,
	); err != nil {
		return Account{}, Device{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE account_recovery_challenges SET consumed_at = NOW() WHERE id = $1`, challenge.ID); err != nil {
		return Account{}, Device{}, err
	}
	if err := tx.Commit(); err != nil {
		return Account{}, Device{}, err
	}
	return account, device, nil
}

func (s *Store) GetAccountStorage(ctx context.Context, accountID string) (AccountStorage, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return AccountStorage{}, errors.New("account id is required")
	}

	var storage AccountStorage
	err := s.db.QueryRowContext(ctx,
		`SELECT account_id, provider, funding_model, wallet_address, encrypted_seed_blob,
		        seed_encryption_hint, status, last_preflight_status, last_preflight_json,
		        last_preflight_at, created_at, updated_at
		   FROM account_storage
		  WHERE account_id = $1`,
		accountID,
	).Scan(scanAccountStorageDest(&storage)...)
	if err == nil {
		storage.EncryptedSeedBackedUp = storage.EncryptedSeedBlob != nil && strings.TrimSpace(*storage.EncryptedSeedBlob) != ""
		s.applyLatestStoragePreflight(ctx, &storage)
		return storage, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return AccountStorage{}, err
	}

	var createdAt time.Time
	if err := s.db.QueryRowContext(ctx, `SELECT created_at FROM accounts WHERE id = $1`, accountID).Scan(&createdAt); err != nil {
		return AccountStorage{}, err
	}
	now := time.Now().UTC()
	storage = AccountStorage{
		AccountID:       accountID,
		Provider:        "local-disk",
		FundingModel:    "operator",
		Status:          "not_configured",
		CreatedAt:       createdAt,
		UpdatedAt:       now,
		LastPreflightAt: nil,
	}
	s.applyLatestStoragePreflight(ctx, &storage)
	return storage, nil
}

func (s *Store) applyLatestStoragePreflight(ctx context.Context, storage *AccountStorage) {
	if storage == nil {
		return
	}
	var kind sql.NullString
	var status sql.NullString
	var payload sql.NullString
	var at sql.NullTime
	err := s.db.QueryRowContext(ctx,
		`SELECT storage_preflight_kind, storage_preflight_status, storage_preflight_json,
		        storage_preflight_at
		   FROM hosts
		  WHERE storage_preflight_kind = 'sia-renterd'
		    AND last_heartbeat_at >= NOW() - INTERVAL '5 minutes'
		  ORDER BY CASE WHEN storage_preflight_status = 'ready' THEN 0 ELSE 1 END,
		           last_heartbeat_at DESC
		  LIMIT 1`,
	).Scan(&kind, &status, &payload, &at)
	if err != nil {
		return
	}
	if strings.TrimSpace(storage.Provider) == "" || storage.Provider == "local-disk" {
		storage.Provider = "sia-renterd"
		storage.FundingModel = "operator-pooled"
	}
	if status.Valid && strings.TrimSpace(storage.Status) == "not_configured" {
		storage.Status = strings.TrimSpace(status.String)
	}
	if payload.Valid && strings.TrimSpace(payload.String) != "" {
		storage.LastPreflightJSON = sanitizedStoragePreflightJSON(payload.String)
	}
	if status.Valid && strings.TrimSpace(status.String) != "" {
		storage.LastPreflightStatus = &status.String
	}
	if at.Valid {
		storage.LastPreflightAt = &at.Time
	}
	// A host heartbeat is node-controlled and is not an authenticated payment
	// instruction. Never copy its wallet address into account-facing funding or
	// wallet fields. The renterd wallet is operator infrastructure, not an
	// account wallet.
	storage.FundingAddress = nil
	_ = kind
}

func sanitizedStoragePreflightJSON(raw string) *string {
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return nil
	}
	redactStoragePaymentAddresses(value)
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	result := string(encoded)
	return &result
}

func redactStoragePaymentAddresses(value any) {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			normalizedKey := strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(strings.TrimSpace(key)))
			switch normalizedKey {
			case "walletaddress", "fundingaddress", "storagewalletaddress":
				delete(typed, key)
			default:
				redactStoragePaymentAddresses(child)
			}
		}
	case []any:
		for _, child := range typed {
			redactStoragePaymentAddresses(child)
		}
	}
}

func (s *Store) UpsertAppCatalogEntries(ctx context.Context, entries []AppCatalogEntry) (int, error) {
	if len(entries) == 0 {
		return 0, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	upserted := 0
	packagesBySource := make(map[string][]string)
	for _, entry := range entries {
		packageName := strings.TrimSpace(entry.PackageName)
		displayName := strings.TrimSpace(entry.DisplayName)
		if packageName == "" || displayName == "" || strings.TrimSpace(entry.APKURL) == "" || strings.TrimSpace(entry.APKSHA256) == "" {
			continue
		}
		source := defaultString(entry.Source, "fdroid")
		result, err := tx.ExecContext(ctx,
			`INSERT INTO app_catalog (
			     package_name, source, display_name, summary, icon_url, version_name,
			     version_code, apk_url, apk_sha256, apk_size_bytes, min_sdk, native_code,
			     license, categories_json, anti_features_json, recommended, enabled,
			     catalog_updated_at, updated_at
			 )
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, TRUE, $17, NOW())
			 ON CONFLICT (package_name) DO UPDATE
			 SET source = EXCLUDED.source,
			     display_name = EXCLUDED.display_name,
			     summary = EXCLUDED.summary,
			     icon_url = EXCLUDED.icon_url,
			     version_name = EXCLUDED.version_name,
			     version_code = EXCLUDED.version_code,
			     apk_url = EXCLUDED.apk_url,
			     apk_sha256 = EXCLUDED.apk_sha256,
			     apk_size_bytes = EXCLUDED.apk_size_bytes,
			     min_sdk = EXCLUDED.min_sdk,
			     native_code = EXCLUDED.native_code,
			     license = EXCLUDED.license,
			     categories_json = EXCLUDED.categories_json,
			     anti_features_json = EXCLUDED.anti_features_json,
			     recommended = EXCLUDED.recommended,
			     enabled = TRUE,
			     catalog_updated_at = EXCLUDED.catalog_updated_at,
			     updated_at = NOW()
			 WHERE EXCLUDED.version_code >= app_catalog.version_code`,
			packageName,
			source,
			displayName,
			strings.TrimSpace(entry.Summary),
			strings.TrimSpace(entry.IconURL),
			strings.TrimSpace(entry.VersionName),
			entry.VersionCode,
			strings.TrimSpace(entry.APKURL),
			strings.TrimSpace(entry.APKSHA256),
			entry.APKSizeBytes,
			entry.MinSDK,
			strings.TrimSpace(entry.NativeCode),
			strings.TrimSpace(entry.License),
			defaultString(entry.CategoriesJSON, "[]"),
			defaultString(entry.AntiFeaturesJSON, "[]"),
			entry.Recommended,
			entry.CatalogUpdatedAt,
		)
		if err != nil {
			return 0, err
		}
		rowsAffected, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		upserted += int(rowsAffected)
		packagesBySource[source] = append(packagesBySource[source], packageName)
	}

	for source, packageNames := range packagesBySource {
		if err := disableMissingCatalogEntriesTX(ctx, tx, source, packageNames); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return upserted, nil
}

func (s *Store) DisableAppCatalogSource(ctx context.Context, source string) (int, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return 0, errors.New("app catalog source is required")
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE app_catalog
		    SET enabled = FALSE,
		        updated_at = NOW()
		  WHERE source = $1
		    AND enabled = TRUE`,
		source,
	)
	if err != nil {
		return 0, err
	}
	rowsAffected, err := result.RowsAffected()
	return int(rowsAffected), err
}

func disableMissingCatalogEntriesTX(ctx context.Context, tx *sql.Tx, source string, packageNames []string) error {
	source = strings.TrimSpace(source)
	if source == "" || len(packageNames) == 0 {
		return nil
	}

	args := make([]any, 0, len(packageNames)+1)
	args = append(args, source)
	placeholders := make([]string, 0, len(packageNames))
	for _, packageName := range packageNames {
		args = append(args, packageName)
		placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)))
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE app_catalog
		    SET enabled = FALSE,
		        updated_at = NOW()
		  WHERE source = $1
		    AND enabled = TRUE
		    AND package_name NOT IN (`+strings.Join(placeholders, ", ")+`)`,
		args...,
	)
	return err
}

func scanAppCatalogRows(rows *sql.Rows) ([]AppCatalogEntry, error) {
	var entries []AppCatalogEntry
	for rows.Next() {
		var entry AppCatalogEntry
		if err := rows.Scan(
			&entry.PackageName,
			&entry.Source,
			&entry.DisplayName,
			&entry.Summary,
			&entry.IconURL,
			&entry.VersionName,
			&entry.VersionCode,
			&entry.APKURL,
			&entry.APKSHA256,
			&entry.APKSizeBytes,
			&entry.MinSDK,
			&entry.NativeCode,
			&entry.License,
			&entry.CategoriesJSON,
			&entry.AntiFeaturesJSON,
			&entry.Recommended,
			&entry.CatalogUpdatedAt,
			&entry.Selected,
		); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

func (s *Store) GetAccountEntitlementSummary(ctx context.Context, accountID string) (AccountEntitlementSummary, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return AccountEntitlementSummary{}, errors.New("account id is required")
	}

	var entitlement AccountEntitlement
	err := s.db.QueryRowContext(ctx,
		`SELECT account_id, source, status, runtime_limit, active_runtime_limit,
		        runtime_starts_per_day, storage_bytes_limit, trial_runtime_seconds,
		        expires_at, created_at, updated_at
		 FROM account_entitlements
		 WHERE account_id = $1`,
		accountID,
	).Scan(
		&entitlement.AccountID,
		&entitlement.Source,
		&entitlement.Status,
		&entitlement.RuntimeLimit,
		&entitlement.ActiveRuntimeLimit,
		&entitlement.RuntimeStartsPerDay,
		&entitlement.StorageBytesLimit,
		&entitlement.TrialRuntimeSeconds,
		&entitlement.ExpiresAt,
		&entitlement.CreatedAt,
		&entitlement.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return missingEntitlementSummary(accountID), nil
		}
		return AccountEntitlementSummary{}, err
	}

	summary := AccountEntitlementSummary{
		AccountID:           entitlement.AccountID,
		Source:              entitlement.Source,
		Status:              entitlement.Status,
		RuntimeLimit:        entitlement.RuntimeLimit,
		ActiveRuntimeLimit:  entitlement.ActiveRuntimeLimit,
		RuntimeStartsPerDay: entitlement.RuntimeStartsPerDay,
		StorageBytesLimit:   entitlement.StorageBytesLimit,
		TrialRuntimeSeconds: entitlement.TrialRuntimeSeconds,
		ExpiresAt:           entitlement.ExpiresAt,
		CanCreateRuntime:    true,
		CanStartRuntime:     true,
	}

	if err := s.db.QueryRowContext(ctx,
		`SELECT
		    COUNT(*) FILTER (WHERE deleted_at IS NULL AND desired_state <> 'deleted') AS runtime_count,
		    COUNT(*) FILTER (WHERE deleted_at IS NULL AND desired_state = 'running') AS active_runtime_count
		 FROM runtimes
		 WHERE account_id = $1`,
		accountID,
	).Scan(&summary.RuntimeCount, &summary.ActiveRuntimeCount); err != nil {
		return AccountEntitlementSummary{}, err
	}

	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM runtime_start_events
		 WHERE account_id = $1
		   AND created_at >= NOW() - INTERVAL '24 hours'`,
		accountID,
	).Scan(&summary.RuntimeStartsUsedToday); err != nil {
		return AccountEntitlementSummary{}, err
	}
	trialSecondsUsed, err := trialRuntimeSecondsUsed(ctx, s.db, accountID)
	if err != nil {
		return AccountEntitlementSummary{}, err
	}
	summary.TrialRuntimeSecondsUsed = trialSecondsUsed
	summary.TrialRuntimeSecondsRemaining = remainingInt64(int64(summary.TrialRuntimeSeconds), trialSecondsUsed)
	storageBytesUsed, err := accountStorageBytesUsed(ctx, s.db, accountID)
	if err != nil {
		return AccountEntitlementSummary{}, err
	}
	summary.StorageBytesUsed = storageBytesUsed
	summary.StorageBytesRemaining = remainingInt64(summary.StorageBytesLimit, storageBytesUsed)

	summary.RuntimeRemaining = remaining(summary.RuntimeLimit, summary.RuntimeCount)
	summary.ActiveRuntimeRemaining = remaining(summary.ActiveRuntimeLimit, summary.ActiveRuntimeCount)
	summary.RuntimeStartsRemainingToday = remaining(summary.RuntimeStartsPerDay, summary.RuntimeStartsUsedToday)

	if !entitlementActive(entitlement) {
		summary.blockCreate(RuntimeEntitlementRequiredCode, ErrRuntimeEntitlement.Error())
		summary.blockStart(RuntimeEntitlementRequiredCode, ErrRuntimeEntitlement.Error())
		return summary, nil
	}
	if summary.RuntimeLimit <= 0 || summary.RuntimeCount >= summary.RuntimeLimit {
		summary.blockCreate(RuntimeQuotaExceededCode, ErrRuntimeQuota.Error())
	}
	if summary.ActiveRuntimeLimit <= 0 || summary.ActiveRuntimeCount >= summary.ActiveRuntimeLimit {
		summary.blockStart(ActiveRuntimeQuotaExceededCode, ErrRuntimeActiveQuota.Error())
	}
	if summary.RuntimeStartsPerDay <= 0 || summary.RuntimeStartsUsedToday >= summary.RuntimeStartsPerDay {
		summary.blockStart(RuntimeStartQuotaExceededCode, ErrRuntimeStartQuota.Error())
	}
	if trialRuntimeTimeExhausted(entitlement, trialSecondsUsed) {
		summary.blockStart(RuntimeTrialTimeExceededCode, ErrRuntimeTrialTimeQuota.Error())
	}
	if strings.EqualFold(strings.TrimSpace(entitlement.Source), "paid") {
		balance, err := accountBalance(ctx, s.db, accountID)
		if err != nil {
			return AccountEntitlementSummary{}, err
		}
		summary.BalanceMicro = &balance
		if s.pricing.Enabled() {
			minimum := s.pricing.MinimumStartMicro()
			summary.MinimumStartBalanceMicro = &minimum
			if paidBalanceCheck(ctx, s.db, s.pricing, accountID, entitlement.Source, minimum) != nil {
				summary.blockStart(RuntimeBalanceInsufficientCode, ErrRuntimeBalance.Error())
			}
		}
	}

	return summary, nil
}

func (s *Store) UpdateAccountStorage(ctx context.Context, accountID string, input UpdateAccountStorageInput) (AccountStorage, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return AccountStorage{}, errors.New("account id is required")
	}

	normalized, err := normalizeAccountStorageInput(input)
	if err != nil {
		return AccountStorage{}, err
	}

	var storage AccountStorage
	err = s.db.QueryRowContext(ctx,
		`INSERT INTO account_storage (
		     account_id, provider, funding_model, wallet_address, encrypted_seed_blob,
		     seed_encryption_hint, status, updated_at
		 )
		 VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())
		 ON CONFLICT (account_id) DO UPDATE
		 SET provider = EXCLUDED.provider,
		     funding_model = EXCLUDED.funding_model,
		     wallet_address = EXCLUDED.wallet_address,
		     encrypted_seed_blob = EXCLUDED.encrypted_seed_blob,
		     seed_encryption_hint = EXCLUDED.seed_encryption_hint,
		     status = EXCLUDED.status,
		     updated_at = NOW()
		 RETURNING account_id, provider, funding_model, wallet_address, encrypted_seed_blob,
		           seed_encryption_hint, status, last_preflight_status, last_preflight_json,
		           last_preflight_at, created_at, updated_at`,
		accountID,
		normalized.Provider,
		normalized.FundingModel,
		nullString(normalized.WalletAddress),
		nullString(normalized.EncryptedSeedBlob),
		nullString(normalized.SeedEncryptionHint),
		normalized.Status,
	).Scan(scanAccountStorageDest(&storage)...)
	if err != nil {
		return AccountStorage{}, err
	}
	storage.EncryptedSeedBackedUp = storage.EncryptedSeedBlob != nil && strings.TrimSpace(*storage.EncryptedSeedBlob) != ""
	return storage, nil
}

func (s *Store) DevicePublicKey(ctx context.Context, accountID, deviceID string) (string, error) {
	if !validUUIDs(accountID, deviceID) {
		return "", ErrDeviceNotFound
	}
	var publicKey string
	err := s.db.QueryRowContext(ctx,
		`SELECT public_key
		 FROM devices d
		 JOIN accounts a ON a.id = d.account_id
		 WHERE d.account_id = $1
		   AND d.id = $2
		   AND a.deleted_at IS NULL
		   AND d.revoked_at IS NULL`,
		accountID,
		deviceID,
	).Scan(&publicKey)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrDeviceNotFound
		}
		return "", err
	}
	return strings.TrimSpace(publicKey), nil
}

// NotificationRelayPublicKey returns the relay key a device registered with
// its notification subscription, while the device and account are active.
func (s *Store) NotificationRelayPublicKey(ctx context.Context, accountID, deviceID string) (string, error) {
	if !validUUIDs(accountID, deviceID) {
		return "", ErrDeviceNotFound
	}
	var publicKey string
	err := s.db.QueryRowContext(ctx,
		`SELECT n.relay_public_key
		   FROM device_notification_subscriptions n
		   JOIN devices d ON d.id = n.device_id AND d.account_id = n.account_id
		   JOIN accounts a ON a.id = d.account_id
		  WHERE n.account_id = $1
		    AND n.device_id = $2
		    AND NULLIF(TRIM(COALESCE(n.relay_public_key, '')), '') IS NOT NULL
		    AND a.deleted_at IS NULL
		    AND d.revoked_at IS NULL`,
		accountID,
		deviceID,
	).Scan(&publicKey)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrDeviceNotFound
		}
		return "", err
	}
	return strings.TrimSpace(publicKey), nil
}

func (s *Store) UpsertDeviceNotificationSubscription(ctx context.Context, subscription DeviceNotificationSubscription) error {
	if strings.TrimSpace(subscription.AccountID) == "" || strings.TrimSpace(subscription.DeviceID) == "" ||
		strings.TrimSpace(subscription.EncryptionPublicKey) == "" {
		return ErrNotificationSubscription
	}
	result, err := s.db.ExecContext(ctx,
		`INSERT INTO device_notification_subscriptions (
		     device_id, account_id, encryption_public_key, relay_public_key, updated_at
		 )
		 SELECT d.id, d.account_id, $3, NULLIF($4, ''), NOW()
		   FROM devices d
		   JOIN accounts a ON a.id = d.account_id
		  WHERE d.id = $2 AND d.account_id = $1
		    AND d.revoked_at IS NULL AND a.deleted_at IS NULL
		 ON CONFLICT (device_id) DO UPDATE
		 SET encryption_public_key = EXCLUDED.encryption_public_key,
		     relay_public_key = EXCLUDED.relay_public_key,
		     account_id = EXCLUDED.account_id,
		     updated_at = NOW()`,
		subscription.AccountID,
		subscription.DeviceID,
		strings.TrimSpace(subscription.EncryptionPublicKey),
		strings.TrimSpace(subscription.RelayPublicKey),
	)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrDeviceNotFound
	}
	return nil
}

func (s *Store) DeleteDeviceNotificationSubscription(ctx context.Context, accountID, deviceID string) error {
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM device_notification_subscriptions WHERE account_id = $1 AND device_id = $2`,
		strings.TrimSpace(accountID), strings.TrimSpace(deviceID),
	)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrNotificationSubscription
	}
	return nil
}

func (s *Store) ListDeviceNotificationSubscriptions(ctx context.Context, accountID string) ([]DeviceNotificationSubscription, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT p.device_id, p.account_id, p.encryption_public_key, p.created_at,
		        p.updated_at, p.last_connected_at
		   FROM device_notification_subscriptions p
		   JOIN devices d ON d.id = p.device_id AND d.account_id = p.account_id
		   JOIN accounts a ON a.id = p.account_id
		  WHERE p.account_id = $1 AND d.revoked_at IS NULL AND a.deleted_at IS NULL`,
		strings.TrimSpace(accountID),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var subscriptions []DeviceNotificationSubscription
	for rows.Next() {
		var item DeviceNotificationSubscription
		if err := rows.Scan(
			&item.DeviceID, &item.AccountID, &item.EncryptionPublicKey,
			&item.CreatedAt, &item.UpdatedAt, &item.LastConnectedAt,
		); err != nil {
			return nil, err
		}
		subscriptions = append(subscriptions, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return subscriptions, nil
}

func (s *Store) ListDeviceNotificationSubscriptionsForNode(ctx context.Context, nodeID string) ([]DeviceNotificationSubscription, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT p.device_id, p.account_id, p.encryption_public_key, p.created_at,
		        p.updated_at, p.last_connected_at
		   FROM device_notification_subscriptions p
		   JOIN devices d ON d.id = p.device_id AND d.account_id = p.account_id
		   JOIN accounts a ON a.id = p.account_id
		   JOIN runtimes r ON r.account_id = p.account_id
		  WHERE r.host_id = $1 AND r.deleted_at IS NULL
		    AND d.revoked_at IS NULL AND a.deleted_at IS NULL`,
		strings.TrimSpace(nodeID),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var subscriptions []DeviceNotificationSubscription
	for rows.Next() {
		var item DeviceNotificationSubscription
		if err := rows.Scan(
			&item.DeviceID, &item.AccountID, &item.EncryptionPublicKey,
			&item.CreatedAt, &item.UpdatedAt, &item.LastConnectedAt,
		); err != nil {
			return nil, err
		}
		subscriptions = append(subscriptions, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return subscriptions, nil
}

func (s *Store) TouchDeviceNotificationSubscription(ctx context.Context, accountID, deviceID string) error {
	result, err := s.db.ExecContext(ctx,
		`UPDATE device_notification_subscriptions p
		    SET last_connected_at = NOW(), updated_at = NOW()
		   FROM devices d, accounts a
		  WHERE p.account_id = $1 AND p.device_id = $2
		    AND d.id = p.device_id AND d.account_id = p.account_id
		    AND a.id = p.account_id AND d.revoked_at IS NULL AND a.deleted_at IS NULL`,
		strings.TrimSpace(accountID), strings.TrimSpace(deviceID),
	)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrNotificationSubscription
	}
	return nil
}

// NotificationSubscriptionActive answers ErrNotificationSubscription once a
// device's subscription is gone, or its device revoked or account deleted:
// what TouchDeviceNotificationSubscription checks, without writing.
func (s *Store) NotificationSubscriptionActive(ctx context.Context, accountID, deviceID string) error {
	if !validUUIDs(accountID, deviceID) {
		return ErrNotificationSubscription
	}
	var active bool
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (
		    SELECT 1
		      FROM device_notification_subscriptions p
		      JOIN devices d ON d.id = p.device_id AND d.account_id = p.account_id
		      JOIN accounts a ON a.id = p.account_id
		     WHERE p.account_id = $1 AND p.device_id = $2
		       AND d.revoked_at IS NULL AND a.deleted_at IS NULL
		)`,
		strings.TrimSpace(accountID), strings.TrimSpace(deviceID),
	).Scan(&active)
	if err != nil {
		return err
	}
	if !active {
		return ErrNotificationSubscription
	}
	return nil
}

func (s *Store) EnqueueRuntimeNotificationDelivery(ctx context.Context, delivery RuntimeNotificationDelivery) (bool, error) {
	if _, err := uuid.Parse(strings.TrimSpace(delivery.ID)); err != nil {
		return false, ErrNotificationDelivery
	}
	if _, err := uuid.Parse(strings.TrimSpace(delivery.EventID)); err != nil {
		return false, ErrNotificationDelivery
	}
	if strings.TrimSpace(delivery.RuntimeID) == "" || strings.TrimSpace(delivery.DeviceID) == "" ||
		strings.TrimSpace(delivery.EnvelopeCiphertext) == "" || !delivery.ExpiresAt.After(time.Now().UTC()) {
		return false, ErrNotificationDelivery
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM runtime_notification_deliveries
		  WHERE expires_at < NOW()
		     OR (delivered_at IS NOT NULL AND delivered_at < NOW() - INTERVAL '24 hours')`); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO runtime_notification_deliveries (
		     id, runtime_id, event_id, device_id, envelope_ciphertext, expires_at
		 ) VALUES ($1, $2, $3, $4, $5, $6)
		 ON CONFLICT (runtime_id, event_id, device_id) DO NOTHING`,
		delivery.ID, delivery.RuntimeID, delivery.EventID, delivery.DeviceID,
		delivery.EnvelopeCiphertext, delivery.ExpiresAt.UTC(),
	)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return rows > 0, nil
}

func (s *Store) EnqueueSecurityNoticeDelivery(ctx context.Context, delivery SecurityNoticeDelivery) (bool, error) {
	if _, err := uuid.Parse(strings.TrimSpace(delivery.ID)); err != nil {
		return false, ErrNotificationDelivery
	}
	if _, err := uuid.Parse(strings.TrimSpace(delivery.EventID)); err != nil {
		return false, ErrNotificationDelivery
	}
	if strings.TrimSpace(delivery.NodeID) == "" || strings.TrimSpace(delivery.DeviceID) == "" ||
		strings.TrimSpace(delivery.EnvelopeCiphertext) == "" || !delivery.ExpiresAt.After(time.Now().UTC()) {
		return false, ErrNotificationDelivery
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM security_notice_deliveries
		  WHERE expires_at < NOW()
		     OR (delivered_at IS NOT NULL AND delivered_at < NOW() - INTERVAL '24 hours')`); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO security_notice_deliveries (
		     id, node_id, event_id, device_id, envelope_ciphertext, expires_at
		 ) VALUES ($1, $2, $3, $4, $5, $6)
		 ON CONFLICT (node_id, event_id, device_id) DO NOTHING`,
		delivery.ID, strings.TrimSpace(delivery.NodeID), delivery.EventID, delivery.DeviceID,
		delivery.EnvelopeCiphertext, delivery.ExpiresAt.UTC(),
	)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return rows > 0, nil
}

// ListPendingNotificationDeliveries returns the device's oldest unacked
// deliveries, skipping excludeIDs: the ones its open stream has already sent.
// Without that, deliveries the phone never acks would fill every batch and
// hold back everything newer until they expire.
func (s *Store) ListPendingNotificationDeliveries(
	ctx context.Context,
	accountID, deviceID string,
	limit int,
	excludeIDs []string,
) ([]RuntimeNotificationDelivery, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	if excludeIDs == nil {
		excludeIDs = []string{}
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT q.id, q.runtime_id, q.event_id, q.device_id, q.envelope_ciphertext,
		        q.created_at, q.expires_at
		   FROM (
		         SELECT n.id, n.runtime_id::text AS runtime_id, n.event_id, n.device_id,
		                n.envelope_ciphertext, n.created_at, n.expires_at
		           FROM runtime_notification_deliveries n
		          WHERE n.delivered_at IS NULL AND n.expires_at > NOW()
		         UNION ALL
		         SELECT s.id, ''::text AS runtime_id, s.event_id, s.device_id,
		                s.envelope_ciphertext, s.created_at, s.expires_at
		           FROM security_notice_deliveries s
		          WHERE s.delivered_at IS NULL AND s.expires_at > NOW()
		         UNION ALL
		         SELECT o.id, ''::text AS runtime_id, o.event_id, o.device_id,
		                o.envelope_ciphertext, o.created_at, o.expires_at
		           FROM operator_notice_deliveries o
		          WHERE o.delivered_at IS NULL AND o.expires_at > NOW()
		        ) q
		   JOIN device_notification_subscriptions p ON p.device_id = q.device_id
		   JOIN devices d ON d.id = p.device_id AND d.account_id = p.account_id
		   JOIN accounts a ON a.id = p.account_id
		  WHERE p.account_id = $1 AND p.device_id = $2
		    AND d.revoked_at IS NULL AND a.deleted_at IS NULL
		    AND NOT (q.id = ANY($4::uuid[]))
		  ORDER BY q.created_at ASC, q.id ASC
		  LIMIT $3`,
		strings.TrimSpace(accountID), strings.TrimSpace(deviceID), limit, excludeIDs,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var deliveries []RuntimeNotificationDelivery
	for rows.Next() {
		var item RuntimeNotificationDelivery
		if err := rows.Scan(
			&item.ID, &item.RuntimeID, &item.EventID, &item.DeviceID,
			&item.EnvelopeCiphertext, &item.CreatedAt, &item.ExpiresAt,
		); err != nil {
			return nil, err
		}
		deliveries = append(deliveries, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return deliveries, nil
}

func (s *Store) MarkNotificationDeliveryDelivered(ctx context.Context, accountID, deviceID, deliveryID string) error {
	if _, err := uuid.Parse(strings.TrimSpace(deliveryID)); err != nil {
		return ErrNotificationDelivery
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, table := range []string{"runtime_notification_deliveries", "security_notice_deliveries", "operator_notice_deliveries"} {
		result, err := tx.ExecContext(ctx,
			`UPDATE `+table+` n
			    SET delivered_at = COALESCE(n.delivered_at, NOW())
			   FROM device_notification_subscriptions p, devices d, accounts a
			  WHERE n.id = $3 AND n.device_id = $2
			    AND p.device_id = n.device_id AND p.account_id = $1
			    AND d.id = p.device_id AND d.account_id = p.account_id
			    AND a.id = p.account_id AND d.revoked_at IS NULL AND a.deleted_at IS NULL`,
			strings.TrimSpace(accountID), strings.TrimSpace(deviceID), strings.TrimSpace(deliveryID),
		)
		if err != nil {
			return err
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if rows > 0 {
			return tx.Commit()
		}
	}
	return ErrNotificationDelivery
}

func (s *Store) RememberDeviceRequestNonce(ctx context.Context, accountID, deviceID, nonce string, expiresAt time.Time) error {
	accountID = strings.TrimSpace(accountID)
	deviceID = strings.TrimSpace(deviceID)
	nonce = strings.TrimSpace(nonce)
	if accountID == "" || deviceID == "" || nonce == "" {
		return ErrDeviceRequestReplay
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM device_request_nonces WHERE expires_at < NOW()`); err != nil {
		return err
	}

	result, err := tx.ExecContext(ctx,
		`INSERT INTO device_request_nonces (account_id, device_id, nonce, expires_at)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT DO NOTHING`,
		accountID,
		deviceID,
		nonce,
		expiresAt.UTC(),
	)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return ErrDeviceRequestReplay
	}

	return tx.Commit()
}

func (s *Store) RememberNodeRequestNonce(ctx context.Context, nodeID, nonce string, expiresAt time.Time) error {
	nodeID = strings.TrimSpace(nodeID)
	nonce = strings.TrimSpace(nonce)
	if nodeID == "" || nonce == "" {
		return ErrNodeRequestReplay
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM node_request_nonces WHERE expires_at < NOW()`); err != nil {
		return err
	}

	result, err := tx.ExecContext(ctx,
		`INSERT INTO node_request_nonces (node_id, nonce, expires_at)
		 VALUES ($1, $2, $3)
		 ON CONFLICT DO NOTHING`,
		nodeID,
		nonce,
		expiresAt.UTC(),
	)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return ErrNodeRequestReplay
	}

	return tx.Commit()
}

func (s *Store) UpsertRuntimeCapability(ctx context.Context, accountID, runtimeID, capabilityID, publicKey string) (RuntimeCapability, error) {
	accountID = strings.TrimSpace(accountID)
	runtimeID = strings.TrimSpace(runtimeID)
	capabilityID = strings.TrimSpace(capabilityID)
	publicKey = strings.TrimSpace(publicKey)
	if accountID == "" || runtimeID == "" || capabilityID == "" || publicKey == "" {
		return RuntimeCapability{}, ErrRuntimeCapability
	}

	var capability RuntimeCapability
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO runtime_capabilities (id, account_id, runtime_id, public_key, scopes, expires_at, revoked_at, last_used_at)
		 SELECT $3, r.account_id, r.id, $4, 'runtime', NOW() + $5::interval, NULL, NULL
		   FROM runtimes r
		  WHERE r.account_id = $1
		    AND r.id = $2
		    AND r.deleted_at IS NULL
		    AND r.desired_state <> 'deleted'
		 ON CONFLICT (id) DO UPDATE
		    SET account_id = EXCLUDED.account_id,
		        runtime_id = EXCLUDED.runtime_id,
		        public_key = EXCLUDED.public_key,
		        scopes = EXCLUDED.scopes,
		        expires_at = EXCLUDED.expires_at,
		        revoked_at = NULL,
		        updated_at = NOW()
		 RETURNING id, account_id, runtime_id, public_key, scopes, created_at, updated_at, expires_at, revoked_at, last_used_at`,
		accountID,
		runtimeID,
		capabilityID,
		publicKey,
		postgresInterval(runtimeCapabilityTTL),
	).Scan(
		&capability.ID,
		&capability.AccountID,
		&capability.RuntimeID,
		&capability.PublicKey,
		&capability.Scopes,
		&capability.CreatedAt,
		&capability.UpdatedAt,
		&capability.ExpiresAt,
		&capability.RevokedAt,
		&capability.LastUsedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RuntimeCapability{}, ErrRuntimeNotFound
		}
		return RuntimeCapability{}, err
	}
	return capability, nil
}

func (s *Store) RuntimeCapabilityPublicKey(ctx context.Context, runtimeID, capabilityID string) (string, string, error) {
	runtimeID = strings.TrimSpace(runtimeID)
	capabilityID = strings.TrimSpace(capabilityID)
	if !validUUIDs(runtimeID) || capabilityID == "" {
		return "", "", ErrRuntimeCapability
	}

	var accountID string
	var publicKey string
	err := s.db.QueryRowContext(ctx,
		`SELECT c.account_id, c.public_key
		   FROM runtime_capabilities c
		   JOIN runtimes r ON r.id = c.runtime_id
		  WHERE c.id = $1
		    AND c.runtime_id = $2
		    AND c.account_id = r.account_id
		    AND c.revoked_at IS NULL
		    AND c.expires_at > NOW()
		    AND r.deleted_at IS NULL
		    AND r.desired_state <> 'deleted'`,
		capabilityID,
		runtimeID,
	).Scan(&accountID, &publicKey)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", ErrRuntimeCapability
		}
		return "", "", err
	}
	return accountID, publicKey, nil
}

func (s *Store) TouchRuntimeCapability(ctx context.Context, capabilityID string) error {
	capabilityID = strings.TrimSpace(capabilityID)
	if capabilityID == "" {
		return ErrRuntimeCapability
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE runtime_capabilities
		    SET last_used_at = NOW(),
		        updated_at = NOW()
		  WHERE id = $1`,
		capabilityID,
	)
	return err
}

func (s *Store) RememberRuntimeCapabilityNonce(ctx context.Context, capabilityID, nonce string, expiresAt time.Time) error {
	capabilityID = strings.TrimSpace(capabilityID)
	nonce = strings.TrimSpace(nonce)
	if capabilityID == "" || nonce == "" {
		return ErrRuntimeCapabilityReplay
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM runtime_capability_nonces WHERE expires_at < NOW()`); err != nil {
		return err
	}

	result, err := tx.ExecContext(ctx,
		`INSERT INTO runtime_capability_nonces (capability_id, nonce, expires_at)
		 VALUES ($1, $2, $3)
		 ON CONFLICT DO NOTHING`,
		capabilityID,
		nonce,
		expiresAt.UTC(),
	)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return ErrRuntimeCapabilityReplay
	}

	return tx.Commit()
}

func (s *Store) ListActiveSessionCapabilities(ctx context.Context, accountID string) ([]ActiveRuntimeSessionSummary, []ActiveRuntimeCapabilitySummary, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return nil, nil, ErrDeviceNotFound
	}

	sessionRows, err := s.db.QueryContext(ctx,
		`SELECT s.id,
		        s.runtime_id,
		        r.name,
		        s.status,
		        s.created_at,
		        s.updated_at,
		        s.expires_at,
		        s.last_client_heartbeat_at,
		        s.capability_id,
		        c.expires_at,
		        c.last_used_at
		   FROM sessions s
		   JOIN runtimes r ON r.id = s.runtime_id
		   LEFT JOIN runtime_capabilities c ON c.id = s.capability_id
		  WHERE r.account_id = $1
		    AND r.deleted_at IS NULL
		    AND s.status IN ('pending', 'active')
		    AND s.expires_at > NOW()
		  ORDER BY s.updated_at DESC`,
		accountID,
	)
	if err != nil {
		return nil, nil, err
	}
	defer sessionRows.Close()

	var sessions []ActiveRuntimeSessionSummary
	for sessionRows.Next() {
		var session ActiveRuntimeSessionSummary
		var heartbeat sql.NullTime
		var capabilityID sql.NullString
		var capabilityExpiresAt sql.NullTime
		var capabilityLastUsedAt sql.NullTime
		if err := sessionRows.Scan(
			&session.SessionID,
			&session.RuntimeID,
			&session.RuntimeName,
			&session.Status,
			&session.CreatedAt,
			&session.UpdatedAt,
			&session.ExpiresAt,
			&heartbeat,
			&capabilityID,
			&capabilityExpiresAt,
			&capabilityLastUsedAt,
		); err != nil {
			return nil, nil, err
		}
		if heartbeat.Valid {
			session.LastClientHeartbeatAt = &heartbeat.Time
		}
		if capabilityID.Valid {
			session.CapabilityID = &capabilityID.String
		}
		if capabilityExpiresAt.Valid {
			session.CapabilityExpiresAt = &capabilityExpiresAt.Time
		}
		if capabilityLastUsedAt.Valid {
			session.CapabilityLastUsedAt = &capabilityLastUsedAt.Time
		}
		sessions = append(sessions, session)
	}
	if err := sessionRows.Err(); err != nil {
		return nil, nil, err
	}

	capabilityRows, err := s.db.QueryContext(ctx,
		`SELECT c.id,
		        c.runtime_id,
		        r.name,
		        c.scopes,
		        c.created_at,
		        c.updated_at,
		        c.expires_at,
		        c.last_used_at
		   FROM runtime_capabilities c
		   JOIN runtimes r ON r.id = c.runtime_id AND r.account_id = c.account_id
		  WHERE c.account_id = $1
		    AND c.revoked_at IS NULL
		    AND c.expires_at > NOW()
		    AND r.deleted_at IS NULL
		    AND r.desired_state <> 'deleted'
		  ORDER BY c.updated_at DESC`,
		accountID,
	)
	if err != nil {
		return nil, nil, err
	}
	defer capabilityRows.Close()

	var capabilities []ActiveRuntimeCapabilitySummary
	for capabilityRows.Next() {
		var capability ActiveRuntimeCapabilitySummary
		var lastUsedAt sql.NullTime
		if err := capabilityRows.Scan(
			&capability.ID,
			&capability.RuntimeID,
			&capability.RuntimeName,
			&capability.Scopes,
			&capability.CreatedAt,
			&capability.UpdatedAt,
			&capability.ExpiresAt,
			&lastUsedAt,
		); err != nil {
			return nil, nil, err
		}
		if lastUsedAt.Valid {
			capability.LastUsedAt = &lastUsedAt.Time
		}
		capabilities = append(capabilities, capability)
	}
	if err := capabilityRows.Err(); err != nil {
		return nil, nil, err
	}

	return sessions, capabilities, nil
}

func (s *Store) VerifyDeviceBlobKeyVerifier(ctx context.Context, accountID, deviceID, blobKeyVerifier string) error {
	_, err := s.VerifiedDeviceBlobKeyVerifier(ctx, accountID, deviceID, blobKeyVerifier)
	return err
}

func (s *Store) VerifiedDeviceBlobKeyVerifier(ctx context.Context, accountID, deviceID, blobKeyVerifier string) (string, error) {
	var storedVerifier sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT blob_key_verifier
		 FROM devices
		 WHERE account_id = $1 AND id = $2 AND revoked_at IS NULL`,
		accountID,
		deviceID,
	).Scan(&storedVerifier)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrDeviceNotFound
		}
		return "", err
	}
	if !storedVerifier.Valid || strings.TrimSpace(storedVerifier.String) == "" {
		return "", ErrIdentityNotFound
	}
	stored, err := normalizeBlobKeyVerifier(storedVerifier.String)
	if err != nil {
		return "", ErrIdentityAuthFailed
	}
	verifier, err := normalizeBlobKeyVerifier(blobKeyVerifier)
	if err != nil {
		return "", err
	}
	if subtle.ConstantTimeCompare([]byte(verifier), []byte(stored)) != 1 {
		return "", ErrIdentityAuthFailed
	}
	return stored, nil
}

func (s *Store) VerifiedAccountBlobKeyVerifier(ctx context.Context, accountID, blobKeyVerifier string) (string, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return "", ErrIdentityNotFound
	}
	verifier, err := normalizeBlobKeyVerifier(blobKeyVerifier)
	if err != nil {
		return "", err
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT blob_key_verifier
		   FROM devices
		  WHERE account_id = $1
		    AND revoked_at IS NULL
		    AND blob_key_verifier IS NOT NULL`,
		accountID,
	)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	foundVerifier := false
	for rows.Next() {
		var storedRaw string
		if err := rows.Scan(&storedRaw); err != nil {
			return "", err
		}
		stored, err := normalizeBlobKeyVerifier(storedRaw)
		if err != nil {
			continue
		}
		foundVerifier = true
		if subtle.ConstantTimeCompare([]byte(verifier), []byte(stored)) == 1 {
			return stored, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if !foundVerifier {
		return "", ErrIdentityNotFound
	}
	return "", ErrIdentityAuthFailed
}

func (s *Store) StartRuntime(ctx context.Context, accountID, runtimeID string) (Runtime, error) {
	return s.startRuntime(ctx, accountID, runtimeID, "", false)
}

// StartRuntimeOnHost starts the runtime on the host holding its keys. With
// freshIdentity its apps also get new device IDs on this start (the
// runtime's "Restart with New Persona"); an ordinary start keeps them.
func (s *Store) StartRuntimeOnHost(ctx context.Context, accountID, runtimeID, hostID string, freshIdentity bool) (Runtime, error) {
	return s.startRuntime(ctx, accountID, runtimeID, strings.TrimSpace(hostID), freshIdentity)
}

// CheckRuntimeStartEntitlement reports, without changing anything, whether a
// start of this runtime would be refused for entitlement, quota, trial time
// or balance, so no VM is prepared for it. A runtime that is already running
// or has cleanup pending is left to startRuntime, which stays authoritative.
func (s *Store) CheckRuntimeStartEntitlement(ctx context.Context, accountID, runtimeID string) error {
	// Not ReadOnly: the entitlement read takes its row lock. Nothing is
	// written, and the rollback releases it.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var desiredState string
	var cleanupPending bool
	if err := tx.QueryRowContext(ctx,
		`SELECT desired_state, cleanup_pending FROM runtimes
		 WHERE account_id = $1 AND id = $2 AND deleted_at IS NULL AND desired_state <> 'deleted'`,
		accountID, runtimeID,
	).Scan(&desiredState, &cleanupPending); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRuntimeNotFound
		}
		return err
	}
	if strings.EqualFold(strings.TrimSpace(desiredState), "running") || cleanupPending {
		return nil
	}
	return ensureRuntimeStartEntitlementTX(ctx, tx, s.pricing, accountID, runtimeID)
}

func (s *Store) startRuntime(ctx context.Context, accountID, runtimeID, requiredHostID string, freshIdentity bool) (Runtime, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Runtime{}, err
	}
	defer tx.Rollback()

	var current Runtime
	if err := tx.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT %s FROM runtimes
		 WHERE account_id = $1
		   AND id = $2
		   AND deleted_at IS NULL
		   AND desired_state <> 'deleted'
		 FOR UPDATE`, runtimeColumns),
		accountID,
		runtimeID,
	).Scan(scanRuntimeDest(&current)...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Runtime{}, ErrRuntimeNotFound
		}
		return Runtime{}, err
	}

	// The row lock serializes start/stop transitions for this runtime. Once the
	// desired state is running, a repeated request is an observation, not a new
	// billable start: preserve the persona, assignment, viewer, and sessions.
	if strings.EqualFold(strings.TrimSpace(current.DesiredState), "running") {
		if err := tx.Commit(); err != nil {
			return Runtime{}, err
		}
		return current, nil
	}
	if current.CleanupPending {
		return Runtime{}, ErrRuntimeCleanupPending
	}
	if err := ensureRuntimeStartEntitlementTX(ctx, tx, s.pricing, accountID, runtimeID); err != nil {
		return Runtime{}, err
	}

	var hostID string
	if requiredHostID != "" {
		hostID, err = requireReadyRuntimeHostTX(ctx, tx, requiredHostID, current)
		if err != nil {
			return Runtime{}, err
		}
	} else {
		hostID, err = pickReadyRuntimeHostTX(ctx, tx, valueOrEmpty(current.HostID), current)
		if err != nil {
			return Runtime{}, err
		}
	}

	var viewerPort sql.NullInt32
	if current.ViewerPort != nil {
		viewerPort = sql.NullInt32{Int32: int32(*current.ViewerPort), Valid: true}
	}
	if !viewerPort.Valid {
		allocatedViewerPort, err := allocateViewerPortTX(ctx, tx)
		if err != nil {
			return Runtime{}, err
		}
		viewerPort = sql.NullInt32{Int32: int32(allocatedViewerPort), Valid: true}
	}
	rotatePersona := true
	// A new start request must reset the idle clock before the node reports the
	// guest running. Otherwise an old session timestamp can make the idle reaper
	// stop a legitimately booting runtime before its new viewer session exists.
	var runtime Runtime
	if err := tx.QueryRowContext(ctx,
		fmt.Sprintf(`UPDATE runtimes
			 SET host_id = $3,
			     status = 'starting',
			     desired_state = 'running',
			     operation_generation = operation_generation + 1,
				     connection_status = 'connecting',
				     viewer_port = $4,
				     wipe_requested = FALSE,
				     last_error = NULL,
				     persona_version = CASE WHEN $5 THEN persona_version + 1 ELSE persona_version END,
				     identity_reset_persona_version = CASE WHEN $6 AND $5 THEN persona_version + 1 ELSE identity_reset_persona_version END,
				     active_persona_json = CASE WHEN $5 THEN NULL ELSE active_persona_json END,
				     container_name = CASE WHEN $5 THEN NULL ELSE container_name END,
				     adb_port = CASE WHEN $5 THEN NULL ELSE adb_port END,
				     started_at = NOW(),
				     deleted_at = NULL,
				     updated_at = NOW()
			 WHERE account_id = $1 AND id = $2 AND deleted_at IS NULL AND desired_state <> 'deleted'
			 RETURNING %s`, runtimeColumns),
		accountID,
		runtimeID,
		hostID,
		viewerPort,
		rotatePersona,
		freshIdentity,
	).Scan(scanRuntimeDest(&runtime)...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Runtime{}, ErrRuntimeNotFound
		}
		return Runtime{}, err
	}

	logMessage := fmt.Sprintf("Runtime start requested. persona_version=%d.", runtime.PersonaVersion)
	if freshIdentity {
		logMessage += " Apps get new device IDs."
	}
	if err := appendRuntimeLogTX(ctx, tx, runtime.ID, "user", "info", logMessage); err != nil {
		return Runtime{}, err
	}
	if err := appendRuntimeStartEventTX(ctx, tx, accountID, runtime.ID); err != nil {
		return Runtime{}, err
	}

	if err := tx.Commit(); err != nil {
		return Runtime{}, err
	}

	return runtime, nil
}

func (s *Store) StopRuntime(ctx context.Context, accountID, runtimeID string) (Runtime, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Runtime{}, err
	}
	defer tx.Rollback()

	var current Runtime
	if err := tx.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT %s FROM runtimes
		 WHERE account_id = $1
		   AND id = $2
		   AND deleted_at IS NULL
		   AND desired_state <> 'deleted'
		 FOR UPDATE`, runtimeColumns),
		accountID,
		runtimeID,
	).Scan(scanRuntimeDest(&current)...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Runtime{}, ErrRuntimeNotFound
		}
		return Runtime{}, err
	}
	if strings.EqualFold(strings.TrimSpace(current.DesiredState), "stopped") {
		if err := tx.Commit(); err != nil {
			return Runtime{}, err
		}
		return current, nil
	}

	var runtime Runtime
	if err := tx.QueryRowContext(ctx,
		fmt.Sprintf(`UPDATE runtimes
		 SET status = 'stopping',
		     desired_state = 'stopped',
		     operation_generation = operation_generation + 1,
		     connection_status = 'disconnecting',
		     started_at = NULL,
		     updated_at = NOW()
		 WHERE account_id = $1 AND id = $2 AND deleted_at IS NULL AND desired_state <> 'deleted'
		 RETURNING %s`, runtimeColumns),
		accountID,
		runtimeID,
	).Scan(scanRuntimeDest(&runtime)...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Runtime{}, ErrRuntimeNotFound
		}
		return Runtime{}, err
	}

	if err := closeRuntimeSessionsTX(ctx, tx, runtime.ID, "runtime stopped"); err != nil {
		return Runtime{}, err
	}
	if _, err := revokeRuntimeCapabilitiesForRuntimeTX(ctx, tx, runtime.ID); err != nil {
		return Runtime{}, err
	}

	if err := appendRuntimeLogTX(ctx, tx, runtime.ID, "user", "info", "Runtime stop requested."); err != nil {
		return Runtime{}, err
	}

	if err := tx.Commit(); err != nil {
		return Runtime{}, err
	}

	return runtime, nil
}

func (s *Store) WipeRuntime(ctx context.Context, accountID, runtimeID string) (Runtime, error) {
	return s.wipeRuntime(ctx, accountID, runtimeID, "")
}

func (s *Store) WipeRuntimeOnHost(ctx context.Context, accountID, runtimeID, hostID string) (Runtime, error) {
	return s.wipeRuntime(ctx, accountID, runtimeID, strings.TrimSpace(hostID))
}

func (s *Store) wipeRuntime(ctx context.Context, accountID, runtimeID, hostID string) (Runtime, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Runtime{}, err
	}
	defer tx.Rollback()

	var runtime Runtime
	if err := tx.QueryRowContext(ctx,
		fmt.Sprintf(`UPDATE runtimes
		 SET host_id = COALESCE(host_id, NULLIF($3, '')),
		     status = 'wiping',
		     desired_state = 'stopped',
		     operation_generation = CASE
		         WHEN wipe_requested OR status = 'wiping' THEN operation_generation
		         ELSE operation_generation + 1
		     END,
		     connection_status = 'offline',
		     started_at = NULL,
		     wipe_requested = TRUE,
		     last_error = NULL,
		     updated_at = NOW()
		 WHERE account_id = $1
			   AND id = $2
			   AND deleted_at IS NULL
			   AND desired_state <> 'deleted'
			   AND (
			       $3 = ''
			       OR host_id = $3
			       OR (
			           host_id IS NULL
			           AND (
			               blob_host_id = $3
			               OR (
			                   blob_host_id IS NULL
			                   AND (
			                       NULLIF(TRIM(COALESCE(blob_manifest_json, '')), '') IS NULL
			                       OR COALESCE(NULLIF(TRIM(blob_store_kind), ''), 'local-disk') <> 'local-disk'
			                   )
			               )
			           )
			       )
			   )
			 RETURNING %s`, runtimeColumns),
		accountID,
		runtimeID,
		hostID,
	).Scan(scanRuntimeDest(&runtime)...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Runtime{}, ErrRuntimeNotFound
		}
		return Runtime{}, err
	}

	if err := closeRuntimeSessionsTX(ctx, tx, runtime.ID, "runtime wiped"); err != nil {
		return Runtime{}, err
	}
	if _, err := revokeRuntimeCapabilitiesForRuntimeTX(ctx, tx, runtime.ID); err != nil {
		return Runtime{}, err
	}

	if err := appendRuntimeLogTX(ctx, tx, runtime.ID, "user", "warn", "Runtime wipe requested. User data will be removed."); err != nil {
		return Runtime{}, err
	}

	if err := tx.Commit(); err != nil {
		return Runtime{}, err
	}

	return runtime, nil
}

func (s *Store) ListRuntimeLogs(ctx context.Context, accountID, runtimeID string, limit int) ([]RuntimeLogEntry, error) {
	if limit <= 0 || limit > 100 {
		limit = 25
	}

	var exists int
	if err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM runtimes
		 WHERE account_id = $1 AND id = $2 AND deleted_at IS NULL AND desired_state <> 'deleted'`,
		accountID,
		runtimeID,
	).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrRuntimeNotFound
		}
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT id, runtime_id, source, level, message, created_at, repeat_count, last_seen_at
		 FROM runtime_logs
		 WHERE runtime_id = $1
		 ORDER BY created_at DESC
		 LIMIT $2`,
		runtimeID,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []RuntimeLogEntry
	for rows.Next() {
		var entry RuntimeLogEntry
		var lastSeenAt sql.NullTime
		if err := rows.Scan(
			&entry.ID,
			&entry.RuntimeID,
			&entry.Source,
			&entry.Level,
			&entry.Message,
			&entry.CreatedAt,
			&entry.RepeatCount,
			&lastSeenAt,
		); err != nil {
			return nil, err
		}
		if lastSeenAt.Valid {
			entry.LastSeenAt = &lastSeenAt.Time
		}
		items = append(items, entry)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}
	if items == nil {
		return []RuntimeLogEntry{}, nil
	}
	return items, nil
}

func (s *Store) AppendRuntimeLog(ctx context.Context, runtimeID, source, level, message string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := appendRuntimeLogTX(ctx, tx, runtimeID, source, level, message); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM runtime_logs
		  WHERE id IN (
		      SELECT id
		        FROM runtime_logs
		       WHERE runtime_id = $1
		       ORDER BY created_at DESC, id DESC
		       OFFSET $2
		  )`,
		runtimeID,
		runtimeLogRetentionRows,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) PruneRuntimeLogs(ctx context.Context, retention time.Duration) (int64, error) {
	if retention <= 0 {
		return 0, nil
	}
	result, err := s.db.ExecContext(
		ctx,
		`DELETE FROM runtime_logs WHERE COALESCE(last_seen_at, created_at) < $1`,
		time.Now().UTC().Add(-retention),
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) AppendSecurityEvent(ctx context.Context, event SecurityEventInput) error {
	return s.AppendSecurityEventLimited(ctx, event, 0, 0)
}

func (s *Store) AppendSecurityEventLimited(ctx context.Context, event SecurityEventInput, maxPerMinute int, retention time.Duration) error {
	tagsJSON, err := json.Marshal(event.Tags)
	if err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if retention > 0 {
		cutoff := time.Now().UTC().Add(-retention)
		if _, err := tx.ExecContext(ctx, `DELETE FROM security_events WHERE created_at < $1`, cutoff); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM security_event_ingest_limits WHERE bucket_start < $1`, cutoff); err != nil {
			return err
		}
	}

	nodeID := strings.TrimSpace(event.NodeID)
	if maxPerMinute > 0 {
		bucketStart := time.Now().UTC().Truncate(time.Minute)
		var count int
		err := tx.QueryRowContext(ctx,
			`INSERT INTO security_event_ingest_limits (node_id, bucket_start, event_count)
			 VALUES ($1, $2, 1)
			 ON CONFLICT (node_id, bucket_start) DO UPDATE
			 SET event_count = security_event_ingest_limits.event_count + 1
			 WHERE security_event_ingest_limits.event_count < $3
			 RETURNING event_count`,
			nodeID,
			bucketStart,
			maxPerMinute,
		).Scan(&count)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSecurityEventRateLimit
		}
		if err != nil {
			return err
		}
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO security_events (node_id, source, rule, priority, output, tags_json, event_json, event_time)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		nodeID,
		defaultString(event.Source, "falco"),
		defaultString(event.Rule, "security event"),
		defaultString(event.Priority, "notice"),
		strings.TrimSpace(event.Output),
		string(tagsJSON),
		defaultString(event.EventJSON, "{}"),
		event.EventTime,
	); err != nil {
		return err
	}

	return tx.Commit()
}

func (s *Store) ListHosts(ctx context.Context) ([]Host, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, advertise_addr, relay_port, docker_socket, binder,
		        audio_streaming, file_import, camera_passthrough, camera_slots, public_key,
		        blob_store_kind, storage_preflight_kind, storage_preflight_status,
		        storage_preflight_json, storage_preflight_at, storage_wallet_address,
		        public_addr, tls_spki_sha256, region,
		        created_at, updated_at, last_heartbeat_at
		 FROM hosts ORDER BY last_heartbeat_at DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var hosts []Host
	for rows.Next() {
		var host Host
		if err := rows.Scan(
			&host.ID,
			&host.Name,
			&host.AdvertiseAddr,
			&host.RelayPort,
			&host.DockerSocket,
			&host.Binder,
			&host.AudioStreaming,
			&host.FileImport,
			&host.CameraPassthrough,
			&host.CameraSlots,
			&host.PublicKey,
			&host.BlobStoreKind,
			&host.StoragePreflightKind,
			&host.StoragePreflightStatus,
			&host.StoragePreflightJSON,
			&host.StoragePreflightAt,
			&host.StorageWalletAddress,
			&host.PublicAddr,
			&host.TLSSPKISHA256,
			&host.Region,
			&host.CreatedAt,
			&host.UpdatedAt,
			&host.LastHeartbeatAt,
		); err != nil {
			return nil, err
		}
		hosts = append(hosts, host)
	}

	return hosts, rows.Err()
}

func (s *Store) NodeReadiness(ctx context.Context) (NodeReadiness, error) {
	var result NodeReadiness
	err := s.db.QueryRowContext(ctx,
		`SELECT
		    COUNT(*) AS observed_nodes,
		    COUNT(*) FILTER (WHERE EXISTS (
		        SELECT 1
		          FROM approved_nodes n
		          JOIN node_operators o ON o.id = n.operator_id AND o.status = 'approved'
		          JOIN approved_node_keys k ON k.node_id = n.node_id AND k.public_key = h.public_key
		         WHERE n.node_id = h.id
		           AND n.status = 'approved'
		           AND (
		               (k.state = 'active' AND k.key_version = n.active_key_version)
		               OR (k.state = 'overlap' AND k.valid_until > NOW())
		           )
		    )) AS approved_nodes,
		    COUNT(*) FILTER (WHERE
		        h.docker_socket = TRUE
		        AND h.binder = TRUE
		        AND h.last_heartbeat_at >= NOW() - INTERVAL '2 minutes'
		        AND EXISTS (
		            SELECT 1
		              FROM approved_nodes n
		              JOIN node_operators o ON o.id = n.operator_id AND o.status = 'approved'
		              JOIN approved_node_keys k ON k.node_id = n.node_id AND k.public_key = h.public_key
		             WHERE n.node_id = h.id
		               AND n.status = 'approved'
		               AND (
		                   (k.state = 'active' AND k.key_version = n.active_key_version)
		                   OR (k.state = 'overlap' AND k.valid_until > NOW())
		               )
		        )
		    ) AS ready_nodes,
		    COUNT(*) FILTER (WHERE h.last_heartbeat_at < NOW() - INTERVAL '2 minutes') AS stale_nodes
		 FROM hosts h`,
	).Scan(&result.ObservedNodes, &result.ApprovedNodes, &result.ReadyNodes, &result.StaleNodes)
	if err != nil {
		return NodeReadiness{}, err
	}
	result.Ready = result.ReadyNodes > 0
	return result, nil
}

func (s *Store) GetHost(ctx context.Context, hostID string) (Host, error) {
	var host Host
	err := s.db.QueryRowContext(ctx,
		`SELECT id, name, advertise_addr, relay_port, docker_socket, binder,
		        audio_streaming, file_import, camera_passthrough, camera_slots, public_key,
		        blob_store_kind, storage_preflight_kind, storage_preflight_status,
		        storage_preflight_json, storage_preflight_at, storage_wallet_address,
		        public_addr, tls_spki_sha256, region,
		        created_at, updated_at, last_heartbeat_at
		 FROM hosts WHERE id = $1`,
		hostID,
	).Scan(
		&host.ID,
		&host.Name,
		&host.AdvertiseAddr,
		&host.RelayPort,
		&host.DockerSocket,
		&host.Binder,
		&host.AudioStreaming,
		&host.FileImport,
		&host.CameraPassthrough,
		&host.CameraSlots,
		&host.PublicKey,
		&host.BlobStoreKind,
		&host.StoragePreflightKind,
		&host.StoragePreflightStatus,
		&host.StoragePreflightJSON,
		&host.StoragePreflightAt,
		&host.StorageWalletAddress,
		&host.PublicAddr,
		&host.TLSSPKISHA256,
		&host.Region,
		&host.CreatedAt,
		&host.UpdatedAt,
		&host.LastHeartbeatAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Host{}, ErrHostNotFound
	}
	return host, err
}

func (s *Store) HostPublicKey(ctx context.Context, hostID string) (string, error) {
	hostID = strings.TrimSpace(hostID)
	if hostID == "" {
		return "", ErrHostNotFound
	}

	var publicKey string
	err := s.db.QueryRowContext(ctx,
		`SELECT public_key FROM hosts WHERE id = $1`,
		hostID,
	).Scan(&publicKey)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrHostNotFound
		}
		return "", err
	}
	return strings.TrimSpace(publicKey), nil
}

// ApproveOperator explicitly approves a new operator or reactivates a revoked
// one. Reactivation preserves node/key history; the operator-status joins used
// by authorization make those nodes usable again only after this audited act.
func (s *Store) ApproveOperator(ctx context.Context, input ApproveOperatorInput) (NodeOperator, error) {
	operatorID, err := normalizeRegistryID(input.OperatorID, "operator id")
	if err != nil {
		return NodeOperator{}, err
	}
	name := boundedRegistryText(input.Name, 256)
	if name == "" {
		name = operatorID
	}
	actor := boundedRegistryText(input.Actor, 256)
	if actor == "" {
		return NodeOperator{}, errors.New("operator approval actor is required")
	}
	reason := boundedRegistryText(input.Reason, 1024)
	if reason == "" {
		return NodeOperator{}, errors.New("operator approval reason is required")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return NodeOperator{}, err
	}
	defer tx.Rollback()

	insertResult, err := tx.ExecContext(ctx,
		`INSERT INTO node_operators (id, name)
		 VALUES ($1, $2)
		 ON CONFLICT (id) DO NOTHING`,
		operatorID,
		name,
	)
	if err != nil {
		return NodeOperator{}, err
	}
	inserted, err := insertResult.RowsAffected()
	if err != nil {
		return NodeOperator{}, err
	}
	var status string
	if err := tx.QueryRowContext(ctx,
		`SELECT status FROM node_operators WHERE id = $1 FOR UPDATE`,
		operatorID,
	).Scan(&status); err != nil {
		return NodeOperator{}, err
	}

	action := "approve"
	now := time.Now().UTC()
	if inserted == 0 && status == "revoked" {
		action = "reactivate"
		if _, err := tx.ExecContext(ctx,
			`UPDATE node_operators
			 SET name = $2, status = 'approved', approved_at = $3,
			     revoked_at = NULL, updated_at = $3
			 WHERE id = $1`,
			operatorID,
			name,
			now,
		); err != nil {
			return NodeOperator{}, err
		}
	} else {
		if status != "approved" {
			return NodeOperator{}, fmt.Errorf("unsupported node operator status %q", status)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE node_operators SET name = $2, updated_at = $3 WHERE id = $1`,
			operatorID,
			name,
			now,
		); err != nil {
			return NodeOperator{}, err
		}
	}
	if err := appendOperatorRegistryAuditTX(ctx, tx, operatorID, action, actor, reason); err != nil {
		return NodeOperator{}, err
	}
	if err := tx.Commit(); err != nil {
		return NodeOperator{}, err
	}
	return s.NodeOperator(ctx, operatorID)
}

// RevokeOperator immediately removes every node owned by an operator from all
// authorization/readiness queries without destroying node or key history.
func (s *Store) RevokeOperator(ctx context.Context, input RevokeOperatorInput) (NodeOperator, error) {
	operatorID, err := normalizeRegistryID(input.OperatorID, "operator id")
	if err != nil {
		return NodeOperator{}, err
	}
	actor := boundedRegistryText(input.Actor, 256)
	if actor == "" {
		return NodeOperator{}, errors.New("operator revocation actor is required")
	}
	reason := boundedRegistryText(input.Reason, 1024)
	if reason == "" {
		return NodeOperator{}, errors.New("operator revocation reason is required")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return NodeOperator{}, err
	}
	defer tx.Rollback()

	var status string
	if err := tx.QueryRowContext(ctx,
		`SELECT status FROM node_operators WHERE id = $1 FOR UPDATE`,
		operatorID,
	).Scan(&status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return NodeOperator{}, ErrNodeOperatorNotFound
		}
		return NodeOperator{}, err
	}
	if status == "revoked" {
		if err := tx.Commit(); err != nil {
			return NodeOperator{}, err
		}
		return s.NodeOperator(ctx, operatorID)
	}
	if status != "approved" {
		return NodeOperator{}, fmt.Errorf("unsupported node operator status %q", status)
	}

	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx,
		`UPDATE node_operators
		 SET status = 'revoked', revoked_at = $2, updated_at = $2
		 WHERE id = $1`,
		operatorID,
		now,
	); err != nil {
		return NodeOperator{}, err
	}
	if err := appendOperatorRegistryAuditTX(ctx, tx, operatorID, "revoke", actor, reason); err != nil {
		return NodeOperator{}, err
	}
	if err := tx.Commit(); err != nil {
		return NodeOperator{}, err
	}
	return s.NodeOperator(ctx, operatorID)
}

func (s *Store) NodeOperator(ctx context.Context, operatorID string) (NodeOperator, error) {
	operatorID, err := normalizeRegistryID(operatorID, "operator id")
	if err != nil {
		return NodeOperator{}, ErrNodeOperatorNotFound
	}
	var operator NodeOperator
	err = s.db.QueryRowContext(ctx,
		`SELECT id, name, status, approved_at, revoked_at, created_at, updated_at
		 FROM node_operators WHERE id = $1`,
		operatorID,
	).Scan(
		&operator.ID,
		&operator.Name,
		&operator.Status,
		&operator.ApprovedAt,
		&operator.RevokedAt,
		&operator.CreatedAt,
		&operator.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return NodeOperator{}, ErrNodeOperatorNotFound
		}
		return NodeOperator{}, err
	}
	return operator, nil
}

// ApproveNode adds a node to the explicit trust registry. Heartbeat-observed
// host rows are deliberately not consulted or copied here: approval requires
// an operator action with independently supplied public-key material. An
// existing operator's display metadata is changed only through ApproveOperator.
func (s *Store) ApproveNode(ctx context.Context, input ApproveNodeInput) (ApprovedNode, error) {
	nodeID, err := normalizeRegistryID(input.NodeID, "node id")
	if err != nil {
		return ApprovedNode{}, err
	}
	operatorID, err := normalizeRegistryID(input.OperatorID, "operator id")
	if err != nil {
		return ApprovedNode{}, err
	}
	operatorName := boundedRegistryText(input.OperatorName, 256)
	if operatorName == "" {
		operatorName = operatorID
	}
	actor := boundedRegistryText(input.Actor, 256)
	if actor == "" {
		return ApprovedNode{}, errors.New("approval actor is required")
	}
	reason := boundedRegistryText(input.Reason, 1024)
	publicKey, fingerprint, err := nodeauth.NormalizePublicKey(input.PublicKey)
	if err != nil {
		return ApprovedNode{}, fmt.Errorf("normalize node public key: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ApprovedNode{}, err
	}
	defer tx.Rollback()

	operatorInsertResult, err := tx.ExecContext(ctx,
		`INSERT INTO node_operators (id, name)
		 VALUES ($1, $2)
		 ON CONFLICT (id) DO NOTHING`,
		operatorID,
		operatorName,
	)
	if err != nil {
		return ApprovedNode{}, err
	}
	operatorInserted, err := operatorInsertResult.RowsAffected()
	if err != nil {
		return ApprovedNode{}, err
	}
	var operatorStatus string
	if err := tx.QueryRowContext(ctx,
		`SELECT status FROM node_operators WHERE id = $1 FOR UPDATE`,
		operatorID,
	).Scan(&operatorStatus); err != nil {
		return ApprovedNode{}, err
	}
	if operatorStatus != "approved" {
		return ApprovedNode{}, ErrNodeOperatorRevoked
	}
	if operatorInserted == 1 {
		if err := appendOperatorRegistryAuditTX(
			ctx,
			tx,
			operatorID,
			"approve",
			actor,
			reason,
		); err != nil {
			return ApprovedNode{}, err
		}
	}

	var existingOperatorID, status string
	var activeKeyVersion int64
	err = tx.QueryRowContext(ctx,
		`SELECT operator_id, status, active_key_version
		 FROM approved_nodes WHERE node_id = $1 FOR UPDATE`,
		nodeID,
	).Scan(&existingOperatorID, &status, &activeKeyVersion)
	if err == nil {
		if status != "approved" {
			return ApprovedNode{}, ErrApprovedNodeRevoked
		}
		var activeFingerprint string
		if err := tx.QueryRowContext(ctx,
			`SELECT fingerprint_sha256
			 FROM approved_node_keys
			 WHERE node_id = $1 AND key_version = $2 AND state = 'active'`,
			nodeID,
			activeKeyVersion,
		).Scan(&activeFingerprint); err != nil {
			return ApprovedNode{}, err
		}
		if existingOperatorID != operatorID || activeFingerprint != fingerprint {
			return ApprovedNode{}, ErrApprovedNodeExists
		}
		if err := tx.Commit(); err != nil {
			return ApprovedNode{}, err
		}
		return s.ApprovedNode(ctx, nodeID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ApprovedNode{}, err
	}

	const firstKeyVersion int64 = 1
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO approved_nodes (node_id, operator_id, active_key_version)
		 VALUES ($1, $2, $3)`,
		nodeID,
		operatorID,
		firstKeyVersion,
	); err != nil {
		return ApprovedNode{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO approved_node_keys (
		     node_id, key_version, public_key, fingerprint_sha256, state
		 ) VALUES ($1, $2, $3, $4, 'active')`,
		nodeID,
		firstKeyVersion,
		publicKey,
		fingerprint,
	); err != nil {
		return ApprovedNode{}, err
	}
	if err := appendNodeRegistryAuditTX(
		ctx,
		tx,
		nodeID,
		operatorID,
		"approve",
		actor,
		reason,
		firstKeyVersion,
		fingerprint,
	); err != nil {
		return ApprovedNode{}, err
	}
	if err := tx.Commit(); err != nil {
		return ApprovedNode{}, err
	}
	return s.ApprovedNode(ctx, nodeID)
}

// EnrollDevelopmentNode preserves the old one-step local-development
// experience while keeping the resulting trust record separate from hosts.
// Production callers must never invoke this method.
func (s *Store) EnrollDevelopmentNode(ctx context.Context, nodeID, publicKey string) (ApprovedNode, error) {
	return s.ApproveNode(ctx, ApproveNodeInput{
		NodeID:       nodeID,
		OperatorID:   "development",
		OperatorName: "Development auto-enrollment",
		PublicKey:    publicKey,
		Actor:        "development-auto-enrollment",
		Reason:       "development-only heartbeat enrollment",
	})
}

func (s *Store) RotateNodeKey(ctx context.Context, input RotateNodeKeyInput) (ApprovedNode, error) {
	nodeID, err := normalizeRegistryID(input.NodeID, "node id")
	if err != nil {
		return ApprovedNode{}, err
	}
	if input.Overlap < 0 || input.Overlap > MaxNodeKeyRotationOverlap {
		return ApprovedNode{}, ErrNodeKeyRotationOverlap
	}
	actor := boundedRegistryText(input.Actor, 256)
	if actor == "" {
		return ApprovedNode{}, errors.New("rotation actor is required")
	}
	reason := boundedRegistryText(input.Reason, 1024)
	publicKey, fingerprint, err := nodeauth.NormalizePublicKey(input.PublicKey)
	if err != nil {
		return ApprovedNode{}, fmt.Errorf("normalize node public key: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ApprovedNode{}, err
	}
	defer tx.Rollback()

	var operatorID, nodeStatus, operatorStatus string
	var activeKeyVersion int64
	if err := tx.QueryRowContext(ctx,
		`SELECT n.operator_id, n.status, n.active_key_version, o.status
		 FROM approved_nodes n
		 JOIN node_operators o ON o.id = n.operator_id
		 WHERE n.node_id = $1
		 FOR UPDATE OF n, o`,
		nodeID,
	).Scan(&operatorID, &nodeStatus, &activeKeyVersion, &operatorStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ApprovedNode{}, ErrApprovedNodeNotFound
		}
		return ApprovedNode{}, err
	}
	if nodeStatus != "approved" {
		return ApprovedNode{}, ErrApprovedNodeRevoked
	}
	if operatorStatus != "approved" {
		return ApprovedNode{}, ErrNodeOperatorRevoked
	}
	var activeFingerprint string
	if err := tx.QueryRowContext(ctx,
		`SELECT fingerprint_sha256
		 FROM approved_node_keys
		 WHERE node_id = $1 AND key_version = $2 AND state = 'active'
		 FOR UPDATE`,
		nodeID,
		activeKeyVersion,
	).Scan(&activeFingerprint); err != nil {
		return ApprovedNode{}, err
	}
	if activeFingerprint == fingerprint {
		return ApprovedNode{}, ErrNodeKeyAlreadyActive
	}

	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx,
		`UPDATE approved_node_keys
		 SET state = 'retired',
		     valid_until = COALESCE(valid_until, $2),
		     retired_at = COALESCE(retired_at, $2)
		 WHERE node_id = $1 AND state = 'overlap'`,
		nodeID,
		now,
	); err != nil {
		return ApprovedNode{}, err
	}
	if input.Overlap > 0 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE approved_node_keys
			 SET state = 'overlap', valid_until = $3
			 WHERE node_id = $1 AND key_version = $2 AND state = 'active'`,
			nodeID,
			activeKeyVersion,
			now.Add(input.Overlap),
		); err != nil {
			return ApprovedNode{}, err
		}
	} else {
		if _, err := tx.ExecContext(ctx,
			`UPDATE approved_node_keys
			 SET state = 'retired', valid_until = $3, retired_at = $3
			 WHERE node_id = $1 AND key_version = $2 AND state = 'active'`,
			nodeID,
			activeKeyVersion,
			now,
		); err != nil {
			return ApprovedNode{}, err
		}
	}

	newKeyVersion := activeKeyVersion + 1
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO approved_node_keys (
		     node_id, key_version, public_key, fingerprint_sha256, state, valid_from
		 ) VALUES ($1, $2, $3, $4, 'active', $5)`,
		nodeID,
		newKeyVersion,
		publicKey,
		fingerprint,
		now,
	); err != nil {
		return ApprovedNode{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE approved_nodes
		 SET active_key_version = $2, updated_at = $3
		 WHERE node_id = $1`,
		nodeID,
		newKeyVersion,
		now,
	); err != nil {
		return ApprovedNode{}, err
	}
	if err := appendNodeRegistryAuditTX(
		ctx,
		tx,
		nodeID,
		operatorID,
		"rotate",
		actor,
		reason,
		newKeyVersion,
		fingerprint,
	); err != nil {
		return ApprovedNode{}, err
	}
	if err := tx.Commit(); err != nil {
		return ApprovedNode{}, err
	}
	return s.ApprovedNode(ctx, nodeID)
}

func (s *Store) RevokeNode(ctx context.Context, input RevokeNodeInput) (ApprovedNode, error) {
	nodeID, err := normalizeRegistryID(input.NodeID, "node id")
	if err != nil {
		return ApprovedNode{}, err
	}
	actor := boundedRegistryText(input.Actor, 256)
	if actor == "" {
		return ApprovedNode{}, errors.New("revocation actor is required")
	}
	reason := boundedRegistryText(input.Reason, 1024)
	if reason == "" {
		return ApprovedNode{}, errors.New("revocation reason is required")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ApprovedNode{}, err
	}
	defer tx.Rollback()

	var operatorID, status string
	var activeKeyVersion int64
	if err := tx.QueryRowContext(ctx,
		`SELECT operator_id, status, active_key_version
		 FROM approved_nodes WHERE node_id = $1 FOR UPDATE`,
		nodeID,
	).Scan(&operatorID, &status, &activeKeyVersion); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ApprovedNode{}, ErrApprovedNodeNotFound
		}
		return ApprovedNode{}, err
	}
	if status == "revoked" {
		if err := tx.Commit(); err != nil {
			return ApprovedNode{}, err
		}
		return s.ApprovedNode(ctx, nodeID)
	}

	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx,
		`UPDATE approved_nodes
		 SET status = 'revoked', revoked_at = $2, updated_at = $2
		 WHERE node_id = $1`,
		nodeID,
		now,
	); err != nil {
		return ApprovedNode{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE approved_node_keys
		 SET state = 'revoked',
		     valid_until = COALESCE(valid_until, $2),
		     retired_at = COALESCE(retired_at, $2)
		 WHERE node_id = $1 AND state IN ('active', 'overlap')`,
		nodeID,
		now,
	); err != nil {
		return ApprovedNode{}, err
	}
	if err := appendNodeRegistryAuditTX(
		ctx,
		tx,
		nodeID,
		operatorID,
		"revoke",
		actor,
		reason,
		activeKeyVersion,
		"",
	); err != nil {
		return ApprovedNode{}, err
	}
	if err := tx.Commit(); err != nil {
		return ApprovedNode{}, err
	}
	return s.ApprovedNode(ctx, nodeID)
}

// AuthorizedNodeKeys returns only keys that may currently authenticate. At
// most one active key and one unexpired overlap key can be returned.
func (s *Store) AuthorizedNodeKeys(ctx context.Context, nodeID string) ([]ApprovedNodeKey, error) {
	nodeID, err := normalizeRegistryID(nodeID, "node id")
	if err != nil {
		return nil, ErrApprovedNodeNotFound
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT k.node_id, k.key_version, k.public_key, k.fingerprint_sha256,
		        k.state, k.valid_from, k.valid_until, k.retired_at, k.created_at
		 FROM approved_nodes n
		 JOIN node_operators o ON o.id = n.operator_id
		 JOIN approved_node_keys k ON k.node_id = n.node_id
		 WHERE n.node_id = $1
		   AND n.status = 'approved'
		   AND o.status = 'approved'
		   AND (
		       (k.state = 'active' AND k.key_version = n.active_key_version)
		       OR (k.state = 'overlap' AND k.valid_until > NOW())
		   )
		 ORDER BY k.key_version DESC`,
		nodeID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys, err := scanApprovedNodeKeys(rows)
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, ErrApprovedNodeNotFound
	}
	return keys, nil
}

func (s *Store) ApprovedNode(ctx context.Context, nodeID string) (ApprovedNode, error) {
	nodeID, err := normalizeRegistryID(nodeID, "node id")
	if err != nil {
		return ApprovedNode{}, ErrApprovedNodeNotFound
	}
	node, err := scanApprovedNodeBase(s.db.QueryRowContext(ctx,
		`SELECT n.node_id, n.operator_id, o.name, o.status, n.status,
		        n.active_key_version, n.approved_at, n.revoked_at,
		        n.created_at, n.updated_at
		 FROM approved_nodes n
		 JOIN node_operators o ON o.id = n.operator_id
		 WHERE n.node_id = $1`,
		nodeID,
	))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ApprovedNode{}, ErrApprovedNodeNotFound
		}
		return ApprovedNode{}, err
	}
	keys, err := s.listNodeKeys(ctx, nodeID)
	if err != nil {
		return ApprovedNode{}, err
	}
	node.Keys = keys
	return node, nil
}

func (s *Store) ListApprovedNodes(ctx context.Context) ([]ApprovedNode, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT n.node_id, n.operator_id, o.name, o.status, n.status,
		        n.active_key_version, n.approved_at, n.revoked_at,
		        n.created_at, n.updated_at
		 FROM approved_nodes n
		 JOIN node_operators o ON o.id = n.operator_id
		 ORDER BY n.node_id`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var nodes []ApprovedNode
	for rows.Next() {
		node, err := scanApprovedNodeBase(rows)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, node)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for index := range nodes {
		keys, err := s.listNodeKeys(ctx, nodes[index].NodeID)
		if err != nil {
			return nil, err
		}
		nodes[index].Keys = keys
	}
	return nodes, nil
}

func (s *Store) listNodeKeys(ctx context.Context, nodeID string) ([]ApprovedNodeKey, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT node_id, key_version, public_key, fingerprint_sha256,
		        state, valid_from, valid_until, retired_at, created_at
		 FROM approved_node_keys
		 WHERE node_id = $1
		 ORDER BY key_version DESC`,
		nodeID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanApprovedNodeKeys(rows)
}

type approvedNodeKeyRows interface {
	Next() bool
	Scan(...any) error
	Err() error
}

func scanApprovedNodeKeys(rows approvedNodeKeyRows) ([]ApprovedNodeKey, error) {
	var keys []ApprovedNodeKey
	for rows.Next() {
		var key ApprovedNodeKey
		if err := rows.Scan(
			&key.NodeID,
			&key.KeyVersion,
			&key.PublicKey,
			&key.FingerprintSHA256,
			&key.State,
			&key.ValidFrom,
			&key.ValidUntil,
			&key.RetiredAt,
			&key.CreatedAt,
		); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

type approvedNodeScanner interface {
	Scan(...any) error
}

func scanApprovedNodeBase(scanner approvedNodeScanner) (ApprovedNode, error) {
	var node ApprovedNode
	err := scanner.Scan(
		&node.NodeID,
		&node.OperatorID,
		&node.OperatorName,
		&node.OperatorStatus,
		&node.Status,
		&node.ActiveKeyVersion,
		&node.ApprovedAt,
		&node.RevokedAt,
		&node.CreatedAt,
		&node.UpdatedAt,
	)
	return node, err
}

func appendNodeRegistryAuditTX(
	ctx context.Context,
	tx *sql.Tx,
	nodeID string,
	operatorID string,
	action string,
	actor string,
	reason string,
	keyVersion int64,
	fingerprint string,
) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO node_registry_audit (
		     node_id, operator_id, action, actor, reason, key_version, fingerprint_sha256
		 ) VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''))`,
		nodeID,
		operatorID,
		action,
		actor,
		reason,
		keyVersion,
		fingerprint,
	)
	return err
}

func appendOperatorRegistryAuditTX(
	ctx context.Context,
	tx *sql.Tx,
	operatorID string,
	action string,
	actor string,
	reason string,
) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO operator_registry_audit (
		     operator_id, action, actor, reason
		 ) VALUES ($1, $2, $3, $4)`,
		operatorID,
		action,
		actor,
		reason,
	)
	return err
}

func normalizeRegistryID(value, label string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 128 {
		return "", fmt.Errorf("%s must contain 1..128 characters", label)
	}
	for index, char := range value {
		allowed := (char >= 'a' && char <= 'z') ||
			(char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') ||
			(index > 0 && (char == '.' || char == '_' || char == ':' || char == '-'))
		if !allowed {
			return "", fmt.Errorf("%s contains an unsupported character", label)
		}
	}
	return value, nil
}

func boundedRegistryText(value string, maxRunes int) string {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) > maxRunes {
		value = string(runes[:maxRunes])
	}
	return value
}

func (s *Store) RuntimeBlobKeyTarget(ctx context.Context, accountID, runtimeID, operation string) (Runtime, Host, error) {
	accountID = strings.TrimSpace(accountID)
	runtimeID = strings.TrimSpace(runtimeID)
	operation = strings.ToLower(strings.TrimSpace(operation))
	if accountID == "" || runtimeID == "" {
		return Runtime{}, Host{}, ErrRuntimeNotFound
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Runtime{}, Host{}, err
	}
	defer tx.Rollback()

	var runtime Runtime
	if err := tx.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT %s FROM runtimes
		 WHERE account_id = $1 AND id = $2 AND deleted_at IS NULL AND desired_state <> 'deleted'`, runtimeColumns),
		accountID,
		runtimeID,
	).Scan(scanRuntimeDest(&runtime)...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Runtime{}, Host{}, ErrRuntimeNotFound
		}
		return Runtime{}, Host{}, err
	}

	var hostID string
	switch operation {
	case "start":
		hostID, err = runtimeStartHostTX(ctx, tx, runtime)
	case "stop":
		// A duplicate stop can race with the node finishing its snapshot and
		// clearing host_id. Use the snapshot owner (or another ready host when
		// there is no node-local blob) so the request remains a controlled,
		// authenticated idempotent mutation instead of failing with a 500.
		hostID, err = runtimeCleanupHostTX(ctx, tx, runtime)
	case "wipe":
		hostID, err = runtimeCleanupHostTX(ctx, tx, runtime)
	case "delete":
		hostID, err = runtimeCleanupHostTX(ctx, tx, runtime)
	case "session":
		if runtime.Status != "running" || runtime.DesiredState != "running" || runtime.ConnectionStatus != "online" {
			return Runtime{}, Host{}, ErrRuntimeNotReady
		}
		hostID = valueOrEmpty(runtime.HostID)
		if hostID == "" {
			return Runtime{}, Host{}, ErrRuntimeNotReady
		}
	default:
		return Runtime{}, Host{}, ErrRuntimeNotReady
	}
	if err != nil {
		return Runtime{}, Host{}, err
	}

	host, err := getBlobKeyHostTX(ctx, tx, hostID)
	if err != nil {
		return Runtime{}, Host{}, err
	}
	if strings.TrimSpace(host.PublicKey) == "" {
		return Runtime{}, Host{}, ErrHostNotFound
	}
	if err := tx.Commit(); err != nil {
		return Runtime{}, Host{}, err
	}
	return runtime, host, nil
}

func (s *Store) PutRuntimeBlobKeyLease(ctx context.Context, handoff RuntimeBlobKeyHandoff) error {
	handoff.AccountID = strings.TrimSpace(handoff.AccountID)
	handoff.RuntimeID = strings.TrimSpace(handoff.RuntimeID)
	handoff.HostID = strings.TrimSpace(handoff.HostID)
	handoff.Operation = strings.TrimSpace(handoff.Operation)
	handoff.LeaseID = strings.TrimSpace(handoff.LeaseID)
	if handoff.AccountID == "" || handoff.RuntimeID == "" || handoff.HostID == "" ||
		handoff.Operation == "" || handoff.LeaseID == "" || !handoff.ExpiresAt.After(time.Now().UTC()) {
		return ErrRuntimeBlobKeyHandoff
	}
	result, err := s.db.ExecContext(ctx,
		`INSERT INTO runtime_blob_key_handoffs (
		     runtime_id, account_id, host_id, operation, lease_id, envelope_json,
		     blob_key_verifier, expires_at, activated_at, updated_at
		 )
		 SELECT r.id, r.account_id, $3, $4, $5, NULL, NULL, $6, NULL, NOW()
		   FROM runtimes r
		  WHERE r.id = $2
		    AND r.account_id = $1
		    AND r.deleted_at IS NULL
		    AND r.desired_state <> 'deleted'
		 ON CONFLICT (runtime_id) DO UPDATE
		 SET account_id = EXCLUDED.account_id,
		     host_id = EXCLUDED.host_id,
		     operation = EXCLUDED.operation,
		     lease_id = EXCLUDED.lease_id,
		     envelope_json = NULL,
		     blob_key_verifier = NULL,
		     expires_at = EXCLUDED.expires_at,
		     activated_at = NULL,
		     updated_at = NOW()`,
		handoff.AccountID,
		handoff.RuntimeID,
		handoff.HostID,
		handoff.Operation,
		handoff.LeaseID,
		handoff.ExpiresAt,
	)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return ErrRuntimeBlobKeyHandoff
	}
	return nil
}

func (s *Store) ActivateRuntimeBlobKeyHandoff(ctx context.Context, handoff RuntimeBlobKeyHandoff) (RuntimeBlobKeyHandoff, error) {
	handoff.AccountID = strings.TrimSpace(handoff.AccountID)
	handoff.RuntimeID = strings.TrimSpace(handoff.RuntimeID)
	handoff.HostID = strings.TrimSpace(handoff.HostID)
	handoff.Operation = strings.TrimSpace(handoff.Operation)
	handoff.LeaseID = strings.TrimSpace(handoff.LeaseID)
	handoff.EnvelopeJSON = strings.TrimSpace(handoff.EnvelopeJSON)
	handoff.BlobKeyVerifier = strings.TrimSpace(handoff.BlobKeyVerifier)
	if handoff.AccountID == "" || handoff.RuntimeID == "" || handoff.HostID == "" ||
		handoff.Operation == "" || handoff.LeaseID == "" || handoff.EnvelopeJSON == "" || handoff.BlobKeyVerifier == "" {
		return RuntimeBlobKeyHandoff{}, ErrRuntimeBlobKeyHandoff
	}

	err := s.db.QueryRowContext(ctx,
		`UPDATE runtime_blob_key_handoffs
		    SET envelope_json = $6,
		        blob_key_verifier = $7,
		        activated_at = NOW(),
		        updated_at = NOW()
		  WHERE account_id = $1
		    AND runtime_id = $2
		    AND host_id = $3
		    AND operation = $4
		    AND lease_id = $5
		    AND expires_at > NOW()
		 RETURNING expires_at`,
		handoff.AccountID,
		handoff.RuntimeID,
		handoff.HostID,
		handoff.Operation,
		handoff.LeaseID,
		handoff.EnvelopeJSON,
		handoff.BlobKeyVerifier,
	).Scan(&handoff.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return RuntimeBlobKeyHandoff{}, ErrRuntimeBlobKeyHandoff
	}
	if err != nil {
		return RuntimeBlobKeyHandoff{}, err
	}
	return handoff, nil
}

func (s *Store) GetRuntimeBlobKeyHandoff(ctx context.Context, runtimeID, hostID string) (RuntimeBlobKeyHandoff, error) {
	var handoff RuntimeBlobKeyHandoff
	err := s.db.QueryRowContext(ctx,
		`SELECT account_id, runtime_id, host_id, operation, lease_id,
		        envelope_json, blob_key_verifier, expires_at
		   FROM runtime_blob_key_handoffs
		  WHERE runtime_id = $1
		    AND host_id = $2
		    AND expires_at > NOW()
		    AND NULLIF(TRIM(COALESCE(envelope_json, '')), '') IS NOT NULL
		    AND NULLIF(TRIM(COALESCE(blob_key_verifier, '')), '') IS NOT NULL`,
		strings.TrimSpace(runtimeID),
		strings.TrimSpace(hostID),
	).Scan(
		&handoff.AccountID,
		&handoff.RuntimeID,
		&handoff.HostID,
		&handoff.Operation,
		&handoff.LeaseID,
		&handoff.EnvelopeJSON,
		&handoff.BlobKeyVerifier,
		&handoff.ExpiresAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return RuntimeBlobKeyHandoff{}, ErrRuntimeBlobKeyHandoff
	}
	return handoff, err
}

func (s *Store) ClearRuntimeBlobKeyHandoff(ctx context.Context, runtimeID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM runtime_blob_key_handoffs WHERE runtime_id = $1`, strings.TrimSpace(runtimeID))
	return err
}

func (s *Store) ClearAccountBlobKeyHandoffs(ctx context.Context, accountID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM runtime_blob_key_handoffs WHERE account_id = $1`, strings.TrimSpace(accountID))
	return err
}

func (s *Store) UpsertHostHeartbeat(ctx context.Context, heartbeat HostHeartbeat) (Host, error) {
	var host Host
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO hosts (
		     id, name, advertise_addr, relay_port, docker_socket, binder,
		     audio_streaming, file_import, camera_passthrough, camera_slots, public_key,
		     blob_store_kind, storage_preflight_kind, storage_preflight_status,
		     storage_preflight_json, storage_preflight_at, storage_wallet_address,
		     public_addr, tls_spki_sha256, region
		 )
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20)
		 ON CONFLICT (id) DO UPDATE
		 SET name = EXCLUDED.name,
		     advertise_addr = EXCLUDED.advertise_addr,
		     relay_port = EXCLUDED.relay_port,
		     docker_socket = EXCLUDED.docker_socket,
		     binder = EXCLUDED.binder,
		     audio_streaming = EXCLUDED.audio_streaming,
		     file_import = EXCLUDED.file_import,
		     camera_passthrough = EXCLUDED.camera_passthrough,
		     camera_slots = EXCLUDED.camera_slots,
		     blob_store_kind = EXCLUDED.blob_store_kind,
		     storage_preflight_kind = EXCLUDED.storage_preflight_kind,
		     storage_preflight_status = EXCLUDED.storage_preflight_status,
		     storage_preflight_json = EXCLUDED.storage_preflight_json,
		     storage_preflight_at = EXCLUDED.storage_preflight_at,
		     storage_wallet_address = EXCLUDED.storage_wallet_address,
		     public_addr = EXCLUDED.public_addr,
		     tls_spki_sha256 = EXCLUDED.tls_spki_sha256,
		     region = EXCLUDED.region,
		     public_key = CASE
		         WHEN COALESCE(EXCLUDED.public_key, '') <> '' THEN EXCLUDED.public_key
		         ELSE hosts.public_key
		     END,
		     updated_at = NOW(),
		     last_heartbeat_at = NOW()
		 RETURNING id, name, advertise_addr, relay_port, docker_socket, binder,
		           audio_streaming, file_import, camera_passthrough, camera_slots, public_key,
		           blob_store_kind, storage_preflight_kind, storage_preflight_status,
		           storage_preflight_json, storage_preflight_at, storage_wallet_address,
		           public_addr, tls_spki_sha256, region,
		           created_at, updated_at, last_heartbeat_at`,
		heartbeat.ID,
		heartbeat.Name,
		heartbeat.AdvertiseAddr,
		heartbeat.RelayPort,
		heartbeat.DockerSocket,
		heartbeat.Binder,
		heartbeat.AudioStreaming,
		heartbeat.FileImport,
		heartbeat.CameraPassthrough,
		max(0, heartbeat.CameraSlots),
		strings.TrimSpace(heartbeat.PublicKey),
		// siaindexd.StoreKind is what nodes on Sia report today.
		normalizeChoice(heartbeat.BlobStoreKind, "local-disk", "local-disk", "sia-indexd", "sia-renterd"),
		nullStringValue(heartbeat.StoragePreflightKind),
		nullStringValue(heartbeat.StoragePreflightStatus),
		nullStringValue(heartbeat.StoragePreflightJSON),
		heartbeat.StoragePreflightAt,
		nullStringValue(heartbeat.StorageWalletAddress),
		strings.TrimSpace(heartbeat.PublicAddr),
		strings.TrimSpace(heartbeat.TLSSPKISHA256),
		strings.TrimSpace(heartbeat.Region),
	).Scan(
		&host.ID,
		&host.Name,
		&host.AdvertiseAddr,
		&host.RelayPort,
		&host.DockerSocket,
		&host.Binder,
		&host.AudioStreaming,
		&host.FileImport,
		&host.CameraPassthrough,
		&host.CameraSlots,
		&host.PublicKey,
		&host.BlobStoreKind,
		&host.StoragePreflightKind,
		&host.StoragePreflightStatus,
		&host.StoragePreflightJSON,
		&host.StoragePreflightAt,
		&host.StorageWalletAddress,
		&host.PublicAddr,
		&host.TLSSPKISHA256,
		&host.Region,
		&host.CreatedAt,
		&host.UpdatedAt,
		&host.LastHeartbeatAt,
	)

	return host, err
}

// AssignPendingRemoteRuntimeCleanup lets a healthy node reclaim deletion work
// for remote object stores when legacy rows have lost both host pointers. Local
// disk snapshots remain unassigned because only their original node can safely
// locate and erase them.
func (s *Store) AssignPendingRemoteRuntimeCleanup(ctx context.Context, hostID, blobStoreKind string) (int, error) {
	hostID = strings.TrimSpace(hostID)
	blobStoreKind = strings.ToLower(strings.TrimSpace(blobStoreKind))
	if hostID == "" || blobStoreKind == "" || blobStoreKind == "local-disk" {
		return 0, nil
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE runtimes
		    SET host_id = $1,
		        status = 'deleting',
		        connection_status = 'offline',
		        updated_at = NOW()
		  WHERE host_id IS NULL
		    AND blob_host_id IS NULL
		    AND deleted_at IS NULL
		    AND desired_state = 'deleted'
		    AND NULLIF(TRIM(COALESCE(blob_manifest_json, '')), '') IS NOT NULL
		    AND LOWER(COALESCE(NULLIF(TRIM(blob_store_kind), ''), 'local-disk')) = $2
		    -- A runtime VM only ever works for its own account.
		    AND NOT EXISTS (
		        SELECT 1 FROM provisioned_vms v
		         WHERE v.id = $1 AND v.account_id IS DISTINCT FROM runtimes.account_id
		    )`,
		hostID,
		blobStoreKind,
	)
	if err != nil {
		return 0, err
	}
	rowsAffected, err := result.RowsAffected()
	return int(rowsAffected), err
}

// ResolveSessionRelayTarget spends a session's relay token for the node that
// hosts the session's runtime, and only for that node: a token presented by
// any other node is left as it was.
func (s *Store) ResolveSessionRelayTarget(ctx context.Context, sessionID, relayToken, hostID string) (SessionRelayTarget, error) {
	if !validUUIDs(sessionID) || strings.TrimSpace(relayToken) == "" || strings.TrimSpace(hostID) == "" {
		return SessionRelayTarget{}, sql.ErrNoRows
	}
	relayTokenHash := hashRelayToken(relayToken)

	var target SessionRelayTarget
	err := s.db.QueryRowContext(ctx,
		`UPDATE sessions AS s
		 SET status = 'active',
		     updated_at = NOW(),
		     last_client_heartbeat_at = NOW(),
		     expires_at = NOW() + INTERVAL '2 minutes',
		     relay_token_consumed_at = NOW()
		 FROM runtimes AS r
		 WHERE s.id = $1
		   AND s.relay_token = $2
		   AND s.relay_token_consumed_at IS NULL
		   AND s.expires_at > NOW()
		   AND s.status IN ('pending', 'active')
		   AND r.id = s.runtime_id
		   AND r.deleted_at IS NULL
		   AND r.desired_state = 'running'
		   AND r.status = 'running'
		   AND r.connection_status = 'online'
		   AND r.host_id = $3
		   AND r.viewer_port IS NOT NULL
		 RETURNING s.id, s.runtime_id, COALESCE(s.device_id::text, ''), r.host_id, r.viewer_port`,
		strings.TrimSpace(sessionID),
		relayTokenHash,
		strings.TrimSpace(hostID),
	).Scan(
		&target.SessionID,
		&target.RuntimeID,
		&target.DeviceID,
		&target.HostID,
		&target.ViewerPort,
	)
	if err != nil {
		return SessionRelayTarget{}, err
	}

	return target, nil
}

func (s *Store) CloseSession(ctx context.Context, accountID, deviceID, sessionID string) error {
	result, err := s.db.ExecContext(ctx,
		`UPDATE sessions AS s
		 SET status = 'closed',
		     updated_at = NOW(),
		     ended_at = NOW(),
		     end_reason = 'client closed'
		 FROM runtimes AS r
		 WHERE s.id = $1
		   AND s.device_id = $2
		   AND r.id = s.runtime_id
		   AND r.account_id = $3
		   AND s.status IN ('pending', 'active')`,
		sessionID,
		deviceID,
		accountID,
	)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return ErrSessionNotFound
	}
	return nil
}

func (s *Store) CloseSessionWithCapability(ctx context.Context, accountID, capabilityID, sessionID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx,
		`UPDATE sessions AS s
		 SET status = 'closed',
		     updated_at = NOW(),
		     ended_at = NOW(),
		     end_reason = 'client closed'
		 FROM runtimes AS r, runtime_capabilities AS c
		 WHERE s.id = $1
		   AND s.capability_id = $2
		   AND r.id = s.runtime_id
		   AND r.account_id = $3
		   AND c.id = s.capability_id
		   AND c.runtime_id = r.id
		   AND c.account_id = r.account_id
		   AND c.revoked_at IS NULL
		   AND c.expires_at > NOW()
		   AND s.status IN ('pending', 'active')`,
		sessionID,
		capabilityID,
		accountID,
	)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return ErrSessionNotFound
	}
	if _, err := revokeRuntimeCapabilityTX(ctx, tx, accountID, capabilityID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetSessionState(ctx context.Context, accountID, deviceID, sessionID string) (SessionState, error) {
	accountID = strings.TrimSpace(accountID)
	deviceID = strings.TrimSpace(deviceID)
	sessionID = strings.TrimSpace(sessionID)
	if accountID == "" || deviceID == "" || sessionID == "" {
		return SessionState{}, ErrSessionNotFound
	}

	var session Session
	var runtime Runtime
	dest := []any{
		&session.ID,
		&session.RuntimeID,
		&session.DeviceID,
		&session.Status,
		&session.CreatedAt,
		&session.UpdatedAt,
		&session.LastClientHeartbeatAt,
		&session.EndedAt,
		&session.EndReason,
		&session.ExpiresAt,
	}
	dest = append(dest, scanRuntimeDest(&runtime)...)

	err := s.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT s.id, s.runtime_id, s.device_id, s.status, s.created_at, s.updated_at,
		                   s.last_client_heartbeat_at, s.ended_at, s.end_reason, s.expires_at,
		                   %s
		    FROM sessions AS s
		    JOIN runtimes AS r ON r.id = s.runtime_id
		   WHERE s.id = $1
		     AND s.device_id = $2
		     AND r.account_id = $3`,
			runtimeColumnsWithAlias("r"),
		),
		sessionID,
		deviceID,
		accountID,
	).Scan(dest...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SessionState{}, ErrSessionNotFound
		}
		return SessionState{}, err
	}

	now := time.Now().UTC()
	effectiveStatus, expired := effectiveSessionStatus(session, now)
	runtimeReady := runtimeReadyForSession(runtime)
	canResume := runtimeReady && !expired && (effectiveStatus == "pending" || effectiveStatus == "active")
	return SessionState{
		Session:         session,
		Runtime:         runtime,
		EffectiveStatus: effectiveStatus,
		IsExpired:       expired,
		RuntimeReady:    runtimeReady,
		CanResume:       canResume,
	}, nil
}

func (s *Store) GetSessionStateWithCapability(ctx context.Context, accountID, capabilityID, sessionID string) (SessionState, error) {
	accountID = strings.TrimSpace(accountID)
	capabilityID = strings.TrimSpace(capabilityID)
	sessionID = strings.TrimSpace(sessionID)
	if accountID == "" || capabilityID == "" || sessionID == "" {
		return SessionState{}, ErrSessionNotFound
	}

	var session Session
	var runtime Runtime
	var sessionCapabilityID sql.NullString
	dest := []any{
		&session.ID,
		&session.RuntimeID,
		&session.DeviceID,
		&sessionCapabilityID,
		&session.Status,
		&session.CreatedAt,
		&session.UpdatedAt,
		&session.LastClientHeartbeatAt,
		&session.EndedAt,
		&session.EndReason,
		&session.ExpiresAt,
	}
	dest = append(dest, scanRuntimeDest(&runtime)...)

	err := s.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT s.id, s.runtime_id, COALESCE(s.device_id::text, ''), s.capability_id, s.status, s.created_at, s.updated_at,
		                   s.last_client_heartbeat_at, s.ended_at, s.end_reason, s.expires_at,
		                   %s
		    FROM sessions AS s
		    JOIN runtimes AS r ON r.id = s.runtime_id
		    JOIN runtime_capabilities c ON c.id = s.capability_id AND c.runtime_id = r.id AND c.account_id = r.account_id
		   WHERE s.id = $1
		     AND s.capability_id = $2
		     AND r.account_id = $3
		     AND c.revoked_at IS NULL
		     AND c.expires_at > NOW()`,
			runtimeColumnsWithAlias("r"),
		),
		sessionID,
		capabilityID,
		accountID,
	).Scan(dest...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SessionState{}, ErrSessionNotFound
		}
		return SessionState{}, err
	}
	if sessionCapabilityID.Valid {
		session.CapabilityID = &sessionCapabilityID.String
	}

	now := time.Now().UTC()
	effectiveStatus, expired := effectiveSessionStatus(session, now)
	runtimeReady := runtimeReadyForSession(runtime)
	canResume := runtimeReady && !expired && (effectiveStatus == "pending" || effectiveStatus == "active")
	return SessionState{
		Session:         session,
		Runtime:         runtime,
		EffectiveStatus: effectiveStatus,
		IsExpired:       expired,
		RuntimeReady:    runtimeReady,
		CanResume:       canResume,
	}, nil
}

func (s *Store) IssueSessionRelayToken(ctx context.Context, accountID, deviceID, sessionID string) (Session, error) {
	accountID = strings.TrimSpace(accountID)
	deviceID = strings.TrimSpace(deviceID)
	sessionID = strings.TrimSpace(sessionID)
	if accountID == "" || deviceID == "" || sessionID == "" {
		return Session{}, ErrSessionNotFound
	}
	relayToken, err := generateRelayToken()
	if err != nil {
		return Session{}, err
	}
	relayTokenHash := hashRelayToken(relayToken)

	var session Session
	err = s.db.QueryRowContext(ctx,
		`UPDATE sessions AS s
		 SET relay_token = $4,
		     relay_token_consumed_at = NULL,
		     updated_at = NOW(),
		     expires_at = NOW() + INTERVAL '2 minutes'
		 FROM runtimes AS r, devices AS d
		 WHERE s.id = $1
		   AND s.device_id = $2
		   AND r.id = s.runtime_id
		   AND r.account_id = $3
		   AND d.id = s.device_id
		   AND d.account_id = r.account_id
		   AND d.revoked_at IS NULL
		   AND s.status IN ('pending', 'active')
		   AND s.expires_at > NOW()
		   AND r.deleted_at IS NULL
		   AND r.desired_state = 'running'
		   AND r.status = 'running'
		   AND r.connection_status = 'online'
		   AND r.host_id IS NOT NULL
		   AND r.viewer_port IS NOT NULL
		 RETURNING s.id, s.runtime_id, s.device_id, s.status, s.created_at, s.updated_at,
		           s.last_client_heartbeat_at, s.ended_at, s.end_reason, s.expires_at`,
		sessionID,
		deviceID,
		accountID,
		relayTokenHash,
	).Scan(
		&session.ID,
		&session.RuntimeID,
		&session.DeviceID,
		&session.Status,
		&session.CreatedAt,
		&session.UpdatedAt,
		&session.LastClientHeartbeatAt,
		&session.EndedAt,
		&session.EndReason,
		&session.ExpiresAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Session{}, ErrSessionNotFound
		}
		return Session{}, err
	}
	session.RelayToken = relayToken
	return session, nil
}

func (s *Store) IssueSessionRelayTokenWithCapability(ctx context.Context, accountID, capabilityID, sessionID string) (Session, error) {
	accountID = strings.TrimSpace(accountID)
	capabilityID = strings.TrimSpace(capabilityID)
	sessionID = strings.TrimSpace(sessionID)
	if accountID == "" || capabilityID == "" || sessionID == "" {
		return Session{}, ErrSessionNotFound
	}
	relayToken, err := generateRelayToken()
	if err != nil {
		return Session{}, err
	}
	relayTokenHash := hashRelayToken(relayToken)

	var session Session
	var sessionCapabilityID sql.NullString
	err = s.db.QueryRowContext(ctx,
		`UPDATE sessions AS s
		 SET relay_token = $4,
		     relay_token_consumed_at = NULL,
		     updated_at = NOW(),
		     expires_at = NOW() + INTERVAL '2 minutes'
		 FROM runtimes AS r, runtime_capabilities AS c
		 WHERE s.id = $1
		   AND s.capability_id = $2
		   AND r.id = s.runtime_id
		   AND r.account_id = $3
		   AND c.id = s.capability_id
		   AND c.runtime_id = r.id
		   AND c.account_id = r.account_id
		   AND c.revoked_at IS NULL
		   AND c.expires_at > NOW()
		   AND s.status IN ('pending', 'active')
		   AND s.expires_at > NOW()
		   AND r.deleted_at IS NULL
		   AND r.desired_state = 'running'
		   AND r.status = 'running'
		   AND r.connection_status = 'online'
		   AND r.host_id IS NOT NULL
		   AND r.viewer_port IS NOT NULL
		 RETURNING s.id, s.runtime_id, COALESCE(s.device_id::text, ''), s.capability_id, s.status, s.created_at, s.updated_at,
		           s.last_client_heartbeat_at, s.ended_at, s.end_reason, s.expires_at`,
		sessionID,
		capabilityID,
		accountID,
		relayTokenHash,
	).Scan(
		&session.ID,
		&session.RuntimeID,
		&session.DeviceID,
		&sessionCapabilityID,
		&session.Status,
		&session.CreatedAt,
		&session.UpdatedAt,
		&session.LastClientHeartbeatAt,
		&session.EndedAt,
		&session.EndReason,
		&session.ExpiresAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Session{}, ErrSessionNotFound
		}
		return Session{}, err
	}
	if sessionCapabilityID.Valid {
		session.CapabilityID = &sessionCapabilityID.String
	}
	session.RelayToken = relayToken
	return session, nil
}

func (s *Store) RequireSessionRuntime(ctx context.Context, accountID, deviceID, sessionID, runtimeID string) error {
	accountID = strings.TrimSpace(accountID)
	deviceID = strings.TrimSpace(deviceID)
	sessionID = strings.TrimSpace(sessionID)
	runtimeID = strings.TrimSpace(runtimeID)
	if !validUUIDs(accountID, deviceID, sessionID, runtimeID) {
		return ErrSessionNotFound
	}

	var found string
	if err := s.db.QueryRowContext(ctx,
		`SELECT s.runtime_id
		   FROM sessions s
		   JOIN runtimes r ON r.id = s.runtime_id
		   JOIN devices d ON d.id = s.device_id AND d.account_id = r.account_id
		  WHERE s.id = $1
		    AND s.runtime_id = $2
		    AND s.device_id = $3
		    AND r.account_id = $4
		    AND d.revoked_at IS NULL
		    AND r.deleted_at IS NULL
		    AND s.status IN ('pending', 'active')`,
		sessionID,
		runtimeID,
		deviceID,
		accountID,
	).Scan(&found); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSessionNotFound
		}
		return err
	}
	return nil
}

func (s *Store) RequireSessionRuntimeWithCapability(ctx context.Context, accountID, capabilityID, sessionID, runtimeID string) error {
	accountID = strings.TrimSpace(accountID)
	capabilityID = strings.TrimSpace(capabilityID)
	sessionID = strings.TrimSpace(sessionID)
	runtimeID = strings.TrimSpace(runtimeID)
	if !validUUIDs(accountID, sessionID, runtimeID) || capabilityID == "" {
		return ErrSessionNotFound
	}

	var found string
	if err := s.db.QueryRowContext(ctx,
		`SELECT s.runtime_id
		   FROM sessions s
		   JOIN runtimes r ON r.id = s.runtime_id
		   JOIN runtime_capabilities c ON c.id = s.capability_id
		  WHERE s.id = $1
		    AND s.runtime_id = $2
		    AND s.capability_id = $3
		    AND r.account_id = $4
		    AND c.runtime_id = r.id
		    AND c.account_id = r.account_id
		    AND c.revoked_at IS NULL
		    AND c.expires_at > NOW()
		    AND r.deleted_at IS NULL
		    AND s.status IN ('pending', 'active')
		    AND s.expires_at > NOW()`,
		sessionID,
		runtimeID,
		capabilityID,
		accountID,
	).Scan(&found); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSessionNotFound
		}
		return err
	}
	return nil
}

func (s *Store) EndSessionAndStopRuntime(ctx context.Context, accountID, deviceID, sessionID, runtimeID string) (Runtime, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Runtime{}, err
	}
	defer tx.Rollback()

	var matchedRuntimeID string
	if err := tx.QueryRowContext(ctx,
		`UPDATE sessions AS s
		 SET status = 'closed',
		     updated_at = NOW(),
		     ended_at = NOW(),
		     end_reason = 'client closed'
		 FROM runtimes AS r
		 WHERE s.id = $1
		   AND s.device_id = $2
		   AND r.id = s.runtime_id
		   AND r.account_id = $3
		   AND s.runtime_id = $4
		   AND s.status IN ('pending', 'active')
		 RETURNING s.runtime_id`,
		sessionID,
		deviceID,
		accountID,
		runtimeID,
	).Scan(&matchedRuntimeID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Runtime{}, ErrSessionNotFound
		}
		return Runtime{}, err
	}

	var runtime Runtime
	if err := tx.QueryRowContext(ctx,
		fmt.Sprintf(`UPDATE runtimes
		 SET status = CASE
		         WHEN host_id IS NULL THEN 'stopped'
		         ELSE 'stopping'
		     END,
		     desired_state = 'stopped',
		     operation_generation = CASE
		         WHEN desired_state = 'stopped' THEN operation_generation
		         ELSE operation_generation + 1
		     END,
		     connection_status = CASE
		         WHEN host_id IS NULL THEN 'offline'
		         ELSE 'disconnecting'
		     END,
		     started_at = NULL,
		     last_error = NULL,
		     updated_at = NOW()
		 WHERE account_id = $1
		   AND id = $2
		   AND deleted_at IS NULL
		   AND desired_state <> 'deleted'
		 RETURNING %s`, runtimeColumns),
		accountID,
		matchedRuntimeID,
	).Scan(scanRuntimeDest(&runtime)...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Runtime{}, ErrRuntimeNotFound
		}
		return Runtime{}, err
	}

	if err := appendRuntimeLogTX(ctx, tx, runtime.ID, "user", "info", "Session closed and runtime stop queued."); err != nil {
		return Runtime{}, err
	}
	if _, err := revokeRuntimeCapabilitiesForRuntimeTX(ctx, tx, runtime.ID); err != nil {
		return Runtime{}, err
	}
	if err := tx.Commit(); err != nil {
		return Runtime{}, err
	}
	return runtime, nil
}

func (s *Store) EndSessionAndStopRuntimeWithCapability(ctx context.Context, accountID, capabilityID, sessionID, runtimeID string) (Runtime, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Runtime{}, err
	}
	defer tx.Rollback()

	var matchedRuntimeID string
	if err := tx.QueryRowContext(ctx,
		`UPDATE sessions AS s
		 SET status = 'closed',
		     updated_at = NOW(),
		     ended_at = NOW(),
		     end_reason = 'client closed'
		 FROM runtimes AS r, runtime_capabilities AS c
		 WHERE s.id = $1
		   AND s.capability_id = $2
		   AND r.id = s.runtime_id
		   AND r.account_id = $3
		   AND s.runtime_id = $4
		   AND c.id = s.capability_id
		   AND c.runtime_id = r.id
		   AND c.account_id = r.account_id
		   AND c.revoked_at IS NULL
		   AND c.expires_at > NOW()
		   AND s.status IN ('pending', 'active')
		 RETURNING s.runtime_id`,
		sessionID,
		capabilityID,
		accountID,
		runtimeID,
	).Scan(&matchedRuntimeID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Runtime{}, ErrSessionNotFound
		}
		return Runtime{}, err
	}

	var runtime Runtime
	if err := tx.QueryRowContext(ctx,
		fmt.Sprintf(`UPDATE runtimes
		 SET status = CASE
		         WHEN host_id IS NULL THEN 'stopped'
		         ELSE 'stopping'
		     END,
		     desired_state = 'stopped',
		     operation_generation = CASE
		         WHEN desired_state = 'stopped' THEN operation_generation
		         ELSE operation_generation + 1
		     END,
		     connection_status = CASE
		         WHEN host_id IS NULL THEN 'offline'
		         ELSE 'disconnecting'
		     END,
		     started_at = NULL,
		     last_error = NULL,
		     updated_at = NOW()
		 WHERE account_id = $1
		   AND id = $2
		   AND deleted_at IS NULL
		   AND desired_state <> 'deleted'
		 RETURNING %s`, runtimeColumns),
		accountID,
		matchedRuntimeID,
	).Scan(scanRuntimeDest(&runtime)...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Runtime{}, ErrRuntimeNotFound
		}
		return Runtime{}, err
	}

	if err := appendRuntimeLogTX(ctx, tx, runtime.ID, "user", "info", "Session closed and runtime stop queued."); err != nil {
		return Runtime{}, err
	}
	if _, err := revokeRuntimeCapabilitiesForRuntimeTX(ctx, tx, runtime.ID); err != nil {
		return Runtime{}, err
	}
	if err := tx.Commit(); err != nil {
		return Runtime{}, err
	}
	return runtime, nil
}

func (s *Store) HeartbeatSession(ctx context.Context, accountID, deviceID, sessionID string) (Session, error) {
	accountID = strings.TrimSpace(accountID)
	deviceID = strings.TrimSpace(deviceID)
	sessionID = strings.TrimSpace(sessionID)
	if accountID == "" || deviceID == "" || sessionID == "" {
		return Session{}, ErrSessionNotFound
	}

	var session Session
	err := s.db.QueryRowContext(ctx,
		`UPDATE sessions AS s
		 SET updated_at = NOW(),
		     last_client_heartbeat_at = CASE
		         WHEN s.status = 'active' THEN NOW()
		         ELSE s.last_client_heartbeat_at
		     END,
		     expires_at = CASE
		         WHEN s.status = 'active' THEN NOW() + INTERVAL '2 minutes'
		         ELSE s.expires_at
		     END
		 FROM runtimes AS r
		 WHERE s.id = $1
		   AND s.device_id = $2
		   AND r.id = s.runtime_id
		   AND r.account_id = $3
		   AND s.status IN ('pending', 'active')
		   AND s.expires_at > NOW()
		   AND r.deleted_at IS NULL
		   AND r.desired_state <> 'deleted'
		 RETURNING s.id, s.runtime_id, s.device_id, s.status, s.created_at, s.updated_at,
		           s.last_client_heartbeat_at, s.ended_at, s.end_reason, s.expires_at`,
		sessionID,
		deviceID,
		accountID,
	).Scan(
		&session.ID,
		&session.RuntimeID,
		&session.DeviceID,
		&session.Status,
		&session.CreatedAt,
		&session.UpdatedAt,
		&session.LastClientHeartbeatAt,
		&session.EndedAt,
		&session.EndReason,
		&session.ExpiresAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Session{}, ErrSessionNotFound
		}
		return Session{}, err
	}
	return session, nil
}

func (s *Store) HeartbeatSessionWithCapability(ctx context.Context, accountID, capabilityID, sessionID string) (Session, error) {
	accountID = strings.TrimSpace(accountID)
	capabilityID = strings.TrimSpace(capabilityID)
	sessionID = strings.TrimSpace(sessionID)
	if accountID == "" || capabilityID == "" || sessionID == "" {
		return Session{}, ErrSessionNotFound
	}

	var session Session
	var sessionCapabilityID sql.NullString
	err := s.db.QueryRowContext(ctx,
		`UPDATE sessions AS s
		 SET updated_at = NOW(),
		     last_client_heartbeat_at = CASE
		         WHEN s.status = 'active' THEN NOW()
		         ELSE s.last_client_heartbeat_at
		     END,
		     expires_at = CASE
		         WHEN s.status = 'active' THEN NOW() + INTERVAL '2 minutes'
		         ELSE s.expires_at
		     END
		 FROM runtimes AS r, runtime_capabilities AS c
		 WHERE s.id = $1
		   AND s.capability_id = $2
		   AND r.id = s.runtime_id
		   AND r.account_id = $3
		   AND c.id = s.capability_id
		   AND c.runtime_id = r.id
		   AND c.account_id = r.account_id
		   AND c.revoked_at IS NULL
		   AND c.expires_at > NOW()
		   AND s.status IN ('pending', 'active')
		   AND s.expires_at > NOW()
		   AND r.deleted_at IS NULL
		   AND r.desired_state <> 'deleted'
		 RETURNING s.id, s.runtime_id, COALESCE(s.device_id::text, ''), s.capability_id, s.status, s.created_at, s.updated_at,
		           s.last_client_heartbeat_at, s.ended_at, s.end_reason, s.expires_at`,
		sessionID,
		capabilityID,
		accountID,
	).Scan(
		&session.ID,
		&session.RuntimeID,
		&session.DeviceID,
		&sessionCapabilityID,
		&session.Status,
		&session.CreatedAt,
		&session.UpdatedAt,
		&session.LastClientHeartbeatAt,
		&session.EndedAt,
		&session.EndReason,
		&session.ExpiresAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Session{}, ErrSessionNotFound
		}
		return Session{}, err
	}
	if sessionCapabilityID.Valid {
		session.CapabilityID = &sessionCapabilityID.String
	}
	return session, nil
}

// ReapStaleSessions ends sessions whose client stopped heartbeating, and
// stops runtimes left with no viewer for their own inactivity period.
func (s *Store) ReapStaleSessions(ctx context.Context, activeSessionTimeout time.Duration) (SessionReapResult, error) {
	if activeSessionTimeout <= 0 {
		activeSessionTimeout = 2 * time.Minute
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SessionReapResult{}, err
	}
	defer tx.Rollback()

	expiredPending, err := queryStringColumnTX(ctx, tx,
		`UPDATE sessions
		 SET status = 'expired',
		     updated_at = NOW(),
		     ended_at = NOW(),
		     end_reason = 'session expired before relay attach'
		 WHERE status = 'pending'
		   AND expires_at <= NOW()
		 RETURNING id`,
	)
	if err != nil {
		return SessionReapResult{}, err
	}

	staleActive, err := queryStringColumnTX(ctx, tx,
		`UPDATE sessions
		 SET status = 'stale',
		     updated_at = NOW(),
		     ended_at = NOW(),
		     end_reason = 'client heartbeat stale'
		 WHERE status = 'active'
		   AND (
		       expires_at <= NOW()
		       OR COALESCE(last_client_heartbeat_at, updated_at, created_at) < NOW() - $1::interval
		   )
		 RETURNING id`,
		postgresInterval(activeSessionTimeout),
	)
	if err != nil {
		return SessionReapResult{}, err
	}

	stoppedRuntimeIDs, err := queryStringColumnTX(ctx, tx,
		`WITH latest_session AS (
		     SELECT runtime_id, MAX(updated_at) AS last_session_at
		       FROM sessions
		      GROUP BY runtime_id
		 ),
		 candidates AS (
		     SELECT r.id
		       FROM runtimes r
		       LEFT JOIN latest_session ls ON ls.runtime_id = r.id
		      WHERE r.deleted_at IS NULL
		        AND r.desired_state = 'running'
		        AND r.status IN ('starting', 'running', 'error')
		        AND `+idleRuntimeLastActivitySQL+` < NOW() - make_interval(secs => r.idle_timeout_seconds)
		        AND NOT EXISTS (
		            SELECT 1
		              FROM sessions live
		             WHERE live.runtime_id = r.id
		               AND (
		                    (live.status = 'pending' AND live.expires_at > NOW())
		                    OR (
		                        live.status = 'active'
		                        AND live.expires_at > NOW()
		                        AND COALESCE(live.last_client_heartbeat_at, live.updated_at, live.created_at) >= NOW() - $1::interval
		                    )
		               )
		        )
		      FOR UPDATE
		 ),
		 updated AS (
		     UPDATE runtimes r
		        SET desired_state = 'stopped',
		            operation_generation = r.operation_generation + 1,
		            connection_status = 'offline',
		            started_at = NULL,
		            last_error = NULL,
		            updated_at = NOW()
		       FROM candidates c
		      WHERE r.id = c.id
		      RETURNING r.id
		 )
		 SELECT id FROM updated`,
		postgresInterval(activeSessionTimeout),
	)
	if err != nil {
		return SessionReapResult{}, err
	}

	revokedStoppedRuntimeCapabilities := 0
	for _, runtimeID := range stoppedRuntimeIDs {
		if err := appendRuntimeLogTX(ctx, tx, runtimeID, "system", "info", "Stopping the runtime after its inactivity period with no viewer open."); err != nil {
			return SessionReapResult{}, err
		}
	}
	for _, runtimeID := range stoppedRuntimeIDs {
		revokedCount, err := revokeRuntimeCapabilitiesForRuntimeTX(ctx, tx, runtimeID)
		if err != nil {
			return SessionReapResult{}, err
		}
		revokedStoppedRuntimeCapabilities += revokedCount
	}

	revokedSessionCapabilities, err := revokeEndedSessionCapabilitiesTX(ctx, tx)
	if err != nil {
		return SessionReapResult{}, err
	}
	revokedExpiredCapabilities, err := revokeExpiredRuntimeCapabilitiesTX(ctx, tx)
	if err != nil {
		return SessionReapResult{}, err
	}
	prunedRuntimeCapabilityNonces, err := pruneExpiredRuntimeCapabilityNoncesTX(ctx, tx)
	if err != nil {
		return SessionReapResult{}, err
	}
	prunedBlobKeyHandoffs, err := pruneExpiredBlobKeyHandoffsTX(ctx, tx)
	if err != nil {
		return SessionReapResult{}, err
	}

	if err := tx.Commit(); err != nil {
		return SessionReapResult{}, err
	}

	return SessionReapResult{
		ExpiredPendingSessions:        len(expiredPending),
		StaleActiveSessions:           len(staleActive),
		RevokedRuntimeCapabilities:    revokedStoppedRuntimeCapabilities + revokedSessionCapabilities + revokedExpiredCapabilities,
		PrunedRuntimeCapabilityNonces: prunedRuntimeCapabilityNonces,
		PrunedBlobKeyHandoffs:         prunedBlobKeyHandoffs,
		StoppedRuntimeIDs:             stoppedRuntimeIDs,
	}, nil
}

func (s *Store) ListAssignedRuntimes(ctx context.Context, hostID string) ([]Runtime, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if err := allocateMissingViewerPortsForHostTX(ctx, tx, hostID); err != nil {
		return nil, err
	}

	rows, err := tx.QueryContext(ctx,
		fmt.Sprintf(`SELECT %s FROM runtimes
		 WHERE host_id = $1
		   AND deleted_at IS NULL
		   AND (desired_state IN ('running', 'stopped', 'deleted')
		        OR status IN ('starting', 'running', 'stopping', 'stopped', 'wiping', 'deleting', 'error'))
		 ORDER BY updated_at DESC`, runtimeColumns),
		hostID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var runtimes []Runtime
	for rows.Next() {
		var runtime Runtime
		if err := rows.Scan(scanRuntimeDest(&runtime)...); err != nil {
			return nil, err
		}
		runtimes = append(runtimes, runtime)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := attachSelectedAppsToRuntimesTX(ctx, tx, runtimes); err != nil {
		return nil, err
	}
	if err := attachStorageQuotaToRuntimesTX(ctx, tx, runtimes); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if runtimes == nil {
		return []Runtime{}, nil
	}
	return runtimes, nil
}

func attachStorageQuotaToRuntimesTX(ctx context.Context, tx *sql.Tx, runtimes []Runtime) error {
	if len(runtimes) == 0 {
		return nil
	}
	type storageQuota struct {
		limit int64
		used  int64
	}
	quotasByAccount := make(map[string]storageQuota)
	for i := range runtimes {
		// Account deletion deliberately removes entitlement rows before the
		// assigned node has erased containers and encrypted blobs. Cleanup work
		// does not consume quota and must remain visible to the node, otherwise
		// one deleted account blocks the complete assignment feed and deadlocks
		// its own cleanup.
		if strings.EqualFold(strings.TrimSpace(runtimes[i].DesiredState), "deleted") ||
			strings.EqualFold(strings.TrimSpace(runtimes[i].Status), "deleting") {
			continue
		}
		accountID := strings.TrimSpace(runtimes[i].AccountID)
		quota, ok := quotasByAccount[accountID]
		if !ok {
			if err := tx.QueryRowContext(ctx,
				`SELECT storage_bytes_limit
				   FROM account_entitlements
				  WHERE account_id = $1`,
				accountID,
			).Scan(&quota.limit); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ErrRuntimeEntitlement
				}
				return err
			}
			used, err := accountStorageBytesUsed(ctx, tx, accountID)
			if err != nil {
				return err
			}
			quota.used = used
			quotasByAccount[accountID] = quota
		}
		limit := quota.limit
		used := quota.used
		runtimes[i].StorageBytesLimit = &limit
		runtimes[i].StorageBytesUsed = &used
	}
	return nil
}

func allocateMissingViewerPortsForHostTX(ctx context.Context, tx *sql.Tx, hostID string) error {
	hostID = strings.TrimSpace(hostID)
	if hostID == "" {
		return nil
	}

	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM runtimes
		 WHERE host_id = $1
		   AND desired_state = 'running'
		   AND deleted_at IS NULL
		   AND viewer_port IS NULL
		 ORDER BY updated_at
		 FOR UPDATE`,
		hostID,
	)
	if err != nil {
		return err
	}

	var runtimeIDs []string
	for rows.Next() {
		var runtimeID string
		if err := rows.Scan(&runtimeID); err != nil {
			rows.Close()
			return err
		}
		runtimeIDs = append(runtimeIDs, runtimeID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	for _, runtimeID := range runtimeIDs {
		viewerPort, err := allocateViewerPortTX(ctx, tx)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE runtimes
			 SET viewer_port = $2,
			     last_error = NULL,
			     updated_at = NOW()
			 WHERE id = $1
			   AND host_id = $3
			   AND desired_state = 'running'
			   AND deleted_at IS NULL
			   AND viewer_port IS NULL`,
			runtimeID,
			viewerPort,
			hostID,
		); err != nil {
			return err
		}
		if err := appendRuntimeLogTX(ctx, tx, runtimeID, "system", "info", fmt.Sprintf("Viewer port %d restored for running runtime assignment.", viewerPort)); err != nil {
			return err
		}
	}

	return nil
}

func (s *Store) RequireRuntimeAssignedToHost(ctx context.Context, runtimeID, hostID string) error {
	runtimeID = strings.TrimSpace(runtimeID)
	hostID = strings.TrimSpace(hostID)
	if runtimeID == "" || hostID == "" {
		return ErrRuntimeNotFound
	}

	var found string
	if err := s.db.QueryRowContext(ctx,
		`SELECT id FROM runtimes
		 WHERE id = $1
		   AND host_id = $2
		   AND deleted_at IS NULL
		   AND desired_state <> 'deleted'`,
		runtimeID,
		hostID,
	).Scan(&found); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRuntimeNotFound
		}
		return err
	}
	return nil
}

func (s *Store) RegisterRuntimeNotificationAgent(
	ctx context.Context,
	runtimeID, hostID string,
	tokenSHA256 []byte,
	versionCode int64,
) error {
	if strings.TrimSpace(runtimeID) == "" || strings.TrimSpace(hostID) == "" ||
		len(tokenSHA256) != sha256.Size || versionCode <= 0 {
		return ErrNotificationAgent
	}
	result, err := s.db.ExecContext(ctx,
		`INSERT INTO runtime_notification_agents (
		     runtime_id, account_id, token_sha256, version_code, configured_at, last_seen_at
		 )
		 SELECT r.id, r.account_id, $3, $4, NOW(), NULL
		   FROM runtimes r
		  WHERE r.id = $1 AND r.host_id = $2
		    AND r.deleted_at IS NULL AND r.desired_state = 'running'
		 ON CONFLICT (runtime_id) DO UPDATE
		 SET account_id = EXCLUDED.account_id,
		     token_sha256 = EXCLUDED.token_sha256,
		     version_code = EXCLUDED.version_code,
		     configured_at = NOW(),
		     last_seen_at = NULL`,
		runtimeID, hostID, tokenSHA256, versionCode,
	)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrRuntimeNotFound
	}
	return nil
}

func (s *Store) AuthenticateRuntimeNotificationAgent(
	ctx context.Context,
	runtimeID string,
	tokenSHA256 []byte,
) (RuntimeNotificationTarget, error) {
	if strings.TrimSpace(runtimeID) == "" || len(tokenSHA256) != sha256.Size {
		return RuntimeNotificationTarget{}, ErrNotificationAgent
	}
	var target RuntimeNotificationTarget
	err := s.db.QueryRowContext(ctx,
		`UPDATE runtime_notification_agents a
		    SET last_seen_at = NOW()
		   FROM runtimes r
		  WHERE a.runtime_id = $1
		    AND a.token_sha256 = $2
		    AND r.id = a.runtime_id
		    AND r.account_id = a.account_id
		    AND r.deleted_at IS NULL
		    AND r.desired_state = 'running'
		 RETURNING a.account_id, a.runtime_id, r.name,
		           EXISTS (SELECT 1 FROM hosts h WHERE h.id = r.host_id AND h.snp_attestation <> '')`,
		runtimeID, tokenSHA256,
	).Scan(&target.AccountID, &target.RuntimeID, &target.RuntimeName, &target.Confidential)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RuntimeNotificationTarget{}, ErrNotificationAgent
		}
		return RuntimeNotificationTarget{}, err
	}
	return target, nil
}

func (s *Store) UpdateRuntimeObservation(ctx context.Context, runtimeID string, observation RuntimeObservation) error {
	if observation.HostID == "" {
		return errors.New("host id is required")
	}
	if observation.OperationGeneration <= 0 {
		return ErrRuntimeObservationStale
	}

	if observation.Deleted {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		var accountID string
		err = tx.QueryRowContext(ctx,
			`UPDATE runtimes
			 SET status = 'deleted',
			     desired_state = 'deleted',
			     connection_status = 'offline',
			     host_id = NULL,
				     active_persona_json = NULL,
				     blob_store_kind = NULL,
				     blob_manifest_json = NULL,
				     blob_host_id = NULL,
				     container_name = NULL,
			     adb_port = NULL,
			     viewer_port = NULL,
			     started_at = NULL,
			     wipe_requested = FALSE,
			     last_error = $3,
			     deleted_at = NOW(),
			     updated_at = NOW()
			 WHERE id = $1
			   AND host_id = $2
			   AND operation_generation = $4
			   AND deleted_at IS NULL
			 RETURNING account_id`,
			runtimeID,
			observation.HostID,
			nullString(observation.LastError),
			observation.OperationGeneration,
		).Scan(&accountID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrRuntimeObservationStale
			}
			return err
		}
		if err := deleteAccountIfRuntimeCleanupDoneTX(ctx, tx, accountID); err != nil {
			return err
		}
		return tx.Commit()
	}

	manifestRaw := strings.TrimSpace(valueOrEmpty(observation.BlobManifestJSON))
	if observation.ClearBlobManifest && manifestRaw != "" {
		return errors.New("blob manifest cannot be set and cleared in the same observation")
	}
	if manifestRaw != "" {
		manifest, err := parseStoredBlobManifestUsage(manifestRaw)
		if err != nil {
			return err
		}
		manifestBytes, err := storedBlobManifestBytesAtDepth(manifest, 0)
		if err != nil {
			return err
		}
		return s.updateRuntimeObservationWithStorageQuota(ctx, runtimeID, observation, manifest, manifestBytes)
	}
	return updateRuntimeObservationRecord(ctx, s.db, runtimeID, observation)
}

type execContexter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func updateRuntimeObservationRecord(ctx context.Context, execer execContexter, runtimeID string, observation RuntimeObservation) error {
	result, err := execer.ExecContext(ctx,
		`UPDATE runtimes
		 SET status = $3,
		     connection_status = $4,
		     host_id = CASE
		         WHEN desired_state <> 'deleted'
		          AND (
		              $3 = 'provisioned'
		              OR ($16 AND desired_state <> 'running' AND $3 IN ('stopped', 'error'))
		          ) THEN NULL
		         ELSE host_id
		     END,
		     container_name = $5,
		     adb_port = $6,
		     viewer_port = CASE
			         WHEN $3 IN ('stopped', 'provisioned') OR ($3 = 'error' AND desired_state <> 'running') THEN NULL
			         ELSE viewer_port
			     END,
			     last_error = $7,
			     blob_last_snapshot_at = COALESCE($8, blob_last_snapshot_at),
			     wipe_requested = CASE WHEN $9 THEN FALSE ELSE wipe_requested END,
			     active_persona_json = CASE WHEN $10 THEN NULL ELSE COALESCE($11, active_persona_json) END,
			     blob_store_kind = CASE WHEN $12 THEN NULL ELSE COALESCE($13, blob_store_kind) END,
			     blob_manifest_json = CASE WHEN $12 THEN NULL ELSE COALESCE($14, blob_manifest_json) END,
			     blob_generation_floor = CASE WHEN $12 THEN blob_generation_floor + `+manifestGenerationSQL+` ELSE blob_generation_floor END,
			     blob_host_id = CASE
			         WHEN $12 THEN NULL
			         -- Only a local-disk snapshot ties the runtime to this node.
			         WHEN NULLIF(TRIM(COALESCE($14, '')), '') IS NOT NULL
			          AND COALESCE(NULLIF(TRIM(COALESCE($13, blob_store_kind)), ''), 'local-disk') <> 'local-disk' THEN NULL
			         WHEN NULLIF(TRIM(COALESCE($14, '')), '') IS NOT NULL THEN $2
			         ELSE blob_host_id
			     END,
			     started_at = CASE
		         WHEN $3 = 'running' AND $4 = 'online' THEN COALESCE(started_at, NOW())
		         WHEN $3 IN ('stopped', 'provisioned', 'deleted') OR ($3 = 'error' AND desired_state <> 'running') THEN NULL
		         ELSE started_at
		     END,
		     load_average = COALESCE($15, load_average),
		     cleanup_pending = CASE
		         WHEN $16 THEN FALSE
		         WHEN $3 = 'stopped' AND desired_state <> 'running' THEN TRUE
		         ELSE cleanup_pending
		     END,
		     updated_at = NOW()
		 WHERE id = $1
		   AND host_id = $2
		   AND operation_generation = $17
		   AND deleted_at IS NULL`,
		runtimeID,
		observation.HostID,
		defaultString(observation.Status, "stopped"),
		defaultString(observation.ConnectionStatus, "offline"),
		nullString(observation.ContainerName),
		nullInt(observation.ADBPort),
		nullString(observation.LastError),
		nullTime(observation.BlobLastSnapshotAt),
		observation.ClearWipeRequested,
		observation.ClearActivePersona,
		nullString(observation.ActivePersonaJSON),
		observation.ClearBlobManifest,
		nullString(observation.BlobStoreKind),
		nullString(observation.BlobManifestJSON),
		nullFloat64(observation.LoadAverage),
		observation.CleanupComplete,
		observation.OperationGeneration,
	)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return ErrRuntimeObservationStale
	}
	return nil
}

func (s *Store) updateRuntimeObservationWithStorageQuota(
	ctx context.Context,
	runtimeID string,
	observation RuntimeObservation,
	incomingManifest *storedBlobManifestUsage,
	incomingManifestBytes int64,
) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var accountID string
	var currentManifestRaw sql.NullString
	if err := tx.QueryRowContext(ctx,
		`SELECT account_id, blob_manifest_json
		   FROM runtimes
		  WHERE id = $1
		    AND host_id = $2
		    AND operation_generation = $3
		    AND deleted_at IS NULL
		  FOR UPDATE`,
		runtimeID,
		observation.HostID,
		observation.OperationGeneration,
	).Scan(&accountID, &currentManifestRaw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRuntimeObservationStale
		}
		return err
	}
	if err := validateStoredBlobManifestAdvance(currentManifestRaw.String, incomingManifest); err != nil {
		return err
	}

	var storageBytesLimit int64
	if err := tx.QueryRowContext(ctx,
		`SELECT storage_bytes_limit
		   FROM account_entitlements
		  WHERE account_id = $1
		  FOR UPDATE`,
		accountID,
	).Scan(&storageBytesLimit); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRuntimeEntitlement
		}
		return err
	}

	rows, err := tx.QueryContext(ctx,
		`SELECT id, blob_manifest_json
		   FROM runtimes
		  WHERE account_id = $1
		    AND id <> $2
		    AND deleted_at IS NULL
		    AND NULLIF(TRIM(COALESCE(blob_manifest_json, '')), '') IS NOT NULL`,
		accountID,
		runtimeID,
	)
	if err != nil {
		return err
	}
	var otherRuntimeBytes int64
	for rows.Next() {
		var otherRuntimeID string
		var raw string
		if err := rows.Scan(&otherRuntimeID, &raw); err != nil {
			rows.Close()
			return err
		}
		manifestBytes, err := storedBlobManifestBytes(raw)
		if err != nil {
			rows.Close()
			return fmt.Errorf("runtime %s has invalid blob storage metadata: %w", otherRuntimeID, err)
		}
		if otherRuntimeBytes > math.MaxInt64-manifestBytes {
			rows.Close()
			return errors.New("account storage usage overflows")
		}
		otherRuntimeBytes += manifestBytes
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if storageBytesLimit <= 0 || incomingManifestBytes > storageBytesLimit-otherRuntimeBytes {
		return ErrRuntimeStorageQuota
	}

	if err := updateRuntimeObservationRecord(ctx, tx, runtimeID, observation); err != nil {
		return err
	}
	return tx.Commit()
}

// manifestGenerationSQL is the newest generation in a runtime row's manifest
// (a migration fallback inside it is older), or 0, read without a cast that
// could fail on a malformed manifest.
const manifestGenerationSQL = `COALESCE((SELECT MAX(m[1]::BIGINT)
	   FROM regexp_matches(COALESCE(runtimes.blob_manifest_json, ''), '"generation"\s*:\s*([0-9]{1,18})', 'g') AS m), 0)`

func validateStoredBlobManifestAdvance(currentRaw string, incoming *storedBlobManifestUsage) error {
	if incoming == nil || incoming.Version != 3 || incoming.Generation <= 0 || strings.TrimSpace(incoming.SnapshotID) == "" {
		return ErrRuntimeSnapshotRollback
	}
	current, err := parseStoredBlobManifestUsage(currentRaw)
	if err != nil {
		return err
	}
	if current == nil {
		if incoming.Generation != 1 {
			return ErrRuntimeSnapshotRollback
		}
		return nil
	}
	if incoming.SnapshotID == current.SnapshotID {
		if incoming.Generation != current.Generation {
			return ErrRuntimeSnapshotRollback
		}
		return nil
	}
	if current.Generation == math.MaxInt64 || incoming.Generation != current.Generation+1 {
		return ErrRuntimeSnapshotRollback
	}
	return nil
}

func (s *Store) CreateSession(ctx context.Context, deviceID, runtimeID string) (Session, error) {
	var accountID string
	var status string
	var desiredState string
	var connectionStatus string
	if err := s.db.QueryRowContext(ctx,
		`SELECT r.account_id, r.status, r.desired_state, r.connection_status
		 FROM runtimes r
		 JOIN devices d ON d.account_id = r.account_id
		 WHERE r.id = $1
		   AND d.id = $2
		   AND d.revoked_at IS NULL
		   AND r.deleted_at IS NULL
		   AND r.desired_state <> 'deleted'`,
		runtimeID,
		deviceID,
	).Scan(&accountID, &status, &desiredState, &connectionStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Session{}, ErrRuntimeNotFound
		}
		return Session{}, err
	}

	if desiredState != "running" || status != "running" || connectionStatus != "online" {
		return Session{}, ErrRuntimeNotReady
	}
	if err := ensureSessionTimeAvailable(ctx, s.db, s.pricing, accountID); err != nil {
		return Session{}, err
	}

	sessionID := uuid.NewString()
	relayToken, err := generateRelayToken()
	if err != nil {
		return Session{}, err
	}
	relayTokenHash := hashRelayToken(relayToken)
	expiresAt := time.Now().UTC().Add(sessionAttachTTL)

	var session Session
	err = s.db.QueryRowContext(ctx,
		`INSERT INTO sessions (id, runtime_id, device_id, status, relay_token, expires_at, last_client_heartbeat_at)
		 VALUES ($1, $2, $3, $4, $5, $6, NOW())
		 ON CONFLICT (runtime_id) WHERE status IN ('pending', 'active') DO UPDATE
		 SET device_id = EXCLUDED.device_id,
		     capability_id = NULL,
		     status = CASE WHEN sessions.expires_at <= NOW() THEN EXCLUDED.status ELSE sessions.status END,
		     relay_token = EXCLUDED.relay_token,
		     relay_token_consumed_at = NULL,
		     expires_at = EXCLUDED.expires_at,
		     created_at = CASE WHEN sessions.expires_at <= NOW() THEN NOW() ELSE sessions.created_at END,
		     last_client_heartbeat_at = NOW(),
		     ended_at = NULL,
		     end_reason = NULL,
		     updated_at = NOW()
		 WHERE sessions.expires_at <= NOW()
		 RETURNING id, runtime_id, device_id, status, created_at, updated_at,
		           last_client_heartbeat_at, ended_at, end_reason, expires_at`,
		sessionID, runtimeID, deviceID, "pending", relayTokenHash, expiresAt,
	).Scan(
		&session.ID,
		&session.RuntimeID,
		&session.DeviceID,
		&session.Status,
		&session.CreatedAt,
		&session.UpdatedAt,
		&session.LastClientHeartbeatAt,
		&session.EndedAt,
		&session.EndReason,
		&session.ExpiresAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrSessionAlreadyActive
	}
	if err != nil {
		return Session{}, err
	}
	session.RelayToken = relayToken

	return session, nil
}

func (s *Store) CreateSessionWithCapability(ctx context.Context, accountID, capabilityID, runtimeID string) (Session, error) {
	accountID = strings.TrimSpace(accountID)
	capabilityID = strings.TrimSpace(capabilityID)
	runtimeID = strings.TrimSpace(runtimeID)
	if accountID == "" || capabilityID == "" || runtimeID == "" {
		return Session{}, ErrRuntimeCapability
	}

	var status string
	var desiredState string
	var connectionStatus string
	if err := s.db.QueryRowContext(ctx,
		`SELECT r.status, r.desired_state, r.connection_status
		   FROM runtimes r
		   JOIN runtime_capabilities c ON c.runtime_id = r.id AND c.account_id = r.account_id
		  WHERE r.id = $1
		    AND r.account_id = $2
		    AND c.id = $3
		    AND c.revoked_at IS NULL
		    AND c.expires_at > NOW()
		    AND r.deleted_at IS NULL
		    AND r.desired_state <> 'deleted'`,
		runtimeID,
		accountID,
		capabilityID,
	).Scan(&status, &desiredState, &connectionStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Session{}, ErrRuntimeNotFound
		}
		return Session{}, err
	}

	if desiredState != "running" || status != "running" || connectionStatus != "online" {
		return Session{}, ErrRuntimeNotReady
	}
	if err := ensureSessionTimeAvailable(ctx, s.db, s.pricing, accountID); err != nil {
		return Session{}, err
	}

	sessionID := uuid.NewString()
	relayToken, err := generateRelayToken()
	if err != nil {
		return Session{}, err
	}
	relayTokenHash := hashRelayToken(relayToken)
	expiresAt := time.Now().UTC().Add(sessionAttachTTL)

	var session Session
	var sessionCapabilityID string
	err = s.db.QueryRowContext(ctx,
		`INSERT INTO sessions (id, runtime_id, device_id, capability_id, status, relay_token, expires_at, last_client_heartbeat_at)
		 VALUES ($1, $2, NULL, $3, $4, $5, $6, NOW())
		 ON CONFLICT (runtime_id) WHERE status IN ('pending', 'active') DO UPDATE
		 SET device_id = NULL,
		     capability_id = EXCLUDED.capability_id,
		     status = CASE WHEN sessions.expires_at <= NOW() THEN EXCLUDED.status ELSE sessions.status END,
		     relay_token = EXCLUDED.relay_token,
		     relay_token_consumed_at = NULL,
		     expires_at = EXCLUDED.expires_at,
		     created_at = CASE WHEN sessions.expires_at <= NOW() THEN NOW() ELSE sessions.created_at END,
		     last_client_heartbeat_at = NOW(),
		     ended_at = NULL,
		     end_reason = NULL,
		     updated_at = NOW()
		 WHERE sessions.expires_at <= NOW()
		 RETURNING id, runtime_id, COALESCE(device_id::text, ''), capability_id, status, created_at, updated_at,
		           last_client_heartbeat_at, ended_at, end_reason, expires_at`,
		sessionID, runtimeID, capabilityID, "pending", relayTokenHash, expiresAt,
	).Scan(
		&session.ID,
		&session.RuntimeID,
		&session.DeviceID,
		&sessionCapabilityID,
		&session.Status,
		&session.CreatedAt,
		&session.UpdatedAt,
		&session.LastClientHeartbeatAt,
		&session.EndedAt,
		&session.EndReason,
		&session.ExpiresAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrSessionAlreadyActive
	}
	if err != nil {
		return Session{}, err
	}
	session.RelayToken = relayToken
	session.CapabilityID = &sessionCapabilityID

	return session, nil
}

// AbortPendingSession closes only the exact, still-pending reservation created
// for the supplied one-time relay token. The token predicate prevents one
// concurrent retry from aborting a newer reservation for the same session.
func (s *Store) AbortPendingSession(ctx context.Context, sessionID, relayToken, reason string) (bool, error) {
	sessionID = strings.TrimSpace(sessionID)
	relayToken = strings.TrimSpace(relayToken)
	if sessionID == "" || relayToken == "" {
		return false, nil
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "session setup aborted"
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE sessions
		 SET status = 'closed',
		     updated_at = NOW(),
		     ended_at = NOW(),
		     end_reason = $3
		 WHERE id = $1
		   AND relay_token = $2
		   AND status = 'pending'`,
		sessionID,
		hashRelayToken(relayToken),
		reason,
	)
	if err != nil {
		return false, err
	}
	rowsAffected, err := result.RowsAffected()
	return rowsAffected > 0, err
}

// pickCleanupHostTX finds a node to stop, wipe or delete a runtime that no
// node holds. It follows the same placement rules as a start: a node in the
// account's region that may serve the account. A confidential account's keys
// then only go to its own VM, never to a shared node its phone would refuse.
func pickCleanupHostTX(ctx context.Context, tx *sql.Tx, runtime Runtime) (string, error) {
	var hostID string
	if err := tx.QueryRowContext(ctx,
		`SELECT h.id FROM hosts h
		 JOIN approved_nodes n ON n.node_id = h.id AND n.status = 'approved'
		 JOIN node_operators o ON o.id = n.operator_id AND o.status = 'approved'
		 JOIN approved_node_keys k ON k.node_id = n.node_id AND k.public_key = h.public_key
		 WHERE h.docker_socket = TRUE
		   AND h.binder = TRUE
		   AND h.last_heartbeat_at >= NOW() - INTERVAL '2 minutes'
		   AND (
		       (k.state = 'active' AND k.key_version = n.active_key_version)
		       OR (k.state = 'overlap' AND k.valid_until > NOW())
		   )
		   AND h.region = COALESCE((SELECT a.runtime_region FROM accounts a WHERE a.id::text = $1), '')
		   AND `+provisionedHostServesAccount("h.id", "$1")+`
		 ORDER BY h.last_heartbeat_at DESC
		 LIMIT 1`,
		runtime.AccountID,
	).Scan(&hostID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNoReadyHost
		}
		return "", err
	}
	return hostID, nil
}

func runtimeStartHostTX(ctx context.Context, tx *sql.Tx, runtime Runtime) (string, error) {
	currentHostID := valueOrEmpty(runtime.HostID)
	if currentHostID != "" {
		return pickReadyRuntimeHostTX(ctx, tx, currentHostID, runtime)
	}
	if runtimeUsesNodeLocalBlob(runtime) {
		blobHostID := valueOrEmpty(runtime.BlobHostID)
		if blobHostID == "" {
			return "", ErrRuntimeBlobOwner
		}
		return requireReadyRuntimeHostTX(ctx, tx, blobHostID, runtime)
	}
	return pickReadyRuntimeHostTX(ctx, tx, "", runtime)
}

func pickReadyRuntimeHostTX(ctx context.Context, tx *sql.Tx, preferredHostID string, runtime Runtime) (string, error) {
	if strings.TrimSpace(preferredHostID) != "" {
		hostID, err := requireReadyRuntimeHostTX(ctx, tx, preferredHostID, runtime)
		if err == nil {
			return hostID, nil
		}
		if err != ErrNoReadyHost {
			return "", err
		}
	}

	requireAudio := runtime.AudioEnabled
	requireFiles := strings.EqualFold(runtime.FileMode, "upload-only") || strings.EqualFold(runtime.FileMode, "bidirectional")
	requireCamera := false
	var hostID string
	err := tx.QueryRowContext(ctx,
		`SELECT h.id FROM hosts h
		 JOIN approved_nodes n ON n.node_id = h.id AND n.status = 'approved'
		 JOIN node_operators o ON o.id = n.operator_id AND o.status = 'approved'
		 JOIN approved_node_keys k ON k.node_id = n.node_id AND k.public_key = h.public_key
		 WHERE h.docker_socket = TRUE
		   AND h.binder = TRUE
		   AND h.last_heartbeat_at >= NOW() - INTERVAL '2 minutes'
		   AND (NOT $1 OR h.audio_streaming = TRUE)
		   AND (NOT $2 OR h.file_import = TRUE)
		   AND (NOT $3 OR (
		       h.camera_passthrough = TRUE
		       AND h.camera_slots > (
		           SELECT COUNT(*) FROM runtimes active_camera
		            WHERE active_camera.host_id = h.id
		              AND active_camera.id <> $4
		              AND active_camera.deleted_at IS NULL
		              AND active_camera.desired_state = 'running'
		              AND active_camera.camera_mode = 'passthrough'
		       )
		   ))
		   AND (
		       (k.state = 'active' AND k.key_version = n.active_key_version)
		       OR (k.state = 'overlap' AND k.valid_until > NOW())
		   )
		   -- New placements stay in the account's region; '' is the default region,
		   -- so remote nodes only receive accounts explicitly assigned to them.
		   AND h.region = COALESCE((SELECT a.runtime_region FROM accounts a WHERE a.id::text = $5), '')
		   AND `+provisionedHostServesAccount("h.id", "$5")+`
		 ORDER BY h.last_heartbeat_at DESC
		 LIMIT 1
		 FOR UPDATE OF h SKIP LOCKED`,
		requireAudio,
		requireFiles,
		requireCamera,
		runtime.ID,
		runtime.AccountID,
	).Scan(&hostID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNoReadyHost
		}
		return "", err
	}
	return hostID, nil
}

func requireReadyRuntimeHostTX(ctx context.Context, tx *sql.Tx, hostID string, runtime Runtime) (string, error) {
	hostID = strings.TrimSpace(hostID)
	if hostID == "" {
		return "", ErrNoReadyHost
	}
	requireAudio := runtime.AudioEnabled
	requireFiles := strings.EqualFold(runtime.FileMode, "upload-only") || strings.EqualFold(runtime.FileMode, "bidirectional")
	requireCamera := false
	var found string
	err := tx.QueryRowContext(ctx,
		`SELECT h.id FROM hosts h
		 JOIN approved_nodes n ON n.node_id = h.id AND n.status = 'approved'
		 JOIN node_operators o ON o.id = n.operator_id AND o.status = 'approved'
		 JOIN approved_node_keys k ON k.node_id = n.node_id AND k.public_key = h.public_key
		 WHERE h.id = $1
		   AND h.docker_socket = TRUE
		   AND h.binder = TRUE
		   AND h.last_heartbeat_at >= NOW() - INTERVAL '2 minutes'
		   AND (NOT $2 OR h.audio_streaming = TRUE)
		   AND (NOT $3 OR h.file_import = TRUE)
		   AND `+provisionedHostServesAccount("h.id", "$6")+`
		   AND (NOT $4 OR (
		       h.camera_passthrough = TRUE
		       AND h.camera_slots > (
		           SELECT COUNT(*) FROM runtimes active_camera
		            WHERE active_camera.host_id = h.id
		              AND active_camera.id <> $5
		              AND active_camera.deleted_at IS NULL
		              AND active_camera.desired_state = 'running'
		              AND active_camera.camera_mode = 'passthrough'
		       )
		   ))
		   AND (
		       (k.state = 'active' AND k.key_version = n.active_key_version)
		       OR (k.state = 'overlap' AND k.valid_until > NOW())
		   )
		 FOR UPDATE OF h`,
		hostID,
		requireAudio,
		requireFiles,
		requireCamera,
		runtime.ID,
		runtime.AccountID,
	).Scan(&found)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNoReadyHost
		}
		return "", err
	}
	return found, nil
}

func runtimeCleanupHostTX(ctx context.Context, tx *sql.Tx, runtime Runtime) (string, error) {
	currentHostID := valueOrEmpty(runtime.HostID)
	if currentHostID != "" {
		return currentHostID, nil
	}
	blobHostID := valueOrEmpty(runtime.BlobHostID)
	if blobHostID != "" {
		return blobHostID, nil
	}
	if runtimeUsesNodeLocalBlob(runtime) {
		return "", ErrRuntimeBlobOwner
	}
	return pickCleanupHostTX(ctx, tx, runtime)
}

func runtimeUsesNodeLocalBlob(runtime Runtime) bool {
	if valueOrEmpty(runtime.BlobManifestJSON) == "" {
		return false
	}
	kind := strings.ToLower(valueOrEmpty(runtime.BlobStoreKind))
	return kind == "" || kind == "local-disk"
}

func requireReadyHostTX(ctx context.Context, tx *sql.Tx, hostID string) (string, error) {
	hostID = strings.TrimSpace(hostID)
	if hostID == "" {
		return "", ErrNoReadyHost
	}
	var found string
	err := tx.QueryRowContext(ctx,
		`SELECT h.id FROM hosts h
		 JOIN approved_nodes n ON n.node_id = h.id AND n.status = 'approved'
		 JOIN node_operators o ON o.id = n.operator_id AND o.status = 'approved'
		 JOIN approved_node_keys k ON k.node_id = n.node_id AND k.public_key = h.public_key
		 WHERE h.id = $1
		   AND h.docker_socket = TRUE
		   AND h.binder = TRUE
		   AND h.last_heartbeat_at >= NOW() - INTERVAL '2 minutes'
		   AND (
		       (k.state = 'active' AND k.key_version = n.active_key_version)
		       OR (k.state = 'overlap' AND k.valid_until > NOW())
		   )`,
		hostID,
	).Scan(&found)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNoReadyHost
		}
		return "", err
	}
	return found, nil
}

func getBlobKeyHostTX(ctx context.Context, tx *sql.Tx, hostID string) (Host, error) {
	var host Host
	err := tx.QueryRowContext(ctx,
		`SELECT h.id, h.name, h.advertise_addr, h.relay_port, h.docker_socket, h.binder,
		        h.audio_streaming, h.file_import, h.camera_passthrough, h.camera_slots, h.public_key,
		        h.blob_store_kind, h.storage_preflight_kind, h.storage_preflight_status,
		        h.storage_preflight_json, h.storage_preflight_at, h.storage_wallet_address,
		        h.public_addr, h.tls_spki_sha256, h.region,
		        h.created_at, h.updated_at, h.last_heartbeat_at
		 FROM hosts h
		 JOIN approved_nodes n ON n.node_id = h.id AND n.status = 'approved'
		 JOIN node_operators o ON o.id = n.operator_id AND o.status = 'approved'
		 JOIN approved_node_keys k ON k.node_id = n.node_id AND k.public_key = h.public_key
		 WHERE h.id = $1
		   AND (
		       (k.state = 'active' AND k.key_version = n.active_key_version)
		       OR (k.state = 'overlap' AND k.valid_until > NOW())
		   )`,
		strings.TrimSpace(hostID),
	).Scan(
		&host.ID,
		&host.Name,
		&host.AdvertiseAddr,
		&host.RelayPort,
		&host.DockerSocket,
		&host.Binder,
		&host.AudioStreaming,
		&host.FileImport,
		&host.CameraPassthrough,
		&host.CameraSlots,
		&host.PublicKey,
		&host.BlobStoreKind,
		&host.StoragePreflightKind,
		&host.StoragePreflightStatus,
		&host.StoragePreflightJSON,
		&host.StoragePreflightAt,
		&host.StorageWalletAddress,
		&host.PublicAddr,
		&host.TLSSPKISHA256,
		&host.Region,
		&host.CreatedAt,
		&host.UpdatedAt,
		&host.LastHeartbeatAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Host{}, ErrHostNotFound
		}
		return Host{}, err
	}
	return host, nil
}

func valueOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func ensureRuntimeCreateEntitlementTX(ctx context.Context, tx *sql.Tx, accountID string) error {
	entitlement, err := accountEntitlementTX(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if !entitlementActive(entitlement) {
		return ErrRuntimeEntitlement
	}
	if entitlement.RuntimeLimit <= 0 {
		return ErrRuntimeQuota
	}

	var runtimeCount int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM runtimes
		 WHERE account_id = $1
		   AND deleted_at IS NULL
		   AND desired_state <> 'deleted'`,
		accountID,
	).Scan(&runtimeCount); err != nil {
		return err
	}
	if runtimeCount >= entitlement.RuntimeLimit {
		return ErrRuntimeQuota
	}
	return nil
}

func ensureRuntimeStartEntitlementTX(ctx context.Context, tx *sql.Tx, pricing Pricing, accountID, runtimeID string) error {
	entitlement, err := accountEntitlementTX(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if !entitlementActive(entitlement) {
		return ErrRuntimeEntitlement
	}
	if entitlement.ActiveRuntimeLimit <= 0 {
		return ErrRuntimeActiveQuota
	}

	var activeRuntimeCount int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM runtimes
		 WHERE account_id = $1
		   AND id <> $2
		   AND deleted_at IS NULL
		   AND desired_state = 'running'`,
		accountID,
		runtimeID,
	).Scan(&activeRuntimeCount); err != nil {
		return err
	}
	if activeRuntimeCount >= entitlement.ActiveRuntimeLimit {
		return ErrRuntimeActiveQuota
	}

	if entitlement.RuntimeStartsPerDay <= 0 {
		return ErrRuntimeStartQuota
	}
	var startsToday int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM runtime_start_events
		 WHERE account_id = $1
		   AND created_at >= NOW() - INTERVAL '24 hours'`,
		accountID,
	).Scan(&startsToday); err != nil {
		return err
	}
	if startsToday >= entitlement.RuntimeStartsPerDay {
		return ErrRuntimeStartQuota
	}
	trialSecondsUsed, err := trialRuntimeSecondsUsed(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if trialRuntimeTimeExhausted(entitlement, trialSecondsUsed) {
		return ErrRuntimeTrialTimeQuota
	}
	return paidBalanceCheck(ctx, tx, pricing, accountID, entitlement.Source, pricing.MinimumStartMicro())
}

func accountEntitlementTX(ctx context.Context, tx *sql.Tx, accountID string) (AccountEntitlement, error) {
	var entitlement AccountEntitlement
	if err := tx.QueryRowContext(ctx,
		`SELECT account_id, source, status, runtime_limit, active_runtime_limit,
		        runtime_starts_per_day, storage_bytes_limit, trial_runtime_seconds,
		        expires_at, created_at, updated_at
		 FROM account_entitlements
		 WHERE account_id = $1
		 FOR UPDATE`,
		accountID,
	).Scan(
		&entitlement.AccountID,
		&entitlement.Source,
		&entitlement.Status,
		&entitlement.RuntimeLimit,
		&entitlement.ActiveRuntimeLimit,
		&entitlement.RuntimeStartsPerDay,
		&entitlement.StorageBytesLimit,
		&entitlement.TrialRuntimeSeconds,
		&entitlement.ExpiresAt,
		&entitlement.CreatedAt,
		&entitlement.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AccountEntitlement{}, ErrRuntimeEntitlement
		}
		return AccountEntitlement{}, err
	}
	return entitlement, nil
}

func entitlementActive(entitlement AccountEntitlement) bool {
	if strings.TrimSpace(entitlement.Status) != "active" {
		return false
	}
	return entitlement.ExpiresAt == nil || entitlement.ExpiresAt.After(time.Now().UTC())
}

func missingEntitlementSummary(accountID string) AccountEntitlementSummary {
	summary := AccountEntitlementSummary{
		AccountID: accountID,
		Source:    "none",
		Status:    "missing",
	}
	summary.blockCreate(RuntimeEntitlementRequiredCode, ErrRuntimeEntitlement.Error())
	summary.blockStart(RuntimeEntitlementRequiredCode, ErrRuntimeEntitlement.Error())
	return summary
}

func (s *AccountEntitlementSummary) blockCreate(code, reason string) {
	s.CanCreateRuntime = false
	if s.CreateRuntimeBlockedCode == "" {
		s.CreateRuntimeBlockedCode = code
		s.CreateRuntimeBlockedReason = reason
	}
}

func (s *AccountEntitlementSummary) blockStart(code, reason string) {
	s.CanStartRuntime = false
	if s.StartRuntimeBlockedCode == "" {
		s.StartRuntimeBlockedCode = code
		s.StartRuntimeBlockedReason = reason
	}
}

func remaining(limit, used int) int {
	value := limit - used
	if value < 0 {
		return 0
	}
	return value
}

func remainingInt64(limit, used int64) int64 {
	value := limit - used
	if value < 0 {
		return 0
	}
	return value
}

type queryRowContexter interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type queryContexter interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type storedBlobManifestUsage struct {
	Version           int                      `json:"version"`
	SnapshotID        string                   `json:"snapshot_id"`
	Generation        int64                    `json:"generation,omitempty"`
	TotalBytes        int64                    `json:"total_bytes"`
	Chunks            []storedBlobChunkUsage   `json:"chunks"`
	MigrationFallback *storedBlobManifestUsage `json:"migration_fallback,omitempty"`
}

type storedBlobChunkUsage struct {
	Size int64 `json:"size"`
}

func storedBlobManifestBytes(raw string) (int64, error) {
	manifest, err := parseStoredBlobManifestUsage(raw)
	if err != nil || manifest == nil {
		return 0, err
	}
	return storedBlobManifestBytesAtDepth(manifest, 0)
}

func parseStoredBlobManifestUsage(raw string) (*storedBlobManifestUsage, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if len(raw) > maxStoredBlobManifestBytes {
		return nil, errors.New("blob manifest exceeds the maximum encoded size")
	}
	var manifest storedBlobManifestUsage
	if err := json.Unmarshal([]byte(raw), &manifest); err != nil {
		return nil, fmt.Errorf("decode blob manifest storage usage: %w", err)
	}
	if _, err := storedBlobManifestBytesAtDepth(&manifest, 0); err != nil {
		return nil, err
	}
	return &manifest, nil
}

func storedBlobManifestBytesAtDepth(manifest *storedBlobManifestUsage, depth int) (int64, error) {
	if manifest == nil {
		return 0, nil
	}
	if depth > 1 {
		return 0, errors.New("blob manifest migration fallback is nested too deeply")
	}
	if manifest.Version < 1 || manifest.Version > 3 {
		return 0, fmt.Errorf("blob manifest has unsupported version %d", manifest.Version)
	}
	if strings.TrimSpace(manifest.SnapshotID) == "" {
		return 0, errors.New("blob manifest has no snapshot id")
	}
	if manifest.Generation < 0 {
		return 0, errors.New("blob manifest has an invalid generation")
	}
	if manifest.TotalBytes <= 0 || manifest.TotalBytes > maxStoredBlobSnapshotBytes {
		return 0, fmt.Errorf("blob manifest has invalid total size %d", manifest.TotalBytes)
	}
	if len(manifest.Chunks) == 0 || len(manifest.Chunks) > maxStoredBlobSnapshotBytes/(4<<20) {
		return 0, fmt.Errorf("blob manifest has invalid chunk count %d", len(manifest.Chunks))
	}
	var chunkTotal int64
	for _, chunk := range manifest.Chunks {
		if chunk.Size <= 0 || chunk.Size > 16<<20 {
			return 0, fmt.Errorf("blob manifest has invalid chunk size %d", chunk.Size)
		}
		if chunkTotal > math.MaxInt64-chunk.Size {
			return 0, errors.New("blob manifest chunk usage overflows")
		}
		chunkTotal += chunk.Size
	}
	if chunkTotal != manifest.TotalBytes {
		return 0, errors.New("blob manifest chunk total does not match total size")
	}
	total := manifest.TotalBytes
	if manifest.MigrationFallback != nil {
		fallbackBytes, err := storedBlobManifestBytesAtDepth(manifest.MigrationFallback, depth+1)
		if err != nil {
			return 0, err
		}
		if total > math.MaxInt64-fallbackBytes {
			return 0, errors.New("blob manifest storage usage overflows")
		}
		total += fallbackBytes
	}
	return total, nil
}

func accountStorageBytesUsed(ctx context.Context, queryer queryContexter, accountID string) (int64, error) {
	rows, err := queryer.QueryContext(ctx,
		`SELECT blob_manifest_json
		   FROM runtimes
		  WHERE account_id = $1
		    AND deleted_at IS NULL
		    AND NULLIF(TRIM(COALESCE(blob_manifest_json, '')), '') IS NOT NULL`,
		strings.TrimSpace(accountID),
	)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	var total int64
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return 0, err
		}
		manifestBytes, err := storedBlobManifestBytes(raw)
		if err != nil {
			return 0, err
		}
		if total > math.MaxInt64-manifestBytes {
			return 0, errors.New("account storage usage overflows")
		}
		total += manifestBytes
	}
	return total, rows.Err()
}

// trialRuntimeSecondsUsed is how long the account's runtimes have run while
// it was on trial, as the usage meter recorded it.
func trialRuntimeSecondsUsed(ctx context.Context, queryer queryRowContexter, accountID string) (int64, error) {
	var used int64
	err := queryer.QueryRowContext(ctx,
		`SELECT trial_runtime_seconds_used FROM account_entitlements WHERE account_id = $1`,
		strings.TrimSpace(accountID),
	).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return used, err
}

func trialRuntimeTimeExhausted(entitlement AccountEntitlement, used int64) bool {
	if !strings.EqualFold(strings.TrimSpace(entitlement.Source), "trial") {
		return false
	}
	return entitlement.TrialRuntimeSeconds <= 0 || used >= int64(entitlement.TrialRuntimeSeconds)
}

// ensureSessionTimeAvailable refuses a session to a trial account without
// trial time left and to a paid account without balance.
func ensureSessionTimeAvailable(ctx context.Context, queryer queryRowContexter, pricing Pricing, accountID string) error {
	var source string
	var limit int
	err := queryer.QueryRowContext(ctx,
		`SELECT source, trial_runtime_seconds
		   FROM account_entitlements
		  WHERE account_id = $1`,
		strings.TrimSpace(accountID),
	).Scan(&source, &limit)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRuntimeEntitlement
	}
	if err != nil {
		return err
	}
	if !strings.EqualFold(strings.TrimSpace(source), "trial") {
		return paidBalanceCheck(ctx, queryer, pricing, accountID, source, 1)
	}
	used, err := trialRuntimeSecondsUsed(ctx, queryer, accountID)
	if err != nil {
		return err
	}
	if limit <= 0 || used >= int64(limit) {
		return ErrRuntimeTrialTimeQuota
	}
	return nil
}

func appendRuntimeStartEventTX(ctx context.Context, tx *sql.Tx, accountID, runtimeID string) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO runtime_start_events (account_id, runtime_id)
		 VALUES ($1, $2)`,
		accountID,
		runtimeID,
	)
	return err
}

// appendRuntimeLogTX adds a line to a runtime's log, or counts it as a repeat
// when the runtime's latest line is the same.
func appendRuntimeLogTX(ctx context.Context, tx *sql.Tx, runtimeID, source, level, message string) error {
	source = truncateRunes(defaultString(source, "system"), runtimeLogSourceRunes)
	level = truncateRunes(defaultString(level, "info"), runtimeLogLevelRunes)
	message = truncateRunes(strings.TrimSpace(message), runtimeLogMessageRunes)
	_, err := tx.ExecContext(ctx,
		`WITH latest AS (
		     SELECT id, source, level, message
		       FROM runtime_logs
		      WHERE runtime_id = $1
		      ORDER BY created_at DESC, id DESC
		      LIMIT 1
		 ), repeated AS (
		     UPDATE runtime_logs l
		        SET repeat_count = l.repeat_count + 1,
		            last_seen_at = NOW()
		       FROM latest
		      WHERE l.id = latest.id
		        AND latest.source = $2 AND latest.level = $3 AND latest.message = $4
		     RETURNING l.id
		 )
		 INSERT INTO runtime_logs (runtime_id, source, level, message)
		 SELECT $1, $2, $3, $4
		  WHERE NOT EXISTS (SELECT 1 FROM repeated)`,
		runtimeID,
		source,
		level,
		message,
	)
	return err
}

func closeRuntimeSessionsTX(ctx context.Context, tx *sql.Tx, runtimeID, reason string) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE sessions
		 SET status = 'closed',
		     updated_at = NOW(),
		     ended_at = NOW(),
		     end_reason = $2
		 WHERE runtime_id = $1
		   AND status IN ('pending', 'active')`,
		runtimeID,
		strings.TrimSpace(reason),
	)
	return err
}

func revokeRuntimeCapabilityTX(ctx context.Context, tx *sql.Tx, accountID, capabilityID string) (int, error) {
	result, err := tx.ExecContext(ctx,
		`UPDATE runtime_capabilities
		    SET revoked_at = COALESCE(revoked_at, NOW()),
		        updated_at = NOW()
		  WHERE account_id = $1
		    AND id = $2
		    AND revoked_at IS NULL`,
		strings.TrimSpace(accountID),
		strings.TrimSpace(capabilityID),
	)
	if err != nil {
		return 0, err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(rowsAffected), nil
}

func revokeRuntimeCapabilitiesForRuntimeTX(ctx context.Context, tx *sql.Tx, runtimeID string) (int, error) {
	result, err := tx.ExecContext(ctx,
		`UPDATE runtime_capabilities
		    SET revoked_at = COALESCE(revoked_at, NOW()),
		        updated_at = NOW()
		  WHERE runtime_id = $1
		    AND revoked_at IS NULL`,
		strings.TrimSpace(runtimeID),
	)
	if err != nil {
		return 0, err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(rowsAffected), nil
}

func revokeEndedSessionCapabilitiesTX(ctx context.Context, tx *sql.Tx) (int, error) {
	result, err := tx.ExecContext(ctx,
		`UPDATE runtime_capabilities AS c
		    SET revoked_at = COALESCE(c.revoked_at, NOW()),
		        updated_at = NOW()
		  WHERE c.revoked_at IS NULL
		    AND EXISTS (
		        SELECT 1
		          FROM sessions ended
		         WHERE ended.capability_id = c.id
		           AND ended.ended_at IS NOT NULL
		           AND ended.status IN ('closed', 'expired', 'stale', 'revoked')
		    )
		    AND NOT EXISTS (
		        SELECT 1
		          FROM sessions live
		         WHERE live.capability_id = c.id
		           AND live.status IN ('pending', 'active')
		           AND live.expires_at > NOW()
		    )`,
	)
	if err != nil {
		return 0, err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(rowsAffected), nil
}

func revokeExpiredRuntimeCapabilitiesTX(ctx context.Context, tx *sql.Tx) (int, error) {
	result, err := tx.ExecContext(ctx,
		`UPDATE runtime_capabilities
		    SET revoked_at = COALESCE(revoked_at, NOW()),
		        updated_at = NOW()
		  WHERE revoked_at IS NULL
		    AND expires_at <= NOW()`,
	)
	if err != nil {
		return 0, err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(rowsAffected), nil
}

func pruneExpiredRuntimeCapabilityNoncesTX(ctx context.Context, tx *sql.Tx) (int, error) {
	result, err := tx.ExecContext(ctx, `DELETE FROM runtime_capability_nonces WHERE expires_at < NOW()`)
	if err != nil {
		return 0, err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(rowsAffected), nil
}

func pruneExpiredBlobKeyHandoffsTX(ctx context.Context, tx *sql.Tx) (int, error) {
	result, err := tx.ExecContext(ctx, `DELETE FROM runtime_blob_key_handoffs WHERE expires_at <= NOW()`)
	if err != nil {
		return 0, err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(rowsAffected), nil
}

func queryStringColumnTX(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if values == nil {
		return []string{}, nil
	}
	return values, nil
}

func postgresInterval(d time.Duration) string {
	seconds := int64(d.Round(time.Second) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	return fmt.Sprintf("%d seconds", seconds)
}

func scanRuntimeDest(runtime *Runtime) []any {
	return []any{
		&runtime.ID,
		&runtime.AccountID,
		&runtime.Name,
		&runtime.Status,
		&runtime.DesiredState,
		&runtime.ConnectionStatus,
		&runtime.HostID,
		&runtime.PersonaVersion,
		&runtime.ActivePersonaJSON,
		&runtime.AndroidImage,
		&runtime.AndroidVersion,
		&runtime.WidthPx,
		&runtime.HeightPx,
		&runtime.DensityDpi,
		&runtime.AudioEnabled,
		&runtime.CameraMode,
		&runtime.FileMode,
		&runtime.BlobAutoSnapshot,
		&runtime.BlobRetainDays,
		&runtime.BlobStoreKind,
		&runtime.BlobManifestJSON,
		&runtime.BlobHostID,
		&runtime.BlobLastSnapshotAt,
		&runtime.StartedAt,
		&runtime.LoadAverage,
		&runtime.ContainerName,
		&runtime.ADBPort,
		&runtime.ViewerPort,
		&runtime.WipeRequested,
		&runtime.CleanupPending,
		&runtime.OperationGeneration,
		&runtime.LastError,
		&runtime.DeletedAt,
		&runtime.CreatedAt,
		&runtime.UpdatedAt,
		&runtime.BlobGenerationFloor,
		&runtime.IdleTimeoutSeconds,
		&runtime.EgressMode,
		&runtime.RegionSealed,
		&runtime.IdentityResetPersonaVersion,
	}
}

func scanAccountStorageDest(storage *AccountStorage) []any {
	return []any{
		&storage.AccountID,
		&storage.Provider,
		&storage.FundingModel,
		&storage.WalletAddress,
		&storage.EncryptedSeedBlob,
		&storage.SeedEncryptionHint,
		&storage.Status,
		&storage.LastPreflightStatus,
		&storage.LastPreflightJSON,
		&storage.LastPreflightAt,
		&storage.CreatedAt,
		&storage.UpdatedAt,
	}
}

// normalizedCreateInput fills in a new runtime's defaults. androidVersion is
// the deployed one, which the runtime is labelled with whatever the client
// sent.
func normalizedCreateInput(input CreateRuntimeInput, androidVersion string) (CreateRuntimeInput, error) {
	if strings.TrimSpace(input.Name) == "" {
		input.Name = "My runtime"
	}
	if input.IdleTimeoutSeconds == 0 {
		input.IdleTimeoutSeconds = DefaultRuntimeIdleTimeout
	}
	if !validRuntimeIdleTimeout(input.IdleTimeoutSeconds) {
		return CreateRuntimeInput{}, ErrRuntimeIdleTimeout
	}
	egressMode, err := normalizeEgressMode(input.EgressMode)
	if err != nil {
		return CreateRuntimeInput{}, err
	}
	input.EgressMode = egressMode
	if err := validateClientAndroidImage(input.AndroidImage); err != nil {
		return CreateRuntimeInput{}, err
	}
	if err := validateClientAndroidVersion(input.AndroidVersion); err != nil {
		return CreateRuntimeInput{}, err
	}
	input.AndroidVersion = androidVersion
	input.AndroidImage = runtimeAndroidImages[androidVersion]
	if input.WidthPx <= 0 {
		input.WidthPx = 720
	}
	if input.HeightPx <= 0 {
		input.HeightPx = 1600
	}
	if input.DensityDpi <= 0 {
		input.DensityDpi = 320
	}
	if !input.AudioEnabledSet {
		input.AudioEnabled = true
	}
	input.CameraMode = normalizeChoice(input.CameraMode, "photo-import", "disabled", "photo-import")
	input.FileMode = normalizeChoice(input.FileMode, "upload-only", "upload-only", "download-only", "bidirectional")
	if !input.BlobAutoSnapshot {
		input.BlobAutoSnapshot = true
	}
	if input.BlobRetainDays <= 0 {
		input.BlobRetainDays = 7
	}
	if err := validateRuntimeProfile(input); err != nil {
		return CreateRuntimeInput{}, err
	}
	return input, nil
}

func normalizeAccountStorageInput(input UpdateAccountStorageInput) (UpdateAccountStorageInput, error) {
	if strings.EqualFold(strings.TrimSpace(input.FundingModel), "user-funded") {
		return UpdateAccountStorageInput{}, errors.New("user-funded storage configuration is disabled")
	}
	input.Provider = normalizeChoice(input.Provider, "local-disk", "local-disk", "sia-renterd")
	input.FundingModel = normalizeChoice(input.FundingModel, "operator", "operator", "operator-pooled")
	input.Status = normalizeChoice(input.Status, "not_configured", "not_configured", "configured", "funding_required", "syncing", "contracts_required", "ready", "error")

	if input.Provider == "sia-renterd" && input.FundingModel != "operator-pooled" {
		return UpdateAccountStorageInput{}, errors.New("sia-renterd storage requires operator-pooled mode")
	}
	if input.FundingModel == "operator-pooled" && input.Provider != "sia-renterd" {
		return UpdateAccountStorageInput{}, errors.New("operator-pooled mode requires sia-renterd provider")
	}
	if input.WalletAddress != nil && strings.TrimSpace(*input.WalletAddress) != "" {
		return UpdateAccountStorageInput{}, errors.New("account wallet configuration is disabled")
	}
	if input.EncryptedSeedBlob != nil && strings.TrimSpace(*input.EncryptedSeedBlob) != "" {
		return UpdateAccountStorageInput{}, errors.New("account storage seed configuration is disabled")
	}
	if input.SeedEncryptionHint != nil && strings.TrimSpace(*input.SeedEncryptionHint) != "" {
		return UpdateAccountStorageInput{}, errors.New("account storage seed configuration is disabled")
	}
	input.WalletAddress = nil
	input.EncryptedSeedBlob = nil
	input.SeedEncryptionHint = nil
	return input, nil
}

func normalizeAppPackageSelections(packageNames []string) ([]string, error) {
	if len(packageNames) > 50 {
		return nil, errors.New("too many app selections")
	}
	seen := map[string]struct{}{}
	normalized := make([]string, 0, len(packageNames))
	for _, packageName := range packageNames {
		value := strings.TrimSpace(packageName)
		if value == "" {
			continue
		}
		if len(value) > 200 {
			return nil, errors.New("app package name is too long")
		}
		for _, r := range value {
			if (r >= 'a' && r <= 'z') ||
				(r >= 'A' && r <= 'Z') ||
				(r >= '0' && r <= '9') ||
				r == '.' || r == '_' {
				continue
			}
			return nil, fmt.Errorf("app package name contains unsupported characters: %s", value)
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		normalized = append(normalized, value)
	}
	return normalized, nil
}

// validateClientAndroidImage accepts no image or one a runtime VM image has
// carried: clients send back the label they were given.
func validateClientAndroidImage(image string) error {
	image = strings.TrimSpace(image)
	if image == "" {
		return nil
	}
	for _, known := range runtimeAndroidImages {
		if image == known {
			return nil
		}
	}
	return ErrRuntimeProfile
}

func validateClientAndroidVersion(version string) error {
	version = strings.TrimSpace(version)
	if version == "" {
		return nil
	}
	if _, ok := runtimeAndroidImages[version]; !ok {
		return ErrRuntimeProfile
	}
	return nil
}

func validateRuntimeProfile(input CreateRuntimeInput) error {
	if _, ok := runtimeAndroidImages[input.AndroidVersion]; !ok {
		return ErrRuntimeProfile
	}
	if input.WidthPx < 480 || input.WidthPx > 1600 {
		return ErrRuntimeProfile
	}
	if input.HeightPx < 480 || input.HeightPx > 1600 {
		return ErrRuntimeProfile
	}
	if input.WidthPx%8 != 0 || input.HeightPx%8 != 0 {
		return ErrRuntimeProfile
	}
	if input.DensityDpi < 240 || input.DensityDpi > 640 || input.DensityDpi%20 != 0 {
		return ErrRuntimeProfile
	}
	if input.CameraMode != "disabled" && input.CameraMode != "photo-import" {
		return ErrRuntimeProfile
	}
	if input.FileMode != "upload-only" {
		return ErrRuntimeProfile
	}
	return nil
}

func allocateViewerPortTX(ctx context.Context, tx *sql.Tx) (int, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT viewer_port FROM runtimes
		 WHERE viewer_port IS NOT NULL
		   AND deleted_at IS NULL`,
	)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	used := map[int]bool{}
	for rows.Next() {
		var viewerPort int
		if err := rows.Scan(&viewerPort); err != nil {
			return 0, err
		}
		used[viewerPort] = true
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	for port := viewerPortStart; port <= viewerPortEnd; port++ {
		if !used[port] {
			return port, nil
		}
	}

	return 0, errors.New("no viewer ports available")
}

// normalizeEgressMode refuses unknown modes rather than falling back, so a
// runtime meant to use Tor never starts direct by mistake.
func normalizeEgressMode(value string) (string, error) {
	switch mode := strings.ToLower(strings.TrimSpace(value)); mode {
	case "":
		return "direct", nil
	case "direct", "tor":
		return mode, nil
	default:
		return "", ErrRuntimeEgressMode
	}
}

// Phones seal a runtime's region (sealedRegionMagic, a nonce, then AES-GCM)
// with a key derived from the runtime's viewer key; only the runtime's VM can
// open it. The control plane checks its shape and size, never its contents.
const (
	sealedRegionMagic    = "VRTREG1\n"
	maxSealedRegionBytes = 2048
)

func validRegionSealed(value string) bool {
	if len(value) > base64.RawURLEncoding.EncodedLen(maxSealedRegionBytes) {
		return false
	}
	sealed, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return false
	}
	return len(sealed) >= len(sealedRegionMagic)+12+16 && string(sealed[:len(sealedRegionMagic)]) == sealedRegionMagic
}

func normalizeChoice(value, fallback string, allowed ...string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	for _, candidate := range allowed {
		if value == candidate {
			return value
		}
	}
	return fallback
}

func defaultString(value, fallback string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return fallback
	}
	return trimmed
}

func truncateRunes(value string, limit int) string {
	value = strings.TrimSpace(value)
	if limit <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}

func nullString(value *string) sql.NullString {
	if value == nil {
		return sql.NullString{}
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: trimmed, Valid: true}
}

func nullStringValue(value string) sql.NullString {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: trimmed, Valid: true}
}

func nullInt(value *int) sql.NullInt32 {
	if value == nil {
		return sql.NullInt32{}
	}
	return sql.NullInt32{Int32: int32(*value), Valid: true}
}

func nullTime(value *time.Time) sql.NullTime {
	if value == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: value.UTC(), Valid: true}
}

func nullFloat64(value *float64) sql.NullFloat64 {
	if value == nil {
		return sql.NullFloat64{}
	}
	return sql.NullFloat64{Float64: *value, Valid: true}
}

func generateRelayToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func hashRelayToken(relayToken string) string {
	digest := sha256.Sum256([]byte("virtroid-relay-token-v1:" + strings.TrimSpace(relayToken)))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

func effectiveSessionStatus(session Session, now time.Time) (string, bool) {
	status := strings.ToLower(strings.TrimSpace(session.Status))
	if status == "" {
		status = "unknown"
	}
	expired := (status == "pending" || status == "active") && !session.ExpiresAt.After(now.UTC())
	if expired {
		return "expired", true
	}
	return status, false
}

func buildRuntimeState(runtime Runtime, hasActiveSession bool, currentDeviceSessionID sql.NullString, idleStopAt sql.NullTime) RuntimeState {
	effectiveState := effectiveRuntimeState(runtime)
	runtimeReady := runtimeReadyForSession(runtime)
	isBusy := effectiveState == "starting" ||
		effectiveState == "stopping" ||
		effectiveState == "wiping" ||
		effectiveState == "deleting" ||
		runtime.CleanupPending
	deleted := effectiveState == "deleted" || runtime.DeletedAt != nil
	hostAssigned := valueOrEmpty(runtime.HostID) != ""

	canConnect := runtimeReady && !deleted
	// A failed runtime can remain assigned while the node is still stopping its
	// guest and persisting encrypted userdata. Do not advertise it as startable
	// until that recovery cleanup has completed; otherwise clients can race a
	// new start against the outstanding stop and retain stale lifecycle state.
	canStart := !deleted && !runtimeReady && !isBusy && !runtime.CleanupPending && (!hostAssigned || runtimeStoppedForSession(runtime))
	canStop := !deleted && hostAssigned && !runtimeStoppedForSession(runtime) &&
		effectiveState != "stopping" &&
		effectiveState != "wiping" &&
		effectiveState != "deleting"
	canWipe := !deleted && !isBusy
	canDelete := !deleted && effectiveState != "deleting" && !runtime.CleanupPending

	blockedReason := ""
	switch {
	case deleted:
		blockedReason = "runtime deleted"
	case runtime.CleanupPending:
		blockedReason = ErrRuntimeCleanupPending.Error()
	case isBusy:
		blockedReason = "runtime lifecycle operation is already in progress"
	case runtime.Status == "error" && runtime.LastError != nil:
		blockedReason = strings.TrimSpace(*runtime.LastError)
	case !runtimeReady && !canStart:
		blockedReason = "runtime is not ready"
	}

	var sessionID *string
	if currentDeviceSessionID.Valid {
		value := currentDeviceSessionID.String
		sessionID = &value
	}

	var stopAt *time.Time
	if idleStopAt.Valid {
		value := idleStopAt.Time.UTC()
		stopAt = &value
	}

	return RuntimeState{
		Runtime:                 runtime,
		IdleStopAt:              stopAt,
		CurrentDeviceSessionID:  sessionID,
		EffectiveState:          effectiveState,
		RuntimeReady:            runtimeReady,
		HasActiveSession:        hasActiveSession,
		HasCurrentDeviceSession: currentDeviceSessionID.Valid,
		CanConnect:              canConnect,
		CanStart:                canStart,
		CanStop:                 canStop,
		CanWipe:                 canWipe,
		CanDelete:               canDelete,
		IsBusy:                  isBusy,
		BlockedReason:           blockedReason,
	}
}

func effectiveRuntimeState(runtime Runtime) string {
	status := strings.ToLower(strings.TrimSpace(runtime.Status))
	desiredState := strings.ToLower(strings.TrimSpace(runtime.DesiredState))
	connectionStatus := strings.ToLower(strings.TrimSpace(runtime.ConnectionStatus))
	switch {
	case runtime.DeletedAt != nil || status == "deleted":
		return "deleted"
	case desiredState == "deleted" || status == "deleting":
		return "deleting"
	case status == "wiping" || runtime.WipeRequested:
		return "wiping"
	case status == "stopping" ||
		connectionStatus == "disconnecting" ||
		desiredState == "stopped" && connectionStatus == "online":
		return "stopping"
	case runtimeReadyForSession(runtime):
		return "running"
	case status == "error":
		return "error"
	case desiredState == "running" ||
		status == "starting" ||
		status == "provisioning" ||
		connectionStatus == "connecting" ||
		connectionStatus == "preparing":
		return "starting"
	case runtimeStoppedForSession(runtime) || status == "provisioned":
		return "stopped"
	case status != "":
		return status
	default:
		return "unknown"
	}
}

func runtimeReadyForSession(runtime Runtime) bool {
	return runtime.Status == "running" &&
		runtime.DesiredState == "running" &&
		runtime.ConnectionStatus == "online" &&
		runtime.HostID != nil &&
		runtime.ViewerPort != nil &&
		runtime.DeletedAt == nil
}

func runtimeStoppedForSession(runtime Runtime) bool {
	stopped := strings.EqualFold(runtime.Status, "stopped") || strings.EqualFold(runtime.Status, "provisioned")
	desiredStopped := strings.EqualFold(runtime.DesiredState, "stopped")
	connectionStatus := strings.TrimSpace(runtime.ConnectionStatus)
	offline := connectionStatus == "" ||
		strings.EqualFold(connectionStatus, "offline") ||
		strings.EqualFold(connectionStatus, "disconnected")
	return stopped && desiredStopped && offline
}

func runtimeColumnsWithAlias(alias string) string {
	parts := strings.Split(runtimeColumns, ", ")
	for i, column := range parts {
		parts[i] = alias + "." + column
	}
	return strings.Join(parts, ", ")
}

func normalizeBlobKeyVerifier(blobKeyVerifier string) (string, error) {
	trimmed := strings.TrimSpace(blobKeyVerifier)
	if trimmed == "" {
		return "", ErrIdentityKeyRequired
	}
	raw, err := base64.RawURLEncoding.DecodeString(trimmed)
	if err != nil {
		return "", ErrIdentityAuthFailed
	}
	if len(raw) != 32 {
		return "", ErrIdentityAuthFailed
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// ValidRegion reports whether region is a valid node/account region label:
// empty (the default region) or 1-32 lowercase letters, digits and dashes.
func ValidRegion(region string) bool {
	if region == "" {
		return true
	}
	if len(region) > 32 || region[0] == '-' {
		return false
	}
	for _, char := range region {
		if (char < 'a' || char > 'z') && (char < '0' || char > '9') && char != '-' {
			return false
		}
	}
	return true
}

// SetNewAccountRegion sets the runtime region new accounts start in, so their
// runtimes go to the nodes provisioned there. Call it before serving.
func (s *Store) SetNewAccountRegion(region string) {
	s.newAccountRegion = region
}

// SetRuntimeAndroidVersion sets the Android the deployed runtime VM image runs
// (RUNTIME_ANDROID_VERSION), which runtimes are labelled with. Call it before
// serving.
func (s *Store) SetRuntimeAndroidVersion(version string) error {
	if _, ok := runtimeAndroidImages[version]; !ok {
		return fmt.Errorf("unknown runtime Android version %q", version)
	}
	s.runtimeAndroidVersion = version
	return nil
}

func (s *Store) deployedAndroidVersion() string {
	if s.runtimeAndroidVersion == "" {
		return defaultRuntimeAndroidVersion
	}
	return s.runtimeAndroidVersion
}

// RelabelRuntimesAndroid labels every runtime with the deployed Android, which
// each runs from its next start (an Android upgrade is one way). It returns
// how many runtimes it relabelled.
func (s *Store) RelabelRuntimesAndroid(ctx context.Context) (int64, error) {
	version := s.deployedAndroidVersion()
	result, err := s.db.ExecContext(ctx, `
		UPDATE runtimes
		   SET android_version = $1,
		       android_image = $2
		 WHERE deleted_at IS NULL
		   AND (android_version <> $1 OR android_image <> $2)
	`, version, runtimeAndroidImages[version])
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// SetAccountRuntimeRegion places the account's future runtimes on nodes in
// region. Existing runtimes keep their node, since their data lives there.
func (s *Store) SetAccountRuntimeRegion(ctx context.Context, accountID, region string) error {
	region = strings.ToLower(strings.TrimSpace(region))
	if !ValidRegion(region) {
		return fmt.Errorf("invalid region %q", region)
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE accounts SET runtime_region = $2 WHERE id::text = $1 AND deleted_at IS NULL`,
		strings.TrimSpace(accountID),
		region,
	)
	if err != nil {
		return err
	}
	if rows, err := result.RowsAffected(); err != nil {
		return err
	} else if rows == 0 {
		return ErrAccountNotFound
	}
	return nil
}

// SessionRelayHost returns the node hosting a session's runtime without
// consuming the relay token, so the edge's node can forward a phone's stream to
// a remote node that then validates and consumes the token itself.
func (s *Store) SessionRelayHost(ctx context.Context, sessionID, relayToken string) (string, error) {
	if !validUUIDs(sessionID) || strings.TrimSpace(relayToken) == "" {
		return "", sql.ErrNoRows
	}
	var hostID string
	err := s.db.QueryRowContext(ctx,
		`SELECT r.host_id
		   FROM sessions s
		   JOIN runtimes r ON r.id = s.runtime_id
		  WHERE s.id = $1
		    AND s.relay_token = $2
		    AND s.relay_token_consumed_at IS NULL
		    AND s.expires_at > NOW()
		    AND s.status IN ('pending', 'active')
		    AND r.deleted_at IS NULL
		    AND r.host_id IS NOT NULL`,
		strings.TrimSpace(sessionID),
		hashRelayToken(strings.TrimSpace(relayToken)),
	).Scan(&hostID)
	return hostID, err
}
