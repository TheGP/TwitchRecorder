package dev.twitchrecorder.player

import android.content.Context
import android.os.Handler
import android.os.Looper
import android.util.Log
import androidx.work.*
import java.util.concurrent.CompletableFuture
import java.util.concurrent.Executors
import java.util.concurrent.locks.ReentrantLock
import kotlin.concurrent.withLock

internal class VerificationRefresh(
    private val schedule: (Runnable) -> Unit,
    private val publish: (Map<String, String>) -> Unit
) {
    private var pending = mutableMapOf<String, String>()

    @Synchronized fun add(key: String, version: String) {
        val first = pending.isEmpty()
        pending[key] = version
        if (first) schedule(Runnable {
            val batch = synchronized(this) { pending.also { pending = mutableMapOf() } }
            publish(batch)
        })
    }
}

internal fun cleanupAfterTransfer(lock: ReentrantLock, cleanup: () -> Unit) =
    CompletableFuture.runAsync { lock.withLock(cleanup) }

object Downloads {
    val transferLock = ReentrantLock()
    var indexed = false
        private set
    private const val VERIFYING = "verifying"
    private const val UNVERIFIED = "unverified"
    private const val WORK = "drive-recording"
    private val worker = Executors.newSingleThreadExecutor()
    private val main = Handler(Looper.getMainLooper())
    private val revisions = mutableMapOf<String, String>()
    private val observers = mutableSetOf<(Boolean) -> Unit>()
    private var initialized = false
    private val removing = mutableSetOf<String>()
    private var requestId: java.util.UUID? = null
    var active: String? = null
        private set
    var status = ""
        private set
    var error: String? = null
        private set

    fun observe(listener: (Boolean) -> Unit) { observers.add(listener) }
    fun detach(listener: (Boolean) -> Unit) { observers.remove(listener) }
    private fun notifyViews(updateLibrary: Boolean = true) {
        observers.toList().forEach { it(updateLibrary) }
    }
    fun available(file: Recording) = revisions[file.key] == file.revision
    fun verifying(file: Recording) = !indexed || revisions[file.key] == VERIFYING
    fun stored(file: Recording) = revisions.containsKey(file.key)

    fun initialize(app: Context, saved: List<Recording>) {
        if (initialized) return
        initialized = true
        WorkManager.getInstance(app).getWorkInfosForUniqueWorkLiveData(WORK).observeForever { jobs ->
            val job = jobs.firstOrNull { !it.state.isFinished } ?: jobs.firstOrNull()
            if (job == null) return@observeForever
            val key = job.tags.firstOrNull { it.startsWith("file:") }?.removePrefix("file:") ?: return@observeForever
            if (!job.state.isFinished) {
                requestId = job.id
                active = key
                error = null
                status = job.progress.getString("status") ?: "Waiting for download…"
            } else if (requestId == job.id) {
                requestId = null
                active = null
                status = ""
                error = job.outputData.getString("error")
                job.outputData.getString("revision")?.let { revisions[key] = it }
            } else return@observeForever
            notifyViews(job.state.isFinished)
        }
        worker.execute {
            val prefs = app.getSharedPreferences("offline", Context.MODE_PRIVATE)
            val names = app.filesDir.list()?.toSet().orEmpty()
            val local = saved.filter { it.key in names }
            val cached = local.associate { it.key to prefs.getString("verified:${it.key}", null) }
            main.post {
                cached.forEach { (key, version) -> revisions.putIfAbsent(key, version ?: VERIFYING) }
                indexed = true
                notifyViews()
            }
            val refresh = VerificationRefresh({ main.postDelayed(it, 100L) }) { batch ->
                batch.forEach { (key, version) ->
                    if (revisions[key] == VERIFYING) revisions[key] = version
                }
                notifyViews()
            }
            for (file in local) {
                if (cached[file.key] != null) continue
                // v0.2 could stamp an old copy with catalog metadata without hashing it.
                val version = prefs.getString("verified:${file.key}", null) ?: run {
                    val verified = runCatching { file.verified(file.local(app.filesDir)) }.getOrDefault(false)
                    if (verified && !prefs.contains("verified:${file.key}")) {
                        prefs.edit().putString("verified:${file.key}", file.revision).apply()
                    }
                    if (verified) file.revision else UNVERIFIED
                }
                refresh.add(file.key, version)
            }
            // Wait off the removal queue, then refresh the list of protected jobs.
            cleanupAfterTransfer(transferLock) {
                val jobs = WorkManager.getInstance(app).getWorkInfosForUniqueWork(WORK).get()
                val protected = jobs.filterNot { it.state.isFinished }.flatMap { it.tags }
                    .map { it.removePrefix("file:") }.toSet()
                val cutoff = System.currentTimeMillis() - java.util.concurrent.TimeUnit.DAYS.toMillis(7)
                cleanPartials(app.filesDir, names, protected, cutoff)
            }.whenComplete { _, error ->
                if (error != null) Log.w("Downloads", "Could not clean up partial recordings", error)
            }
        }
    }

    fun start(app: Context, file: Recording): Boolean {
        if (active != null || file.key in removing) return false
        val data = Data.Builder().putString("name", file.name).putString("source", file.source)
            .putLong("size", file.size).putString("md5", file.md5).putLong("modified", file.modified).build()
        val request = OneTimeWorkRequest.Builder(DownloadWorker::class.java)
            .setConstraints(Constraints.Builder().setRequiredNetworkType(NetworkType.CONNECTED).build())
            .addTag("file:${file.key}").setInputData(data).build()
        requestId = request.id
        active = file.key
        error = null
        status = "Starting · ${file.name}"
        notifyViews()
        WorkManager.getInstance(app).enqueueUniqueWork(WORK, ExistingWorkPolicy.KEEP, request)
        return true
    }

    fun remove(app: Context, file: Recording) {
        if (active == file.key || !removing.add(file.key)) return
        worker.execute {
            val deleted = file.local(app.filesDir).delete()
            if (deleted) app.getSharedPreferences("offline", Context.MODE_PRIVATE).edit().remove("verified:${file.key}").apply()
            main.post {
                removing.remove(file.key)
                if (deleted) revisions.remove(file.key)
                error = if (deleted) null else "Could not remove file"
                notifyViews()
            }
        }
    }
}
