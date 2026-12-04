package io.virtroid.client

import io.virtroid.client.api.WalletEntry
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class WalletFormatTest {
    @Test
    fun formatsUsdtFromMillionths() {
        assertEquals("0.00", WalletActivity.formatUsdt(0))
        assertEquals("25.00", WalletActivity.formatUsdt(25_000_000))
        assertEquals("69.190552", WalletActivity.formatUsdt(69_190_552))
        assertEquals("0.10", WalletActivity.formatUsdt(100_000))
        assertEquals("-1.25", WalletActivity.formatUsdt(-1_250_000))
    }

    @Test
    fun tellsPrivateServerTimeFromRuntimeTime() {
        fun entry(kind: String, reference: String) = WalletEntry(kind, -1_000, reference, "2026-12-04T10:00:00Z")
        assertTrue(WalletActivity.isServerTime(entry("runtime", "vm:pvm-0123abcd:2026-12-04T10")))
        assertFalse(WalletActivity.isServerTime(entry("runtime", "runtime:5f0c:2026-12-04T10")))
        assertFalse(WalletActivity.isServerTime(entry("storage", "storage:2026-12")))
        assertFalse(WalletActivity.isServerTime(entry("deposit", "vm:not-a-charge")))
    }

    @Test
    fun trialMinimumComesFromTheServer() {
        assertTrue(WalletActivity.trialNeedsMinimum(10_000_000))
        // Older servers send none: any deposit ends the trial there.
        assertFalse(WalletActivity.trialNeedsMinimum(0))
        assertFalse(WalletActivity.trialNeedsMinimum(1))
    }
}
