package dev.twitchrecorder.player

import com.google.android.gms.common.api.CommonStatusCodes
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

internal fun driveAuthMessage(status: Int?, fallback: String): String {
    if (status == null) return fallback
    val detail = when (status) {
        CommonStatusCodes.DEVELOPER_ERROR ->
            "Check the Android OAuth client in Google Cloud. Its package and signing SHA-1 must match this build."
        CommonStatusCodes.NETWORK_ERROR -> "Check your internet connection and try again."
        CommonStatusCodes.CANCELED -> "Google authorization was cancelled or interrupted."
        CommonStatusCodes.INVALID_ACCOUNT -> "Choose an account signed in on this device."
        CommonStatusCodes.SIGN_IN_REQUIRED -> "Sign in to Google on this device and retry."
        else -> fallback
    }
    return "Google error $status. $detail"
}
