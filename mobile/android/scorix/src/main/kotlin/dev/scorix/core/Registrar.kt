package dev.scorix.core

import android.content.Context
import dev.scorix.AudioPlugin
import dev.scorix.BrowserPlugin
import dev.scorix.CapturePlugin
import dev.scorix.ClipboardPlugin
import dev.scorix.DialogPlugin
import dev.scorix.HapticsPlugin
import dev.scorix.KeystorePlugin
import dev.scorix.LinkPlugin
import dev.scorix.LocalePlugin
import dev.scorix.ScorixPlugin
import dev.scorix.ScorixRegistrar
import dev.scorix.SharePlugin
import dev.scorix.ShortcutPlugin
import dev.scorix.SpeechPlugin

class Registrar : ScorixRegistrar {
    override fun plugins(context: Context): List<ScorixPlugin> = listOf(KeystorePlugin(), ClipboardPlugin(), DialogPlugin(), BrowserPlugin(), SharePlugin(), LocalePlugin(), CapturePlugin(), HapticsPlugin(), AudioPlugin(), SpeechPlugin(), ShortcutPlugin(), LinkPlugin())
}
