package io.virtroid.client

import android.content.Context
import android.content.Intent
import android.graphics.Bitmap
import android.graphics.Color
import android.os.Bundle
import android.view.View
import android.widget.LinearLayout
import android.widget.TextView
import androidx.appcompat.app.AppCompatActivity
import androidx.core.view.ViewCompat
import androidx.core.view.WindowCompat
import androidx.core.view.isVisible
import androidx.core.view.updatePadding
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.lifecycleScope
import androidx.lifecycle.repeatOnLifecycle
import com.google.zxing.BarcodeFormat
import com.google.zxing.EncodeHintType
import com.google.zxing.qrcode.QRCodeWriter
import io.virtroid.client.api.VirtroidApi
import io.virtroid.client.api.VirtroidApiException
import io.virtroid.client.api.WalletEntry
import io.virtroid.client.api.WalletSummary
import io.virtroid.client.data.SessionStore
import io.virtroid.client.databinding.ScreenWalletBinding
import io.virtroid.client.security.AppLockStore
import io.virtroid.client.security.copySensitiveToClipboard
import io.virtroid.client.security.enableSecureWindow
import io.virtroid.client.ui.Notice
import io.virtroid.client.ui.SafeArea
import io.virtroid.client.ui.VirtroidMotion
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.math.BigDecimal
import java.time.Instant
import java.time.ZoneId
import java.time.format.DateTimeFormatter

/** The account's USDT balance, its TRC20 deposit address and recent activity. */
class WalletActivity : AppCompatActivity() {
    private lateinit var binding: ScreenWalletBinding
    private lateinit var sessionStore: SessionStore
    private val api = VirtroidApi()
    private var shownAddress: String? = null
    private var shownBalanceMicro: Long? = null
    private var shownEntries: List<WalletEntry>? = null
    private val timeFormatter = DateTimeFormatter.ofPattern("d MMM, HH:mm").withZone(ZoneId.systemDefault())

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        enableSecureWindow()
        binding = ScreenWalletBinding.inflate(layoutInflater)
        setContentView(binding.root)
        WindowCompat.setDecorFitsSystemWindows(window, false)
        sessionStore = SessionStore(this)

        ViewCompat.setOnApplyWindowInsetsListener(binding.walletRoot) { view, insets ->
            val bars = insets.getInsets(SafeArea.bars())
            view.updatePadding(left = bars.left, top = bars.top, right = bars.right, bottom = bars.bottom)
            insets
        }
        binding.walletBackButton.setOnClickListener { finish() }
        binding.walletRefreshButton.setOnClickListener {
            VirtroidMotion.spin(binding.walletRefreshButton)
            lifecycleScope.launch { refresh() }
        }
        binding.walletCopyButton.setOnClickListener { copyAddress() }

        binding.walletBalanceText.isVisible = false
        skeletons.forEach { it.startLoading() }
        // While the wallet is open a deposit shows up without a manual refresh.
        lifecycleScope.launch {
            repeatOnLifecycle(Lifecycle.State.STARTED) {
                while (true) {
                    refresh()
                    delay(REFRESH_INTERVAL_MS)
                }
            }
        }
    }

    private suspend fun refresh() {
        val accountId = sessionStore.accountId
        val deviceId = sessionStore.deviceId
        if (accountId.isNullOrBlank() || deviceId.isNullOrBlank()) {
            // Locked, not missing: stay open behind the unlock screen.
            if (!AppLockStore(this).isLocked()) {
                finish()
            }
            return
        }
        runCatching { api.getWallet(sessionStore.baseUrl, accountId, deviceId) }
            .onSuccess { render(it) }
            .onFailure { error ->
                val message = if (error is VirtroidApiException && error.code == "wallet_unavailable") {
                    getString(R.string.wallet_unavailable)
                } else {
                    getString(R.string.wallet_load_failed, error.virtroidDisplayMessage(this))
                }
                if (stopSkeletons()) binding.walletBalanceText.isVisible = true
                binding.walletStatusText.text = message
                binding.walletStatusText.visibility = View.VISIBLE
            }
    }

    private val skeletons
        get() = listOf(binding.walletBalanceSkeleton, binding.walletDepositSkeleton, binding.walletHistorySkeleton)

    /** Takes the loading outlines away, with what replaces them moving into place; false if there were none. */
    private fun stopSkeletons(): Boolean {
        if (skeletons.none { it.isLoading }) return false
        VirtroidMotion.animateChanges(binding.walletRoot, overlap = true)
        skeletons.forEach { it.stopLoading() }
        return true
    }

    private suspend fun render(wallet: WalletSummary) {
        // Drawn first, so everything below shows at once.
        val newQrCode = if (wallet.depositAddress != shownAddress) {
            withContext(Dispatchers.Default) { qrCode(wallet.depositAddress) }
        } else {
            null
        }
        // The first answer fills the screen in, and later ones add to it.
        if (!stopSkeletons() && (wallet.entries != shownEntries || binding.walletStatusText.isVisible)) {
            VirtroidMotion.animateChanges(binding.walletRoot)
        }
        binding.walletBalanceText.isVisible = true
        binding.walletStatusText.visibility = View.GONE
        binding.walletBalanceText.text = getString(R.string.wallet_amount, formatUsdt(wallet.balanceMicro))
        if (shownBalanceMicro?.let { wallet.balanceMicro > it } == true) {
            VirtroidMotion.flashText(binding.walletBalanceText, getColor(R.color.v_accent))
        }
        shownBalanceMicro = wallet.balanceMicro
        val pricing = buildList {
            if (wallet.runtimePricePerHourMicro > 0) {
                add(
                    if (wallet.runtimeVmBilled && wallet.runtimeVmRetireAfterSeconds > 0) {
                        getString(
                            R.string.wallet_pricing_server,
                            formatUsdt(wallet.runtimePricePerHourMicro),
                            trialMinutes(this@WalletActivity, wallet.runtimeVmRetireAfterSeconds),
                            formatUsdt(wallet.storagePricePerGibMonthMicro),
                        )
                    } else {
                        getString(
                            R.string.wallet_pricing,
                            formatUsdt(wallet.runtimePricePerHourMicro),
                            formatUsdt(wallet.storagePricePerGibMonthMicro),
                        )
                    },
                )
            }
            if (wallet.plan == "trial") {
                addAll(trialNotes(wallet))
            } else if (wallet.plan == "paid" && wallet.runtimeVmBilled && wallet.runtimePricePerHourMicro > 0) {
                add(getString(R.string.wallet_paid_balance_note))
            }
        }
        binding.walletPricingText.text = pricing.joinToString("\n\n")
        binding.walletPricingText.visibility = if (pricing.isEmpty()) View.GONE else View.VISIBLE
        binding.walletDepositCard.visibility = View.VISIBLE
        if (newQrCode != null) {
            shownAddress = wallet.depositAddress
            binding.walletAddressText.text = wallet.depositAddress
            binding.walletQrImage.setImageBitmap(newQrCode)
        }
        // Rebuilt only when it changed: this runs every few seconds.
        if (wallet.entries != shownEntries) {
            shownEntries = wallet.entries
            renderHistory(wallet.entries)
        }
    }

    /** What the trial has left, and what ends it: the first deposit, or deposits adding up to the server's minimum. */
    private fun trialNotes(wallet: WalletSummary): List<String> {
        val timeLeft = trialMinutes(this, wallet.trialSecondsRemaining)
        if (!trialNeedsMinimum(wallet.paidDepositMinimumMicro)) {
            return listOf(
                if (wallet.trialSecondsRemaining > 0) {
                    getString(R.string.wallet_trial_note, timeLeft)
                } else {
                    getString(R.string.wallet_trial_used_up)
                },
            )
        }
        val minimum = formatUsdt(wallet.paidDepositMinimumMicro)
        return buildList {
            add(
                if (wallet.trialSecondsRemaining > 0) {
                    getString(R.string.wallet_trial_note_minimum, timeLeft, minimum)
                } else {
                    getString(R.string.wallet_trial_used_up_minimum, minimum)
                },
            )
            if (wallet.depositedMicro > 0) {
                add(getString(R.string.wallet_trial_deposited, formatUsdt(wallet.depositedMicro), minimum))
            }
        }
    }

    private fun renderHistory(entries: List<WalletEntry>) {
        val container = binding.walletHistoryContainer
        container.removeAllViews()
        if (entries.isEmpty()) {
            container.addView(historyText(getString(R.string.wallet_history_empty), R.color.v_text_muted))
            return
        }
        entries.forEach { entry ->
            val row = LinearLayout(this).apply {
                orientation = LinearLayout.HORIZONTAL
                setPadding(0, dp(10), 0, dp(10))
            }
            val label = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
            label.addView(historyText(kindLabel(entry), R.color.v_text_primary))
            label.addView(historyText(formatTime(entry.createdAt), R.color.v_text_muted).apply { textSize = 12f })
            row.addView(label, LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f))
            val amount = (if (entry.amountMicro > 0) "+" else "") + formatUsdt(entry.amountMicro)
            row.addView(historyText(amount, if (entry.amountMicro > 0) R.color.v_accent else R.color.v_text_primary))
            container.addView(row)
        }
    }

    private fun historyText(text: String, colorRes: Int): TextView =
        TextView(this).apply {
            this.text = text
            textSize = 14f
            setTextColor(getColor(colorRes))
        }

    private fun kindLabel(entry: WalletEntry): String =
        getString(
            when (entry.kind) {
                "deposit" -> R.string.wallet_kind_deposit
                "runtime" -> if (isServerTime(entry)) R.string.wallet_kind_server else R.string.wallet_kind_runtime
                "storage" -> R.string.wallet_kind_storage
                else -> R.string.wallet_kind_adjustment
            },
        )

    private fun formatTime(raw: String): String =
        runCatching { timeFormatter.format(Instant.parse(raw)) }.getOrDefault("")

    private fun copyAddress() {
        val address = shownAddress ?: return
        copySensitiveToClipboard("USDT deposit address", address, clearAfterMs = ADDRESS_CLIPBOARD_MS)
        Notice.confirm(this, getString(R.string.wallet_address_copied))
    }

    private fun dp(value: Int): Int = (value * resources.displayMetrics.density).toInt()

    companion object {
        private const val REFRESH_INTERVAL_MS = 15_000L
        // Long enough to switch to another app and paste.
        private const val ADDRESS_CLIPBOARD_MS = 120_000L
        private const val QR_SIZE_PX = 512

        fun createIntent(context: Context): Intent = Intent(context, WalletActivity::class.java)

        /** A charge for the account's own runtime VM, rather than for a runtime's time on a shared node. */
        internal fun isServerTime(entry: WalletEntry): Boolean =
            entry.kind == "runtime" && entry.reference.startsWith("vm:")

        /** Whether a trial ends only once deposits add up to a minimum; older servers end it on any deposit. */
        internal fun trialNeedsMinimum(paidDepositMinimumMicro: Long): Boolean = paidDepositMinimumMicro > 1

        /** USDT from millionths: at least two decimals, up to six. */
        internal fun formatUsdt(micro: Long): String {
            val value = BigDecimal.valueOf(micro, 6).stripTrailingZeros()
            return if (value.scale() < 2) value.setScale(2).toPlainString() else value.toPlainString()
        }

        private fun qrCode(text: String): Bitmap {
            val matrix = QRCodeWriter().encode(
                text,
                BarcodeFormat.QR_CODE,
                QR_SIZE_PX,
                QR_SIZE_PX,
                mapOf(EncodeHintType.MARGIN to 1),
            )
            val pixels = IntArray(matrix.width * matrix.height) { index ->
                if (matrix.get(index % matrix.width, index / matrix.width)) Color.BLACK else Color.WHITE
            }
            return Bitmap.createBitmap(pixels, matrix.width, matrix.height, Bitmap.Config.RGB_565)
        }
    }
}
