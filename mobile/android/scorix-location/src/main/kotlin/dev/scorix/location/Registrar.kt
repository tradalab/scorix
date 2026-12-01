package dev.scorix.location

import android.content.Context
import dev.scorix.LocationPlugin
import dev.scorix.ScorixPlugin
import dev.scorix.ScorixRegistrar

class Registrar : ScorixRegistrar {
    override fun plugins(context: Context): List<ScorixPlugin> = listOf(LocationPlugin())
}
