package dev.twitchrecorder.player

import java.io.File
import java.io.InputStream
import java.io.IOException
import java.io.FileOutputStream
import java.security.MessageDigest

private fun String.digestKey() = MessageDigest.getInstance("SHA-256").digest(toByteArray())
    .joinToString("") { "%02x".format(it) }

data class Recording(val name: String, val source: String, val size: Long, val md5: String = "", val modified: Long = 0, val chatId: String = "") {
    val key = source.digestKey()
    val title get() = name.substringBeforeLast('.').replace('_', ' ')
    val revision get() = "$size:" + md5.ifBlank { modified.toString() }
    fun partial(dir: File) = File(dir, "$key.${revision.digestKey()}.part")
    fun local(dir: File) = File(dir, key)
}

fun nextUnwatched(names: List<String>, current: String, direction: Int, watched: (String) -> Boolean): String? {
    var i = names.indexOf(current)
    if (i < 0) return null
    while (true) {
        i += direction
        val name = names.getOrNull(i) ?: return null
        if (!watched(name)) return name
    }
}

private fun MessageDigest.include(file: File) {
    file.inputStream().use { input ->
        val buffer = ByteArray(128 * 1024)
        while (true) {
            if (Thread.currentThread().isInterrupted) throw InterruptedException()
            val n = input.read(buffer)
            if (n < 0) break
            update(buffer, 0, n)
        }
    }
}

private fun MessageDigest.matches(expected: String) =
    digest().joinToString("") { "%02x".format(it) }.equals(expected, true)

private fun Recording.matchesSize(file: File): Boolean {
    val bytes = file.length()
    return bytes > 0 && (size < 0 || bytes == size) && file.isFile
}

fun Recording.verified(file: File): Boolean {
    if (md5.isBlank() || !matchesSize(file)) return false
    return MessageDigest.getInstance("MD5").apply { include(file) }.matches(md5)
}

fun Recording.alreadySaved(dir: File, savedRevision: String?, partial: File = partial(dir)): Boolean {
    val target = local(dir)
    if (savedRevision == revision) return matchesSize(target)
    // Promotion renames the partial away. While it exists, the old copy is unchanged.
    return !partial.exists() && verified(target)
}

fun Recording.finishComplete(dir: File, partial: File): Boolean {
    if (size <= 0 || !verified(partial)) return false
    check(partial.renameTo(local(dir))) { "Could not save file" }
    return true
}

private val partName = Regex("([0-9a-f]{64})(?:[.](?:[0-9a-f-]{36}|[0-9a-f]{64}))?[.]part")

fun cleanPartials(dir: File, names: Set<String>, activeKeys: Set<String>, cutoff: Long) {
    var failures = 0
    for (name in names) {
        val key = partName.matchEntire(name)?.groupValues?.get(1) ?: continue
        if (key in activeKeys) continue
        val file = File(dir, name)
        if (file.isFile && file.lastModified() < cutoff && !file.delete() && file.exists()) failures++
    }
    if (failures > 0) throw IOException("Failed to remove $failures expired partial files")
}

fun Recording.resumeOffset(partial: File): Long {
    val bytes = partial.length()
    return if ((md5.isNotBlank() || modified > 0) &&
        bytes in 1 until size) bytes else 0
}

fun Recording.downloadDigest(partial: File, offset: Long): MessageDigest? {
    if (md5.isBlank()) return null
    return MessageDigest.getInstance("MD5").apply { if (offset > 0) include(partial) }
}

fun Recording.download(dir: File, input: InputStream, partial: File = partial(dir),
                       offset: Long = 0, hash: MessageDigest? = downloadDigest(partial, offset),
                       progress: (Long) -> Unit) {
    var resumable = false
    try {
        input.use { src ->
            require(offset == 0L || partial.length() == offset)
            if (offset == 0L) hash?.reset() // Drive may ignore the requested range.
            FileOutputStream(partial, offset > 0).buffered().use { out ->
                val buffer = ByteArray(128 * 1024)
                var total = offset
                while (true) {
                    if (Thread.currentThread().isInterrupted) throw InterruptedException()
                    val n = src.read(buffer)
                    if (n == -1) break
                    out.write(buffer, 0, n)
                    hash?.update(buffer, 0, n)
                    total += n
                    progress(total)
                }
                if (total < size && (md5.isNotBlank() || modified > 0)) throw IOException("Incomplete download")
                check(total > 0 && (size < 0 || total == size)) { "Incomplete download" }
            }
        }
        if (md5.isNotBlank()) check(hash?.matches(md5) == true) { "Drive checksum mismatch" }
        check(partial.renameTo(local(dir))) { "Could not save file" }
    } catch (e: Exception) {
        resumable = e is IOException || e is InterruptedException
        throw e
    } finally {
        if (!resumable) partial.delete()
    }
}
