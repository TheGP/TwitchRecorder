package dev.twitchrecorder.player

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.content.Context
import android.content.pm.ServiceInfo
import android.net.Uri
import android.os.Build
import android.os.SystemClock
import android.provider.DocumentsContract.Document.COLUMN_LAST_MODIFIED
import android.provider.OpenableColumns
import androidx.work.*
import java.io.File
import java.io.IOException
import kotlin.concurrent.withLock

internal fun Recording.transferIfNeeded(dir: File, savedRevision: String?, partial: File, transfer: () -> Unit) {
    if (alreadySaved(dir, savedRevision, partial) || finishComplete(dir, partial)) return
    // Remember the failed local check even if connecting fails before the first byte.
    if (local(dir).exists() && !partial.exists()) partial.createNewFile()
    transfer()
}

class DownloadWorker(private val app: Context, params: WorkerParameters) : Worker(app, params) {
    private fun foreground(): ForegroundInfo {
        val channel = NotificationChannel("downloads", "Downloads", NotificationManager.IMPORTANCE_LOW)
        app.getSystemService(NotificationManager::class.java).createNotificationChannel(channel)
        val notification = Notification.Builder(app, channel.id).setSmallIcon(android.R.drawable.stat_sys_download)
            .setContentTitle("Saving recording from Drive").setOngoing(true).build()
        return if (Build.VERSION.SDK_INT >= 29)
            ForegroundInfo(42, notification, ServiceInfo.FOREGROUND_SERVICE_TYPE_DATA_SYNC)
        else ForegroundInfo(42, notification)
    }

    // A stopped worker can still be unwinding when WorkManager dispatches its retry.
    override fun doWork(): Result = Downloads.transferLock.withLock { runTransfer() }

    private fun runTransfer(): Result {
        val file = Recording(inputData.getString("name")!!, inputData.getString("source")!!,
            inputData.getLong("size", -1), inputData.getString("md5").orEmpty(), inputData.getLong("modified", 0))
        val partial = file.partial(app.filesDir)
        return try {
            setForegroundAsync(foreground()).get()
            val previous = File(app.filesDir, "${file.key}.$id.part")
            if (!partial.exists() && previous.exists()) previous.renameTo(partial)
            val prefs = app.getSharedPreferences("offline", Context.MODE_PRIVATE)
            val key = "verified:${file.key}"
            file.transferIfNeeded(app.filesDir, prefs.getString(key, null), partial) { transfer(file, partial) }
            prefs.edit().putString(key, file.revision).commit()
            Result.success(Data.Builder().putString("revision", file.revision).build())
        } catch (e: Exception) {
            if (isStopped || (e is IOException && e !is Unauthorized && runAttemptCount < 3)) {
                Result.retry()
            } else {
                // A fresh request for the same revision can reuse these bytes after reconnecting.
                if (file.resumeOffset(partial) == 0L && partial.length() != file.size) partial.delete()
                Result.failure(Data.Builder().putString("error", e.message ?: "Download failed").build())
            }
        }
    }

    private fun transfer(file: Recording, partial: File) {
        var offset = file.resumeOffset(partial)
        val hash = file.downloadDigest(partial, offset)
        if (isStopped) throw InterruptedException()
        val uri = Uri.parse(file.source)
        val remote = if (file.source.startsWith(Drive.API)) {
            if (Drive.auth.token == null) Drive.auth.token = Drive.renew(app, null)
            Drive.open(app, file.source, offset, file.size)
        } else null
        try {
            val input = if (remote != null) {
                if (remote.responseCode == 200) offset = 0
                remote.inputStream
            } else {
                require(uri.scheme == "content" && uri.authority == "com.google.android.apps.docs.storage")
                if (offset > 0) {
                    val columns = arrayOf(COLUMN_LAST_MODIFIED, OpenableColumns.SIZE)
                    val matches = app.contentResolver.query(uri, columns, null, null, null)?.use {
                        it.moveToFirst() && it.getLong(0) == file.modified && it.getLong(1) == file.size
                    }
                    check(matches == true) { "Drive file changed. Pick it again." }
                }
                val stream = checkNotNull(app.contentResolver.openInputStream(uri))
                if (offset > 0 && runCatching { stream.skip(offset) }.getOrNull() != offset) {
                    stream.close()
                    offset = 0
                    checkNotNull(app.contentResolver.openInputStream(uri))
                } else stream
            }
            var last = 0L
            file.download(app.filesDir, input, partial, offset, hash) { bytes ->
                if (isStopped) throw InterruptedException()
                val now = SystemClock.elapsedRealtime()
                if (now - last > 1000) {
                    last = now
                    val amount = if (file.size > 0) "${100 * bytes / file.size}%" else "${bytes / 1048576} MB"
                    setProgressAsync(Data.Builder().putString("status", "Saving $amount · ${file.name}").build())
                }
            }
        } finally { remote?.disconnect() }
    }
}
