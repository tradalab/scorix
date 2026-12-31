package dev.scorix

import android.content.ActivityNotFoundException
import android.content.Intent
import android.net.Uri
import android.os.Bundle

internal class BrowserPlugin : BrowserPluginBase() {
    override fun open(req: BrowserUrl, reply: Reply<Empty>) {
        val a = reply.call.activity ?: return reply.reject("no_activity", "opening a url needs an Activity on screen")
        // Started blind instead of checked with resolveActivity: from API 30 that
        // check sees no other app unless the manifest lists it under <queries>.
        try {
            a.startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(req.url)).apply { if (req.inApp) asCustomTab() })
            reply.resolve(Empty())
        } catch (e: ActivityNotFoundException) {
            reply.reject("unavailable", "no app can open ${req.url}")
        }
    }

    private fun Intent.asCustomTab() {
        putExtras(Bundle().apply { putBinder(CUSTOM_TAB_SESSION, null) })
        putExtra(CUSTOM_TAB_SHARE_STATE, CUSTOM_TAB_SHARE_OFF)
    }

    private companion object {
        const val CUSTOM_TAB_SESSION = "android.support.customtabs.extra.SESSION"
        const val CUSTOM_TAB_SHARE_STATE = "androidx.browser.customtabs.extra.SHARE_STATE"
        const val CUSTOM_TAB_SHARE_OFF = 2
    }
}
