package dev.scorix

import android.Manifest
import android.app.Activity
import android.content.Context
import android.content.pm.PackageManager
import android.media.MediaRecorder
import android.os.Build
import android.os.SystemClock
import java.io.File

internal class RecorderPlugin : RecorderPluginBase() {
    private var recorder: MediaRecorder? = null
    private var file: File? = null
    private var startedAt = 0L
    private var durationMs = 0L
    private var count = 0

    override fun start(req: RecorderStart, reply: Reply<RecorderStatus>) {
        val c = ScorixHost.appContext ?: return reply.reject("unavailable", "the app is not started")
        if (recorder != null) return reply.reject("busy", "a recording is already running")
        if (req.maxMs < 0 || req.maxMs > MAX_MS) return reply.reject("invalid_request", "max_ms ${req.maxMs} must be between 0 and $MAX_MS")
        val declared = c.packageManager.getPackageInfo(c.packageName, PackageManager.GET_PERMISSIONS)
            .requestedPermissions?.toSet().orEmpty()
        if (MIC !in declared) {
            return reply.reject(
                "unavailable",
                "the app does not declare the microphone: add <uses-permission android:name=\"android.permission.RECORD_AUDIO\" /> to its AndroidManifest.xml",
            )
        }
        if (granted(c)) return begin(c, req, reply)
        reply.call.requestPermissions(arrayOf(MIC)) {
            if (granted(c)) begin(c, req, reply) else reply.reject("denied", "the user did not allow the microphone")
        }
    }

    override fun stop(req: Empty, reply: Reply<Recording>) {
        if (recorder != null) finish()
        val f = file?.takeIf { it.exists() && it.length() > 0 } ?: return reply.reject("not_found", "nothing was recorded")
        val data = try { f.readBytes() } catch (e: java.io.IOException) { return reply.reject("failed", e.message ?: e.toString()) } finally { drop() }
        reply.resolve(Recording(data = data, mime = "audio/mp4", durationMs = durationMs))
    }

    override fun cancel(req: Empty, reply: Reply<Empty>) {
        if (recorder != null) finish()
        drop()
        reply.resolve(Empty())
    }

    override fun status(req: Empty, reply: Reply<RecorderStatus>) {
        val r = recorder ?: return reply.resolve(RecorderStatus(recording = false, elapsedMs = durationMs))
        val peak = try { r.maxAmplitude } catch (e: IllegalStateException) { 0 }
        reply.resolve(RecorderStatus(recording = true, elapsedMs = SystemClock.elapsedRealtime() - startedAt, level = (peak / 32767.0).coerceIn(0.0, 1.0)))
    }

    override fun onStop(activity: Activity) {
        if (recorder != null) finish()
    }

    private fun begin(c: Context, req: RecorderStart, reply: Reply<RecorderStatus>) {
        if (recorder != null) return reply.reject("busy", "a recording is already running")
        drop()
        val dir = File(c.cacheDir, "scorix-recorder").apply { mkdirs() }
        val out = File(dir, "${++count}.m4a")
        @Suppress("DEPRECATION")
        val r = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) MediaRecorder(c) else MediaRecorder()
        try {
            r.setAudioSource(MediaRecorder.AudioSource.MIC)
            r.setOutputFormat(MediaRecorder.OutputFormat.MPEG_4)
            r.setAudioEncoder(MediaRecorder.AudioEncoder.AAC)
            r.setAudioChannels(1)
            r.setAudioSamplingRate(SAMPLE_RATE)
            r.setAudioEncodingBitRate(BIT_RATE)
            r.setMaxDuration(if (req.maxMs == 0) MAX_MS else req.maxMs)
            r.setOutputFile(out.absolutePath)
            r.setOnInfoListener { _, what, _ ->
                if (what == MediaRecorder.MEDIA_RECORDER_INFO_MAX_DURATION_REACHED && recorder === r) finish()
            }
            r.prepare()
            r.start()
        } catch (e: Exception) {
            r.release()
            out.delete()
            return reply.reject("failed", e.message ?: e.toString())
        }
        recorder = r
        file = out
        startedAt = SystemClock.elapsedRealtime()
        durationMs = 0L
        reply.resolve(RecorderStatus(recording = true))
    }

    private fun finish() {
        val r = recorder ?: return
        recorder = null
        durationMs = SystemClock.elapsedRealtime() - startedAt
        try {
            r.stop()
        } catch (e: RuntimeException) {
            file?.delete()
            durationMs = 0L
        } finally {
            r.release()
        }
    }

    private fun drop() {
        file?.delete()
        file = null
    }

    private fun granted(c: Context) = c.checkSelfPermission(MIC) == PackageManager.PERMISSION_GRANTED

    private companion object {
        const val MIC = Manifest.permission.RECORD_AUDIO
        const val MAX_MS = 600_000
        const val SAMPLE_RATE = 44_100
        const val BIT_RATE = 64_000
    }
}
