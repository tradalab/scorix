package dev.scorix

import android.annotation.SuppressLint
import android.content.Context
import android.content.Intent
import android.content.pm.ShortcutInfo
import android.content.pm.ShortcutManager
import android.graphics.drawable.Icon
import android.os.Build
import androidx.annotation.RequiresApi
import org.json.JSONObject

internal object Shortcuts {
    const val ACTION = "dev.scorix.SHORTCUT"
    const val ID = "dev.scorix.shortcut.id"
    const val ROUTE = "dev.scorix.shortcut.route"

    @Volatile var launch = ShortcutItem()
        private set

    fun opened(c: Context, intent: Intent) {
        val id = intent.getStringExtra(ID) ?: return
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.N_MR1) return
        val m = c.getSystemService(ShortcutManager::class.java) ?: return
        val own = (m.manifestShortcuts + m.dynamicShortcuts + m.pinnedShortcuts).firstOrNull { it.id == id } ?: return
        val item = ShortcutItem(id = id, route = own.intent?.getStringExtra(ROUTE).orEmpty())
        launch = item
        ScorixHost.emit("mod:shortcut:opened", JSONObject().put("id", item.id).put("route", item.route))
    }
}

internal class ShortcutPlugin : ShortcutPluginBase() {
    private fun manager(reply: Reply<*>): Pair<Context, ShortcutManager>? {
        val c = ScorixHost.appContext ?: return null.also { reply.reject("unavailable", "the app is not started") }
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.N_MR1) return null.also { reply.reject("unavailable", "app shortcuts need Android 7.1") }
        return c to c.getSystemService(ShortcutManager::class.java)
    }

    override fun set(req: ShortcutList, reply: Reply<Empty>) {
        val (c, m) = manager(reply) ?: return
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.N_MR1) return
        val bad = req.items.firstOrNull { it.id.isEmpty() || it.label.isEmpty() }
        if (bad != null) return reply.reject("invalid_request", "a shortcut needs an id and a label")
        val launcher = c.packageManager.getLaunchIntentForPackage(c.packageName)?.component
            ?: return reply.reject("unavailable", "the app has no launcher Activity")
        val added = try {
            req.items.map { info(c, launcher.className, it) }
        } catch (e: IllegalArgumentException) {
            return reply.reject("invalid_request", e.message ?: e.toString())
        }
        val ids = req.items.map { it.id }.toSet()
        val kept = m.dynamicShortcuts.filter { it.id !in ids }
        try {
            m.dynamicShortcuts = kept + added
        } catch (e: IllegalArgumentException) {
            return reply.reject("invalid_request", "the launcher takes at most ${m.maxShortcutCountPerActivity} shortcuts")
        } catch (e: IllegalStateException) {
            return reply.reject("unavailable", e.message ?: e.toString())
        }
        reply.resolve(Empty())
    }

    override fun list(req: Empty, reply: Reply<ShortcutList>) {
        val (_, m) = manager(reply) ?: return
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.N_MR1) return
        reply.resolve(ShortcutList(items = m.dynamicShortcuts.map {
            ShortcutItem(
                id = it.id,
                label = it.shortLabel?.toString().orEmpty(),
                icon = it.extras?.getString(ICON).orEmpty(),
                route = it.intent?.getStringExtra(Shortcuts.ROUTE).orEmpty(),
            )
        }))
    }

    override fun remove(req: ShortcutIds, reply: Reply<Empty>) {
        val (_, m) = manager(reply) ?: return
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.N_MR1) return
        m.removeDynamicShortcuts(req.ids)
        reply.resolve(Empty())
    }

    override fun launch(req: Empty, reply: Reply<ShortcutItem>) = reply.resolve(Shortcuts.launch)

    @SuppressLint("DiscouragedApi")
    @RequiresApi(Build.VERSION_CODES.N_MR1)
    private fun info(c: Context, launcher: String, s: ShortcutItem): ShortcutInfo {
        val res = if (s.icon.isEmpty()) c.applicationInfo.icon else c.resources.getIdentifier(s.icon, "drawable", c.packageName)
        require(s.icon.isEmpty() || res != 0) { "no drawable named ${s.icon} in the app" }
        val intent = Intent(Shortcuts.ACTION).setClassName(c, launcher).putExtra(Shortcuts.ID, s.id).putExtra(Shortcuts.ROUTE, s.route)
        val b = ShortcutInfo.Builder(c, s.id).setShortLabel(s.label).setIntent(intent)
            .setExtras(android.os.PersistableBundle().apply { putString(ICON, s.icon) })
        if (res != 0) b.setIcon(Icon.createWithResource(c, res))
        return b.build()
    }

    private companion object {
        const val ICON = "dev.scorix.shortcut.icon"
    }
}
