package io.virtroid.client.push

import android.content.Context
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update

/**
 * Follows the phone's default network for the notification relay, so the
 * relay waits for a network instead of failing against none, and tries
 * again as soon as one appears.
 */
internal class RelayNetworkWatcher(context: Context) {
    private val connectivity = context.applicationContext.getSystemService(ConnectivityManager::class.java)
    private val _state = MutableStateFlow(RelayNetwork.UNKNOWN)
    private var registered = false

    val state: StateFlow<RelayNetwork> = _state.asStateFlow()

    // Android calls these in order on its own thread: onAvailable is always
    // followed at once by onCapabilitiesChanged (and, from Android 10,
    // onBlockedStatusChanged), which fill in what onAvailable leaves out.
    private val callback = object : ConnectivityManager.NetworkCallback() {
        override fun onAvailable(network: Network) {
            val id = network.networkHandle
            _state.update { current ->
                if (current.id == id) current else RelayNetwork(id, blocked = false, validated = false)
            }
        }

        override fun onCapabilitiesChanged(network: Network, capabilities: NetworkCapabilities) {
            update(network) { it.copy(validated = capabilities.hasCapability(NetworkCapabilities.NET_CAPABILITY_VALIDATED)) }
        }

        // Android 10 and later: battery, data saver or app sleep rules can
        // keep a network from Virtroid while the phone itself is online.
        override fun onBlockedStatusChanged(network: Network, blocked: Boolean) {
            update(network) { it.copy(blocked = blocked) }
        }

        override fun onLost(network: Network) {
            update(network) { RelayNetwork.NONE }
        }
    }

    fun start() {
        val manager = connectivity ?: return
        if (registered) return
        registered = runCatching {
            // Until the callback reports, the network Android says is active.
            // A blocked app sees none here; the callback then says blocked.
            _state.value = manager.activeNetwork?.let { network ->
                RelayNetwork(
                    id = network.networkHandle,
                    blocked = false,
                    validated = manager.getNetworkCapabilities(network)
                        ?.hasCapability(NetworkCapabilities.NET_CAPABILITY_VALIDATED) == true,
                )
            } ?: RelayNetwork.NONE
            manager.registerDefaultNetworkCallback(callback)
        }.isSuccess
        // Without the callback the state would never change: retry blind, as before.
        if (!registered) _state.value = RelayNetwork.UNKNOWN
    }

    fun stop() {
        if (!registered) return
        registered = false
        runCatching { connectivity?.unregisterNetworkCallback(callback) }
    }

    private fun update(network: Network, change: (RelayNetwork) -> RelayNetwork) {
        val id = network.networkHandle
        _state.update { current -> if (current.id == id) change(current) else current }
    }
}
