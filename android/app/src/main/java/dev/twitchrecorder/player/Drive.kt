package dev.twitchrecorder.player

import android.content.Context
import android.net.Uri
import com.google.android.gms.auth.GoogleAuthUtil
import com.google.android.gms.auth.api.identity.AuthorizationRequest
import com.google.android.gms.auth.api.identity.Identity
import com.google.android.gms.common.api.Scope
import com.google.android.gms.tasks.Tasks
import java.io.IOException
import java.util.concurrent.TimeUnit
import org.json.JSONObject
import java.net.HttpURLConnection
import java.net.URL

object Drive {
    const val API = "https://www.googleapis.com/drive/v3/files"
    const val SCOPE = "https://www.googleapis.com/auth/drive.readonly"
    val auth = DriveAuth()
    fun authorization() = AuthorizationRequest.builder().setRequestedScopes(listOf(Scope(SCOPE), Scope("https://www.googleapis.com/auth/drive.file"))).build()

    // Called only from a network worker. Interactive consent stays in the activity.
    fun renew(context: Context, expired: String?): String {
        try {
            if (expired != null) GoogleAuthUtil.clearToken(context, expired)
            val task = Identity.getAuthorizationClient(context).authorize(authorization())
            return Tasks.await(task, 30, TimeUnit.SECONDS).accessToken ?: throw Unauthorized()
        } catch (error: Exception) {
            throw IOException("Reconnect Google Drive to continue.", error)
        }
    }

    fun open(context: Context, url: String, offset: Long = 0, size: Long = -1): HttpURLConnection {
        require(url.startsWith("$API/") || url.startsWith("$API?"))
        return auth.request({ renew(context, it) }) { access ->
            val connection = URL(url).openConnection() as HttpURLConnection
            try {
                connection.apply {
                    connectTimeout = 15000
                    readTimeout = 45000
                    instanceFollowRedirects = false
                    setRequestProperty("Authorization", "Bearer $access")
                    if (offset > 0) setRequestProperty("Range", "bytes=$offset-")
                    if (responseCode == 401) throw Unauthorized()
                    if (responseCode == 206 && offset > 0) {
                        check(getHeaderField("Content-Range") == "bytes $offset-${size - 1}/$size") {
                            "Drive returned a different byte range"
                        }
                    } else if (responseCode != 200) throw IOException("Drive returned $responseCode.")
                }
            } catch (error: Exception) {
                connection.disconnect()
                throw error
            }
        }
    }

    internal fun list(context: Context, query: String): List<JSONObject> {
        val items = mutableListOf<JSONObject>()
        var page = ""
        do {
            val url = Uri.parse(API).buildUpon()
                .appendQueryParameter("q", "trashed = false and $query")
                .appendQueryParameter("fields", "nextPageToken,files(id,name,size,md5Checksum,modifiedTime)")
                .appendQueryParameter("pageSize", "1000")
            if (page.isNotEmpty()) url.appendQueryParameter("pageToken", page)
            val connection = open(context, url.toString())
            val result = try {
                connection.inputStream.bufferedReader().use { JSONObject(it.readText()) }
            } finally { connection.disconnect() }
            val files = result.getJSONArray("files")
            for (i in 0 until files.length()) items.add(files.getJSONObject(i))
            page = result.optString("nextPageToken")
        } while (page.isNotEmpty())
        return items
    }

    fun folder(context: Context): String {
        val folders = list(context, "name = 'TwitchRecorder' and mimeType = 'application/vnd.google-apps.folder' and 'root' in parents")
        check(folders.size == 1) { "Expected one TwitchRecorder folder directly in My Drive. Check the folder name and account." }
        return folders.single().getString("id")
    }

    fun recordings(context: Context, folder: String): List<Recording> {
        val files = list(context, "'$folder' in parents")
        val chats = files.filter { it.getString("name").endsWith(".chat.jsonl") }
            .associate { it.getString("name").removeSuffix(".chat.jsonl") to it.getString("id") }
        return files.filter { it.getString("name").endsWith(".ts", true) && it.optLong("size") > 0 }
            .sortedByDescending { it.getString("modifiedTime") }
            .map {
                val name = it.getString("name")
                Recording(name, "$API/${it.getString("id")}?alt=media", it.getLong("size"),
                    it.optString("md5Checksum"), chatId = chats[name.dropLast(3)].orEmpty())
            }
    }

    // A sync pass is bound to the authorization that listed the archive folder.
    // If it changed mid-request, recheck the folder on the next pass before writing.
    fun uploadHistory(access: String, name: String, id: String?, data: ByteArray) {
        check(access === auth.token)
        val boundary = "listener-" + java.util.UUID.randomUUID()
        val endpoint = "https://www.googleapis.com/upload/drive/v3/files"
        val url = if (id == null) "$endpoint?uploadType=multipart" else "$endpoint/${Uri.encode(id)}?uploadType=media"
        val conn = URL(url).openConnection() as HttpURLConnection
        try {
            conn.connectTimeout = 15000
            conn.readTimeout = 30000
            conn.instanceFollowRedirects = false
            conn.doOutput = true
            conn.requestMethod = if (id == null) "POST" else "PATCH"
            conn.setRequestProperty("Authorization", "Bearer $access")
            conn.setRequestProperty("Content-Type", if (id == null) "multipart/related; boundary=$boundary" else "application/json")
            conn.outputStream.use { out ->
                if (id != null) out.write(data) else {
                    val meta = JSONObject().put("name", name).put("mimeType", "application/json")
                    out.write("--$boundary\r\nContent-Type: application/json; charset=UTF-8\r\n\r\n$meta\r\n".toByteArray())
                    out.write("--$boundary\r\nContent-Type: application/json\r\n\r\n".toByteArray())
                    out.write(data)
                    out.write("\r\n--$boundary--\r\n".toByteArray())
                }
            }
            if (conn.responseCode !in 200..299) throw IOException("History upload failed (${conn.responseCode})")
        } finally { conn.disconnect() }
    }
}
