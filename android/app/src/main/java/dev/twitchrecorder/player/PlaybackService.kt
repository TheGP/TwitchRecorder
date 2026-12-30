package dev.twitchrecorder.player

import android.os.Handler
import android.os.Looper
import androidx.media3.common.*
import androidx.media3.datasource.DefaultDataSource
import androidx.media3.datasource.DataSource
import androidx.media3.datasource.DataSpec
import androidx.media3.datasource.HttpDataSource
import androidx.media3.exoplayer.ExoPlayer
import androidx.media3.exoplayer.source.DefaultMediaSourceFactory
import androidx.media3.session.MediaSession
import androidx.media3.session.MediaSessionService

@androidx.media3.common.util.UnstableApi
class PlaybackService : MediaSessionService(), Player.Listener {
    private lateinit var session: MediaSession
    private val handler = Handler(Looper.getMainLooper())
    private val checkpoint = object : Runnable {
        override fun run() {
            save(checkpoint = true)
            handler.postDelayed(this, 10000)
        }
    }

    override fun onCreate() {
        super.onCreate()
        History.init(this)
        val sources = DefaultDataSource.Factory(this)
        val source = DataSource.Factory {
            val delegate = sources.createDataSource()
            object : DataSource by delegate {
                override fun open(dataSpec: DataSpec): Long {
                    if (!dataSpec.uri.toString().startsWith(Drive.API + "/")) return delegate.open(dataSpec)
                    return Drive.auth.request({ Drive.renew(applicationContext, it) }) { access ->
                        try {
                            delegate.open(dataSpec.withAdditionalHeaders(mapOf("Authorization" to "Bearer $access")))
                        } catch (error: HttpDataSource.InvalidResponseCodeException) {
                            if (error.responseCode != 401) throw error
                            delegate.close()
                            throw Unauthorized()
                        }
                    }
                }
            }
        }
        val player = ExoPlayer.Builder(this)
            .setMediaSourceFactory(DefaultMediaSourceFactory(source))
            .setAudioAttributes(AudioAttributes.DEFAULT, true)
            .setHandleAudioBecomingNoisy(true)
            .setSeekBackIncrementMs(30000).setSeekForwardIncrementMs(30000)
            .setWakeMode(C.WAKE_MODE_NETWORK)
            .build()
        session = MediaSession.Builder(this, player).build()
        player.addListener(this)
    }

    override fun onGetSession(controllerInfo: MediaSession.ControllerInfo) = session

    private fun save(checkpoint: Boolean = false) {
        val p = session.player
        val id = p.currentMediaItem?.mediaId ?: return
        if (p.playbackState == Player.STATE_READY && p.currentPosition > 0)
            History.set(id, "p", p.currentPosition.toString(), checkpoint)
    }

    override fun onIsPlayingChanged(isPlaying: Boolean) {
        handler.removeCallbacks(checkpoint)
        if (isPlaying) handler.post(checkpoint) else save()
    }

    override fun onPlaybackStateChanged(state: Int) {
        if (state == Player.STATE_ENDED) {
            val id = session.player.currentMediaItem?.mediaId ?: return
            History.set(id, "w", "1")
            History.set(id, "p", "0")
        }
    }

    override fun onDestroy() {
        handler.removeCallbacks(checkpoint)
        if (session.player.isPlaying) save()
        session.player.removeListener(this)
        session.player.release()
        session.release()
        super.onDestroy()
    }
}
