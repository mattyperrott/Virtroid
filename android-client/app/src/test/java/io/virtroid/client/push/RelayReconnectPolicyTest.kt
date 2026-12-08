package io.virtroid.client.push

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import kotlin.random.Random

class RelayReconnectPolicyTest {
    private val wifi = RelayNetwork(id = 100L, blocked = false, validated = true)
    private val mobile = RelayNetwork(id = 200L, blocked = false, validated = true)
    private val noInternet = wifi.copy(validated = false)
    private val blocked = wifi.copy(blocked = true)

    @Test
    fun failuresWithoutANetworkNeverWarn() {
        val policy = RelayReconnectPolicy()

        for (minute in 0..120) {
            assertNull(policy.onFailure(minute * 60_000L, RelayNetwork.NONE, RelayNetwork.NONE))
        }
    }

    @Test
    fun failuresOnABlockedOrUnvalidatedNetworkNeverWarn() {
        val policy = RelayReconnectPolicy()

        for (minute in 0..120) {
            assertNull(policy.onFailure(minute * 60_000L, blocked, blocked))
            assertNull(policy.onFailure(minute * 60_000L, noInternet, noInternet))
        }
    }

    @Test
    fun aFailureAcrossANetworkChangeDoesNotCount() {
        val policy = RelayReconnectPolicy()

        for (minute in 0..120) {
            assertNull(policy.onFailure(minute * 60_000L, wifi, mobile))
            assertNull(policy.onFailure(minute * 60_000L, wifi, RelayNetwork.NONE))
            assertNull(policy.onFailure(minute * 60_000L, wifi, noInternet))
        }
    }

    @Test
    fun aShortOutageWhileOnlineDoesNotWarn() {
        val policy = RelayReconnectPolicy()

        // What used to log: three quick failures a few seconds apart.
        assertNull(policy.onFailure(0L, wifi, wifi))
        assertNull(policy.onFailure(3_000L, wifi, wifi))
        assertNull(policy.onFailure(9_000L, wifi, wifi))
        assertNull(policy.onFailure(119_000L, wifi, wifi))
    }

    @Test
    fun anOutageWhileOnlineWarnsAfterTwoMinutesThenEveryHalfHour() {
        val policy = RelayReconnectPolicy()

        assertNull(policy.onFailure(0L, wifi, wifi))
        assertNull(policy.onFailure(30_000L, wifi, wifi))
        assertEquals(120_000L, policy.onFailure(120_000L, wifi, wifi))
        assertNull(policy.onFailure(180_000L, wifi, wifi))
        assertNull(policy.onFailure(120_000L + 29 * 60_000L, wifi, wifi))
        assertEquals(32 * 60_000L, policy.onFailure(32 * 60_000L, wifi, wifi))
    }

    @Test
    fun twoMinutesNeedsAtLeastThreeFailures() {
        val policy = RelayReconnectPolicy()

        assertNull(policy.onFailure(0L, wifi, wifi))
        assertNull(policy.onFailure(10 * 60_000L, wifi, wifi))
        assertEquals(20 * 60_000L, policy.onFailure(20 * 60_000L, wifi, wifi))
    }

    @Test
    fun aNewNetworkStartsTheOutageClockAgain() {
        val policy = RelayReconnectPolicy()

        assertNull(policy.onFailure(0L, wifi, wifi))
        assertNull(policy.onFailure(60_000L, wifi, wifi))
        policy.onNetworkChanged()
        assertNull(policy.onFailure(150_000L, mobile, mobile))
        assertNull(policy.onFailure(200_000L, mobile, mobile))
        assertNull(policy.onFailure(260_000L, mobile, mobile))
        assertEquals(120_000L, policy.onFailure(270_000L, mobile, mobile))
    }

    @Test
    fun aNewNetworkDoesNotRepeatAWarningSoonerThanHalfAnHour() {
        val policy = RelayReconnectPolicy()
        listOf(0L, 60_000L, 120_000L).forEach { policy.onFailure(it, wifi, wifi) }

        policy.onNetworkChanged()
        listOf(130_000L, 200_000L).forEach { assertNull(policy.onFailure(it, mobile, mobile)) }
        assertNull(policy.onFailure(260_000L, mobile, mobile))
    }

    @Test
    fun aConnectionEndsTheOutage() {
        val policy = RelayReconnectPolicy()
        listOf(0L, 60_000L).forEach { policy.onFailure(it, wifi, wifi) }

        policy.onConnected()
        assertNull(policy.onFailure(130_000L, wifi, wifi))
        assertNull(policy.onFailure(200_000L, wifi, wifi))
        assertEquals(120_000L, policy.onFailure(250_000L, wifi, wifi))
    }

    @Test
    fun aConnectionLetsTheNextOutageWarnAgain() {
        val policy = RelayReconnectPolicy()
        listOf(0L, 60_000L, 120_000L).forEach { policy.onFailure(it, wifi, wifi) }

        policy.onConnected()
        listOf(300_000L, 360_000L).forEach { assertNull(policy.onFailure(it, wifi, wifi)) }
        assertEquals(120_000L, policy.onFailure(420_000L, wifi, wifi))
    }

    @Test
    fun delaysDoubleUpToAMinuteWithHalfJitterEitherWay() {
        val policy = RelayReconnectPolicy()
        val bases = listOf(2_000L, 4_000L, 8_000L, 16_000L, 32_000L, 60_000L, 60_000L)
        val random = Random(7)

        bases.forEach { base ->
            val delay = policy.nextDelayMs(random)
            assertTrue("$delay for base $base", delay >= base / 2 && delay < base / 2 + base)
        }
    }

    @Test
    fun aNewNetworkOrAConnectionStartsTheDelaysOver() {
        val policy = RelayReconnectPolicy(initialDelayMs = 2_000L)
        val noJitter = object : Random() {
            override fun nextBits(bitCount: Int) = 0
            override fun nextLong(until: Long) = until / 2
        }
        repeat(5) { policy.nextDelayMs(noJitter) }

        policy.onNetworkChanged()
        assertEquals(2_000L, policy.nextDelayMs(noJitter))
        policy.nextDelayMs(noJitter)
        policy.onConnected()
        assertEquals(2_000L, policy.nextDelayMs(noJitter))
    }

    @Test
    fun aDifferentReturningOrNewlyValidatedNetworkIsANewWay() {
        assertTrue(mobile.isNewWayFrom(wifi))
        assertTrue(wifi.isNewWayFrom(RelayNetwork.NONE))
        assertTrue(wifi.isNewWayFrom(blocked))
        assertTrue(wifi.isNewWayFrom(noInternet))
    }

    @Test
    fun theSameNetworkNoNetworkOrABlockedOneIsNotANewWay() {
        assertFalse(wifi.isNewWayFrom(wifi))
        assertFalse(noInternet.isNewWayFrom(wifi))
        assertFalse(RelayNetwork.NONE.isNewWayFrom(wifi))
        assertFalse(blocked.isNewWayFrom(wifi))
        assertFalse(mobile.copy(blocked = true).isNewWayFrom(wifi))
    }

    @Test
    fun anUnknownNetworkCountsAsOnline() {
        assertTrue(RelayNetwork.UNKNOWN.usable)
        assertTrue(RelayNetwork.UNKNOWN.online)
        assertFalse(RelayNetwork.NONE.usable)
    }
}
