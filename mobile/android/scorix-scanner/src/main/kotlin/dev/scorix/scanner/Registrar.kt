package dev.scorix.scanner

import android.content.Context
import dev.scorix.ScannerPlugin
import dev.scorix.ScorixPlugin
import dev.scorix.ScorixRegistrar

class Registrar : ScorixRegistrar {
    override fun plugins(context: Context): List<ScorixPlugin> = listOf(ScannerPlugin())
}
