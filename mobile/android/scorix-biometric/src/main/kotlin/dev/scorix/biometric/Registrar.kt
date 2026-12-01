package dev.scorix.biometric

import android.content.Context
import dev.scorix.BiometricPlugin
import dev.scorix.ScorixPlugin
import dev.scorix.ScorixRegistrar

class Registrar : ScorixRegistrar {
    override fun plugins(context: Context): List<ScorixPlugin> = listOf(BiometricPlugin())
}
