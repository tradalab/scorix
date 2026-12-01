package dev.scorix

import android.app.LocaleManager
import android.os.Build
import android.os.LocaleList

internal class LocalePlugin : LocalePluginBase() {
    override fun get(req: Empty, reply: Reply<AppLocale>) {
        val c = ScorixHost.appContext ?: return reply.reject("unavailable", "the app is not started")
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.TIRAMISU) return reply.resolve(AppLocale())
        val locales = c.getSystemService(LocaleManager::class.java).applicationLocales
        reply.resolve(AppLocale(language = locales.toLanguageTags(), supported = true))
    }

    override fun set(req: AppLocale, reply: Reply<Empty>) {
        val c = ScorixHost.appContext ?: return reply.reject("unavailable", "the app is not started")
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.TIRAMISU) return reply.resolve(Empty())
        c.getSystemService(LocaleManager::class.java).applicationLocales =
            if (req.language.isEmpty()) LocaleList.getEmptyLocaleList() else LocaleList.forLanguageTags(req.language)
        reply.resolve(Empty())
    }
}
