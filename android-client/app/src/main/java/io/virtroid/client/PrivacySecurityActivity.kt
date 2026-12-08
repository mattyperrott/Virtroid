package io.virtroid.client

import android.content.Context
import android.content.Intent
import android.os.Bundle
import android.widget.TextView
import androidx.appcompat.app.AppCompatActivity
import androidx.biometric.BiometricManager
import androidx.biometric.BiometricPrompt
import androidx.core.content.ContextCompat
import androidx.core.view.ViewCompat
import androidx.core.view.WindowCompat
import androidx.core.view.updatePadding
import androidx.lifecycle.lifecycleScope
import io.virtroid.client.data.AppLogStore
import io.virtroid.client.data.AppSettingsStore
import io.virtroid.client.data.SessionStore
import io.virtroid.client.databinding.ScreenPrivacySecurityBinding
import io.virtroid.client.security.AppLockStore
import io.virtroid.client.security.ClipboardAutoClear
import io.virtroid.client.security.ProtectedAlertDialogBuilder
import io.virtroid.client.security.applyScreenCaptureProtection
import io.virtroid.client.security.enableSecureWindow
import io.virtroid.client.security.promptPinCode
import io.virtroid.client.security.showConfirmation
import io.virtroid.client.ui.Notice
import io.virtroid.client.ui.SafeArea
import io.virtroid.client.ui.VirtroidSheet
import io.virtroid.client.update.UpdatePrompt
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneId
import java.time.format.DateTimeFormatter
import java.util.Locale
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

class PrivacySecurityActivity : AppCompatActivity() {
    private lateinit var binding: ScreenPrivacySecurityBinding
    private lateinit var appSettings: AppSettingsStore
    private lateinit var appLockStore: AppLockStore
    private lateinit var sessionStore: SessionStore
    private lateinit var appLogs: AppLogStore
    private var bindingSettings = false
    // Short enough for the telemetry's fixed value box: today's time of day
    // in the phone's 12- or 24-hour style, otherwise the date.
    private val todayFormatter by lazy {
        DateTimeFormatter.ofPattern(if (android.text.format.DateFormat.is24HourFormat(this)) "HH:mm" else "h:mm a")
    }
    private val olderDateFormatter = DateTimeFormatter.ofPattern("d MMM")

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        enableSecureWindow()
        binding = ScreenPrivacySecurityBinding.inflate(layoutInflater)
        setContentView(binding.root)
        WindowCompat.setDecorFitsSystemWindows(window, false)

        appSettings = AppSettingsStore(this)
        appLockStore = AppLockStore(this)
        sessionStore = SessionStore(this)
        appLogs = AppLogStore.get(this)

        ViewCompat.setOnApplyWindowInsetsListener(binding.privacyRoot) { view, insets ->
            val bars = insets.getInsets(SafeArea.bars())
            view.updatePadding(left = bars.left, top = bars.top, right = bars.right, bottom = bars.bottom)
            insets
        }

        binding.privacyBackButton.setOnClickListener { finish() }
        binding.autoLockTimerRow.setOnClickListener { chooseAutoLockTimer() }
        binding.failedAttemptsRow.setOnClickListener { chooseFailedAttemptsThreshold() }
        binding.uiInactivityTimeoutRow.setOnClickListener { chooseInactivityTimeout() }
        binding.appPermissionsRow.setOnClickListener {
            startActivity(PermissionsActivity.createIntent(this, settingsMode = true))
        }
        binding.forceClearCacheButton.setOnClickListener { forceClearCache() }
        binding.operatorVisibilityRow.setOnClickListener { showOperatorVisibility() }
        binding.checkForUpdatesButton.setOnClickListener { UpdatePrompt.check(this, quiet = false) }
        binding.appVersionText.text = getString(R.string.update_version, BuildConfig.VERSION_NAME)

        binding.requirePinSwitch.contentDescription = getString(R.string.privacy_require_pin_biometric)
        binding.biometricUnlockSwitch.contentDescription = getString(R.string.privacy_biometric_vault_unlock)
        binding.requireUnlockResumeSwitch.contentDescription = getString(R.string.privacy_require_unlock_resume)
        binding.blockScreenCaptureSwitch.contentDescription = getString(R.string.privacy_block_screen_capture)
        binding.autoClearClipboardSwitch.contentDescription = getString(R.string.privacy_auto_clear_clipboard)

        binding.requirePinSwitch.setOnCheckedChangeListener { _, checked ->
            if (!bindingSettings) {
                lifecycleScope.launch { setAppLockEnabled(checked) }
            }
        }
        binding.biometricUnlockSwitch.setOnCheckedChangeListener { _, checked ->
            if (!bindingSettings) {
                if (checked) {
                    enableBiometricUnlock()
                } else {
                    appLockStore.clearBiometricUnlock()
                    renderSettings()
                }
            }
        }
        binding.requireUnlockResumeSwitch.setOnCheckedChangeListener { _, checked ->
            if (!bindingSettings) {
                appSettings.requireUnlockOnResume = checked
                appLogs.info("Require unlock on app resume set to $checked", "settings")
            }
        }
        binding.blockScreenCaptureSwitch.setOnCheckedChangeListener { _, checked ->
            if (!bindingSettings) {
                appSettings.blockScreenCapture = checked
                applyScreenCaptureProtection()
                appLogs.info("Screen capture protection set to $checked", "privacy")
                renderTelemetry()
            }
        }
        binding.autoClearClipboardSwitch.setOnCheckedChangeListener { _, checked ->
            if (!bindingSettings) {
                appSettings.autoClearClipboard = checked
                if (!checked) {
                    ClipboardAutoClear.get(this).cancel()
                }
                appLogs.info("Auto-clear clipboard set to $checked", "privacy")
            }
        }

        renderSettings()
        appLogs.info("Privacy settings screen opened", "settings")
    }

    override fun onResume() {
        super.onResume()
        renderTelemetry()
    }

    private fun renderSettings() {
        bindingSettings = true
        val lockConfigured = appLockStore.hasCredential()
        val lockEnabled = appLockStore.isEnabled() && lockConfigured
        binding.requirePinSwitch.isChecked = lockEnabled
        binding.biometricUnlockSwitch.isEnabled = lockEnabled &&
            appLockStore.mode == AppLockStore.LockMode.PIN &&
            appLockStore.isUnlocked()
        binding.biometricUnlockSwitch.isChecked = appSettings.biometricUnlockEnabled &&
            appLockStore.canUseBiometricUnlock()
        binding.requireUnlockResumeSwitch.isChecked = appSettings.requireUnlockOnResume
        binding.blockScreenCaptureSwitch.isChecked = appSettings.blockScreenCapture
        binding.autoClearClipboardSwitch.isChecked = appSettings.autoClearClipboard
        binding.autoLockTimerValue.text = appSettings.autoLockLabel()
        binding.autoLockTimerRow.contentDescription = getString(
            R.string.accessibility_setting_value,
            getString(R.string.privacy_auto_lock_timer),
            binding.autoLockTimerValue.text,
        )
        binding.failedAttemptsValue.text = getString(
            R.string.privacy_failed_attempts_value,
            appSettings.failedAttemptsThreshold,
        )
        binding.failedAttemptsRow.contentDescription = getString(
            R.string.accessibility_setting_value,
            getString(R.string.privacy_failed_attempts_backoff),
            binding.failedAttemptsValue.text,
        )
        binding.uiInactivityTimeoutValue.text = appSettings.uiInactivityLabel()
        binding.uiInactivityTimeoutRow.contentDescription = getString(
            R.string.accessibility_setting_value,
            getString(R.string.privacy_ui_inactivity_timeout),
            binding.uiInactivityTimeoutValue.text,
        )
        bindingSettings = false
        renderTelemetry()
    }

    private fun renderTelemetry() {
        val lockConfigured = appLockStore.hasCredential()
        val lockEnabled = appLockStore.isEnabled() && lockConfigured
        binding.appLockStatusValue.text = when {
            lockEnabled -> getString(R.string.privacy_telemetry_secured)
            lockConfigured -> getString(R.string.privacy_telemetry_disabled)
            else -> getString(R.string.privacy_telemetry_setup_needed)
        }
        binding.appLockStatusValue.showProtected(lockEnabled)
        val captureBlocked = appSettings.blockScreenCapture
        binding.screenshotProtectionValue.text = if (captureBlocked) {
            getString(R.string.privacy_telemetry_active)
        } else {
            getString(R.string.privacy_telemetry_off)
        }
        binding.screenshotProtectionValue.showProtected(captureBlocked)
        val linked = sessionStore.hasAccess()
        binding.trustedDeviceValue.text = if (linked) {
            getString(R.string.privacy_telemetry_verified)
        } else {
            getString(R.string.privacy_telemetry_unlinked)
        }
        binding.trustedDeviceValue.showProtected(linked)
        binding.lastUnlockValue.text = telemetryTime(appLockStore.lastUnlockAtMs())
        binding.lastSessionEndValue.text = telemetryTime(appSettings.lastSessionEndAtMs())
    }

    /** Lime while the protection a status names is on, muted while it isn't. */
    private fun TextView.showProtected(on: Boolean) {
        setTextColor(getColor(if (on) R.color.v_accent else R.color.v_text_muted))
    }

    /** A recorded time: today's as a time of day, older ones as their date. */
    private fun telemetryTime(epochMs: Long): String {
        if (epochMs <= 0L) return getString(R.string.privacy_telemetry_never)
        val time = Instant.ofEpochMilli(epochMs).atZone(ZoneId.systemDefault())
        val formatter = if (time.toLocalDate() == LocalDate.now()) todayFormatter else olderDateFormatter
        return formatter.format(time).uppercase(Locale.getDefault())
    }

    private suspend fun setAppLockEnabled(enabled: Boolean) {
        if (!enabled) {
            showConfirmation(
                title = getString(R.string.privacy_disable_app_lock_title),
                message = getString(R.string.privacy_disable_app_lock_body),
                confirmLabel = getString(R.string.privacy_disable_app_lock_confirm),
                onCancelled = ::renderSettings,
                onConfirmed = {
                    appLockStore.setEnabled(false)
                    appLogs.warn("App lock disabled", "auth")
                    renderSettings()
                },
            )
            return
        }

        if (!appLockStore.hasCredential()) {
            val pin = collectPinSetup()
            if (pin.isNullOrBlank()) {
                renderSettings()
                return
            }
            runCatching {
                // Two 210,000-iteration PBKDF2 derivations: not on the main thread.
                withContext(Dispatchers.Default) {
                    appLockStore.saveCredential(AppLockStore.LockMode.PIN, pin)
                }
            }.onFailure { error ->
                appLogs.error("App lock setup failed: ${error.message}", "auth")
                toast(getString(R.string.privacy_app_lock_setup_failed))
                renderSettings()
                return
            }
        }
        appLockStore.setEnabled(true)
        appSettings.biometricUnlockEnabled = false
        appLogs.info("App lock enabled", "auth")
        renderSettings()
    }

    private fun enableBiometricUnlock() {
        if (!appLockStore.isEnabled() || !appLockStore.hasCredential() || !appLockStore.isUnlocked()) {
            toast(getString(R.string.lock_biometric_vault_unavailable))
            renderSettings()
            return
        }
        if (BiometricManager.from(this).canAuthenticate(BIOMETRIC_AUTHENTICATORS) !=
            BiometricManager.BIOMETRIC_SUCCESS
        ) {
            toast(getString(R.string.privacy_biometric_not_available))
            renderSettings()
            return
        }
        val cipher = appLockStore.biometricEncryptCipher()
        if (cipher == null) {
            toast(getString(R.string.privacy_biometric_enable_failed))
            renderSettings()
            return
        }

        val prompt = BiometricPrompt(
            this,
            ContextCompat.getMainExecutor(this),
            object : BiometricPrompt.AuthenticationCallback() {
                override fun onAuthenticationSucceeded(result: BiometricPrompt.AuthenticationResult) {
                    super.onAuthenticationSucceeded(result)
                    val authenticatedCipher = result.cryptoObject?.cipher
                    if (authenticatedCipher == null || !appLockStore.saveBiometricVaultKey(authenticatedCipher)) {
                        toast(getString(R.string.privacy_biometric_enable_failed))
                    }
                    renderSettings()
                }

                override fun onAuthenticationError(errorCode: Int, errString: CharSequence) {
                    super.onAuthenticationError(errorCode, errString)
                    renderSettings()
                }

                override fun onAuthenticationFailed() {
                    super.onAuthenticationFailed()
                    appLogs.warn("Biometric setup attempt failed", "auth")
                }
            },
        )
        prompt.authenticate(
            BiometricPrompt.PromptInfo.Builder()
                .setTitle(getString(R.string.privacy_biometric_vault_unlock))
                .setSubtitle(getString(R.string.privacy_biometric_vault_unlock_body))
                .setNegativeButtonText(getString(R.string.biometric_unlock_use_pin))
                .setAllowedAuthenticators(BIOMETRIC_AUTHENTICATORS)
                .build(),
            BiometricPrompt.CryptoObject(cipher),
        )
    }

    private suspend fun collectPinSetup(): String? {
        val first = promptPinCode(
            title = getString(R.string.lock_pin_prompt),
            hint = getString(R.string.privacy_pin_setup_body),
        )?.trim().orEmpty()
        if (!first.matches(Regex("\\d{${AppLockStore.NEW_PIN_LENGTH}}"))) {
            toast(getString(R.string.lock_pin_invalid_format))
            return null
        }
        val second = promptPinCode(
            title = getString(R.string.lock_pin_confirm_prompt),
            hint = getString(R.string.lock_pin_confirm_prompt),
        )?.trim().orEmpty()
        if (first != second) {
            toast(getString(R.string.lock_pin_mismatch))
            return null
        }
        return first
    }

    private fun chooseAutoLockTimer() {
        val labels = AppSettingsStore.AUTO_LOCK_OPTIONS.map { it.first }.toTypedArray()
        val checked = AppSettingsStore.AUTO_LOCK_OPTIONS.indexOfFirst { it.second == appSettings.autoLockTimeoutMs }
            .coerceAtLeast(0)
        ProtectedAlertDialogBuilder(this)
            .setTitle(getString(R.string.privacy_auto_lock_timer))
            .setSingleChoiceItems(labels, checked) { dialog, which ->
                appSettings.autoLockTimeoutMs = AppSettingsStore.AUTO_LOCK_OPTIONS[which].second
                appLogs.info("Auto-lock timer set to ${AppSettingsStore.AUTO_LOCK_OPTIONS[which].first}", "settings")
                dialog.dismiss()
                renderSettings()
            }
            .show()
    }

    private fun chooseFailedAttemptsThreshold() {
        val values = listOf(3, 5, 10)
        val labels = values.map { getString(R.string.privacy_failed_attempts_value, it) }.toTypedArray()
        val checked = values.indexOf(appSettings.failedAttemptsThreshold).coerceAtLeast(1)
        ProtectedAlertDialogBuilder(this)
            .setTitle(getString(R.string.privacy_failed_attempts_backoff))
            .setSingleChoiceItems(labels, checked) { dialog, which ->
                appSettings.failedAttemptsThreshold = values[which]
                appLogs.info("Failed attempts threshold set to ${values[which]}", "settings")
                dialog.dismiss()
                renderSettings()
            }
            .show()
    }

    private fun chooseInactivityTimeout() {
        val labels = AppSettingsStore.INACTIVITY_OPTIONS.map { it.first }.toTypedArray()
        val checked = AppSettingsStore.INACTIVITY_OPTIONS.indexOfFirst { it.second == appSettings.uiInactivityTimeoutMs }
            .coerceAtLeast(1)
        ProtectedAlertDialogBuilder(this)
            .setTitle(getString(R.string.privacy_ui_inactivity_timeout))
            .setSingleChoiceItems(labels, checked) { dialog, which ->
                appSettings.uiInactivityTimeoutMs = AppSettingsStore.INACTIVITY_OPTIONS[which].second
                appLogs.info("UI inactivity timeout set to ${AppSettingsStore.INACTIVITY_OPTIONS[which].first}", "settings")
                dialog.dismiss()
                renderSettings()
            }
            .show()
    }

    /** What the people running Virtroid can and can't see, today. */
    private fun showOperatorVisibility() {
        VirtroidSheet(this)
            .title(getString(R.string.privacy_operator_visibility_title))
            .row(R.drawable.ic_eye_off, getString(R.string.operator_visibility_screen_title), getString(R.string.operator_visibility_screen_body))
            .row(R.drawable.ic_lock, getString(R.string.operator_visibility_memory_title), getString(R.string.operator_visibility_memory_body))
            .row(R.drawable.ic_hexagon, getString(R.string.operator_visibility_storage_title), getString(R.string.operator_visibility_storage_body))
            .row(R.drawable.ic_key, getString(R.string.operator_visibility_key_title), getString(R.string.operator_visibility_key_body))
            .row(R.drawable.ic_account, getString(R.string.operator_visibility_metadata_title), getString(R.string.operator_visibility_metadata_body))
            .note(getString(R.string.operator_visibility_note))
            .primary(getString(R.string.storage_info_close)) {}
            .show()
    }

    private fun forceClearCache() {
        val result = appSettings.clearSafeLocalCache()
        if (appSettings.autoClearClipboard) {
            appSettings.clearClipboard()
        }
        if (result.failedTargets.isEmpty()) {
            appLogs.info("Local cache cleared (${result.deletedItems} items)", "privacy")
            toast(getString(R.string.privacy_cache_cleared))
        } else {
            appLogs.error("Cache clear partial failure: ${result.failedTargets.joinToString()}", "privacy")
            toast(getString(R.string.privacy_cache_clear_failed))
        }
    }

    private fun toast(message: String) {
        Notice.show(this, message)
    }

    companion object {
        private const val BIOMETRIC_AUTHENTICATORS = BiometricManager.Authenticators.BIOMETRIC_STRONG

        fun createIntent(context: Context): Intent {
            return Intent(context, PrivacySecurityActivity::class.java)
        }
    }
}
