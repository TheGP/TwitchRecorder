package dev.twitchrecorder.player

import org.junit.Assert.*
import org.junit.Test

class HistoryTest {
    private val marker = "a.ts|b" + "a".repeat(32)
    @Test fun desktopSnapshotRoundTripsWithoutLocalPickerHistory() {
        val json = """{"a.ts|p":{"t":1,"v":"125000"},"a.ts|f":{"t":2,"v":"0"},
            "a.ts|w":{"t":3,"v":"1"},"$marker":{"t":4,"v":"124999:Intro: 🎧"}}"""
        val items = decodeHistory(json, 100)
        assertEquals(4, items.size)
        assertEquals("124999:Intro: 🎧", items[marker]?.value)
        val data = encodeHistory(items + ("local|p" to Change(5, "100")))
        assertEquals(items, decodeHistory(String(data), 100))
    }

    @Test fun newerRewindOrDeletionWinsAgainstOfflineEdits() {
        assertTrue(Change(2, "90").wins(Change(1, "100"), "p"))
        assertTrue(Change(1, "100").wins(Change(1, "90"), "p"))
        assertFalse(Change(1, "90").wins(Change(1, "100"), "p"))
        assertTrue(Change(3, "").wins(Change(2, "100:label"), marker))
        assertFalse(Change(2, "100:label").wins(Change(3, ""), marker))
        assertTrue(Change(3, "0").wins(Change(2, "1"), "w"))
        assertEquals("", decodeHistory("""{"$marker":{"t":3,"v":""}}""", 10)[marker]?.value)
    }

    @Test fun ignoresInvalidOrFutureFields() {
        val json = """{"../a.ts|p":{"t":1,"v":"100"},"a.ts|p":{"t":1,"v":"-1"},
            "a.ts|f":{"t":1,"v":"2"},"a.ts|w":{"t":999999999,"v":"1"},
            "$marker":{"t":3,"v":"bad:label"},"a.ts|x":{"t":1,"v":"1"}}"""
        assertTrue(decodeHistory(json, 100).isEmpty())
    }
}
