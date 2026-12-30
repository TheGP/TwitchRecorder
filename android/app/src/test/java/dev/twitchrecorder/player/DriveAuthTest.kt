package dev.twitchrecorder.player

import org.junit.Assert.*
import org.junit.Test
import java.io.IOException
import java.util.concurrent.CyclicBarrier
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger

class DriveAuthTest {
    private val auth = DriveAuth().apply { token = "expired" }

    @Test fun retriesOnceAndClearsRejectedToken() {
        val attempts = mutableListOf<String>()
        assertThrows(Unauthorized::class.java) {
            auth.request({ "fresh" }) { attempts.add(it); throw Unauthorized() }
        }
        assertEquals(listOf("expired", "fresh"), attempts)
        assertNull(auth.token)
    }

    @Test fun simultaneousFailuresShareOneRenewal() {
        val pool = Executors.newFixedThreadPool(2)
        val barrier = CyclicBarrier(2)
        val renewals = AtomicInteger()
        try {
            val requests = List(2) {
                pool.submit<String> {
                    auth.request({ renewals.incrementAndGet(); "fresh" }) { access ->
                        if (access == "expired") {
                            barrier.await(5, TimeUnit.SECONDS)
                            throw Unauthorized()
                        }
                        access
                    }
                }
            }
            requests.forEach { assertEquals("fresh", it.get(10, TimeUnit.SECONDS)) }
            assertEquals(1, renewals.get())
        } finally {
            pool.shutdownNow()
        }
    }

    @Test fun ordinaryNetworkFailureDoesNotInvalidateAccess() {
        assertThrows(IOException::class.java) {
            auth.request({ error("Unexpected renewal") }) { throw IOException("network") }
        }
        assertEquals("expired", auth.token)
    }

    @Test fun consentRequiredClearsExpiredToken() {
        assertThrows(IOException::class.java) {
            auth.request({ throw IOException("Reconnect") }) { throw Unauthorized() }
        }
        assertNull(auth.token)
    }
}
