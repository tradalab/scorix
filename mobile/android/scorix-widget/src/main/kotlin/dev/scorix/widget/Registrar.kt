package dev.scorix.widget

import android.content.Context
import dev.scorix.ScorixPlugin
import dev.scorix.ScorixRegistrar
import dev.scorix.ScorixWidget
import dev.scorix.WidgetPlugin

class Registrar : ScorixRegistrar {
    override fun plugins(context: Context): List<ScorixPlugin> = listOf(WidgetPlugin())

    override fun onBackgroundRefresh(context: Context) = ScorixWidget.refreshAll(context)
}
