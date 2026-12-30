package dev.twitchrecorder.player

import android.content.Context
import android.content.SharedPreferences
import android.os.Handler
import android.os.Looper
import java.security.MessageDigest
import java.util.UUID
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import org.json.JSONObject

private const val LIMIT = 4 * 1024 * 1024
private const val PREFIX = "TwitchListener-v1-"
private val snapshotName = Regex("$PREFIX[0-9a-f]{32}[.]json")
private val recordingName = Regex("[a-zA-Z0-9_-]+[.][tT][sS]")
private val bookmarkField = Regex("b[0-9a-f]{32}")
private fun newId() = UUID.randomUUID().toString().replace("-", "")

internal data class Change(val time: Long, val value: String) {
    fun wins(old: Change?, field: String): Boolean {
        if (old == null || time != old.time) return old == null || time > old.time
        return if (field == "p") value.toLong() > old.value.toLong() else value > old.value
    }
}

private fun String.validMillis() = toLongOrNull()?.let { it in 0L..604800000L && it.toString() == this } == true

internal fun decodeHistory(json: String, now: Long): Map<String, Change> {
    val data = JSONObject(json)
    return buildMap {
        for (key in data.keys()) {
            if (key.substringBefore('|').length > 255 || !recordingName.matches(key.substringBefore('|'))) continue
            val entry = data.optJSONObject(key) ?: continue
            val t = entry.optLong("t")
            val v = entry.opt("v") as? String ?: continue
            if (t !in 1..now + 86400000L) continue
            val field = key.substringAfter('|', "")
            val valid = when (field) {
                "w", "f" -> v == "0" || v == "1"
                "p" -> v.validMillis()
                else -> bookmarkField.matches(field) && (v.isEmpty() || (':' in v &&
                    v.substringBefore(':').validMillis() &&
                    v.substringAfter(':').let { it.codePointCount(0, it.length) <= 120 }))
            }
            if (valid) put(key, Change(t, v))
        }
    }
}

internal fun encodeHistory(entries: Map<String, Change>): ByteArray {
    val json = JSONObject()
    for ((key, change) in entries.toSortedMap()) {
        if (recordingName.matches(key.substringBefore('|')))
            json.put(key, JSONObject().put("t", change.time).put("v", change.value))
    }
    return json.toString().toByteArray().also { require(it.size <= LIMIT) }
}

data class Marker(val field: String, val ms: Long, val label: String)

// Local edits are durable even without Drive. Each installation only replaces its own
// snapshot. A cleared field keeps its timestamp so offline copies cannot resurrect it.
object History {
    private lateinit var prefs: SharedPreferences
    private lateinit var app: Context
    private val entries = mutableMapOf<String, Change>()
    private val names = mutableMapOf<String, String>()
    private val worker = Executors.newSingleThreadScheduledExecutor()
    private val main by lazy { Handler(Looper.getMainLooper()) }
    private val seen = mutableMapOf<String, String>()
    private var queued = false
    var observer: ((Boolean, Set<String>) -> Unit)? = null
    private var lastCheckpoint = 0L

    @Synchronized fun init(context: Context) {
        if (::prefs.isInitialized) return
        app = context.applicationContext
        prefs = app.getSharedPreferences("library", Context.MODE_PRIVATE)
        for ((key, raw) in prefs.all) {
            if (!key.startsWith("history:") || raw !is String) continue
            val time = raw.substringBefore(':').toLongOrNull() ?: continue
            entries[key.removePrefix("history:")] = Change(time, raw.substringAfter(':'))
        }
        if (!prefs.contains("device")) prefs.edit().putString("device", newId()).apply()
    }

    @Synchronized fun bind(files: Collection<Recording>) {
        val editor = prefs.edit()
        for (file in files) {
            val key = file.key
            val name = if (file.source.startsWith(Drive.API + "/") && recordingName.matches(file.name)) file.name else key
            names[key] = name
            for ((field, legacy) in listOf("w" to "watched", "f" to "star", "p" to "position")) {
                val old = "$legacy:$key"
                if (!prefs.contains(old)) continue
                val value = if (field == "p") prefs.getLong(old, 0).toString() else if (prefs.getBoolean(old, false)) "1" else "0"
                if (value != "0") apply(editor, "$name|$field", Change(1, value))
                editor.remove(old)
            }
        }
        editor.apply()
    }

    private fun apply(editor: SharedPreferences.Editor, id: String, change: Change) {
        if (!change.wins(entries[id], id.substringAfter('|'))) return
        entries[id] = change
        editor.putString("history:$id", "${change.time}:${change.value}")
    }

    @Synchronized fun get(key: String, field: String) = entries["${names[key] ?: key}|$field"]?.value ?: "0"

    @Synchronized fun set(key: String, field: String, value: String, checkpoint: Boolean = false) {
        val id = "${names[key] ?: key}|$field"
        val old = entries[id]
        if (old?.value == value) {
            if (!checkpoint && field == "p" && Drive.auth.token != null) schedule()
            return
        }
        val editor = prefs.edit()
        apply(editor, id, Change(maxOf(System.currentTimeMillis(), (old?.time ?: 0) + 1), value))
        editor.apply()
        if (names[key] != key && Drive.auth.token != null && prefs.contains("archiveFolder")) {
            if (checkpoint && System.currentTimeMillis() - lastCheckpoint < 30000) return
            lastCheckpoint = System.currentTimeMillis()
            schedule()
        }
    }

    @Synchronized fun markers(key: String): List<Marker> {
        val prefix = "${names[key] ?: key}|b"
        return entries.mapNotNull { (id, entry) ->
            if (!id.startsWith(prefix) || entry.value.isEmpty()) return@mapNotNull null
            Marker(id.substringAfter('|'), entry.value.substringBefore(':').toLong(), entry.value.substringAfter(':'))
        }.sortedBy { it.ms }
    }

    fun add(key: String, ms: Long, label: String) = set(key, "b" + newId(), "$ms:$label")

    @Synchronized private fun schedule() {
        if (queued) return
        queued = true
        worker.schedule({
            synchronized(this) { queued = false }
            exchange()
        }, 3, TimeUnit.SECONDS)
    }

    fun refresh(done: ((Boolean) -> Unit)? = null) {
        worker.execute { exchange(done) }
    }

    private fun exchange(done: ((Boolean) -> Unit)? = null) {
        val moved = mutableSetOf<String>()
        val ok = runCatching {
            val access = Drive.auth.token ?: throw Unauthorized()
            val folder = Drive.folder(app)
            check(folder == prefs.getString("archiveFolder", null))
            check(access === Drive.auth.token)
            val mine = "$PREFIX${prefs.getString("device", null)}.json"
            val files = Drive.list(app, "'root' in parents and 'me' in owners and name contains '$PREFIX'")
                .filter { snapshotName.matches(it.getString("name")) }
            val own = files.filter { it.getString("name") == mine }
            check(own.size <= 1)
            for (file in files) {
                val id = file.getString("id")
                val hash = file.optString("md5Checksum")
                check(hash.isNotEmpty() && file.optLong("size") in 2..LIMIT.toLong())
                if (seen[id] == hash) continue
                val conn = Drive.open(app, "${Drive.API}/$id?alt=media")
                val incoming = try {
                    val bytes = conn.inputStream.use { input ->
                        val out = java.io.ByteArrayOutputStream()
                        val buffer = ByteArray(8192)
                        while (true) {
                            val n = input.read(buffer)
                            if (n < 0) break
                            require(out.size() + n <= LIMIT)
                            out.write(buffer, 0, n)
                        }
                        out.toByteArray()
                    }
                    decodeHistory(String(bytes, Charsets.UTF_8), System.currentTimeMillis())
                } finally { conn.disconnect() }
                check(access === Drive.auth.token)
                synchronized(this) {
                    val editor = prefs.edit()
                    for ((key, change) in incoming) {
                        val old = entries[key]
                        apply(editor, key, change)
                        if (key.endsWith("|p") && entries[key] != old) moved.add(key.removeSuffix("|p"))
                    }
                    editor.apply()
                }
                seen[id] = hash
            }
            val data = encodeHistory(synchronized(this) { entries.toMap() })
            val hash = MessageDigest.getInstance("MD5").digest(data).joinToString("") { "%02x".format(it) }
            if (data.size > 2 && hash != own.firstOrNull()?.optString("md5Checksum"))
                Drive.uploadHistory(access, mine, own.firstOrNull()?.getString("id"), data)
        }.isSuccess
        main.post { observer?.invoke(ok, moved); done?.invoke(ok) }
    }
}
