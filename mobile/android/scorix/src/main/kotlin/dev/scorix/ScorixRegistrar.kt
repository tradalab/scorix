package dev.scorix

import android.app.Activity
import android.content.Context
import android.content.pm.PackageManager

/**
 * One per Android module, named in that module's manifest by a `dev.scorix.registrar.<module>`
 * meta-data and built by reflection with no arguments; plugins and onAttach run on the main thread.
 */
interface ScorixRegistrar {
    /** Built once per process, before the app's own plugins, which replace one of the same name. */
    fun plugins(context: Context): List<ScorixPlugin> = emptyList()

    /** Every time an Activity attaches to the host, including a recreated one. */
    fun onAttach(activity: Activity) {}

    /** On a WorkManager thread with no Activity; the process may hold no page either. */
    fun onBackgroundRefresh(context: Context) {}

    companion object {
        private const val PREFIX = "dev.scorix.registrar."

        @Volatile private var loaded: List<ScorixRegistrar>? = null

        /** The registrars of every module in the merged manifest, in meta-data name order. */
        fun all(context: Context): List<ScorixRegistrar> = loaded ?: synchronized(this) {
            loaded ?: load(context.applicationContext ?: context).also { loaded = it }
        }

        private fun load(c: Context): List<ScorixRegistrar> {
            val meta = c.packageManager.getApplicationInfo(c.packageName, PackageManager.GET_META_DATA).metaData ?: return emptyList()
            return meta.keySet().filter { it.startsWith(PREFIX) }.sorted().map { key ->
                val name = meta.getString(key) ?: throw IllegalStateException("meta-data $key names no registrar class")
                Class.forName(name).getDeclaredConstructor().newInstance() as ScorixRegistrar
            }
        }
    }
}
