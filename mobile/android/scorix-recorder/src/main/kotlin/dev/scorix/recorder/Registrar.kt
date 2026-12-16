package dev.scorix.recorder

import android.content.Context
import dev.scorix.RecorderPlugin
import dev.scorix.ScorixPlugin
import dev.scorix.ScorixRegistrar

class Registrar : ScorixRegistrar {
    override fun plugins(context: Context): List<ScorixPlugin> = listOf(RecorderPlugin())
}
