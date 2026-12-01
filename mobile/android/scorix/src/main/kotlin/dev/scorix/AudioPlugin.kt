package dev.scorix

import android.app.Activity
import android.media.AudioAttributes
import android.media.MediaPlayer
import android.media.SoundPool
import android.os.Handler
import android.os.Looper
import java.io.File
import java.io.IOException

internal class AudioPlugin : AudioPluginBase() {
    private class Pending(val id: String, val file: File, val reply: Reply<Empty>)

    private val main = Handler(Looper.getMainLooper())
    private var pool: SoundPool? = null
    private var seq = 0
    private val latest = HashMap<String, Int>()
    private val effects = HashMap<String, Int>()
    private val effectFiles = HashMap<String, File>()
    private val decoding = HashMap<Int, Pending>()
    private val decodingOf = HashMap<String, Int>()
    private val tracks = HashMap<String, File>()
    private var player: MediaPlayer? = null
    private var playing: String? = null
    private var pausedByUser = false
    private var pausedByStop = false

    private fun attributes(content: Int) = AudioAttributes.Builder()
        .setUsage(AudioAttributes.USAGE_GAME)
        .setContentType(content)
        .build()

    private fun pool(): SoundPool = pool ?: SoundPool.Builder()
        .setMaxStreams(MAX_STREAMS)
        .setAudioAttributes(attributes(AudioAttributes.CONTENT_TYPE_SONIFICATION))
        .build()
        .also { p ->
            p.setOnLoadCompleteListener { _, sample, status -> decoded(sample, status == 0) }
            pool = p
        }

    private fun decoded(sample: Int, ok: Boolean) {
        val job = decoding.remove(sample) ?: return
        decodingOf.remove(job.id)
        if (!ok) {
            pool?.unload(sample)
            job.file.delete()
            return job.reply.reject("failed", "clip ${job.id} could not be decoded")
        }
        dropEffect(job.id)
        effects[job.id] = sample
        effectFiles[job.id] = job.file
        job.reply.resolve(Empty())
    }

    private fun dropEffect(id: String) {
        effects.remove(id)?.let { pool?.unload(it) }
        effectFiles.remove(id)?.delete()
    }

    private fun cancelDecoding(id: String) {
        val sample = decodingOf.remove(id) ?: return
        val job = decoding.remove(sample) ?: return
        pool?.unload(sample)
        job.file.delete()
        job.reply.reject("cancelled", "a later Load or Unload of ${job.id} replaced it")
    }

    private fun dropTrack(id: String) {
        if (playing == id) release()
        tracks.remove(id)?.delete()
    }

    private fun fileFor(id: String, music: Boolean, token: Int): File? {
        val dir = File(ScorixHost.appContext?.cacheDir ?: return null, CACHE_DIR).apply { mkdirs() }
        val safe = id.replace(Regex("[^A-Za-z0-9._-]"), "_")
        return File(dir, "${if (music) "music" else "effect"}-$safe-${id.hashCode().toUInt()}-$token")
    }

    override fun load(req: AudioClip, reply: Reply<Empty>) {
        if (req.id.isEmpty()) return reply.reject("invalid_request", "a clip needs an id")
        if (req.data.isEmpty()) return reply.reject("invalid_request", "clip ${req.id} has no data")
        val token = ++seq
        val file = fileFor(req.id, req.music, token) ?: return reply.reject("unavailable", "the app is not started")
        latest[req.id] = token
        Thread {
            try {
                file.writeBytes(req.data)
            } catch (e: IOException) {
                file.delete()
                return@Thread reply.reject("failed", e.message ?: e.toString())
            }
            main.post {
                if (latest[req.id] != token) {
                    file.delete()
                    return@post reply.reject("cancelled", "a later Load or Unload of ${req.id} replaced it")
                }
                if (req.music) {
                    dropTrack(req.id)
                    tracks[req.id] = file
                    return@post reply.resolve(Empty())
                }
                cancelDecoding(req.id)
                val sample = pool().load(file.path, 1)
                decoding[sample] = Pending(req.id, file, reply)
                decodingOf[req.id] = sample
            }
        }.start()
    }

    override fun unload(req: AudioId, reply: Reply<Empty>) {
        latest[req.id] = ++seq
        cancelDecoding(req.id)
        dropEffect(req.id)
        dropTrack(req.id)
        reply.resolve(Empty())
    }

    override fun play(req: AudioPlay, reply: Reply<AudioStream>) {
        if (pausedByStop) return reply.reject("paused", "the app is off screen")
        val sample = effects[req.id] ?: return reply.reject("not_found", "no effect loaded as ${req.id}")
        val v = req.volume.toFloat().coerceIn(0f, 1f)
        val stream = pool().play(sample, v, v, 1, req.loop, req.rate.toFloat().coerceIn(0.5f, 2f))
        if (stream == 0) return reply.reject("failed", "no free stream for ${req.id}")
        reply.resolve(AudioStream(stream))
    }

    override fun stop(req: AudioStream, reply: Reply<Empty>) {
        pool?.stop(req.stream)
        reply.resolve(Empty())
    }

    override fun musicPlay(req: AudioMusic, reply: Reply<Empty>) {
        val file = tracks[req.id] ?: return reply.reject("not_found", "no music loaded as ${req.id}")
        release()
        val volume = req.volume.toFloat().coerceIn(0f, 1f)
        val p = MediaPlayer()
        try {
            p.setAudioAttributes(attributes(AudioAttributes.CONTENT_TYPE_MUSIC))
            p.setDataSource(file.path)
            p.isLooping = req.loop
            p.setVolume(volume, volume)
            p.prepare()
        } catch (e: Exception) {
            p.release()
            return reply.reject("failed", e.message ?: e.toString())
        }
        p.setOnCompletionListener { if (player === it) release() }
        p.setOnErrorListener { mp, _, _ ->
            if (player === mp) release()
            true
        }
        player = p
        playing = req.id
        pausedByUser = false
        if (!pausedByStop) p.start()
        reply.resolve(Empty())
    }

    override fun musicPause(req: Empty, reply: Reply<Empty>) {
        pausedByUser = true
        player?.takeIf { it.isPlaying }?.pause()
        reply.resolve(Empty())
    }

    override fun musicResume(req: Empty, reply: Reply<Empty>) {
        pausedByUser = false
        if (!pausedByStop) player?.start()
        reply.resolve(Empty())
    }

    override fun musicStop(req: Empty, reply: Reply<Empty>) {
        release()
        reply.resolve(Empty())
    }

    override fun musicVolume(req: AudioVolume, reply: Reply<Empty>) {
        val v = req.volume.toFloat().coerceIn(0f, 1f)
        player?.setVolume(v, v)
        reply.resolve(Empty())
    }

    override fun onStop(activity: Activity) {
        pausedByStop = true
        pool?.autoPause()
        player?.takeIf { it.isPlaying }?.pause()
    }

    override fun onStart(activity: Activity) {
        pausedByStop = false
        pool?.autoResume()
        if (!pausedByUser) player?.start()
    }

    private fun release() {
        player?.release()
        player = null
        playing = null
    }

    private companion object {
        const val MAX_STREAMS = 8
        const val CACHE_DIR = "scorix-audio"
    }
}
