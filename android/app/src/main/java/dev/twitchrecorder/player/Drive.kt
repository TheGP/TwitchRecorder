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
    fun authorization() = AuthorizationRequest.builder().setRequestedScopes(listOf(Scope(SCOPE))).build()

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

    private fun list(context: Context, query: String): List<JSONObject> {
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

    fun recordings(context: Context): List<Recording> {
        val folders = list(context, "name = 'TwitchRecorder' and mimeType = 'application/vnd.google-apps.folder' and 'root' in parents")
        check(folders.size == 1) { "Expected one TwitchRecorder folder directly in My Drive. Check the folder name and account." }
        return list(context, "'${folders.single().getString("id")}' in parents")
            .filter { it.getString("name").endsWith(".ts", true) && it.optLong("size") > 0 }
            .sortedByDescending { it.getString("modifiedTime") }
            .map { Recording(it.getString("name"), "$API/${it.getString("id")}?alt=media", it.getLong("size"), it.optString("md5Checksum")) }
    }
}
