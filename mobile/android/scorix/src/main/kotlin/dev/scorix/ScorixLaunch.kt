package dev.scorix

import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.net.Uri

object ScorixLaunch {
    /** Opens the launcher Activity by name, so no intent filter is needed; a non-empty [url] reaches Go as a deep link. */
    fun open(c: Context, url: String): PendingIntent {
        val launch = c.packageManager.getLaunchIntentForPackage(c.packageName) ?: Intent()
        val intent = if (url.isEmpty()) launch else Intent(Intent.ACTION_VIEW, Uri.parse(url)).setComponent(launch.component)
        return PendingIntent.getActivity(c, url.hashCode(), intent, PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
    }
}
