package io.virtroid.client.push

import kotlin.random.Random

/**
 * The phone's default network as the notification relay sees it. [id] is
 * the network's handle, null when the phone has no network at all.
 */
internal data class RelayNetwork(
    val id: Long?,
    val blocked: Boolean,
    val validated: Boolean,
) {
    /** Worth trying the server on: there is a network and Android lets Virtroid use it. */
    val usable: Boolean get() = id != null && !blocked

    /**
     * Android's own check says this network reaches the internet, so a
     * failure on it is the server's, not the phone's.
     */
    val online: Boolean get() = usable && validated

    /**
     * Whether this network is a reason to stop waiting and try again now:
     * a different network, one that came back or was unblocked, or one
     * Android has just found to reach the internet.
     */
    fun isNewWayFrom(previous: RelayNetwork): Boolean =
        usable && (id != previous.id || !previous.usable || (validated && !previous.validated))

    companion object {
        val NONE = RelayNetwork(id = null, blocked = false, validated = false)

        /** When Android can't report the network: act as if online, as the relay did before watching it. */
        val UNKNOWN = RelayNetwork(id = -1L, blocked = false, validated = true)
    }
}

/**
 * When the notification relay retries, and which failures deserve a
 * warning in the app's log.
 *
 * A failure counts only when the phone was online, on the same network,
 * for the whole attempt. No network, a network switch or a network without
 * internet is the phone's state, not a fault, and the relay waits it out
 * quietly. A warning needs the server to have been unreachable for
 * [warnAfterMs] over at least [minFailuresToWarn] attempts, and then
 * repeats at most every [warnEveryMs] while it stays that way.
 */
internal class RelayReconnectPolicy(
    private val initialDelayMs: Long = 2_000L,
    private val maxDelayMs: Long = 60_000L,
    private val warnAfterMs: Long = 2 * 60_000L,
    private val warnEveryMs: Long = 30 * 60_000L,
    private val minFailuresToWarn: Int = 3,
) {
    private var nextDelayMs = initialDelayMs
    private var failures = 0
    private var outageSinceMs: Long? = null
    private var lastWarnedAtMs: Long? = null

    /** A stream opened, or ended cleanly: whatever was wrong is over. */
    fun onConnected() {
        nextDelayMs = initialDelayMs
        failures = 0
        outageSinceMs = null
        lastWarnedAtMs = null
    }

    /** A new way to the server: try it soon, and count failures afresh. */
    fun onNetworkChanged() {
        nextDelayMs = initialDelayMs
        failures = 0
        outageSinceMs = null
    }

    /**
     * An attempt failed at [nowMs] (a clock that keeps counting in deep
     * sleep). [atStart] and [atEnd] are the network when it began and when
     * it failed. Returns how long the server has been unreachable when this
     * failure should be logged, otherwise null.
     */
    fun onFailure(nowMs: Long, atStart: RelayNetwork, atEnd: RelayNetwork): Long? {
        if (!atStart.online || atEnd != atStart) return null
        failures++
        val since = outageSinceMs ?: nowMs.also { outageSinceMs = it }
        val outageMs = nowMs - since
        if (failures < minFailuresToWarn || outageMs < warnAfterMs) return null
        val lastWarned = lastWarnedAtMs
        if (lastWarned != null && nowMs - lastWarned < warnEveryMs) return null
        lastWarnedAtMs = nowMs
        return outageMs
    }

    /**
     * How long to wait before the next attempt: doubling from
     * [initialDelayMs] up to [maxDelayMs], jittered by half either way so
     * phones that lost the server together don't all come back in the same
     * second.
     */
    fun nextDelayMs(random: Random): Long {
        val base = nextDelayMs
        nextDelayMs = (base * 2).coerceAtMost(maxDelayMs)
        return base / 2 + random.nextLong(base)
    }
}
