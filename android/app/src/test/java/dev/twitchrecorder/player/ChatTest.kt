package dev.twitchrecorder.player

import org.junit.Assert.assertEquals
import org.junit.Test

class ChatTest {
    @Test fun ordersChatAndFollowsSeeksIncludingTies() {
        val chat = readChat("""
            {"offset_seconds":2.5,"username":"u","message":"Hi!"}
            {"offset_seconds":0,"username":"a","display_name":"Alice","message":"👋"}
            {"offset_seconds":2.5,"username":"b","message":"hello"}
        """.trimIndent().byteInputStream())
        assertEquals(ChatLine(0, "Alice", "👋"), chat.first())
        assertEquals(ChatLine(2500, "u", "Hi!"), chat[1])
        assertEquals(3, chat.visibleCount(2500))
        assertEquals(1, chat.visibleCount(2499))
        assertEquals(0, chat.visibleCount(-1))
    }

    @Test fun skipsCorruptOrOversizedLinesAndReadsFinalRecordWithoutNewline() {
        val good = """{"offset_seconds":0.125,"username":"a","message":"x"}"""
        val input = listOf("bad", " ".repeat(20000) + good,
            good.replace("0.125","-1"), good.replace("0.125","\"1\""),
            good.replace("\"x\"", "null"), good).joinToString("\r\n")
        assertEquals(listOf(ChatLine(125, "a", "x")), readChat(input.byteInputStream()))
    }
}
