package dev.scorix.play

import android.content.Context
import dev.scorix.AppUpdatePlugin
import dev.scorix.ReviewPlugin
import dev.scorix.ScorixPlugin
import dev.scorix.ScorixRegistrar

class Registrar : ScorixRegistrar {
    override fun plugins(context: Context): List<ScorixPlugin> = listOf(ReviewPlugin(), AppUpdatePlugin())
}
