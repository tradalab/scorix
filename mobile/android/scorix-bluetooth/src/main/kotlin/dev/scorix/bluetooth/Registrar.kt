package dev.scorix.bluetooth

import android.content.Context
import dev.scorix.BluetoothPlugin
import dev.scorix.ScorixPlugin
import dev.scorix.ScorixRegistrar

class Registrar : ScorixRegistrar {
    override fun plugins(context: Context): List<ScorixPlugin> = listOf(BluetoothPlugin())
}
