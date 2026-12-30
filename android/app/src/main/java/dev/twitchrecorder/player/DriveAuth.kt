package dev.twitchrecorder.player

import java.io.IOException
import java.util.concurrent.atomic.AtomicReference

class Unauthorized : IOException("Drive authorization expired. Reconnect Drive.")

class DriveAuth {
    private val current = AtomicReference<String?>()
    var token: String?
        get() = current.get()
        set(value) = current.set(value)

    fun <T> request(renew: (String) -> String, send: (String) -> T): T {
        val first = token ?: throw Unauthorized()
        try {
            return send(first)
        } catch (_: Unauthorized) {
            // Only network workers wait for renewal. Never overwrite an interactive login.
            val fresh = synchronized(this) {
                if (token === first) {
                    try {
                        current.compareAndSet(first, renew(first))
                    } catch (error: Exception) {
                        current.compareAndSet(first, null)
                        throw error
                    }
                }
                token ?: throw Unauthorized()
            }
            try {
                return send(fresh)
            } catch (error: Unauthorized) {
                current.compareAndSet(fresh, null)
                throw error
            }
        }
    }
}
