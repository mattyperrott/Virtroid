package io.virtroid.client

import android.os.Bundle
import android.view.LayoutInflater
import android.view.View
import android.view.WindowManager
import android.widget.LinearLayout
import android.widget.TextView
import androidx.appcompat.app.AppCompatActivity
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat
import androidx.core.view.WindowInsetsControllerCompat
import androidx.core.view.isInvisible
import androidx.core.view.isVisible
import com.google.android.material.dialog.MaterialAlertDialogBuilder
import io.virtroid.client.databinding.RuntimeCardBinding
import io.virtroid.client.ui.VirtroidMotion

class UiPreviewActivity : AppCompatActivity() {
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        WindowCompat.setDecorFitsSystemWindows(window, false)
        window.addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
        WindowInsetsControllerCompat(window, window.decorView).apply {
            hide(WindowInsetsCompat.Type.statusBars() or WindowInsetsCompat.Type.navigationBars())
            systemBarsBehavior = WindowInsetsControllerCompat.BEHAVIOR_SHOW_TRANSIENT_BARS_BY_SWIPE
        }

        val screen = intent.getStringExtra(EXTRA_SCREEN)
        when (screen) {
            "welcome_live" -> {
                startActivity(android.content.Intent(this, WelcomeActivity::class.java))
                finish()
                return
            }
            "permissions_live" -> {
                startActivity(PermissionsActivity.createIntent(this))
                finish()
                return
            }
            "privacy_security_live" -> {
                startActivity(PrivacySecurityActivity.createIntent(this))
                finish()
                return
            }
            "system_logs" -> {
                startActivity(SystemLogsActivity.createIntent(this))
                finish()
                return
            }
            "alert_dialog" -> {
                setContentView(R.layout.screen_my_runtimes)
                window.decorView.post {
                    MaterialAlertDialogBuilder(this)
                        .setTitle(getString(R.string.session_prepare_failed_title))
                        .setMessage(
                            "Reconcile failed: selected app package identity verification failed: " +
                                "installed artifact did not provide the expected package: org.fdroid.basic",
                        )
                        .setNegativeButton(getString(R.string.controls_cancel), null)
                        .setPositiveButton(getString(R.string.session_prepare_retry), null)
                        .show()
                }
                return
            }
            "identity_password_dialog" -> {
                showPreviewDialog(R.layout.dialog_identity_password_setup)
                return
            }
            "identity_recovery_dialog" -> {
                showPreviewDialog(R.layout.dialog_identity_recovery)
                return
            }
            "secure_text_entry_dialog" -> {
                showPreviewDialog(R.layout.dialog_secure_text_entry)
                return
            }
        }
        val layout = when (screen) {
            "welcome" -> R.layout.screen_welcome
            "identity_provisioning" -> R.layout.screen_identity_provisioning
            "permissions" -> R.layout.screen_permissions
            "pin_authentication" -> R.layout.screen_pin_authentication
            "my_runtimes" -> R.layout.screen_my_runtimes
            "create_session" -> R.layout.screen_create_session
            "account_identity" -> R.layout.screen_account_identity
            "app_install" -> R.layout.screen_app_install
            "camera_capture" -> R.layout.screen_camera_capture
            "session_controls" -> R.layout.screen_session_controls
            "session_viewer" -> R.layout.screen_session_viewer
            "privacy_security" -> R.layout.screen_privacy_security
            "system_logs" -> R.layout.screen_system_logs
            "system_logs_static" -> R.layout.screen_system_logs
            else -> R.layout.screen_my_runtimes
        }
        setContentView(layout)
        window.decorView.post {
            window.clearFlags(WindowManager.LayoutParams.FLAG_SECURE)
        }
        when (screen) {
            "my_runtimes" -> previewRuntimes()
            "pin_authentication" -> {
                findViewById<View>(R.id.button_fingerprint)?.isInvisible = true
            }
        }
    }

    private fun showPreviewDialog(layoutRes: Int) {
        setContentView(R.layout.screen_identity_provisioning)
        window.decorView.post {
            MaterialAlertDialogBuilder(this)
                .setView(layoutInflater.inflate(layoutRes, null, false))
                .show()
        }
    }

    private fun previewRuntimes() {
        findViewById<TextView>(R.id.runtimeEmptyText)?.isVisible = false
        val container = findViewById<LinearLayout>(R.id.runtimeListContainer) ?: return
        container.removeAllViews()
        val inflater = LayoutInflater.from(this)
        container.addView(
            RuntimeCardBinding.inflate(inflater, container, false).apply {
                runtimeTitleText.text = getString(R.string.session_title_fallback)
                runtimeSubtitleText.text = "Online"
                runtimeStatusDot.setBackgroundResource(R.drawable.bg_dot_accent)
                runtimeStatOneValue.text = getString(R.string.runtime_stat_load_unknown)
                runtimeStatTwoValue.text = getString(R.string.runtime_stat_load_unknown)
                runtimeStatThreeValue.text = getString(R.string.runtime_stat_load_unknown)
                runtimeProvisioningFrame.isVisible = true
                runtimeStatsRow.isVisible = true
                liveRuntimeActionRow.isVisible = true
                startRuntimeButton.isVisible = false
                stopRuntimeButton.isVisible = true
            }.root,
        )
        container.addView(
            RuntimeCardBinding.inflate(inflater, container, false).apply {
                runtimeTitleText.text = getString(R.string.session_title_fallback)
                runtimeSubtitleText.text = "Off"
                runtimeStatusDot.setBackgroundResource(R.drawable.bg_dot_muted)
                runtimeProvisioningFrame.isVisible = false
                startRuntimeButton.isVisible = true
                stopRuntimeButton.isVisible = false
            }.root,
        )
        container.addView(
            RuntimeCardBinding.inflate(inflater, container, false).apply {
                runtimeTitleText.text = getString(R.string.session_title_fallback)
                runtimeSubtitleText.text = getString(R.string.runtime_connectivity_starting)
                runtimeStatusDot.setBackgroundResource(R.drawable.bg_dot_amber)
                runtimeProvisioningFrame.isVisible = true
                runtimeStatsRow.isVisible = false
                liveRuntimeActionRow.isVisible = false
                runtimeProvisioningLogContainer.isVisible = true
                startRuntimeButton.isVisible = true
                stopRuntimeButton.isVisible = false
                runtimeSettingsButton.isEnabled = false
                VirtroidMotion.setBusy(startRuntimeButton, true)
            }.root,
        )
    }

    companion object {
        private const val EXTRA_SCREEN = "screen"
    }
}
