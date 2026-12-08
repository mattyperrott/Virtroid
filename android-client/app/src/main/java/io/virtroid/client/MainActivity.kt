package io.virtroid.client

import android.app.KeyguardManager
import android.content.Context
import android.content.Intent
import android.content.res.ColorStateList
import android.os.Bundle
import android.os.SystemClock
import android.view.LayoutInflater
import android.view.View
import android.view.WindowManager
import android.widget.ImageView
import androidx.activity.OnBackPressedCallback
import androidx.appcompat.app.AppCompatActivity
import androidx.core.view.ViewCompat
import androidx.core.view.WindowCompat
import androidx.core.view.isVisible
import androidx.core.view.updatePadding
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.lifecycleScope
import androidx.lifecycle.repeatOnLifecycle
import androidx.lifecycle.withResumed
import androidx.lifecycle.withStarted
import io.virtroid.client.api.EntitlementSummary
import io.virtroid.client.api.RuntimeState
import io.virtroid.client.api.RuntimeSummary
import io.virtroid.client.api.RuntimeUpdate
import io.virtroid.client.api.VirtroidApi
import io.virtroid.client.data.ActiveSessionStore
import io.virtroid.client.data.AppLogStore
import io.virtroid.client.data.AppSettingsStore
import io.virtroid.client.data.SessionStore
import io.virtroid.client.databinding.RuntimeCardBinding
import io.virtroid.client.databinding.ScreenMyRuntimesBinding
import io.virtroid.client.device.DeviceRuntimeProfile
import io.virtroid.client.push.NotificationRelayManager
import io.virtroid.client.security.AppLockStore
import io.virtroid.client.security.BlobKeyEnvelopeCrypto
import io.virtroid.client.security.ConfidentialRuntimeGuard
import io.virtroid.client.security.IdentityKeyManager
import io.virtroid.client.security.IdentityPasswordStore
import io.virtroid.client.security.ProtectedAlertDialogBuilder
import io.virtroid.client.security.SnapshotRollbackGuard
import io.virtroid.client.security.enableSecureWindow
import io.virtroid.client.security.promptIdentityPassword
import io.virtroid.client.security.showConfirmation
import io.virtroid.client.security.unlockAccountKeyWithBiometric
import io.virtroid.client.ui.LiveSweep
import io.virtroid.client.ui.Notice
import io.virtroid.client.ui.SafeArea
import io.virtroid.client.ui.TabBar
import io.virtroid.client.ui.ViewerTransition
import io.virtroid.client.ui.VirtroidMotion
import io.virtroid.client.update.UpdatePrompt
import java.io.IOException
import java.time.Duration
import java.time.Instant
import java.time.OffsetDateTime
import java.time.format.DateTimeFormatter
import java.util.Locale
import kotlin.math.max
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch

class MainActivity : AppCompatActivity() {
    private lateinit var binding: ScreenMyRuntimesBinding

    private val api = VirtroidApi()
    private lateinit var sessionStore: SessionStore
    private lateinit var activeSessionStore: ActiveSessionStore
    private lateinit var identityPasswordStore: IdentityPasswordStore
    private lateinit var identityKeyManager: IdentityKeyManager
    private lateinit var snapshotRollbackGuard: SnapshotRollbackGuard
    private val confidentialRuntimeGuard by lazy { ConfidentialRuntimeGuard(this) }
    private lateinit var appLogs: AppLogStore
    private lateinit var appSettings: AppSettingsStore
    private val timestampFormatter = DateTimeFormatter.ofPattern("MMM d HH:mm", Locale.US)
    private var runtimePollJob: Job? = null
    private var refreshJob: Job? = null
    private var connectJob: Job? = null
    private var refreshSaysErrors = false
    // The runtime being connected to, whose button shows it.
    private var connectingRuntimeId: String? = null
    private val runtimeProvisioningStartedAtMs = mutableMapOf<String, Long>()
    private val runtimeProvisioningLogMessages = mutableMapOf<String, List<String>>()
    // Runtimes waiting for their private server, and what the server last said.
    private val runtimeHostProgress = mutableMapOf<String, RuntimeHostProgress>()
    private val runtimeHostEvents = mutableMapOf<String, List<String>>()
    // Runtimes whose private server is being started only to erase them.
    private val runtimeHostDeletions = mutableSetOf<String>()
    // A delete the controls screen handed over before the list loaded.
    private var pendingDeleteRuntimeId: String? = null
    private val reportedRuntimeErrors = mutableMapOf<String, String>()
    // The cards on screen, kept from one refresh to the next so what changes
    // can move, and a tap under way or TalkBack's place survives a refresh.
    private val runtimeCards = mutableMapOf<String, RuntimeCard>()
    // False until the list has come once: until then its outline stands in for it.
    private var listLoaded = false
    // Null until the log's first count: that one is not news.
    private var shownBadgeCount: Int? = null
    private val locallyStoppingRuntimeIds = mutableSetOf<String>()
    private val locallyStoppingRuntimeStartedAtMs = mutableMapOf<String, Long>()
    private var latestEntitlement: EntitlementSummary? = null
    private var latestRuntimes: List<RuntimeSummary> = emptyList()
    private var latestRuntimeStates: Map<String, RuntimeState> = emptyMap()

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        enableSecureWindow()
        binding = ScreenMyRuntimesBinding.inflate(layoutInflater)
        setContentView(binding.root)
        WindowCompat.setDecorFitsSystemWindows(window, false)

        sessionStore = SessionStore(this)
        activeSessionStore = ActiveSessionStore(this)
        identityPasswordStore = IdentityPasswordStore(this)
        identityKeyManager = IdentityKeyManager(this, api)
        snapshotRollbackGuard = SnapshotRollbackGuard(this)
        appLogs = AppLogStore.get(this)
        appSettings = AppSettingsStore(this)
        NotificationRelayManager(this).ensureRegistered()
        if (sessionStore.baseUrl.isBlank()) {
            sessionStore.baseUrl = DEFAULT_CONTROL_PLANE_URL
        }

        ViewCompat.setOnApplyWindowInsetsListener(binding.mainContentLayout) { view, insets ->
            val bars = insets.getInsets(SafeArea.bars())
            // The header's own padding spaces it from the top.
            view.updatePadding(
                left = 24 + bars.left,
                top = bars.top,
                right = 24 + bars.right,
                bottom = 112 + bars.bottom,
            )
            insets
        }

        binding.bottomNav.setTabs(
            listOf(binding.runtimesNavButton, binding.accountNavButton, binding.logsNavButton, binding.settingsNavButton),
            first = binding.runtimesNavButton,
        )
        binding.notificationButton.setOnClickListener { openTab(binding.logsNavButton, SystemLogsActivity.createIntent(this)) }
        binding.createRuntimeButton.setOnClickListener {
            openNewRuntime()
        }
        binding.runtimesNavButton.setOnClickListener { refreshRuntimes() }
        binding.runtimePull.canPull = { !binding.runtimeSkeleton.isLoading }
        binding.runtimePull.onRefresh = ::refreshFromPull
        ViewCompat.addAccessibilityAction(binding.runtimeScroll, getString(R.string.home_refresh)) { _, _ ->
            refreshRuntimes()
            true
        }
        binding.accountNavButton.setOnClickListener {
            openTab(binding.accountNavButton, AccountIdentityActivity.createIntent(this))
        }
        binding.logsNavButton.setOnClickListener {
            openTab(binding.logsNavButton, SystemLogsActivity.createIntent(this))
        }
        binding.trialBannerText.setOnClickListener { startActivity(WalletActivity.createIntent(this)) }
        binding.settingsNavButton.setOnClickListener {
            openTab(binding.settingsNavButton, PrivacySecurityActivity.createIntent(this))
        }
        lifecycleScope.launch {
            repeatOnLifecycle(Lifecycle.State.STARTED) {
                appLogs.entries.collect {
                    updateNotificationBadge()
                }
            }
        }

        // A live viewer waits behind the list: Back leaves the app, as it does
        // without one, instead of returning to it.
        onBackPressedDispatcher.addCallback(this, leaveApp)
        handleRuntimeLifecycleIntent(intent)
        if (savedInstanceState == null) {
            // Not when recreated: the delete already ran.
            handleRuntimeDeleteIntent(intent)
            UpdatePrompt.check(this, quiet = true)
        }
        refreshRuntimes()
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        handleRuntimeLifecycleIntent(intent)
        handleRuntimeDeleteIntent(intent)
        refreshRuntimes(showBusy = false)
    }

    override fun onResume() {
        super.onResume()
        // Not onStart: covered only briefly, Android may not have stopped this screen.
        leaveApp.isEnabled = SessionActivity.liveSessionId != null
        ViewerTransition.enterList(this) { runtimeCards[it]?.binding?.root }
        NotificationRelayManager(this).ensureRegistered()
        refreshRuntimes(showBusy = false)
        // Home from a tab's screen, once the bar can be seen again.
        binding.bottomNav.postDelayed(slideHome, SLIDE_HOME_AFTER_MS)
    }

    override fun onStop() {
        ViewerTransition.finish(this)
        super.onStop()
    }

    private val leaveApp = object : OnBackPressedCallback(false) {
        override fun handleOnBackPressed() {
            moveTaskToBack(true)
        }
    }

    private val slideHome = Runnable { binding.bottomNav.select(binding.runtimesNavButton) }

    /** Opens a tab's screen, the bar's highlight on its way there. */
    private fun openTab(tab: ImageView, intent: Intent) {
        binding.bottomNav.removeCallbacks(slideHome)
        binding.bottomNav.select(tab, TabBar.SLIDE_AWAY_MS)
        startActivity(intent)
    }

    override fun onPause() {
        binding.bottomNav.removeCallbacks(slideHome)
        runtimePollJob?.cancel()
        runtimePollJob = null
        super.onPause()
    }

    override fun onDestroy() {
        runtimePollJob?.cancel()
        refreshJob?.cancel()
        connectJob?.cancel()
        super.onDestroy()
    }

    /** A pull shows its own progress; what goes wrong is still said. */
    private fun refreshFromPull() {
        refreshRuntimes(showBusy = false, showErrors = true)
        val refresh = refreshJob
        if (refresh?.isActive == true) {
            refresh.invokeOnCompletion { binding.runtimePull.post(binding.runtimePull::finish) }
        } else {
            binding.runtimePull.finish()
        }
    }

    private fun refreshRuntimes(showBusy: Boolean = true, showErrors: Boolean = showBusy) {
        if (refreshJob?.isActive == true) {
            // Asked for now: what goes wrong in the one under way is said.
            if (showErrors) refreshSaysErrors = true
            return
        }
        // The device key signs only while the phone is unlocked; the list
        // refreshes again when the screen comes back.
        if (getSystemService(KeyguardManager::class.java)?.isDeviceLocked == true) {
            return
        }
        val accountId = sessionStore.accountId
        val deviceId = sessionStore.deviceId
        if (accountId.isNullOrBlank() || deviceId.isNullOrBlank()) {
            // Locked, not missing: the unlock screen is opening (the app locks
            // as this screen resumes), and this refreshes again after it.
            if (AppLockStore(this).isLocked()) {
                return
            }
            startActivity(Intent(this, OnboardingActivity::class.java))
            finish()
            return
        }

        val baseUrl = currentBaseUrl()
        if (showBusy) {
            setBusy(true, getString(R.string.status_refreshing))
        }

        refreshSaysErrors = showErrors
        if (!listLoaded) binding.runtimeSkeleton.startLoading()

        refreshJob = lifecycleScope.launch {
            runCatching {
                if (showBusy) appLogs.info("Refreshing runtime list", "runtime")
                val entitlement = api.getEntitlement(baseUrl, accountId, deviceId)
                val runtimeStates = api.listRuntimeStates(baseUrl, accountId, deviceId)
                runtimeStates.forEach { snapshotRollbackGuard.verifyAndRecord(accountId, it.runtime) }
                val runtimes = runtimeStates.map { it.runtime }
                val stateByRuntimeId = runtimeStates.associateBy { it.runtime.id }
                reconcileStoredActiveSession(baseUrl, accountId, deviceId)
                updateProvisioningMetadata(baseUrl, accountId, deviceId, runtimes, stateByRuntimeId)
                RuntimeListState(runtimeStates, entitlement)
            }.onSuccess { state ->
                latestEntitlement = state.entitlement
                state.runtimeStates
                    .map { it.runtime }
                    .filter { runtime ->
                        val runtimeState = state.runtimeStates.firstOrNull { it.runtime.id == runtime.id }
                        runtime.isStoppedForSession() ||
                            runtimeState?.effectiveState.equals("stopped", ignoreCase = true)
                    }
                    .forEach { clearRuntimeLocallyStopping(it.id) }
                renderRuntimeStates(state.runtimeStates, state.entitlement)
                if (showBusy) {
                    setBusy(false)
                }
                startPendingDelete()
            }.onFailure { error ->
                // The screen closed while it waited: nothing failed.
                if (error is CancellationException) return@onFailure
                stopSkeleton()
                appLogs.error(error.message ?: getString(R.string.status_error), "runtime")
                if (showBusy) {
                    setBusy(false)
                }
                if (refreshSaysErrors) {
                    showError(error)
                }
            }
            refreshJob = null
        }
    }

    private suspend fun reconcileStoredActiveSession(
        baseUrl: String,
        accountId: String,
        deviceId: String,
    ) {
        val activeSession = activeSessionStore.load() ?: return
        if (
            activeSession.accountId != accountId ||
            activeSession.deviceId != deviceId ||
            activeSession.baseUrl.trimEnd('/') != baseUrl.trimEnd('/') ||
            activeSession.sessionId.isBlank()
        ) {
            activeSessionStore.clear()
            appLogs.warn("Cleared active session because it no longer matches this device", "session")
            return
        }

        runCatching {
            api.getSessionState(baseUrl, accountId, deviceId, activeSession.runtimeId, activeSession.sessionId)
        }.onSuccess {
            if (it.canResumeRuntime(activeSession.runtimeId)) {
                activeSessionStore.touch(activeSession.sessionId)
            } else {
                appSettings.recordSessionEnd(AppSettingsStore.SESSION_END_SERVER)
                activeSessionStore.clear()
                appLogs.warn("Cleared active session because backend state is ${it.effectiveStatus}", "session")
            }
        }.onFailure { error ->
            if (error.isGoneSessionResponse()) {
                appSettings.recordSessionEnd(AppSettingsStore.SESSION_END_SERVER)
                activeSessionStore.clear()
                appLogs.warn("Cleared stale active session after backend reported it gone: ${error.message}", "session")
            } else {
                appLogs.warn("Active session heartbeat unavailable during refresh: ${error.message}", "session")
            }
        }
    }

    private fun renderRuntimeStates(runtimeStates: List<RuntimeState>, entitlement: EntitlementSummary? = latestEntitlement) {
        renderRuntimes(
            runtimes = runtimeStates.map { it.runtime },
            entitlement = entitlement,
            stateByRuntimeId = runtimeStates.associateBy { it.runtime.id },
        )
    }

    private fun renderRuntimes(
        runtimes: List<RuntimeSummary>,
        entitlement: EntitlementSummary? = latestEntitlement,
        stateByRuntimeId: Map<String, RuntimeState> = latestRuntimeStates,
    ) {
        latestEntitlement = entitlement
        latestRuntimes = runtimes
        latestRuntimeStates = stateByRuntimeId
        val trialBanner = entitlement?.trialBanner(this)
        val cardStates = runtimes.associate { it.id to runtimeCardState(it, stateByRuntimeId[it.id]) }
        // Only when something appears, leaves or changes size, not on every refresh.
        val firstCards = runtimeCards.isEmpty()
        val layoutChanges = cardStates.keys.toList() != runtimeCards.keys.toList() ||
            cardStates.any { (id, state) -> runtimeCards[id]?.state?.hasSameLayout(state) == false } ||
            binding.trialBannerText.isVisible != (trialBanner != null)
        val outlined = binding.runtimeSkeleton.isLoading
        listLoaded = true
        if (outlined) {
            stopSkeleton()
        } else if (layoutChanges && !firstCards && lifecycle.currentState.isAtLeast(Lifecycle.State.RESUMED)) {
            VirtroidMotion.animateChanges(binding.mainContentLayout)
        }
        binding.trialBannerText.isVisible = trialBanner != null
        binding.trialBannerText.text = trialBanner.orEmpty()
        binding.runtimeEmptyText.isVisible = runtimes.isEmpty()
        binding.runtimeEmptyText.text = if (runtimes.isEmpty()) {
            entitlement?.createRuntimeBlockedMessage(this) ?: getString(R.string.home_empty_subtitle)
        } else {
            getString(R.string.home_empty_subtitle)
        }
        (runtimeCards.keys - cardStates.keys).forEach { id ->
            runtimeCards.remove(id)?.let { binding.runtimeListContainer.removeView(it.binding.root) }
        }

        val inflater = LayoutInflater.from(this)
        val newCards = mutableListOf<View>()
        runtimes.forEachIndexed { index, runtime ->
            // Taken out and put back, so the map keeps the list's order.
            val kept = runtimeCards.remove(runtime.id)
            val card = kept ?: RuntimeCard(RuntimeCardBinding.inflate(inflater, binding.runtimeListContainer, false))
            runtimeCards[runtime.id] = card
            bindRuntimeCard(card, runtime, cardStates.getValue(runtime.id))
            showConnecting(card, runtime.id)
            val root = card.binding.root
            if (binding.runtimeListContainer.getChildAt(index) !== root) {
                binding.runtimeListContainer.removeView(root)
                binding.runtimeListContainer.addView(root, index)
            }
            if (kept == null) newCards += root
        }
        // Out of the outline, cards fade in where it was.
        if (firstCards && !outlined) {
            VirtroidMotion.riseIn(newCards)
        }
        updateRuntimePolling(runtimes)
    }

    /** Takes the loading outline away; what changes with it fades and moves into place. */
    private fun stopSkeleton() {
        if (!binding.runtimeSkeleton.isLoading) return
        if (lifecycle.currentState.isAtLeast(Lifecycle.State.RESUMED)) {
            VirtroidMotion.animateChanges(binding.mainContentLayout, overlap = true)
        }
        binding.runtimeSkeleton.stopLoading()
    }

    private fun mergeRuntimeState(state: RuntimeState) {
        latestRuntimeStates = latestRuntimeStates + (state.runtime.id to state)
        mergeRuntimeSnapshot(state.runtime)
    }

    private fun mergeRuntimeSnapshot(runtime: RuntimeSummary) {
        if (latestRuntimes.isEmpty()) {
            latestRuntimes = listOf(runtime)
        } else {
            var replaced = false
            latestRuntimes = latestRuntimes.map {
                if (it.id == runtime.id) {
                    replaced = true
                    runtime
                } else {
                    it
                }
            }
            if (!replaced) {
                latestRuntimes = listOf(runtime) + latestRuntimes
            }
        }
        renderRuntimes(latestRuntimes)
    }

    /** What the card of [runtime] shows now; also keeps the local stopping and progress markers up to date. */
    private fun runtimeCardState(runtime: RuntimeSummary, state: RuntimeState?): RuntimeCardState {
        val effectiveState = state?.effectiveState.orEmpty()
        val backendConnectable = state?.canConnectRuntime(runtime.id) == true
        if (runtime.isStoppedForSession() || effectiveState.equals("stopped", ignoreCase = true)) {
            clearRuntimeLocallyStopping(runtime.id)
        }
        if (
            runtime.id in locallyStoppingRuntimeIds &&
            backendConnectable &&
            localStoppingMarkerExpired(runtime.id)
        ) {
            clearRuntimeLocallyStopping(runtime.id)
            appLogs.warn("Runtime ${runtime.name} still reported online after shutdown request; local stopping marker cleared", "session")
        }
        val isLocallyStopping = runtime.id in locallyStoppingRuntimeIds && !runtime.isStoppedForSession()
        val isLive = (backendConnectable || runtime.isReadyForSession()) && !isLocallyStopping
        val isWaitingForHost = runtime.id in runtimeHostProgress
        val isBusy = isWaitingForHost || (state?.needsRuntimePolling() ?: runtime.isTransitioning())
        if (isBusy || isLocallyStopping) {
            runtimeProvisioningStartedAtMs.putIfAbsent(runtime.id, System.currentTimeMillis())
        } else {
            runtimeProvisioningStartedAtMs.remove(runtime.id)
            runtimeProvisioningLogMessages.remove(runtime.id)
        }
        return RuntimeCardState(
            state = state,
            isLocallyStopping = isLocallyStopping,
            isLive = isLive,
            isWaitingForHost = isWaitingForHost,
            isBusy = isBusy,
            milestone = if (isLocallyStopping) {
                runtime.stoppingMilestone()
            } else {
                runtime.hostProvisioningMilestone() ?: runtime.provisioningMilestone(effectiveState)
            },
        )
    }

    private fun bindRuntimeCard(card: RuntimeCard, runtime: RuntimeSummary, cardState: RuntimeCardState) {
        val cardBinding = card.binding
        val state = cardState.state
        val isLocallyStopping = cardState.isLocallyStopping
        val isLive = cardState.isLive
        val isWaitingForHost = cardState.isWaitingForHost
        val isBusy = cardState.isBusy
        // Seen offline before: one that was online when its card first came is not news.
        if (isLive && card.state?.isLive == false) showCameOnline(card)
        card.state = cardState

        cardBinding.runtimeTitleText.text = runtimeDisplayName(runtime.name)
        VirtroidMotion.changeText(
            cardBinding.runtimeSubtitleText,
            if (isLocallyStopping) {
                getString(R.string.runtime_connectivity_stopping)
            } else if (isWaitingForHost) {
                getString(
                    if (runtime.id in runtimeHostDeletions) R.string.runtime_connectivity_deleting else R.string.runtime_connectivity_starting,
                )
            } else {
                state?.connectivityLabel(isLive) ?: runtime.connectivityLabel(isLive)
            },
        )
        VirtroidMotion.changeBackground(
            cardBinding.runtimeStatusDot,
            when {
                isLive -> R.drawable.bg_dot_accent
                isLocallyStopping -> R.drawable.bg_dot_amber
                isBusy -> R.drawable.bg_dot_amber
                else -> R.drawable.bg_dot_muted
            },
        )
        VirtroidMotion.setStatusPulse(cardBinding.runtimeStatusDot, isLive || isBusy || isLocallyStopping)
        cardBinding.root.strokeColor = getColor(if (isLive) R.color.v_border else R.color.v_border)

        cardBinding.runtimeStatOneValue.text = runtime.hardwareLabel()
        cardBinding.runtimeStatTwoValue.text = runtime.uptimeLabel()
        cardBinding.runtimeStatThreeValue.text = runtime.loadLabel()

        // The runtime's own error goes to the logs, not the card, and a notice
        // that opens them says it happened, once per error and only while this
        // screen is in front (the unlock screen covers it on resume). An account
        // limit that blocks starting it is said in a red notice when Start is tapped.
        runtime.lastError?.takeIf { it.isNotBlank() }?.let { error ->
            if (reportedRuntimeErrors[runtime.id] != error) {
                reportedRuntimeErrors[runtime.id] = error
                appLogs.critical("Runtime ${runtime.name}: $error", "runtime")
            }
            if (lifecycle.currentState.isAtLeast(Lifecycle.State.RESUMED) &&
                appSettings.firstNoticeOfRuntimeError(runtime.id, error)
            ) {
                Notice.errorWithAction(
                    this,
                    getString(R.string.runtime_error_notice, runtimeDisplayName(runtime.name)),
                    getString(R.string.runtime_error_notice_action),
                ) { startActivity(SystemLogsActivity.createIntent(this)) }
            }
        }
        // Off, the card is only its name, with Settings and Start beside it. On,
        // its stats and Connect show under the name, and Stop takes Start's
        // place. Deleting a phone is in its settings.
        cardBinding.runtimeStatsRow.isVisible = isLive
        cardBinding.liveRuntimeActionRow.isVisible = isLive
        cardBinding.startRuntimeButton.isVisible = !isLive
        cardBinding.stopRuntimeButton.isVisible = isLive
        val provisioningMilestone = cardState.milestone
        cardBinding.runtimeProvisioningFrame.isVisible = isLive || provisioningMilestone != null
        if (provisioningMilestone != null) {
            showRuntimeProvisioning(cardBinding, provisioningMilestone)
        } else {
            hideRuntimeProvisioning(cardBinding)
        }
        val actionsEnabled = provisioningMilestone == null && !isLocallyStopping
        // Blocked by an account limit, Start stays tappable but muted, to say
        // why (and open the wallet when out of trial time or balance). Its
        // press animation owns the alpha, so the colours mute it instead.
        val startBlockedByAccount = latestEntitlement?.canStartRuntime == false
        cardBinding.startRuntimeButton.isEnabled = actionsEnabled && (state?.canStart ?: true)
        // The text colour is the spinner's while it starts.
        cardBinding.startRuntimeButton.setTextColor(
            getColor(if (startBlockedByAccount) R.color.v_text_muted else R.color.v_accent),
        )
        cardBinding.startRuntimeButton.backgroundTintList = ColorStateList.valueOf(
            getColor(if (startBlockedByAccount) R.color.v_neutral_button_fill else R.color.v_accent_button_fill),
        )
        cardBinding.startRuntimeButton.strokeColor = ColorStateList.valueOf(
            getColor(if (startBlockedByAccount) R.color.v_neutral_button_stroke else R.color.v_accent_button_stroke),
        )
        // While it is busy its icon is the spinner, with a colour of its own.
        if (runtime.id != connectingRuntimeId) {
            VirtroidMotion.setBusy(cardBinding.startRuntimeButton, false)
            cardBinding.startRuntimeButton.iconTint = ColorStateList.valueOf(
                getColor(if (startBlockedByAccount) R.color.v_text_muted else R.color.v_accent),
            )
        }
        cardBinding.runtimeSettingsButton.isEnabled = actionsEnabled
        cardBinding.stopRuntimeButton.isEnabled = actionsEnabled && (state?.canStop ?: true)

        cardBinding.connectRuntimeButton.setOnClickListener {
            if (isLocallyStopping) {
                refreshRuntimes(showBusy = false)
                return@setOnClickListener
            }
            connectRuntime(runtime)
        }
        cardBinding.startRuntimeButton.setOnClickListener {
            if (isLocallyStopping) {
                refreshRuntimes(showBusy = false)
                return@setOnClickListener
            }
            latestEntitlement?.startRuntimeBlockedMessage(this)?.let { message ->
                Notice.error(this, message)
                if (latestEntitlement?.startNeedsDeposit() == true) {
                    startActivity(WalletActivity.createIntent(this))
                }
                return@setOnClickListener
            }
            connectRuntime(runtime)
        }
        cardBinding.stopRuntimeButton.setOnClickListener {
            confirmRuntimeStop(runtime)
        }
        cardBinding.runtimeSettingsButton.setOnClickListener {
            startActivity(ControlsActivity.createIntent(this, runtime.id))
        }
    }

    private fun confirmRuntimeStop(runtime: RuntimeSummary) {
        showConfirmation(
            title = getString(R.string.controls_stop_now_confirm_title),
            message = getString(R.string.controls_stop_now_confirm_body),
            confirmLabel = getString(R.string.controls_stop_now_confirm),
            onConfirmed = { stopRuntime(runtime) },
        )
    }

    /**
     * Stops a running phone from its card, as Stop now on its controls screen
     * does. Its card then shows it stopping and saving until it is off.
     */
    private fun stopRuntime(runtime: RuntimeSummary) {
        val stopButton = runtimeCards[runtime.id]?.binding?.stopRuntimeButton
        stopButton?.let { VirtroidMotion.setBusy(it, true) }
        mutateRuntime(getString(R.string.status_stopping_runtime)) {
            try {
                val accountId = requireAccountId() ?: return@mutateRuntime
                val deviceId = requireDeviceId() ?: return@mutateRuntime
                val blobAccessKey = requireBlobAccessKey(accountId, deviceId)
                api.stopRuntime(currentBaseUrl(), accountId, deviceId, runtime.id, blobAccessKey)
                activeSessionStore.loadForRuntime(runtime.id)?.let { activeSessionStore.clear() }
                markRuntimeLocallyStopping(runtime.id)
                appLogs.info("Runtime stop requested from its card", "runtime")
            } finally {
                stopButton?.let { VirtroidMotion.setBusy(it, false) }
            }
        }
    }

    private fun deleteRuntime(runtime: RuntimeSummary) {
        mutateRuntime(getString(R.string.status_deleting_runtime)) {
            val accountId = requireAccountId() ?: return@mutateRuntime
            val deviceId = requireDeviceId() ?: return@mutateRuntime
            val blobAccessKey = requireBlobAccessKey(accountId, deviceId)
            val state = runCatching {
                api.getRuntimeState(currentBaseUrl(), accountId, deviceId, runtime.id)
            }.getOrNull()
            // Wiping hands the runtime's keys to the account's own private
            // server, which may first have to be started for it.
            try {
                if (state?.canWipe != false) {
                    retryWhileRuntimeHostProvisioning(
                        onWaiting = { _, progress -> showRuntimeHostProgress(runtime, progress, deleting = true) },
                        beforeAttempt = { withStarted { } },
                    ) {
                        api.wipeRuntime(currentBaseUrl(), accountId, deviceId, runtime.id, blobAccessKey)
                    }
                    snapshotRollbackGuard.clearRuntime(accountId, runtime.id)
                }
                activeSessionStore.loadForRuntime(runtime.id)?.let {
                    activeSessionStore.clear()
                }
                retryWhileRuntimeHostProvisioning(
                    onWaiting = { _, progress -> showRuntimeHostProgress(runtime, progress, deleting = true) },
                    beforeAttempt = { withStarted { } },
                ) {
                    api.deleteRuntime(currentBaseUrl(), accountId, deviceId, runtime.id, blobAccessKey)
                }
            } finally {
                clearRuntimeHostProgress(runtime.id)
            }
            snapshotRollbackGuard.clearRuntime(accountId, runtime.id)
            identityPasswordStore.saveConfigured(accountId, deviceId)
        }
    }

    private fun openNewRuntime() {
        latestEntitlement?.createRuntimeBlockedMessage(this)?.let { message ->
            toast(message)
            if (latestEntitlement?.createNeedsDeposit() == true) {
                startActivity(WalletActivity.createIntent(this))
            }
            return
        }
        startActivity(NewRuntimeActivity.createIntent(this), VirtroidMotion.riseOver(this))
    }

    private fun connectRuntime(runtime: RuntimeSummary) {
        val runtimeState = latestRuntimeStates[runtime.id]
        if (runtime.isStoppedForSession() || runtimeState?.effectiveState.equals("stopped", ignoreCase = true)) {
            clearRuntimeLocallyStopping(runtime.id)
        }
        if (
            runtime.id in locallyStoppingRuntimeIds &&
            runtimeState?.canConnectRuntime(runtime.id) == true &&
            localStoppingMarkerExpired(runtime.id)
        ) {
            clearRuntimeLocallyStopping(runtime.id)
            appLogs.warn("Runtime ${runtime.name} still reported online after shutdown request; allowing reconnect", "session")
        }
        if (runtime.id in locallyStoppingRuntimeIds && !runtime.isStoppedForSession()) {
            refreshRuntimes(showBusy = false)
            return
        }

        activeSessionStore.loadForRuntime(runtime.id)?.let { session ->
            if (SessionActivity.liveSessionId == session.sessionId) {
                // The viewer screen still holds this session's stream. A new
                // relay token would make the node restart its viewer and cut
                // that stream, so just bring the screen back.
                appLogs.info("Returning to the open viewer for ${runtime.name}", "session")
                openViewer(
                    runtime.id,
                    Intent(this, SessionActivity::class.java).addFlags(Intent.FLAG_ACTIVITY_REORDER_TO_FRONT),
                )
                return
            }
            lifecycleScope.launch {
                runCatching {
                    val state = api.getSessionState(session.baseUrl, session.accountId, session.deviceId, session.runtimeId, session.sessionId)
                    val relayRefresh = if (state.canResumeRuntime(runtime.id)) {
                        api.issueSessionRelayToken(session.baseUrl, session.accountId, session.deviceId, session.runtimeId, session.sessionId)
                            .also { refresh ->
                                confidentialRuntimeGuard.check(session.runtimeId, session.relayTlsPin, refresh.viewerPublicKey, refresh.attestation) {
                                    api.fetchSnpMeasurements(session.baseUrl)
                                }
                            }
                    } else {
                        null
                    }
                    state to relayRefresh
                }.onSuccess {
                    val (state, relayRefresh) = it
                    if (state.canResumeRuntime(runtime.id) && relayRefresh != null &&
                        session.hasViewerKeyFor(relayRefresh.viewerProtocol)
                    ) {
                        val updatedSession = session.copy(
                            relayToken = relayRefresh.relayToken,
                            viewerPublicKey = relayRefresh.viewerPublicKey,
                            viewerProtocol = relayRefresh.viewerProtocol,
                        )
                        activeSessionStore.save(updatedSession)
                        appLogs.info("Returning to active session for ${runtime.name}", "session")
                        openViewer(
                            runtime.id,
                            SessionActivity.createIntent(this@MainActivity, updatedSession).addFlags(Intent.FLAG_ACTIVITY_REORDER_TO_FRONT),
                        )
                    } else {
                        activeSessionStore.clear()
                        appLogs.warn("Stored active session is ${state.effectiveStatus}; creating a fresh session", "session")
                        connectRuntime(runtime)
                    }
                }.onFailure { error ->
                    if (error.isGoneSessionResponse()) {
                        activeSessionStore.clear()
                        appLogs.warn("Stored active session was gone on backend: ${error.message}", "session")
                        connectRuntime(runtime)
                    } else {
                        appLogs.warn("Stored active session heartbeat failed: ${error.message}", "session")
                        showError(error)
                    }
                }
            }
            return
        }

        val accountId = requireAccountId() ?: return
        val deviceId = requireDeviceId() ?: return
        val baseUrl = currentBaseUrl()
        if (connectJob?.isActive == true) {
            return
        }
        setConnecting(runtime.id)
        setBusy(true, getString(R.string.status_preparing_session))
        appLogs.info("Preparing session for ${runtime.name}", "session")

        connectJob = lifecycleScope.launch {
            try {
                runCatching {
                    val blobAccessKey = requireBlobAccessKey(accountId, deviceId)
                    val readyRuntime = ensureRuntimeReady(baseUrl, accountId, deviceId, runtime, blobAccessKey)
                    val session = api.createSession(
                        baseUrl = baseUrl,
                        accountId = accountId,
                        deviceId = deviceId,
                        runtimeId = readyRuntime.id,
                        maxSize = sessionMaxSize(),
                        bitRate = DEFAULT_SESSION_BIT_RATE,
                        blobAccessKey = blobAccessKey,
                    )
                    confidentialRuntimeGuard.check(readyRuntime.id, session.relayTlsPin, session.viewerPublicKey, session.attestation) {
                        api.fetchSnpMeasurements(baseUrl)
                    }
                    identityPasswordStore.saveConfigured(accountId, deviceId)
                    Triple(session, readyRuntime, BlobKeyEnvelopeCrypto.runtimeViewerKey(blobAccessKey, readyRuntime.id))
                }.onSuccess { (session, readyRuntime, viewerKey) ->
                    setBusy(false)
                    val activeSession = ActiveSessionStore.ActiveSession(
                        accountId = accountId,
                        deviceId = deviceId,
                        baseUrl = baseUrl,
                        runtimeId = readyRuntime.id,
                        runtimeName = readyRuntime.name,
                        viewerAddress = session.viewerAddress,
                        relayHost = session.relayHost,
                        relayPort = session.relayPort,
                        relayTls = session.relayTls,
                        relayPath = session.relayPath,
                        relayToken = session.relayToken,
                        sessionId = session.sessionId,
                        viewerPublicKey = session.viewerPublicKey,
                        viewerProtocol = session.viewerProtocol,
                        viewerKey = viewerKey,
                        relayTlsPin = session.relayTlsPin,
                        relayFallbackHost = session.relayFallbackHost,
                        relayFallbackPort = session.relayFallbackPort,
                        relayFallbackNodeRttMs = session.relayFallbackNodeRttMs,
                        audioEnabled = readyRuntime.audioEnabled,
                        cameraMode = readyRuntime.cameraMode,
                        fileMode = readyRuntime.fileMode,
                    )
                    activeSessionStore.save(activeSession)
                    appLogs.info("Session created for ${readyRuntime.name}", "session")
                    openViewer(runtime.id, SessionActivity.createIntent(this@MainActivity, activeSession))
                }.onFailure { error ->
                    if (error is CancellationException) return@launch
                    setBusy(false)
                    appLogs.error(error.message ?: getString(R.string.status_error), "session")
                    showSessionPrepareError(error, runtime)
                }
            } finally {
                connectJob = null
                setConnecting(null)
            }
        }
    }

    /** Opens the viewer out of the runtime's card, if that is on screen. */
    private fun openViewer(runtimeId: String, intent: Intent) {
        val inFront = lifecycle.currentState.isAtLeast(Lifecycle.State.RESUMED)
        startActivity(intent, if (inFront) ViewerTransition.leaveList(this, runtimeId, runtimeCards[runtimeId]?.binding?.root) else null)
    }

    /** Marks a runtime coming online, unless its connection is only coming and going. */
    private fun showCameOnline(card: RuntimeCard) {
        val now = SystemClock.elapsedRealtime()
        val recently = card.cameOnlineAtMs?.let { now - it < CAME_ONLINE_AGAIN_MS } == true
        card.cameOnlineAtMs = now
        if (recently || !lifecycle.currentState.isAtLeast(Lifecycle.State.RESUMED)) return
        VirtroidMotion.confirmHaptic(card.binding.root)
        LiveSweep.play(card.binding.root)
    }

    private fun setConnecting(runtimeId: String?) {
        connectingRuntimeId = runtimeId
        runtimeCards.forEach { (id, card) -> showConnecting(card, id) }
    }

    private fun showConnecting(card: RuntimeCard, runtimeId: String) {
        val connecting = runtimeId == connectingRuntimeId
        VirtroidMotion.setBusy(card.binding.connectRuntimeButton, connecting)
        VirtroidMotion.setBusy(card.binding.startRuntimeButton, connecting)
    }

    private suspend fun ensureRuntimeReady(
        baseUrl: String,
        accountId: String,
        deviceId: String,
        runtime: RuntimeSummary,
        blobAccessKey: String,
    ): RuntimeSummary {
        val currentState = latestRuntimeState(baseUrl, accountId, deviceId, runtime.id)
        val currentRuntime = currentState.runtime
        if (currentRuntime.isStoppedForSession() || currentState.effectiveState.equals("stopped", ignoreCase = true)) {
            clearRuntimeLocallyStopping(currentRuntime.id)
        }
        if (
            currentRuntime.id in locallyStoppingRuntimeIds &&
            currentState.canConnectRuntime(runtime.id) &&
            localStoppingMarkerExpired(currentRuntime.id)
        ) {
            clearRuntimeLocallyStopping(currentRuntime.id)
            appLogs.warn("Runtime ${currentRuntime.name} still reported online after shutdown request; allowing session start", "session")
        }
        if (currentRuntime.id in locallyStoppingRuntimeIds && !currentRuntime.isStoppedForSession()) {
            throw IOException(getString(R.string.runtime_shutdown_in_progress))
        }
        if (currentState.canConnectRuntime(runtime.id)) {
            return currentRuntime
        }
        if (currentState.effectiveState.equals("starting", ignoreCase = true)) {
            return waitForRuntimeReady(baseUrl, accountId, deviceId, currentRuntime.id)
        }
        if (currentState.isBusy || currentState.effectiveState in setOf("stopping", "wiping", "deleting", "deleted")) {
            throw IOException(currentState.blockedReason ?: getString(R.string.runtime_shutdown_in_progress))
        }
        latestEntitlement?.startRuntimeBlockedMessage(this)?.let { message ->
            throw IOException(message)
        }

        setBusy(true, getString(R.string.status_starting_runtime_for_session))
        val profiledRuntime = updateRuntimeForViewerAspect(baseUrl, accountId, deviceId, currentRuntime)
        // A first start can take minutes while the private server is built.
        // Keep the screen on meanwhile: the device keys only sign while the
        // phone is unlocked, and the user should see the progress.
        window.addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
        try {
            try {
                retryWhileRuntimeHostProvisioning(
                    onWaiting = { _, progress -> showRuntimeHostProgress(profiledRuntime, progress) },
                    // If the user leaves the app anyway, wait for them to come back
                    // instead of failing to sign while the phone is locked.
                    beforeAttempt = { withStarted { } },
                ) {
                    api.startRuntime(baseUrl, accountId, deviceId, profiledRuntime.id, blobAccessKey)
                }
            } finally {
                clearRuntimeHostProgress(profiledRuntime.id)
            }
            return waitForRuntimeReady(baseUrl, accountId, deviceId, profiledRuntime.id)
        } finally {
            window.clearFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
        }
    }

    private suspend fun latestRuntimeState(
        baseUrl: String,
        accountId: String,
        deviceId: String,
        runtimeId: String,
    ): RuntimeState {
        val state = api.getRuntimeState(baseUrl, accountId, deviceId, runtimeId)
        mergeRuntimeState(state)
        updateProvisioningMetadata(baseUrl, accountId, deviceId, latestRuntimes)
        return state
    }

    private suspend fun updateRuntimeForViewerAspect(
        baseUrl: String,
        accountId: String,
        deviceId: String,
        runtime: RuntimeSummary,
    ): RuntimeSummary {
        if (runtime.isReadyForSession()) {
            return runtime
        }
        val profile = DeviceRuntimeProfile.from(this)
        if (runtime.widthPx == profile.widthPx &&
            runtime.heightPx == profile.heightPx &&
            runtime.densityDpi == profile.densityDpi
        ) {
            return runtime
        }
        appLogs.info(
            "Updating ${runtime.name} display profile to ${profile.widthPx}x${profile.heightPx}@${profile.densityDpi}dpi for viewer fit",
            "runtime",
        )
        return api.updateRuntime(
            baseUrl = baseUrl,
            accountId = accountId,
            deviceId = deviceId,
            runtimeId = runtime.id,
            update = RuntimeUpdate(
                name = runtime.name,
                androidImage = runtime.androidImage,
                androidVersion = runtime.androidVersion,
                widthPx = profile.widthPx,
                heightPx = profile.heightPx,
                densityDpi = profile.densityDpi,
                audioEnabled = runtime.audioEnabled,
                cameraMode = runtime.cameraMode,
                fileMode = runtime.fileMode,
                blobAutoSnapshot = runtime.blobAutoSnapshot,
                blobRetainDays = runtime.blobRetainDays,
            ),
        )
    }

    /** [deleting]: the server is started only to erase the runtime, which the card says. */
    private fun showRuntimeHostProgress(runtime: RuntimeSummary, progress: RuntimeHostProgress, deleting: Boolean = false) {
        runtimeHostProgress[runtime.id] = progress
        if (deleting) runtimeHostDeletions += runtime.id
        // Each step once: the server's note on what it is doing, or before
        // there is one, the stage.
        val step = progress.detail.ifBlank { progress.stage.ifBlank { getString(R.string.runtime_host_provisioning_title) } }
        val steps = runtimeHostEvents[runtime.id].orEmpty()
        if (step != steps.lastOrNull()) {
            runtimeHostEvents[runtime.id] = (steps + step).takeLast(3)
            val purpose = if (deleting) "Deleting ${runtime.name}, private server" else "Private server for ${runtime.name}"
            appLogs.info("$purpose: $step (${formatElapsed(progress.elapsedSeconds)})", "runtime")
        }
        if (latestRuntimes.isNotEmpty()) {
            renderRuntimes(latestRuntimes)
        }
    }

    private fun clearRuntimeHostProgress(runtimeId: String) {
        if (runtimeHostProgress.remove(runtimeId) != null) {
            runtimeHostEvents.remove(runtimeId)
            runtimeHostDeletions.remove(runtimeId)
            if (latestRuntimes.isNotEmpty()) {
                renderRuntimes(latestRuntimes)
            }
        }
    }

    private fun RuntimeSummary.hostProvisioningMilestone(): RuntimeProvisioningMilestone? {
        val progress = runtimeHostProgress[id] ?: return null
        val steps = runtimeHostEvents[id].orEmpty()
        val deleting = id in runtimeHostDeletions
        return RuntimeProvisioningMilestone(
            title = if (deleting) {
                getString(R.string.runtime_lifecycle_title_deleting)
            } else {
                progress.stage.ifBlank { getString(R.string.runtime_host_provisioning_title) }
            },
            command = getString(R.string.runtime_host_provisioning_command, formatElapsed(progress.elapsedSeconds)),
            detail = getString(if (deleting) R.string.runtime_host_deleting_detail else R.string.runtime_host_provisioning_detail),
            events = steps
                .mapIndexed { index, step ->
                    val done = index < steps.lastIndex
                    getString(if (done) R.string.runtime_host_provisioning_step_done else R.string.runtime_host_provisioning_step, step)
                }
                .ifEmpty { listOf(getString(R.string.runtime_progress_event_waiting)) },
        )
    }

    private suspend fun waitForRuntimeReady(
        baseUrl: String,
        accountId: String,
        deviceId: String,
        runtimeId: String,
    ): RuntimeSummary {
        var startedAtMs = System.currentTimeMillis()
        while (true) {
            // Wait while the screen is not started: the device keys only sign
            // while the phone is unlocked, and there is no one to show. The
            // time away does not count against the wait.
            val pausedAtMs = System.currentTimeMillis()
            withStarted { }
            startedAtMs += System.currentTimeMillis() - pausedAtMs
            val state = latestRuntimeState(baseUrl, accountId, deviceId, runtimeId)
            val runtime = state.runtime

            if (state.canConnectRuntime(runtimeId)) {
                return runtime
            }

            terminalRuntimeStartReason(state)?.let { throw IOException(it) }

            setBusy(
                true,
                getString(
                    R.string.status_waiting_runtime_ready,
                    state.effectiveState.ifBlank { runtime.status.ifBlank { "starting" } },
                    runtime.connectionStatus.ifBlank { "offline" },
                ),
            )

            if (System.currentTimeMillis() - startedAtMs >= CONNECT_WAIT_MAX_MS) {
                throw IOException(getString(R.string.runtime_start_timeout))
            }
            delay(runtimeWaitDelayMs(startedAtMs))
        }
    }

    private fun runtimeWaitDelayMs(startedAtMs: Long): Long {
        val elapsedMs = System.currentTimeMillis() - startedAtMs
        return when {
            elapsedMs < 30_000L -> 1_000L
            elapsedMs < 120_000L -> 2_000L
            else -> 5_000L
        }
    }

    private fun terminalRuntimeStartReason(state: RuntimeState): String? {
        val runtime = state.runtime
        val runtimeError = runtime.lastError?.takeIf { it.isNotBlank() }
        val blockedReason = state.blockedReason?.takeIf { it.isNotBlank() }

        return when {
            runtimeError != null && !runtime.status.equals("running", ignoreCase = true) -> runtimeError
            state.effectiveState.equals("error", ignoreCase = true) -> {
                runtimeError ?: blockedReason ?: getString(R.string.status_error)
            }
            state.effectiveState.equals("deleted", ignoreCase = true) ||
                state.effectiveState.equals("deleting", ignoreCase = true) -> {
                blockedReason ?: getString(R.string.runtime_deleted)
            }
            state.effectiveState.equals("stopping", ignoreCase = true) ||
                state.effectiveState.equals("wiping", ignoreCase = true) -> {
                blockedReason ?: getString(R.string.runtime_shutdown_in_progress)
            }
            state.effectiveState.equals("stopped", ignoreCase = true) -> {
                blockedReason ?: getString(R.string.runtime_missing_for_session)
            }
            else -> null
        }
    }

    private fun mutateRuntime(
        statusMessage: String,
        request: suspend () -> Unit,
    ) {
        setBusy(true, statusMessage)
        lifecycleScope.launch {
            runCatching { request() }
                .onSuccess { refreshRuntimes() }
                .onFailure {
                    // The screen closed while it waited: nothing failed.
                    if (it is CancellationException) return@onFailure
                    setBusy(false)
                    showError(it)
                }
        }
    }

    private fun requireAccountId(): String? {
        return sessionStore.accountId?.takeIf { it.isNotBlank() } ?: run {
            toast(getString(R.string.account_missing))
            null
        }
    }

    private fun requireDeviceId(): String? {
        return sessionStore.deviceId?.takeIf { it.isNotBlank() } ?: run {
            toast(getString(R.string.device_missing))
            null
        }
    }

    private suspend fun requireBlobAccessKey(accountId: String, deviceId: String): String {
        identityPasswordStore.unlockedBlobAccessKey(accountId, deviceId)?.let { return it }
        unlockAccountKeyWithBiometric(accountId, deviceId, identityPasswordStore)?.let { return it }
        val password = promptIdentityPassword(
            title = getString(R.string.identity_unlock_title),
            hint = getString(R.string.identity_password_prompt),
        )?.trim().orEmpty()
        if (password.isBlank()) {
            throw IOException(getString(R.string.identity_password_required))
        }
        return identityKeyManager.unlockOrMigrate(
            sessionStore.baseUrl,
            accountId,
            deviceId,
            password,
        )
    }

    private fun currentBaseUrl(): String {
        return sessionStore.baseUrl
    }

    private fun updateRuntimePolling(runtimes: List<RuntimeSummary>) {
        val shouldPoll = runtimes.any {
            latestRuntimeStates[it.id]?.needsRuntimePolling() == true ||
                it.isTransitioning() ||
                it.id in locallyStoppingRuntimeIds
        }
        // Only while the list is on screen: a refresh that finishes after
        // the app leaves it must not start polling in the background.
        if (!shouldPoll || !lifecycle.currentState.isAtLeast(Lifecycle.State.RESUMED)) {
            runtimePollJob?.cancel()
            runtimePollJob = null
            return
        }
        if (runtimePollJob?.isActive == true) {
            return
        }

        runtimePollJob = lifecycleScope.launch {
            while (isActive) {
                delay(RUNTIME_POLL_DELAY_MS)
                refreshRuntimes(showBusy = false)
            }
        }
    }

    private fun sessionMaxSize(): Int {
        val metrics = resources.displayMetrics
        return max(metrics.widthPixels, metrics.heightPixels).coerceIn(720, 1600)
    }

    private fun setBusy(isBusy: Boolean, message: String? = null) {
        VirtroidMotion.setVisible(binding.progressIndicator, isBusy, hidden = View.INVISIBLE)
        binding.statusText.text = getString(R.string.home_secure_client)
        binding.notificationButton.isEnabled = !isBusy
        binding.createRuntimeButton.isEnabled = !isBusy && (latestEntitlement?.canCreateRuntime ?: true)
    }

    private fun updateNotificationBadge() {
        val count = appLogs.unresolvedCriticalCount()
        binding.notificationBadgeText.isVisible = count > 0
        binding.notificationBadgeText.text = count.coerceAtMost(99).toString()
        if (shownBadgeCount?.let { count > it } == true) {
            VirtroidMotion.popIn(binding.notificationBadgeText)
        }
        shownBadgeCount = count
    }

    private suspend fun updateProvisioningMetadata(
        baseUrl: String,
        accountId: String,
        deviceId: String,
        runtimes: List<RuntimeSummary>,
        stateByRuntimeId: Map<String, RuntimeState> = latestRuntimeStates,
    ) {
        val transitioningIds = runtimes
            .filter {
                val effectiveState = stateByRuntimeId[it.id]?.effectiveState.orEmpty()
                val deleted = it.desiredState.equals("deleted", ignoreCase = true) ||
                    effectiveState.equals("deleted", ignoreCase = true) ||
                    effectiveState.equals("deleting", ignoreCase = true)
                !deleted && (
                    stateByRuntimeId[it.id]?.needsRuntimePolling() == true ||
                        it.isTransitioning() ||
                        it.id in locallyStoppingRuntimeIds
                    )
            }
            .map { it.id }
            .toSet()
        runtimeProvisioningStartedAtMs.keys.removeAll { it !in transitioningIds }
        runtimeProvisioningLogMessages.keys.removeAll { it !in transitioningIds }
        transitioningIds.forEach { runtimeId ->
            runtimeProvisioningStartedAtMs.putIfAbsent(runtimeId, System.currentTimeMillis())
            runCatching {
                api.listRuntimeLogs(baseUrl, accountId, deviceId, runtimeId, limit = 4)
                    .asReversed()
                    .mapNotNull { sanitizeRuntimeProgressMessage(it.message) }
            }.onSuccess { messages ->
                if (!messages.isNullOrEmpty()) {
                    runtimeProvisioningLogMessages[runtimeId] = messages
                }
            }
        }
    }

    private fun showRuntimeProvisioning(
        cardBinding: RuntimeCardBinding,
        milestone: RuntimeProvisioningMilestone,
    ) {
        VirtroidMotion.changeText(cardBinding.runtimeProvisioningTitleText, milestone.title)
        cardBinding.runtimeProvisioningCommandText.text = milestone.command
        cardBinding.runtimeProvisioningDetailText.text = milestone.detail
        cardBinding.runtimeProvisioningEventTrailText.text = milestone.events.joinToString("\n")
        VirtroidMotion.fadeTo(cardBinding.runtimeInteractiveContent, 0.08f)
        cardBinding.runtimeProvisioningLogContainer.isVisible = true
    }

    private fun hideRuntimeProvisioning(cardBinding: RuntimeCardBinding) {
        VirtroidMotion.fadeTo(cardBinding.runtimeInteractiveContent, 1f)
        cardBinding.runtimeProvisioningLogContainer.isVisible = false
    }

    private fun formatTimestamp(value: String?): String {
        if (value.isNullOrBlank()) {
            return getString(R.string.runtime_stat_ping_offline)
        }

        return runCatching {
            OffsetDateTime.parse(value).format(timestampFormatter)
        }.getOrDefault(value)
    }

    private fun RuntimeSummary.hardwareLabel(): String {
        val brand = personaBrand?.trim().orEmpty()
        val model = personaModel?.trim().orEmpty()
        return listOf(brand, model)
            .filter { it.isNotBlank() }
            .map { it.toTitleWords() }
            .distinctBy { it.lowercase(Locale.US) }
            .joinToString(" ")
            .ifBlank { getString(R.string.runtime_stat_load_unknown) }
    }

    private fun RuntimeSummary.uptimeLabel(): String {
        if (!isReadyForSession()) {
            return getString(R.string.runtime_stat_load_unknown)
        }
        val started = startedAt?.let { value ->
            runCatching { OffsetDateTime.parse(value).toInstant() }
                .recoverCatching { Instant.parse(value) }
                .getOrNull()
        } ?: return getString(R.string.runtime_stat_load_unknown)
        val seconds = Duration.between(started, Instant.now()).seconds.coerceAtLeast(0L)
        val days = seconds / 86_400L
        val hours = (seconds % 86_400L) / 3_600L
        val minutes = (seconds % 3_600L) / 60L
        return when {
            days > 0L -> "${days}d ${hours}h"
            hours > 0L -> "${hours}h ${minutes}m"
            minutes > 0L -> "${minutes}m"
            else -> "${seconds}s"
        }
    }

    private fun RuntimeSummary.loadLabel(): String {
        // The last load a runtime reported stays on it after it stops.
        if (!isReadyForSession()) {
            return getString(R.string.runtime_stat_load_unknown)
        }
        val value = loadAverage ?: return getString(R.string.runtime_stat_load_unknown)
        return String.format(Locale.US, "%.2f", value)
    }

    private fun String.toTitleWords(): String {
        return split(Regex("\\s+"))
            .filter { it.isNotBlank() }
            .joinToString(" ") { word ->
                word.replaceFirstChar { char ->
                    if (char.isLowerCase()) char.titlecase(Locale.US) else char.toString()
                }
            }
    }

    private fun showError(error: Throwable) {
        toast(error.virtroidDisplayMessage(this))
    }

    private fun showSessionPrepareError(error: Throwable, runtime: RuntimeSummary) {
        val message = error.virtroidDisplayMessage(this)
        ProtectedAlertDialogBuilder(this)
            .setTitle(getString(R.string.session_prepare_failed_title))
            .setMessage(message)
            .setNegativeButton(getString(R.string.controls_cancel), null)
            .setPositiveButton(getString(R.string.session_prepare_retry)) { _, _ ->
                connectRuntime(runtime)
            }
            .show()
    }

    private fun toast(message: String) {
        Notice.show(this, message)
    }

    private fun RuntimeSummary.isReadyForSession(): Boolean {
        return status.equals("running", ignoreCase = true) &&
            desiredState.equals("running", ignoreCase = true) &&
            connectionStatus.equals("online", ignoreCase = true) &&
            !hostId.isNullOrBlank()
    }

    private fun RuntimeSummary.isStoppedForSession(): Boolean {
        val stopped = status.equals("stopped", ignoreCase = true)
        val desiredStopped = desiredState.equals("stopped", ignoreCase = true)
        val offline = connectionStatus.isBlank() ||
            connectionStatus.equals("offline", ignoreCase = true) ||
            connectionStatus.equals("disconnected", ignoreCase = true)
        return stopped && desiredStopped && offline
    }

    private fun RuntimeState.connectivityLabel(isLive: Boolean): String {
        return when (effectiveState.lowercase(Locale.US)) {
            "running" -> if (isLive) getString(R.string.runtime_connectivity_online) else getString(R.string.runtime_connectivity_offline)
            "starting" -> getString(R.string.runtime_connectivity_starting)
            "stopping" -> getString(R.string.runtime_connectivity_stopping)
            "wiping" -> getString(R.string.runtime_connectivity_wiping)
            "deleting" -> getString(R.string.runtime_connectivity_deleting)
            else -> getString(R.string.runtime_connectivity_offline)
        }
    }

    private fun RuntimeState.needsRuntimePolling(): Boolean {
        return isBusy || effectiveState.equals("starting", ignoreCase = true)
    }

    private fun RuntimeSummary.connectivityLabel(isLive: Boolean): String {
        return when {
            isLive -> getString(R.string.runtime_connectivity_online)
            isStartingForSession() -> getString(R.string.runtime_connectivity_starting)
            else -> getString(R.string.runtime_connectivity_offline)
        }
    }

    private fun RuntimeSummary.isStartingForSession(): Boolean {
        if (status.equals("error", ignoreCase = true)) {
            return false
        }
        return desiredState.equals("running", ignoreCase = true) && !isReadyForSession() ||
            status.equals("starting", ignoreCase = true) ||
            status.equals("provisioning", ignoreCase = true) ||
            connectionStatus.equals("connecting", ignoreCase = true) ||
            connectionStatus.equals("preparing", ignoreCase = true)
    }

    private fun RuntimeSummary.isTransitioning(): Boolean {
        if (status.equals("error", ignoreCase = true)) {
            return false
        }
        return desiredState.equals("deleted", ignoreCase = true) ||
            status.equals("deleting", ignoreCase = true) ||
            status.equals("wiping", ignoreCase = true) ||
            status.equals("stopping", ignoreCase = true) ||
            desiredState.equals("stopped", ignoreCase = true) && connectionStatus.equals("online", ignoreCase = true) ||
            desiredState.equals("running", ignoreCase = true) && !isReadyForSession() ||
            status.equals("starting", ignoreCase = true) ||
            status.equals("provisioning", ignoreCase = true) ||
            connectionStatus.equals("connecting", ignoreCase = true) ||
            connectionStatus.equals("preparing", ignoreCase = true)
    }

    private fun RuntimeSummary.provisioningMilestone(effectiveState: String = ""): RuntimeProvisioningMilestone? {
        val backendState = effectiveState.lowercase(Locale.US)
        val backendBusy = backendState in setOf("starting", "stopping", "wiping", "deleting")
        if (!backendBusy && (isReadyForSession() || !isTransitioning())) {
            return null
        }
        if (!lastError.isNullOrBlank()) {
            return RuntimeProvisioningMilestone(
                title = getString(R.string.runtime_provisioning_title_error),
                command = getString(R.string.runtime_provisioning_command_error),
                detail = lastError.orEmpty(),
                events = listOf(getString(R.string.runtime_provisioning_event_error)),
            )
        }

        runtimeProvisioningStartedAtMs.getOrPut(id) { System.currentTimeMillis() }
        val logMessages = runtimeProvisioningLogMessages[id].orEmpty()
        val latestLog = logMessages.lastOrNull()
        fun detail(defaultValue: String): String = latestLog ?: defaultValue
        fun command(): String = getString(
            R.string.runtime_progress_command_state,
            backendState.ifBlank { status.ifBlank { "unknown" } },
            connectionStatus.ifBlank { "offline" },
        )
        fun events(fallback: String): List<String> = runtimeProgressEvents(logMessages, fallback)

        return when {
            backendState == "deleting" ||
                desiredState.equals("deleted", ignoreCase = true) ||
                status.equals("deleting", ignoreCase = true) -> RuntimeProvisioningMilestone(
                title = getString(R.string.runtime_lifecycle_title_deleting),
                command = command(),
                detail = detail(getString(R.string.runtime_lifecycle_detail_deleting)),
                events = events(getString(R.string.runtime_progress_event_waiting)),
            )
            backendState == "wiping" || status.equals("wiping", ignoreCase = true) -> RuntimeProvisioningMilestone(
                title = getString(R.string.runtime_lifecycle_title_wiping),
                command = command(),
                detail = detail(getString(R.string.runtime_lifecycle_detail_wiping)),
                events = events(getString(R.string.runtime_progress_event_waiting)),
            )
            backendState == "stopping" ||
                status.equals("stopping", ignoreCase = true) ||
                desiredState.equals("stopped", ignoreCase = true) && connectionStatus.equals("online", ignoreCase = true) -> RuntimeProvisioningMilestone(
                title = getString(R.string.runtime_lifecycle_title_stopping),
                command = command(),
                detail = detail(getString(R.string.runtime_lifecycle_detail_stopping)),
                events = events(getString(R.string.runtime_progress_event_waiting)),
            )
            status.equals("provisioning", ignoreCase = true) || connectionStatus.equals("preparing", ignoreCase = true) -> RuntimeProvisioningMilestone(
                title = getString(R.string.runtime_provisioning_title_viewer),
                command = command(),
                detail = detail(getString(R.string.runtime_provisioning_detail_viewer)),
                events = events(getString(R.string.runtime_progress_event_waiting)),
            )
            else -> RuntimeProvisioningMilestone(
                title = getString(R.string.runtime_provisioning_title_connect),
                command = command(),
                detail = detail(getString(R.string.runtime_provisioning_detail_connect)),
                events = events(getString(R.string.runtime_progress_event_waiting)),
            )
        }
    }

    private fun RuntimeSummary.stoppingMilestone(): RuntimeProvisioningMilestone {
        runtimeProvisioningStartedAtMs.getOrPut(id) { System.currentTimeMillis() }
        val logMessages = runtimeProvisioningLogMessages[id].orEmpty()
        val detail = logMessages.lastOrNull()
            ?: getString(R.string.runtime_lifecycle_detail_stopping)
        return RuntimeProvisioningMilestone(
            title = getString(R.string.runtime_lifecycle_title_stopping),
            command = getString(
                R.string.runtime_progress_command_state,
                status.ifBlank { "stopping" },
                connectionStatus.ifBlank { "offline" },
            ),
            detail = detail,
            events = runtimeProgressEvents(logMessages, getString(R.string.runtime_progress_event_waiting)),
        )
    }

    private fun handleRuntimeLifecycleIntent(intent: Intent?) {
        val stoppingRuntimeId = intent
            ?.getStringExtra(EXTRA_STOPPING_RUNTIME_ID)
            ?.takeIf { it.isNotBlank() }
            ?: return
        markRuntimeLocallyStopping(stoppingRuntimeId)
        activeSessionStore.clear()
        if (latestRuntimes.isNotEmpty()) {
            renderRuntimes(latestRuntimes)
        }
    }

    /**
     * Runs a delete the controls screen confirmed. It runs here so the
     * runtime's card shows its progress: the account's private server may
     * first have to start, which takes minutes.
     */
    private fun handleRuntimeDeleteIntent(intent: Intent?) {
        pendingDeleteRuntimeId = intent
            ?.getStringExtra(EXTRA_DELETE_RUNTIME_ID)
            ?.takeIf { it.isNotBlank() }
            ?: return
        if (latestRuntimes.isNotEmpty()) startPendingDelete()
    }

    /** Starts the delete handed over by the controls screen, once the runtime is listed. */
    private fun startPendingDelete() {
        val runtimeId = pendingDeleteRuntimeId ?: return
        pendingDeleteRuntimeId = null
        val runtime = latestRuntimes.firstOrNull { it.id == runtimeId } ?: return
        // A new intent arrives before the screen is back in front, and the
        // delete may first ask to unlock the account key.
        lifecycleScope.launch { withResumed { deleteRuntime(runtime) } }
    }

    private fun markRuntimeLocallyStopping(runtimeId: String) {
        locallyStoppingRuntimeIds.add(runtimeId)
        locallyStoppingRuntimeStartedAtMs[runtimeId] = System.currentTimeMillis()
    }

    private fun clearRuntimeLocallyStopping(runtimeId: String) {
        locallyStoppingRuntimeIds.remove(runtimeId)
        locallyStoppingRuntimeStartedAtMs.remove(runtimeId)
    }

    private fun localStoppingMarkerExpired(runtimeId: String): Boolean {
        val startedAt = locallyStoppingRuntimeStartedAtMs[runtimeId] ?: return false
        return System.currentTimeMillis() - startedAt >= LOCAL_STOPPING_MARKER_GRACE_MS
    }

    private fun runtimeProgressEvents(messages: List<String>, fallback: String): List<String> {
        val events = messages
            .mapNotNull(::sanitizeRuntimeProgressMessage)
            .takeLast(3)
            .map { getString(R.string.runtime_provisioning_event_runtime_log, it) }
        return events.ifEmpty { listOf(fallback) }
    }

    private fun sanitizeRuntimeProgressMessage(message: String): String? {
        var sanitized = message.trim()
        if (sanitized.isBlank()) {
            return null
        }
        sanitized = sanitized.replace(Regex(""" on host [A-Za-z0-9_.-]+"""), "")
        sanitized = sanitized.replace(
            Regex("""Runtime container [A-Za-z0-9_.-]+ started on port \d+ with persona"""),
            "Runtime container started with persona",
        )
        sanitized = sanitized.replace(
            Regex("""Encrypted viewer proxy prepared on guest port \d+\."""),
            "Encrypted viewer proxy prepared.",
        )
        return sanitized
    }

    private data class RuntimeProvisioningMilestone(
        val title: String,
        val command: String,
        val detail: String,
        val events: List<String>,
    )

    /** A runtime's card on screen and what it last showed. */
    private class RuntimeCard(val binding: RuntimeCardBinding) {
        var state: RuntimeCardState? = null
        var cameOnlineAtMs: Long? = null
    }

    private class RuntimeCardState(
        val state: RuntimeState?,
        val isLocallyStopping: Boolean,
        val isLive: Boolean,
        val isWaitingForHost: Boolean,
        val isBusy: Boolean,
        val milestone: RuntimeProvisioningMilestone?,
    ) {
        /** Whether a card going from this to [other] keeps its parts and its height. */
        fun hasSameLayout(other: RuntimeCardState): Boolean =
            isLive == other.isLive && milestone?.events?.size == other.milestone?.events?.size
    }

    private data class RuntimeListState(
        val runtimeStates: List<RuntimeState>,
        val entitlement: EntitlementSummary,
    )

    companion object {
        val DEFAULT_CONTROL_PLANE_URL = BuildConfig.DEFAULT_CONTROL_PLANE_URL
        private const val EXTRA_STOPPING_RUNTIME_ID = "io.virtroid.client.extra.STOPPING_RUNTIME_ID"
        private const val EXTRA_DELETE_RUNTIME_ID = "io.virtroid.client.extra.DELETE_RUNTIME_ID"
        const val DEFAULT_SESSION_BIT_RATE = 4_000_000
        private const val SLIDE_HOME_AFTER_MS = 120L
        private const val CAME_ONLINE_AGAIN_MS = 30_000L
        private const val CONNECT_WAIT_MAX_MS = 10 * 60 * 1_000L
        private const val LOCAL_STOPPING_MARKER_GRACE_MS = 45_000L
        const val RUNTIME_POLL_DELAY_MS = 2_000L

        fun createRuntimeStoppingIntent(context: Context, runtimeId: String): Intent {
            return Intent(context, MainActivity::class.java)
                .putExtra(EXTRA_STOPPING_RUNTIME_ID, runtimeId)
        }

        /** Back to the runtime list, which deletes the runtime (already confirmed). */
        fun createRuntimeDeleteIntent(context: Context, runtimeId: String): Intent {
            return Intent(context, MainActivity::class.java)
                .putExtra(EXTRA_DELETE_RUNTIME_ID, runtimeId)
                .addFlags(Intent.FLAG_ACTIVITY_CLEAR_TOP or Intent.FLAG_ACTIVITY_SINGLE_TOP)
        }
    }
}
