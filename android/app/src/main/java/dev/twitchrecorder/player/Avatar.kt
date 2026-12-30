package dev.twitchrecorder.player

import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.util.LruCache
import android.widget.ImageView
import java.io.ByteArrayOutputStream
import java.net.HttpURLConnection
import java.net.URL
import java.util.concurrent.ArrayBlockingQueue
import java.util.concurrent.ThreadPoolExecutor
import java.util.concurrent.TimeUnit

private val channelFile = Regex("""([a-zA-Z0-9_]{1,25})-(?:[0-9]{4}-[0-9]{2}-[0-9]{2}|[0-9]{2}-[0-9]{2}-[0-9]{4})(?:-[0-9]+)?[.][tT][sS]""")

internal fun avatarLogin(name: String): String? {
    val login = channelFile.matchEntire(name)?.groupValues?.get(1)?.lowercase() ?: return null
    return if (login == "nyx") "n_y_x_official" else login
}

private val imageTag = Regex("""(?i)<meta\s+[^>]*(?:property|name)=["'](?:og:image|twitter:image)["'][^>]*>""")
private val imageContent = Regex("""(?i)\bcontent=["'](https://static-cdn[.]jtvnw[.]net/jtv_user_pictures/[^"'\s]+)["']""")

internal fun avatarUrl(html: String): String? = imageTag.findAll(html)
    .firstNotNullOfOrNull { imageContent.find(it.value)?.groupValues?.get(1) }?.replace("&amp;", "&")

// Only the current recording triggers a public Twitch lookup. Never send Drive credentials.
internal object Avatars {
    // Rapidly stepping through recordings should only queue the most recent profile.
    private val worker = ThreadPoolExecutor(1, 1, 0, TimeUnit.SECONDS,
        ArrayBlockingQueue(1), ThreadPoolExecutor.DiscardOldestPolicy())
    private val cache = LruCache<String, Bitmap>(16)

    fun show(view: ImageView, name: String?) {
        val login = name?.let(::avatarLogin)
        if (view.tag == login && view.drawable != null) return
        view.tag = login
        view.setImageResource(R.drawable.listener)
        if (login == null) return
        cache.get(login)?.let { view.setImageBitmap(it); return }
        worker.execute {
            val image = runCatching { fetch(login) }.getOrNull() ?: return@execute
            cache.put(login, image)
            view.post { if (view.tag == login) view.setImageBitmap(image) }
        }
    }

    private fun fetch(login: String): Bitmap? {
        val page = read("https://www.twitch.tv/$login", 1024 * 1024)
        val url = avatarUrl(page.decodeToString()) ?: return null
        val data = read(url, 2 * 1024 * 1024)
        val options = BitmapFactory.Options().apply { inJustDecodeBounds = true }
        BitmapFactory.decodeByteArray(data, 0, data.size, options)
        if (options.outWidth !in 1..2048 || options.outHeight !in 1..2048) return null
        options.inJustDecodeBounds = false
        options.inSampleSize = 1
        while (maxOf(options.outWidth, options.outHeight) / options.inSampleSize > 256) options.inSampleSize *= 2
        return BitmapFactory.decodeByteArray(data, 0, data.size, options)
    }

    private fun read(url: String, limit: Int): ByteArray {
        val request = URL(url).openConnection() as HttpURLConnection
        try {
            request.instanceFollowRedirects = false
            request.connectTimeout = 5000
            request.readTimeout = 5000
            request.setRequestProperty("User-Agent", "Mozilla/5.0")
            check(request.responseCode == 200)
            return request.inputStream.use { input ->
                val bytes = ByteArrayOutputStream()
                val buffer = ByteArray(8192)
                while (true) {
                    val n = input.read(buffer)
                    if (n < 0) break
                    check(bytes.size() + n <= limit)
                    bytes.write(buffer, 0, n)
                }
                bytes.toByteArray()
            }
        } finally { request.disconnect() }
    }
}
