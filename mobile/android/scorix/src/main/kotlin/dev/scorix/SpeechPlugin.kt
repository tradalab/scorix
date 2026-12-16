package dev.scorix

import android.content.Context
import android.os.Handler
import android.os.Looper
import android.speech.tts.TextToSpeech
import android.speech.tts.UtteranceProgressListener
import java.util.Locale

internal class SpeechPlugin : SpeechPluginBase() {
    private val main = Handler(Looper.getMainLooper())
    private var tts: TextToSpeech? = null
    private var ready = false
    private val waiting = mutableListOf<(TextToSpeech?) -> Unit>()
    private var current: Reply<Empty>? = null
    private var lastId = ""
    private var seq = 0

    override fun speak(req: SpeechText, reply: Reply<Empty>) {
        val c = ScorixHost.appContext ?: return reply.reject("unavailable", "the app is not started")
        if (req.text.isBlank()) return reply.reject("invalid_request", "text is empty")
        engine(c) { t ->
            if (t == null) return@engine reply.reject("unavailable", "this device has no text-to-speech engine")
            val locale = localeOf(req.lang)
            when (t.isLanguageAvailable(locale)) {
                TextToSpeech.LANG_MISSING_DATA -> return@engine reply.reject("unsupported", "the voice for ${locale.toLanguageTag()} is not downloaded")
                TextToSpeech.LANG_NOT_SUPPORTED -> return@engine reply.reject("unsupported", "no installed voice reads ${locale.toLanguageTag()}")
            }
            interrupt("a later Speak cut it in")
            t.setLanguage(locale)
            t.setSpeechRate(if (req.rate > 0) req.rate.toFloat() else 1f)
            t.setPitch(if (req.pitch > 0) req.pitch.toFloat() else 1f)
            val parts = chunks(req.text.trim(), TextToSpeech.getMaxSpeechInputLength() - 1)
            val run = ++seq
            parts.forEachIndexed { i, part -> t.speak(part, TextToSpeech.QUEUE_ADD, null, "$run.$i") }
            lastId = "$run.${parts.size - 1}"
            current = reply
            reply.call.onCancel { main.post { if (current === reply) { current = null; tts?.stop() } } }
        }
    }

    override fun stop(req: Empty, reply: Reply<Empty>) {
        interrupt("Stop was called")
        reply.resolve(Empty())
    }

    override fun available(req: SpeechLang, reply: Reply<SpeechSupport>) {
        val c = ScorixHost.appContext ?: return reply.reject("unavailable", "the app is not started")
        engine(c) { t ->
            if (t == null) return@engine reply.resolve(SpeechSupport())
            when (t.isLanguageAvailable(localeOf(req.lang))) {
                TextToSpeech.LANG_MISSING_DATA -> reply.resolve(SpeechSupport(needsData = true))
                TextToSpeech.LANG_NOT_SUPPORTED -> reply.resolve(SpeechSupport())
                else -> reply.resolve(SpeechSupport(available = true))
            }
        }
    }

    private fun interrupt(why: String) {
        val r = current ?: return
        current = null
        tts?.stop()
        r.reject("canceled", why)
    }

    private fun engine(c: Context, then: (TextToSpeech?) -> Unit) {
        val t = tts
        if (t != null && ready) return then(t)
        waiting += then
        if (t != null) return
        tts = TextToSpeech(c.applicationContext) { status -> main.post { initialized(status == TextToSpeech.SUCCESS) } }
    }

    private fun initialized(ok: Boolean) {
        val t = tts
        if (ok && t != null) {
            ready = true
            t.setOnUtteranceProgressListener(progress)
        } else {
            t?.shutdown()
            tts = null
        }
        val all = waiting.toList()
        waiting.clear()
        all.forEach { it(if (ok) t else null) }
    }

    private val progress = object : UtteranceProgressListener() {
        override fun onStart(utteranceId: String) {}

        override fun onDone(utteranceId: String) {
            main.post {
                if (utteranceId != lastId) return@post
                val r = current ?: return@post
                current = null
                r.resolve(Empty())
            }
        }

        @Deprecated("Deprecated in Java")
        override fun onError(utteranceId: String) = failed(utteranceId)

        override fun onError(utteranceId: String, errorCode: Int) = failed(utteranceId)

        private fun failed(utteranceId: String) {
            main.post {
                if (utteranceId.substringBefore('.') != lastId.substringBefore('.')) return@post
                val r = current ?: return@post
                current = null
                tts?.stop()
                r.reject("failed", "the speech engine could not read the text")
            }
        }
    }

    private fun localeOf(tag: String): Locale = if (tag.isBlank()) Locale.getDefault() else Locale.forLanguageTag(tag)

    private fun chunks(text: String, max: Int): List<String> {
        val out = mutableListOf<String>()
        var rest = text
        while (rest.length > max) {
            val window = rest.substring(0, max)
            val cut = listOf(". ", "! ", "? ", "\n", "; ", ", ", " ").map { window.lastIndexOf(it) }.firstOrNull { it > max / 2 }?.plus(1) ?: max
            out += rest.substring(0, cut).trim()
            rest = rest.substring(cut).trimStart()
        }
        if (rest.isNotEmpty()) out += rest
        return out
    }
}
