package dev.scorix.googlesignin

import android.content.Context
import dev.scorix.GoogleSignInPlugin
import dev.scorix.ScorixPlugin
import dev.scorix.ScorixRegistrar

class Registrar : ScorixRegistrar {
    override fun plugins(context: Context): List<ScorixPlugin> = listOf(GoogleSignInPlugin())
}
