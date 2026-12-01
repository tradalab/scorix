package dev.scorix.notification

import android.content.Context
import dev.scorix.NotificationAlarm
import dev.scorix.NotificationPlugin
import dev.scorix.ScorixPlugin
import dev.scorix.ScorixRegistrar

class Registrar : ScorixRegistrar {
    override fun plugins(context: Context): List<ScorixPlugin> = listOf(NotificationPlugin())

    override fun onBackgroundRefresh(context: Context) = NotificationAlarm.fire(context)
}
