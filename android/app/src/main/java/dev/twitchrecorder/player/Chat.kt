package dev.twitchrecorder.player

import android.app.Activity
import android.app.AlertDialog
import android.graphics.Color
import android.text.SpannableString
import android.text.format.DateUtils
import android.text.style.ForegroundColorSpan
import android.view.Gravity
import android.view.View
import android.view.ViewGroup
import android.widget.BaseAdapter
import android.widget.FrameLayout
import android.widget.ListView
import android.widget.TextView
import androidx.media3.common.Player
import org.json.JSONException
import org.json.JSONObject
import java.io.InputStream
import java.util.concurrent.Executors

internal data class ChatLine(val millis: Long, val author: String, val text: String)

// Limit the wire size, individual JSON records and retained text independently.
internal fun readChat(input: InputStream): List<ChatLine> {
    val lines = mutableListOf<ChatLine>()
    val buffer = ByteArray(16384)
    val line = ByteArray(16384)
    var length = 0
    var total = 0
    var chars = 0
    fun finish() {
        if (length !in 1..line.size) return
        val data = try {
            JSONObject(String(line, 0, length, Charsets.UTF_8))
        } catch (_: JSONException) { return }
        catch (_: StackOverflowError) { return } // Maliciously nested JSON on older Android versions.
        val time = (data.opt("offset_seconds") as? Number)?.toDouble() ?: return
        if (!time.isFinite() || time < 0) return
        val username = data.opt("username") as? String ?: return
        val author = (data.opt("display_name") as? String).orEmpty().ifBlank { username }
        val text = data.opt("message") as? String ?: return
        chars += author.length + text.length
        require(lines.size < 100000 && chars <= 8000000) { "Chat is too large to display." }
        lines.add(ChatLine((time * 1000).toLong(), author, text))
    }
    while (true) {
        if (Thread.currentThread().isInterrupted) throw InterruptedException()
        val count = input.read(buffer)
        if (count < 0) break
        total += count
        require(total <= 64 * 1024 * 1024) { "Chat is too large to display." }
        for (index in 0 until count) {
            val byte = buffer[index]
            if (byte == 10.toByte()) {
                finish()
                length = 0
            } else if (length < line.size) line[length++] = byte
            else length = line.size + 1
        }
    }
    finish()
    lines.sortBy { it.millis }
    return lines
}

internal fun List<ChatLine>.visibleCount(position: Long): Int {
    var low = 0
    var high = size
    while (low < high) {
        val mid = (low + high) / 2
        if (this[mid].millis <= position) low = mid + 1 else high = mid
    }
    return low
}

class Chat(private val activity: Activity) {
    private val worker = Executors.newSingleThreadExecutor()
    private var current: AlertDialog? = null

    fun show(url: String, player: Player) {
        current?.dismiss()
        val recording = player.currentMediaItem?.mediaId ?: return
        val empty = TextView(activity).apply {
            gravity = Gravity.CENTER
            text = "Loading chat…"
        }
        val list = ListView(activity).apply {
            divider = null
            transcriptMode = ListView.TRANSCRIPT_MODE_NORMAL
            emptyView = empty
        }
        val panel = FrameLayout(activity).apply {
            val height = resources.displayMetrics.heightPixels / 2
            addView(empty, -1, height)
            addView(list, -1, height)
        }
        val dialog = AlertDialog.Builder(activity).setTitle("Chat replay").setView(panel)
            .setNeutralButton("Pause", null).setPositiveButton("Close", null).show()
        current = dialog
        val toggle = dialog.getButton(AlertDialog.BUTTON_NEUTRAL)
        toggle.setOnClickListener {
            if (player.playWhenReady) player.pause() else player.play()
        }
        val adapter = object : BaseAdapter() {
            var messages = emptyList<ChatLine>()
            var visible = 0
            override fun getCount() = visible
            override fun getItem(position: Int) = messages[position]
            override fun getItemId(position: Int) = position.toLong()
            override fun getView(position: Int, old: View?, parent: ViewGroup): View {
                val row = old as? TextView ?: TextView(activity).apply {
                    val pad = (resources.displayMetrics.density * 6).toInt()
                    setPadding(pad * 3, pad, pad * 3, pad)
                    textSize = 15f
                    setTextColor(Color.WHITE)
                }
                val message = getItem(position)
                val time = DateUtils.formatElapsedTime(message.millis / 1000)
                row.text = SpannableString("$time  ${message.author}  ${message.text}").apply {
                    setSpan(ForegroundColorSpan(Color.rgb(159,180,192)), 0, time.length, 0)
                    setSpan(ForegroundColorSpan(Color.rgb(134,231,202)), time.length + 2,
                        time.length + 2 + message.author.length, 0)
                }
                return row
            }
        }
        list.adapter = adapter
        list.setOnItemClickListener { _, _, index, _ -> player.seekTo(adapter.getItem(index).millis) }
        val tick = object : Runnable {
            override fun run() {
                if (!dialog.isShowing || current !== dialog) return
                if (player.currentMediaItem?.mediaId != recording) return dialog.dismiss()
                val count = adapter.messages.visibleCount(player.currentPosition)
                if (count != adapter.visible) {
                    val jump = count < adapter.visible || count > adapter.visible + 1
                    adapter.visible = count
                    adapter.notifyDataSetChanged()
                    if (jump && count > 0) list.setSelection(count - 1)
                }
                val caption = if (player.playWhenReady) "Pause" else "Play"
                if (toggle.text != caption) toggle.text = caption
                list.postDelayed(this, 300)
            }
        }
        val task = worker.submit {
            val result = runCatching {
                val connection = Drive.open(activity.applicationContext, url)
                try { connection.inputStream.use(::readChat) } finally { connection.disconnect() }
            }
            activity.runOnUiThread {
                if (!dialog.isShowing || current !== dialog) return@runOnUiThread
                result.onSuccess {
                    adapter.messages = it
                    empty.text = if (it.isEmpty()) "No chat messages." else "Waiting for the first message…"
                }.onFailure {
                    empty.text = if (it is IllegalArgumentException) "Chat is too large to display."
                        else "Could not load chat. Check your connection or reconnect Drive."
                }
            }
        }
        dialog.setOnDismissListener {
            task.cancel(true)
            list.removeCallbacks(tick)
            if (current === dialog) current = null
        }
        tick.run()
    }

    fun close() {
        current?.dismiss()
        current = null
        worker.shutdownNow()
    }
}
