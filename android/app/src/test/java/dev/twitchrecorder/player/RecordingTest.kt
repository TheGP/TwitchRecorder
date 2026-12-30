package dev.twitchrecorder.player

import org.junit.Assert.*
import org.junit.Rule
import org.junit.Test
import org.junit.rules.TemporaryFolder

class RecordingTest {
    @get:Rule val dir = TemporaryFolder()
    private val file = Recording("../../clip.ts", "content://drive/example", 3, "900150983cd24fb0d6963f7d28e17f72")

    @Test fun verifiedDownloadUsesPrivateName() {
        file.download(dir.root,"abc".byteInputStream()) { assertEquals(3L,it) }
        assertEquals("abc",file.local(dir.root).readText())
        assertEquals(dir.root,file.local(dir.root).parentFile)
        assertEquals(1,dir.root.list()!!.size)
    }

    @Test fun badDownloadsNeverReplaceGoodCopy() {
        val target = file.local(dir.root)
        target.writeText("good")
        for (bad in listOf("abd", "abcd")) {
            assertThrows(IllegalStateException::class.java) {
                file.download(dir.root,bad.byteInputStream()) {}
            }
            assertEquals("good",target.readText())
            assertEquals(1,dir.root.list()!!.size)
        }
    }

    @Test fun shortResponseCanResumeWithoutReplacingLocalCopy() {
        file.local(dir.root).writeText("old")
        assertThrows(java.io.IOException::class.java) {
            file.download(dir.root, "ab".byteInputStream()) {}
        }
        assertEquals("old", file.local(dir.root).readText())
        val partial = dir.root.listFiles()!!.single { it.name.endsWith(".part") }
        assertEquals(2L, file.resumeOffset(partial))
    }

    @Test fun interruptionKeepsOnlyResumableBytes() {
        assertThrows(InterruptedException::class.java) {
            file.download(dir.root,"ab".byteInputStream()) { throw InterruptedException() }
        }
        val partial = dir.root.listFiles()!!.single()
        assertEquals(2L, file.resumeOffset(partial))
        assertFalse(file.local(dir.root).exists())
        file.download(dir.root, "c".byteInputStream(), partial, file.resumeOffset(partial)) {
            assertEquals(3L, it)
        }
        assertEquals("abc", file.local(dir.root).readText())
        assertFalse(partial.exists())
    }

    @Test fun skipWatchedInBothDirections() {
        val order = listOf("a","b","c","d","e")
        val seen = setOf("b","c","d")
        assertEquals("a",nextUnwatched(order,"c",-1,seen::contains))
        assertEquals("e",nextUnwatched(order,"c",1,seen::contains))
        assertNull(nextUnwatched(order,"e",1,seen::contains))
        assertNull(nextUnwatched(order,"missing",1,seen::contains))
    }

    @Test fun changedDriveContentInvalidatesOnlyTheOfflineRevision() {
        val changed = file.copy(md5 = "another checksum")
        assertEquals(file.key, changed.key)
        assertNotEquals(file.revision, changed.revision)
        assertNotEquals(file.revision, file.copy(size = 4).revision)
        assertEquals(file.revision, file.copy(name = "renamed.ts").revision)
    }

    @Test fun pickerDownloadWithoutChecksumStillChecksLength() {
        val picked = file.copy(md5 = "")
        assertNotEquals(picked.revision, picked.copy(modified = 42).revision)
        picked.download(dir.root, "xyz".byteInputStream()) {}
        assertThrows(IllegalStateException::class.java) {
            picked.download(dir.root, "xy".byteInputStream()) {}
        }
        assertEquals("xyz", picked.local(dir.root).readText())
    }

    @Test fun legacyCopyRequiresMatchingChecksumAndSize() {
        val old = file.local(dir.root)
        old.writeText("xyz")
        assertFalse(file.verified(old))
        old.writeText("abc")
        assertTrue(file.verified(old))
        assertFalse(file.copy(size = 4).verified(old))
        assertFalse(file.copy(md5 = "").verified(old))
    }

    @Test fun corruptPrefixCannotReplaceVerifiedOfflineCopy() {
        file.local(dir.root).writeText("abc")
        val part = dir.newFile("partial")
        part.writeText("xx")
        assertThrows(IllegalStateException::class.java) {
            file.download(dir.root, "c".byteInputStream(), part, 2) {}
        }
        assertFalse(part.exists())
        assertEquals("abc", file.local(dir.root).readText())
    }

    @Test fun retryReusesOnlyTheSameRevision() {
        val part = file.partial(dir.root)
        part.writeText("ab")
        assertEquals(part, file.copy(name = "renamed").partial(dir.root))
        assertNotEquals(part, file.copy(md5 = "changed").partial(dir.root))
        file.copy().download(dir.root, "c".byteInputStream(), offset = 2) {}
        assertEquals("abc", file.local(dir.root).readText())
    }

    @Test fun retryRecognizesPromotionBeforeAndAfterRevisionCommit() {
        assertFalse(file.alreadySaved(dir.root, file.revision))
        file.download(dir.root, "abc".byteInputStream()) {}
        assertTrue(file.alreadySaved(dir.root, null))
        assertTrue(file.alreadySaved(dir.root, "previous"))
        assertTrue(file.alreadySaved(dir.root, file.revision))
        file.local(dir.root).writeText("ab")
        assertFalse(file.alreadySaved(dir.root, file.revision))
        file.local(dir.root).writeText("xyz")
        assertFalse(file.alreadySaved(dir.root, "previous"))
        val picked = file.copy(md5 = "", modified = 42)
        assertFalse(picked.alreadySaved(dir.root, null))
        assertTrue(picked.alreadySaved(dir.root, picked.revision))
    }

    @Test fun retrySkipsReadingOldCopyUntilPromotion() {
        file.local(dir.root).writeText("old")
        val part = file.partial(dir.root)
        assertThrows(java.net.ConnectException::class.java) {
            file.transferIfNeeded(dir.root, "previous", part) {
                throw java.net.ConnectException("offline")
            }
        }
        assertTrue(part.isFile)
        assertEquals(0L, part.length())
        assertEquals("old", file.local(dir.root).readText())
        Thread.currentThread().interrupt()
        try {
            // A checksum read would throw InterruptedException.
            assertFalse(file.alreadySaved(dir.root, "previous", part))
        } finally {
            Thread.interrupted()
        }
        part.writeText("abc")
        assertTrue(file.finishComplete(dir.root, part))
        assertTrue(file.alreadySaved(dir.root, "previous", part))
    }

    @Test fun verificationBurstSchedulesOneRefreshAndAllowsLaterUpdates() {
        val queued = mutableListOf<Runnable>()
        val batches = mutableListOf<Map<String, String>>()
        val refresh = VerificationRefresh({ queued.add(it) }) { batches.add(it) }
        val expected = (1..500).associate { "key$it" to "version$it" }
        expected.forEach { (key, version) -> refresh.add(key, version) }
        assertTrue(batches.isEmpty())
        queued.single().run()
        assertEquals(expected, batches.single())
        queued.clear()
        refresh.add("key1", "new")
        queued.single().run()
        assertEquals(listOf(expected, mapOf("key1" to "new")), batches)
    }

    @Test fun cleanupWaitsForTransferAndReportsFailures() {
        val lock = java.util.concurrent.locks.ReentrantLock()
        lock.lock()
        val cleanup = try {
            cleanupAfterTransfer(lock) {
                check(lock.isHeldByCurrentThread)
                throw java.io.IOException("query failed")
            }.also { assertFalse(it.isDone) }
        } finally {
            lock.unlock()
        }
        val error = assertThrows(java.util.concurrent.ExecutionException::class.java) {
            cleanup.get(5, java.util.concurrent.TimeUnit.SECONDS)
        }
        assertTrue(error.cause is java.io.IOException)
    }

    @Test fun ignoredRangeResetsPrecomputedPrefix() {
        val part = file.partial(dir.root)
        part.writeText("ab")
        val digest = file.downloadDigest(part, 2)
        file.download(dir.root, "abc".byteInputStream(), part, 0, digest) {}
        assertEquals("abc", file.local(dir.root).readText())
    }

    @Test fun completePartialMustPassChecksumBeforePromotion() {
        val part = file.partial(dir.root)
        file.local(dir.root).writeText("old")
        part.writeText("xyz")
        assertFalse(file.finishComplete(dir.root, part))
        assertEquals("old", file.local(dir.root).readText())
        part.writeText("abc")
        assertFalse(file.copy(md5 = "").finishComplete(dir.root, part))
        assertTrue(file.finishComplete(dir.root, part))
        assertFalse(part.exists())
        assertEquals("abc", file.local(dir.root).readText())
    }

    @Test fun cleanupProtectsActiveRecentAndUnrelatedFiles() {
        val active = file.copy(source = "active")
        val keep = active.partial(dir.root)
        val stale = file.partial(dir.root)
        val legacy = dir.newFile("${file.key}.${java.util.UUID.randomUUID()}.part")
        val unrelated = dir.newFile("other.part")
        val recent = file.copy(source = "recent").partial(dir.root)
        recent.writeText("a")
        for (part in listOf(keep, stale, legacy, unrelated)) {
            part.writeText("a")
            assertTrue(part.setLastModified(10000))
        }
        cleanPartials(dir.root, dir.root.list()!!.toSet(), setOf(active.key), 20000)
        assertTrue(keep.exists() && unrelated.exists() && recent.exists())
        assertFalse(stale.exists() || legacy.exists())
    }

    @Test fun onlyIncompleteKnownRevisionsRequestARange() {
        val part = dir.newFile("partial")
        part.writeText("a")
        assertEquals(0L, file.copy(md5 = "").resumeOffset(part))
        assertEquals(1L, file.copy(md5 = "", modified = 42).resumeOffset(part))
        part.writeText("abc")
        assertEquals(0L, file.resumeOffset(part))
    }
}
