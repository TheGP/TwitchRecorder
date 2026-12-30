package dev.twitchrecorder.player

import android.app.Activity
import android.app.AlertDialog
import android.app.Dialog
import android.content.*
import android.graphics.Color
import android.graphics.Typeface
import android.graphics.drawable.GradientDrawable
import android.net.Uri
import android.os.Bundle
import android.provider.DocumentsContract.Document.COLUMN_LAST_MODIFIED
import android.provider.OpenableColumns
import android.text.TextUtils
import android.view.*
import android.widget.*
import androidx.media3.common.*
import androidx.media3.session.MediaController
import androidx.media3.session.SessionToken
import androidx.media3.ui.PlayerView
import com.google.android.gms.auth.api.identity.AuthorizationResult
import com.google.android.gms.auth.api.identity.Identity
import com.google.android.gms.common.api.ApiException
import org.json.JSONArray
import java.util.concurrent.Executors

@androidx.media3.common.util.UnstableApi
class MainActivity : Activity(), Player.Listener {
    private val prefs by lazy { getSharedPreferences("library", MODE_PRIVATE) }
    private val worker = Executors.newSingleThreadExecutor()
    private val main by lazy { java.util.concurrent.Executor { runOnUiThread(it) } }
    private val connection by lazy {
        MediaController.Builder(this, SessionToken(this, ComponentName(this, PlaybackService::class.java))).buildAsync()
    }
    private var player: MediaController? = null
    private val library = linkedMapOf<String, Recording>()
    private var rows = listOf<String>()
    private var filter = "All"
    private var query = ""
    private var order = listOf<String>()
    private var downloading: String? = null
    private val downloadListener: (Boolean) -> Unit = { updateLibrary ->
        progress.text = Downloads.status
        progress.visibility = if (Downloads.active == null) View.GONE else View.VISIBLE
        if (downloading != Downloads.active || updateLibrary) {
            if (downloading != null && Downloads.active == null && Downloads.error == null) toast("Saved offline")
            downloading = Downloads.active
            Downloads.error?.let { notice(it) }
            render()
            continueAuthorization()
        }
    }
    private lateinit var screen: PlayerView
    private lateinit var title: TextView
    private lateinit var status: TextView
    private lateinit var progress: TextView
    private lateinit var list: ListView
    private lateinit var previous: ImageButton
    private lateinit var next: ImageButton
    private lateinit var avatar: ImageView
    private lateinit var currentStar: TextView
    private lateinit var currentSeen: TextView
    private var fullscreen: Dialog? = null
    private val tabs = mutableListOf<TextView>()
    private val mint = Color.rgb(134,231,202)
    private val dim = Color.rgb(159,180,192)
    private val panel = Color.rgb(24,38,49)
    private val ink = Color.rgb(11,17,25)
    private val Int.dp get() = (this * resources.displayMetrics.density).toInt()
    private fun row() = LinearLayout(this).apply { gravity = Gravity.CENTER_VERTICAL }
    private fun column() = row().apply { orientation = LinearLayout.VERTICAL }
    private fun label(value: String, size: Int = 14, color: Int = Color.WHITE) = TextView(this).apply {
        text = value
        textSize = size.toFloat()
        setTextColor(color)
        gravity = Gravity.CENTER_VERTICAL
        maxLines = 1
        ellipsize = TextUtils.TruncateAt.END
    }
    private fun rounded(color: Int) = GradientDrawable().apply { setColor(color); cornerRadius = 12.dp.toFloat() }
    private fun action(value: String, description: String = value, click: () -> Unit) = label(value, 14, mint).apply {
        contentDescription = description
        gravity = Gravity.CENTER
        background = rounded(panel)
        minWidth = 42.dp
        minHeight = 44.dp
        setTypeface(null, Typeface.BOLD)
        setOnClickListener { click() }
    }
    private fun LinearLayout.cell(view: View, weight: Float = 1f) {
        addView(view, LinearLayout.LayoutParams(if (weight == 0f) -2 else 0, -2, weight).apply { setMargins(3.dp,3.dp,3.dp,3.dp) })
    }
    private fun notice(message: String) {
        status.text = message
        status.visibility = if (message.isEmpty()) View.GONE else View.VISIBLE
    }
    private fun toast(message: String) = Toast.makeText(this, message, Toast.LENGTH_LONG).show()

    override fun onCreate(state: Bundle?) {
        super.onCreate(state)
        History.init(this)
        val root = column()
        root.setBackgroundColor(ink)
        root.setOnApplyWindowInsetsListener { view, insets ->
            view.setPadding(12.dp + insets.systemWindowInsetLeft, insets.systemWindowInsetTop + 8.dp,
                12.dp + insets.systemWindowInsetRight, insets.systemWindowInsetBottom)
            insets
        }
        root.addView(row().apply {
            cell(label("Listener", 26).apply { setTypeface(null, Typeface.BOLD) })
            cell(action("  Pick files  ") { pick() }, 0f)
            cell(action("  Connect Drive  ") { connect() }, 0f)
        })
        status = label("", 13, dim).apply { maxLines = 4; setPadding(6.dp,8.dp,6.dp,8.dp) }
        root.addView(status)
        title = label("Choose a recording", 16).apply { setTypeface(null, Typeface.BOLD); gravity = Gravity.CENTER }
        avatar = ImageView(this).apply {
            background = GradientDrawable().apply { shape = GradientDrawable.OVAL; setColor(panel) }
            clipToOutline = true
            scaleType = ImageView.ScaleType.CENTER_CROP
        }
        currentStar = action("", "Toggle favorite") {
            player?.currentMediaItem?.mediaId?.let(::toggleFavorite)
        }.apply { textSize = 22f }
        currentSeen = action("", "Toggle watched") {
            player?.currentMediaItem?.mediaId?.let(::toggleWatched)
        }
        root.addView(row().apply {
            addView(avatar, 40.dp, 40.dp)
            cell(title)
            cell(currentStar, 0f)
            cell(currentSeen, 0f)
            cell(ImageButton(this@MainActivity).apply {
                setImageResource(android.R.drawable.ic_lock_silent_mode_off)
                setColorFilter(mint)
                background = rounded(panel)
                minimumWidth = 42.dp
                minimumHeight = 44.dp
                contentDescription = "Playback volume"
                setOnClickListener { showVolume() }
            }, 0f)
        })
        screen = layoutInflater.inflate(R.layout.player, root, false) as PlayerView
        screen.setFullscreenButtonClickListener { showFullscreen() }
        previous = screen.findViewById<ImageButton>(R.id.previous_recording).apply {
            contentDescription = "Previous unwatched recording"
            setOnClickListener { step(-1) }
        }
        next = screen.findViewById<ImageButton>(R.id.next_recording).apply {
            contentDescription = "Next unwatched recording"
            setOnClickListener { step(1) }
        }
        root.addView(screen)
        tools = row().apply {
            cell(action("+ Bookmark") { addMarker() })
            markers = action("Bookmarks") { showMarkers() }
            cell(markers)
            chatButton = action("Chat") { showChat() }
            cell(chatButton, .65f)
            visibility = View.GONE
        }
        root.addView(tools)
        root.addView(EditText(this).apply {
            hint = "Search recordings"
            setSingleLine()
            textSize = 15f
            addTextChangedListener(object : android.text.TextWatcher {
                override fun afterTextChanged(s: android.text.Editable?) { query = s.toString(); render() }
                override fun beforeTextChanged(s: CharSequence?, a: Int, b: Int, c: Int) {}
                override fun onTextChanged(s: CharSequence?, a: Int, b: Int, c: Int) {}
            })
        }, -1, 48.dp)
        root.addView(row().apply {
            for (name in listOf("All","Unwatched","Favorites","Offline")) {
                val tab = action(name) { filter = name; render() }
                tabs.add(tab)
                cell(tab, if (name == "All") .6f else 1.1f)
            }
        })
        progress = label("", 13, mint).apply { visibility = View.GONE }
        root.addView(progress,-1,32.dp)
        list = ListView(this).apply { adapter = recordings; dividerHeight = 1.dp }
        root.addView(list, LinearLayout.LayoutParams(-1,0,1f))
        setContentView(root)
        pendingAction = state?.getString("driveAction")
        awaitingConsent = state?.getBoolean("driveConsent") == true
        notice("Reading library…")
        worker.execute {
            val saved = JSONArray(prefs.getString("items","[]"))
            val items = List(saved.length()) { i ->
                val item = saved.getJSONArray(i)
                Recording(item.getString(0),item.getString(1),item.getLong(2),item.getString(3),item.optLong(4),item.optString(5))
            }
            runOnUiThread {
                if (isDestroyed) return@runOnUiThread
                History.bind(items)
                items.forEach { library[it.key] = it }
                loaded = true
                notice(if (library.isEmpty()) "Tap Connect Drive to load recordings from My Drive → TwitchRecorder." else "")
                Downloads.initialize(applicationContext, items)
                Downloads.observe(downloadListener)
                downloadListener(true)
                resumeHistory()
            }
        }
        connection.addListener({
            if (!isDestroyed) {
                player = runCatching { connection.get() }.getOrElse {
                    AlertDialog.Builder(this).setMessage("Could not connect to the playback service.")
                        .setPositiveButton("Retry") { _, _ -> recreate() }
                        .setNegativeButton("Cancel", null).show()
                    return@addListener
                }
                screen.player = player
                player?.let {
                    it.volume = prefs.getFloat("playbackVolume", 1f)
                    onVideoSizeChanged(it.videoSize)
                }
                player?.addListener(this)
                render()
                continueAuthorization()
            }
        }, main)
    }

    private fun watched(key: String) = History.get(key, "w") == "1"
    private fun favorite(key: String) = History.get(key, "f") == "1"
    private fun adjacent(direction: Int) = nextUnwatched(
        order, player?.currentMediaItem?.mediaId ?: "", direction, ::watched
    )
    private fun step(direction: Int) { adjacent(direction)?.let { play(it) } }
    private fun matches(file: Recording) =
        file.name.contains(query,true) && when (filter) {
            "Favorites" -> favorite(file.key)
            "Offline" -> Downloads.available(file)
            else -> true
        }

    private fun render() {
        val current = player?.currentMediaItem?.mediaId
        val playing = library[current]
        title.text = playing?.title ?: "Choose a recording"
        Avatars.show(avatar, playing?.name)
        for (view in listOf(avatar, currentStar, currentSeen)) {
            view.visibility = if (playing == null) View.GONE else View.VISIBLE
        }
        if (playing != null) bindFlags(playing.key, currentStar, currentSeen)
        tools.visibility = if (current in library) View.VISIBLE else View.GONE
        if (current != null) {
            markers.text = "Bookmarks (${History.markers(current).size})"
            chatButton.visibility = if (library[current]?.chatId.isNullOrEmpty()) View.GONE else View.VISIBLE
        }
        order = library.filterValues(::matches).keys.toList()
        rows = if (filter == "Unwatched") order.filterNot(::watched) else order
        tabs.forEach {
            val selected = it.text == filter
            it.background = rounded(if (selected) mint else panel)
            it.setTextColor(if (selected) ink else dim)
        }
        for ((button, dir) in listOf(previous to -1,next to 1)) {
            button.isEnabled = adjacent(dir) != null
            button.alpha = if (button.isEnabled) 1f else .35f
        }
        recordings.notifyDataSetChanged()
    }

    private fun toggleFavorite(key: String) {
        History.set(key, "f", if (favorite(key)) "0" else "1")
        render()
    }

    private fun toggleWatched(key: String) {
        History.set(key, "w", if (watched(key)) "0" else "1")
        render()
    }

    private fun bindFlags(key: String, star: TextView, seen: TextView) {
        val starred = favorite(key)
        val checked = watched(key)
        star.text = if (starred) "★" else "☆"
        star.setTextColor(if (starred) Color.rgb(255,207,114) else mint)
        star.contentDescription = if (starred) "Remove favorite" else "Add favorite"
        seen.text = if (checked) "✓" else "○"
        seen.contentDescription = if (checked) "Mark unwatched" else "Mark watched"
    }

    private inner class RecordingRow : LinearLayout(this@MainActivity) {
        private lateinit var file: Recording
        private val name = label("", 15)
        private val details = label("", 12, dim)
        private val storage = action("") {
            if (Downloads.available(file)) remove(file) else download(file)
        }
        private val star = action("") { toggleFavorite(file.key) }
        private val seen = action("") { toggleWatched(file.key) }

        init {
            gravity = Gravity.CENTER_VERTICAL
            setPadding(3.dp,9.dp,3.dp,9.dp)
            cell(column().apply {
                addView(name)
                addView(details)
                setOnClickListener { play(file.key) }
            })
            storage.setOnLongClickListener {
                if (!Downloads.stored(file)) false else { remove(file); true }
            }
            star.textSize = 22f
            cell(storage, 0f)
            cell(star, 0f)
            cell(seen, 0f)
        }

        fun bind(item: Recording) {
            file = item
            val selected = file.key == player?.currentMediaItem?.mediaId
            val local = Downloads.available(file)
            val verifying = Downloads.verifying(file)
            background = if (selected) rounded(panel) else null
            name.text = file.title
            name.setTextColor(if (selected) mint else Color.WHITE)
            val size = if (file.size > 0) "  ·  ${file.size / 1048576} MB" else ""
            details.text = when {
                verifying -> "Verifying…"
                local -> "Offline"
                Downloads.stored(file) -> "Update available"
                else -> "Drive"
            } + size
            storage.isEnabled = !verifying
            storage.text = if (verifying || downloading == file.key) "…" else if (local) "−" else "↓"
            storage.contentDescription = if (verifying) "Verifying offline copy" else if (local) "Remove offline copy" else "Download from Drive"
            bindFlags(file.key, star, seen)
        }
    }

    private val recordings = object : BaseAdapter() {
        override fun getCount() = rows.size
        override fun getItem(i: Int) = library.getValue(rows[i])
        override fun getItemId(i: Int) = i.toLong()
        override fun getView(i: Int, old: View?, parent: ViewGroup): View =
            (old as? RecordingRow ?: RecordingRow()).apply { bind(getItem(i)) }
    }

    private fun play(key: String) {
        val p = player ?: return
        val file = library.getValue(key)
        val local = file.local(filesDir)
        val uri = if (Downloads.available(file)) Uri.fromFile(local) else Uri.parse(file.source)
        if (uri.scheme == "https" && !prefs.contains("archiveFolder")) { connect("first:$key"); return }
        if (uri.scheme == "https" && Drive.auth.token == null) { connect("play:$key"); return }
        val item = MediaItem.Builder().setMediaId(key).setUri(uri)
            .setMediaMetadata(MediaMetadata.Builder().setTitle(file.title).build()).build()
        val old = p.currentMediaItem?.mediaId
        if (old != null && p.isPlaying && p.currentPosition > 0)
            History.set(old, "p", p.currentPosition.toString())
        p.setMediaItem(item, History.get(key, "p").toLong())
        p.prepare()
        p.play()
        render()
    }

    override fun onPlayerError(error: PlaybackException) {
        notice("Playback failed. Check Drive access or try downloading first. ${error.errorCodeName}")
    }

    private fun showVolume() {
        val p = player ?: return
        val slider = SeekBar(this).apply {
            max = 100
            progress = (p.volume * 100).toInt()
            contentDescription = "Playback volume"
            setPadding(24.dp, 12.dp, 24.dp, 12.dp)
            setOnSeekBarChangeListener(object : SeekBar.OnSeekBarChangeListener {
                override fun onProgressChanged(bar: SeekBar, value: Int, fromUser: Boolean) {
                    if (fromUser) p.volume = value / 100f
                }
                override fun onStartTrackingTouch(bar: SeekBar) {}
                override fun onStopTrackingTouch(bar: SeekBar) { prefs.edit().putFloat("playbackVolume", p.volume).apply() }
            })
        }
        AlertDialog.Builder(this).setTitle("Playback volume").setView(slider)
            .setPositiveButton("Done", null).show()
    }

    private fun showFullscreen() {
        val p = player ?: return
        val dialog = Dialog(this, android.R.style.Theme_Black_NoTitleBar_Fullscreen)
        val video = PlayerView(this).apply {
            setShowPreviousButton(false)
            setShowNextButton(false)
            setFullscreenButtonClickListener { dialog.dismiss() }
            setFullscreenButtonState(true)
        }
        dialog.setContentView(video)
        dialog.setOnDismissListener {
            fullscreen = null
            if (!isDestroyed) {
                PlayerView.switchTargetView(p, video, screen)
                screen.setFullscreenButtonState(false)
            }
        }
        fullscreen = dialog
        dialog.show()
        PlayerView.switchTargetView(p, screen, video)
    }

    override fun onVideoSizeChanged(videoSize: VideoSize) {
        val video = videoSize.height > 0
        screen.layoutParams = screen.layoutParams.apply { height = if (video) 196.dp else 100.dp }
        screen.findViewById<View>(androidx.media3.ui.R.id.exo_fullscreen).visibility = if (video) View.VISIBLE else View.GONE
        screen.controllerHideOnTouch = video
        screen.controllerShowTimeoutMs = if (video) 3500 else 0
        screen.showController()
    }

    override fun onPlaybackStateChanged(state: Int) {
        if (state == Player.STATE_READY) notice("")
        if (state == Player.STATE_ENDED) render()
    }

    private fun merge(files: List<Recording>, sync: Boolean = false) {
        val old = library.values.toList()
        library.clear()
        files.forEach { library[it.key] = it }
        old.filter { !sync || !it.source.startsWith(Drive.API) || Downloads.stored(it) || Downloads.active == it.key }
            .forEach { library.putIfAbsent(it.key,it) }
        History.bind(library.values)
        val data = JSONArray()
        library.values.forEach { data.put(JSONArray(listOf(it.name,it.source,it.size,it.md5,it.modified,it.chatId))) }
        prefs.edit().putString("items",data.toString()).apply()
        notice(if (files.isEmpty()) "No completed .ts recordings found in My Drive → TwitchRecorder." else "")
        render()
    }

    private lateinit var tools: LinearLayout
    private lateinit var markers: TextView
    private lateinit var chatButton: TextView
    private val chat by lazy { Chat(this) }
    private val observer: (Boolean, Set<String>) -> Unit = { ok, moved ->
        if (loaded && resumed) {
            val p = player
            val key = p?.currentMediaItem?.mediaId
            if (key != null && library[key]?.name in moved && !p.playWhenReady && p.playbackState == Player.STATE_READY) {
                p.seekTo(History.get(key, "p").toLong())
            }
            render()
            if (!ok) notice("History sync paused. Changes saved on this device. Reconnect Drive to retry.")
            else if (status.text.startsWith("History sync paused")) notice("")
        }
    }
    private val poll = Runnable { resumeHistory() }

    private fun resumeHistory() {
        if (!loaded || !resumed || !prefs.contains("archiveFolder")) return
        status.removeCallbacks(poll)
        status.postDelayed(poll, 30000)
        if (pendingAction != null) return
        if (Drive.auth.token != null) History.refresh()
        else worker.execute {
            val access = runCatching { Drive.renew(applicationContext, null) }.getOrNull()
            runOnUiThread {
                if (resumed && !isDestroyed && pendingAction == null && Drive.auth.token == null) {
                    if (access == null) notice("Reconnect Drive to sync history.")
                    else {
                        Drive.auth.token = access
                        History.refresh()
                    }
                }
            }
        }
    }

    private fun showChat() {
        val p = player ?: return
        val key = p.currentMediaItem?.mediaId ?: return
        val id = library[key]?.chatId?.takeIf { it.isNotEmpty() } ?: return
        if (Drive.auth.token == null) return connect("chat:$key")
        chat.show("${Drive.API}/$id?alt=media", p)
    }

    private fun addMarker() {
        val p = player ?: return
        val key = p.currentMediaItem?.mediaId ?: return
        val ms = p.currentPosition.coerceAtLeast(0)
        val items = History.markers(key)
        if (items.size >= 500) return toast("Bookmark limit reached")
        if (items.any { kotlin.math.abs(it.ms - ms) < 500 }) return toast("Already bookmarked")
        val input = EditText(this).apply {
            hint = "Optional label"
            setSingleLine()
            filters = arrayOf(android.text.InputFilter.LengthFilter(120))
        }
        AlertDialog.Builder(this).setTitle("Bookmark at ${timeLabel(ms)}").setView(input)
            .setNegativeButton("Cancel", null).setPositiveButton("Save") { _, _ ->
                History.add(key, ms, input.text.toString().trim())
                render()
            }.show()
    }

    private fun timeLabel(ms: Long) = android.text.format.DateUtils.formatElapsedTime(ms / 1000)

    private fun showMarkers() {
        val p = player ?: return
        val key = p.currentMediaItem?.mediaId ?: return
        val items = History.markers(key)
        if (items.isEmpty()) return toast("No bookmarks yet")
        val labels = items.map { "${timeLabel(it.ms)}   ${it.label}" }.toTypedArray()
        val dialog = AlertDialog.Builder(this).setTitle("Bookmarks · Hold to delete")
            .setItems(labels) { _, i -> if (p.currentMediaItem?.mediaId == key) p.seekTo(items[i].ms) }
            .setNegativeButton("Close", null).create()
        dialog.listView.setOnItemLongClickListener { _, _, i, _ ->
            dialog.dismiss()
            AlertDialog.Builder(this).setTitle("Delete bookmark?").setMessage(labels[i])
                .setNegativeButton("Cancel", null).setPositiveButton("Delete") { _, _ ->
                    History.set(key, items[i].field, "")
                    render()
                }.show()
            true
        }
        dialog.show()
    }

    private fun pick() {
        startActivityForResult(Intent(Intent.ACTION_OPEN_DOCUMENT).apply {
            addCategory(Intent.CATEGORY_OPENABLE)
            type = "*/*"
            putExtra(Intent.EXTRA_ALLOW_MULTIPLE,true)
            addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION or Intent.FLAG_GRANT_PERSISTABLE_URI_PERMISSION)
        }, 1)
    }

    private var pendingAction: String? = null
    private var awaitingConsent = false
    private var authorizing = false
    private var loaded = false

    private var resumed = false

    override fun onStop() {
        status.removeCallbacks(poll)
        if (History.observer === observer) History.observer = null
        resumed = false
        super.onStop()
        // Activity-scoped Google task listeners are detached on stop.
        authorizing = false
    }

    override fun onResume() {
        super.onResume()
        resumed = true
        History.observer = observer
        resumeHistory()
        continueAuthorization()
    }

    override fun onSaveInstanceState(outState: Bundle) {
        outState.putString("driveAction", pendingAction)
        outState.putBoolean("driveConsent", awaitingConsent)
        super.onSaveInstanceState(outState)
    }

    private fun connect(action: String = "sync") {
        if (authorizing || awaitingConsent) return
        pendingAction = action
        authorize()
    }

    private fun authorize() {
        authorizing = true
        val request = Drive.authorization()
        Identity.getAuthorizationClient(this).authorize(request)
            .addOnSuccessListener(this) { result ->
                authorizing = false
                if (result.hasResolution()) {
                    awaitingConsent = true
                    runCatching { startIntentSenderForResult(result.pendingIntent!!.intentSender,2,null,0,0,0) }
                        .onFailure { authFailed("Could not open Google consent. Check Google Play services.", it) }
                } else authorized(result)
            }.addOnFailureListener(this) { authFailed("Google could not start Drive authorization.", it) }
            .addOnCanceledListener(this) { authFailed("Google authorization was interrupted.") }
    }

    private fun authFailed(reason: String, error: Throwable? = null) {
        val retry = pendingAction ?: "sync"
        pendingAction = null
        authorizing = false
        awaitingConsent = false
        if (isFinishing || isDestroyed) return
        val message = driveAuthMessage((error as? ApiException)?.statusCode, reason)
        notice(message)
        AlertDialog.Builder(this).setTitle("Drive access unavailable")
            .setMessage(message)
            .setPositiveButton("Retry") { _, _ -> connect(retry) }
            .setNegativeButton("Close", null).show()
    }

    private fun authorized(result: AuthorizationResult) {
        Drive.auth.token = result.accessToken?.takeIf { it.isNotBlank() }
            ?: return authFailed("Google returned no Drive access token. Check the app’s OAuth access for this account.")
        continueAuthorization()
    }

    private fun continueAuthorization() {
        val action = pendingAction ?: return
        if (!loaded || awaitingConsent || authorizing || !resumed) return
        if ((action == "sync" || action.startsWith("first:")) && !Downloads.indexed) return
        if (action.startsWith("download:") && library[action.substringAfter(':')]?.let(Downloads::verifying) == true) return
        if (Drive.auth.token == null) return authorize()
        if (action.startsWith("play:") && player == null) return
        pendingAction = null
        if (action == "sync") return sync()
        if (action.startsWith("first:")) return sync(action.substringAfter(':'))
        val file = library[action.substringAfter(':')] ?: return notice("Recording no longer available.")
        when {
            action.startsWith("play:") -> History.refresh {
                if (!isDestroyed && resumed && file.key in library) play(file.key)
            }
            action.startsWith("chat:") -> showChat()
            else -> download(file)
        }
    }

    private fun sync(playAfter: String? = null) {
        val previousFiles = library.values.filter { it.source.startsWith(Drive.API + "/") }.map { it.key }.toSet()
        notice("Reading TwitchRecorder from Google Drive…")
        worker.execute {
            val result = runCatching {
                val folder = Drive.folder(applicationContext)
                check(prefs.getString("archiveFolder", folder) == folder) { "Reconnect the original Drive account to protect your history." }
                val files = Drive.recordings(applicationContext, folder)
                if (!prefs.contains("archiveFolder") && previousFiles.isNotEmpty()) {
                    check(files.any { it.key in previousFiles }) { "No matching recordings. Reconnect the original Drive account to protect your history." }
                }
                prefs.edit().putString("archiveFolder", folder).apply()
                files
            }
            runOnUiThread {
                if (isDestroyed) return@runOnUiThread
                result.onFailure { notice(it.message ?: "Could not load Drive") }.onSuccess { files ->
                    History.bind(files)
                    notice("Syncing playback history…")
                    History.refresh { ok ->
                        if (!isDestroyed) {
                            merge(files, true)
                            if (!ok) notice("History sync paused. Reconnect Drive to retry.")
                            if (resumed) {
                                status.removeCallbacks(poll)
                                status.postDelayed(poll, 30000)
                                if (playAfter != null && playAfter in library && Drive.auth.token != null) play(playAfter)
                            }
                        }
                    }
                }
            }
        }
    }

    override fun onActivityResult(code: Int, result: Int, data: Intent?) {
        super.onActivityResult(code,result,data)
        if (code == 2) {
            awaitingConsent = false
            if (data == null) {
                if (result == RESULT_CANCELED) {
                    pendingAction = null
                    return notice("Google returned without granting access. Tap Connect Drive to retry.")
                }
                return authFailed("Google returned no authorization data.")
            }
            // Google can return a status in the intent even when the activity did not report success.
            val response = runCatching { Identity.getAuthorizationClient(this).getAuthorizationResultFromIntent(data) }
                .getOrElse { return authFailed("Google did not grant Drive access. Check OAuth registration and test users.", it) }
            authorized(response)
        } else if (code == 1 && result == RESULT_OK && data != null) {
            val uris = data.clipData?.let { clips -> List(clips.itemCount) { clips.getItemAt(it).uri } }
                ?: listOfNotNull(data.data)
            notice("Reading Drive selection…")
            worker.execute {
                var denied = 0
                val items = uris.mapNotNull { uri ->
                    if (uri.scheme != "content" || uri.authority != "com.google.android.apps.docs.storage") return@mapNotNull null
                    runCatching {
                        contentResolver.query(uri,arrayOf(OpenableColumns.DISPLAY_NAME,OpenableColumns.SIZE,COLUMN_LAST_MODIFIED),null,null,null)?.use { cursor ->
                            check(cursor.moveToFirst())
                            val name = cursor.getString(0)
                            check(name.substringAfterLast('.').lowercase() in listOf("ts","mp4","m4a","aac","mp3","mkv"))
                            contentResolver.takePersistableUriPermission(uri,Intent.FLAG_GRANT_READ_URI_PERMISSION)
                            val modified = cursor.getColumnIndex(COLUMN_LAST_MODIFIED)
                            Recording(name, uri.toString(), if (cursor.isNull(1)) -1 else cursor.getLong(1),
                                modified = if (modified < 0 || cursor.isNull(modified)) 0 else cursor.getLong(modified))
                        }
                    }.onFailure { if (it is SecurityException) denied++ }.getOrNull()
                }
                val rejected = uris.size - items.size - denied
                runOnUiThread {
                    if (!isDestroyed) {
                        if (items.isNotEmpty()) merge(items)
                        val issues = mutableListOf<String>()
                        if (denied > 0) issues.add("Drive access denied for $denied file(s). Select them again.")
                        if (rejected > 0) issues.add("Skipped $rejected unreadable or unsupported file(s). Choose media in Google Drive.")
                        if (issues.isNotEmpty()) notice(issues.joinToString(" "))
                    }
                }
            }
        }
    }

    private fun download(file: Recording) {
        if (Downloads.verifying(file) || Downloads.available(file)) return
        if (file.source.startsWith(Drive.API) && Drive.auth.token == null) { connect("download:${file.key}"); return }
        if (!Downloads.start(applicationContext, file)) toast("A download is already running")
    }

    private fun remove(file: Recording) {
        AlertDialog.Builder(this).setTitle("Remove offline copy?")
            .setMessage("The original stays in Google Drive.").setNegativeButton("Cancel",null)
            .setPositiveButton("Remove") { _,_ ->
                Downloads.remove(applicationContext, file)
            }.show()
    }

    override fun onDestroy() {
        fullscreen?.dismiss()
        chat.close()
        player?.removeListener(this)
        screen.player = null
        MediaController.releaseFuture(connection)
        Downloads.detach(downloadListener)
        worker.shutdownNow()
        super.onDestroy()
    }
}
