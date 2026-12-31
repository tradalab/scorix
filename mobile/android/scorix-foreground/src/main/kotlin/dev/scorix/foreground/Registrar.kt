package dev.scorix.foreground

import android.content.Context
import dev.scorix.ForegroundPlugin
import dev.scorix.ScorixPlugin
import dev.scorix.ScorixRegistrar

class Registrar : ScorixRegistrar {
    override fun plugins(context: Context): List<ScorixPlugin> = listOf(ForegroundPlugin())
}
